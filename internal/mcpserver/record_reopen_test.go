package mcpserver

import (
	"errors"
	"image"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	models "github.com/device-management-toolkit/go-wsman-messages/v2/pkg/wsman/cim/models"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Srv-02/openlamt/internal/amt"
	"github.com/Srv-02/openlamt/internal/capture"
	"github.com/Srv-02/openlamt/internal/favorites"
	"github.com/Srv-02/openlamt/internal/kvm/kvmtest"
	"github.com/Srv-02/openlamt/internal/session"
)

// fastReopen makes a recording reopen its session after 1 ms instead of seconds.
func fastReopen(t *testing.T) {
	t.Helper()
	oldDelay, oldMax := recReopenDelay, recReopenMax
	recReopenDelay, recReopenMax = time.Millisecond, 4*time.Millisecond
	t.Cleanup(func() { recReopenDelay, recReopenMax = oldDelay, oldMax })
}

// feedProbe sees the steps of a recording's feed (kvmManager.onFeed) and can hold it at one.
type feedProbe struct {
	t      *testing.T
	events chan string
	mu     sync.Mutex
	holds  map[string]chan struct{}
}

// probeFeed installs a probe on the server of h; call it before kvm_record_start.
func probeFeed(h *harness) *feedProbe {
	p := &feedProbe{t: h.t, events: make(chan string, 4096), holds: map[string]chan struct{}{}}
	h.srv.s.kvm.onFeed = func(step string) {
		p.mu.Lock()
		hold := p.holds[step]
		p.mu.Unlock()
		select {
		case p.events <- step:
		default:
		}
		if hold != nil {
			<-hold
		}
	}
	return p
}

// hold stops the feed at step until release is called; later steps of that name pass.
func (p *feedProbe) hold(step string) (release func()) {
	ch := make(chan struct{})
	p.mu.Lock()
	p.holds[step] = ch
	p.mu.Unlock()
	var once sync.Once
	release = func() {
		once.Do(func() {
			p.mu.Lock()
			delete(p.holds, step)
			p.mu.Unlock()
			close(ch)
		})
	}
	p.t.Cleanup(release)
	return release
}

// wait waits up to 5 s for step and returns the steps seen before it.
func (p *feedProbe) wait(step string) []string {
	p.t.Helper()
	var seen []string
	deadline := time.After(5 * time.Second)
	for {
		select {
		case s := <-p.events:
			if s == step {
				return seen
			}
			seen = append(seen, s)
		case <-deadline:
			p.t.Fatalf("the recording never reached %q (steps: %v)", step, seen)
		}
	}
}

func count(steps []string, step string) int {
	n := 0
	for _, s := range steps {
		if s == step {
			n++
		}
	}
	return n
}

func warningsOf(out map[string]any) string {
	var all []string
	ws, _ := out["warnings"].([]any)
	for _, w := range ws {
		all = append(all, w.(string))
	}
	return strings.Join(all, "\n")
}

// dropKVM ends the KVM session of NUC as AMT does: the client closes, the entry stays.
func dropKVM(h *harness) {
	e := h.kvmEntry("NUC")
	e.mu.Lock()
	c := e.client
	e.mu.Unlock()
	_ = c.Close()
}

// returnsWithin runs f and fails the test if it does not return within 5 s.
func returnsWithin(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s blocks while the recording reopens the KVM session", what)
	}
}

// startHangingReopen starts a recording on NUC whose reopen hangs in OpenKVM until the test ends.
func startHangingReopen(t *testing.T) (*harness, map[string]any) {
	fastReopen(t)
	h, _, _ := recHarness(t)
	p := probeFeed(h)
	start := h.mustOK("kvm_record_start", dev("NUC", "folder", t.TempDir()))
	gate := make(chan struct{})
	h.devices["192.0.2.10"].KVMGate = gate
	t.Cleanup(func() { close(gate) }) // runs before the server's Close
	dropKVM(h)
	p.wait("open")
	return h, start
}

// TestKVMRecordStopReturnsWhileReopenHangs: a reopen of the recording that hangs at the device
// never blocks kvm_record_stop (defect 1 of #204).
func TestKVMRecordStopReturnsWhileReopenHangs(t *testing.T) {
	h, start := startHangingReopen(t)
	var out map[string]any
	returnsWithin(t, "kvm_record_stop", func() { out = h.mustOK("kvm_record_stop", dev("NUC")) })
	if out["path"] != start["path"] || out["ended_by"] != "stopped" {
		t.Fatalf("%v", out)
	}
	readAVI(t, start["path"].(string))
	returnsWithin(t, "kvm_disconnect", func() { h.mustOK("kvm_disconnect", dev("NUC")) })
}

// TestKVMServerCloseReturnsWhileReopenHangs: the same for the server's Close.
func TestKVMServerCloseReturnsWhileReopenHangs(t *testing.T) {
	h, start := startHangingReopen(t)
	returnsWithin(t, "Close", h.srv.Close)
	readAVI(t, start["path"].(string))
}

// TestKVMRecordingWaitsForPowerAction: while a power action runs the recording never opens
// KVM again, whether the action closed the session or AMT had ended it before (defect 2).
func TestKVMRecordingWaitsForPowerAction(t *testing.T) {
	for _, ended := range []bool{false, true} {
		name := map[bool]string{false: "session open", true: "session ended before"}[ended]
		t.Run(name, func(t *testing.T) {
			fastReopen(t)
			h, srv, _ := recHarness(t)
			f := h.devices["192.0.2.10"]
			p := probeFeed(h)
			start := h.mustOK("kvm_record_start", dev("NUC", "folder", t.TempDir()))
			release := func() {}
			if ended {
				release = p.hold("delay")
				dropKVM(h)
				p.wait("delay")
			}
			gate := make(chan struct{})
			endPower := sync.OnceFunc(func() { close(gate) })
			t.Cleanup(endPower)
			f.PowerGate = gate
			done := make(chan string, 1)
			go func() {
				text, _, _ := h.call("power_action", dev("NUC", "action", "cycle"))
				done <- text
			}()
			eventually(t, "power command", f.PowerStarted)
			release()
			p.wait("power")
			if n := srv.Connections(); n != 1 {
				t.Fatalf("%d KVM connections while the power action runs", n)
			}
			endPower()
			if text := <-done; !strings.Contains(text, "accepted") {
				t.Fatalf("power_action: %s", text)
			}
			p.wait("resumed")
			if n := srv.Connections(); n != 2 {
				t.Fatalf("connections %d", n)
			}
			out := h.mustOK("kvm_record_stop", dev("NUC"))
			if w := warningsOf(out); !strings.Contains(w, "power action") || !strings.Contains(w, "the video shows the last picture") {
				t.Fatalf("warnings %q", w)
			}
			readAVI(t, start["path"].(string))
		})
	}
}

// TestKVMRecordingNeverTurnsKVMOn: KVM that the person turned off stays off; the recording
// waits instead (defect 3). The defaults would let a tool call turn it on (group settings on,
// require_client_confirmation off).
func TestKVMRecordingNeverTurnsKVMOn(t *testing.T) {
	fastReopen(t)
	h, _, _ := recHarness(t)
	f := h.devices["192.0.2.10"]
	p := probeFeed(h)
	start := h.mustOK("kvm_record_start", dev("NUC", "folder", t.TempDir()))
	release := p.hold("delay")
	dropKVM(h)
	p.wait("delay")
	f.Redirection().KVMOff = true // as after set_remote_features with kvm false
	release()
	p.wait("wait")
	if on := f.RedirectionEnabled(); len(on) != 0 {
		t.Fatalf("the recording turned on %v", on)
	}
	out := h.mustOK("kvm_record_stop", dev("NUC"))
	w := warningsOf(out)
	if !strings.Contains(w, "KVM is turned off on the device") || !strings.Contains(w, "until the recording ended") {
		t.Fatalf("warnings %q", w)
	}
	readAVI(t, start["path"].(string))
}

// TestKVMRecordingNeverStartsConsent: a reopen that needs user consent makes the device show no
// code; the recording waits until kvm_connect with the code opened the session, then goes on
// with it (defect 4).
func TestKVMRecordingNeverStartsConsent(t *testing.T) {
	fastReopen(t)
	h, srv, _ := recHarness(t)
	f := h.devices["192.0.2.10"]
	p := probeFeed(h)
	start := h.mustOK("kvm_record_start", dev("NUC", "folder", t.TempDir()))
	release := p.hold("delay")
	dropKVM(h)
	p.wait("delay")
	f.Consent, f.ConsentCode = true, "123456"
	release()
	seen := p.wait("wait")
	if n := f.ConsentPrompts(); n != 0 {
		t.Fatalf("the recording started user consent %d times", n)
	}
	if n := count(seen, "open"); n != 1 {
		t.Fatalf("%d opens before waiting (steps %v)", n, seen)
	}
	h.mustOK("kvm_connect", dev("NUC", "consent_code", "123456"))
	p.wait("resumed")
	if n := f.ConsentPrompts(); n != 1 {
		t.Fatalf("consent prompts %d, want the one of kvm_connect", n)
	}
	if n := srv.Connections(); n != 2 {
		t.Fatalf("connections %d", n)
	}
	out := h.mustOK("kvm_record_stop", dev("NUC"))
	w := warningsOf(out)
	if !strings.Contains(w, "user consent") || !strings.Contains(w, " to ") || strings.Contains(w, "until the recording ended") {
		t.Fatalf("warnings %q", w)
	}
	readAVI(t, start["path"].(string))
}

// limitRecording puts a recording on the entry of NUC that ends by itself at its size limit.
func limitRecording(t *testing.T, h *harness) *capture.Recorder {
	t.Helper()
	f, err := capture.CreateUnique(t.TempDir(), "limit.avi")
	if err != nil {
		t.Fatal(err)
	}
	noise := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for i := range noise.Pix {
		noise.Pix[i] = byte(i * 7)
	}
	r, err := capture.StartRecorder(f, noise, capture.RecorderOptions{FPS: 30, Limit: 4000})
	if err != nil {
		t.Fatal(err)
	}
	e := h.kvmEntry("NUC")
	e.mu.Lock()
	rec := newRecording(r, 30)
	e.rec = rec
	e.mu.Unlock()
	deadline := time.After(5 * time.Second)
	for {
		r.Offer(noise)
		select {
		case <-rec.ended: // the recording saw its limit and finished the file
			return r
		case <-deadline:
			t.Fatal("the recording never reached its limit")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// TestKVMRecordResultSurvivesIdleTimeout: a recording that ended at its limit no longer keeps
// the session; after the idle timeout removed it, kvm_record_stop still returns the result,
// once (defect 5a).
func TestKVMRecordResultSurvivesIdleTimeout(t *testing.T) {
	h, _, _ := recHarness(t)
	clock, skew := skewClock()
	h.srv.s.kvm.now = clock
	r := limitRecording(t, h)
	e := h.kvmEntry("NUC")
	skew.Store(int64(3 * time.Hour))
	h.srv.s.kvm.expire(e)
	if h.kvmEntry("NUC") != nil {
		t.Fatal("the session of a finished recording stays open after the idle timeout")
	}
	out := h.mustOK("kvm_record_stop", dev("NUC"))
	if out["path"] != r.Path() || !strings.Contains(out["ended_by"].(string), "size limit") {
		t.Fatalf("%v", out)
	}
	h.mustFail("kvm_record_stop", dev("NUC"), "No recording")
}

// TestKVMRecordResultAfterFavoriteChange: update_favorite and delete_favorite end the session
// and return the finished recording (defect 5b).
func TestKVMRecordResultAfterFavoriteChange(t *testing.T) {
	for _, tool := range []string{"update_favorite", "delete_favorite"} {
		t.Run(tool, func(t *testing.T) {
			h := newFavHarness(t)
			h.saved("NUC", "192.0.2.10", false)
			f := &session.Fake{FP: testFP, St: amt.Status{PowerState: models.PowerStateOn, AMTVersion: "16.1.25", ControlMode: amt.ControlModeAdmin}}
			h.devices["192.0.2.10"] = f
			addKVM(t, f, kvmtest.Options{Width: 128, Height: 64, Updates: [][]byte{solidUpdate(128, 64, red565)}})
			h.elicit = func(*mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
			}
			h.cfg.KVMIdleTimeout = time.Hour
			h.start()
			h.mustOK("kvm_connect", dev("NUC"))
			start := h.mustOK("kvm_record_start", dev("NUC", "folder", t.TempDir()))
			args := dev("NUC")
			if tool == "update_favorite" {
				args = dev("NUC", "host", "192.0.2.11")
			}
			out := h.mustOK(tool, args)
			rec, _ := out["recording"].(map[string]any)
			if rec["path"] != start["path"] || !strings.Contains(rec["ended_by"].(string), "favorite") {
				t.Fatalf("%v", out)
			}
			readAVI(t, start["path"].(string))
		})
	}
}

// TestCaptureNameLimitsBytes: a long name of multi-byte characters is cut to at most
// maxCaptureName bytes at a character boundary, so the file can be created (defect 6).
func TestCaptureNameLimitsBytes(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 11, 12, 0, time.UTC)
	long := strings.Repeat("日", 100)
	got, err := captureName(long, "NUC", now, "png")
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSuffix(got, ".png")
	if len(base) > maxCaptureName || !utf8.ValidString(got) || !strings.HasPrefix(long, base) || len(base) < maxCaptureName-3 {
		t.Fatalf("%q (%d bytes)", got, len(base))
	}
	h, _, _ := recHarness(t)
	dir := t.TempDir()
	_, _, out := h.screenshot(dev("NUC", "save", true, "folder", dir, "name", long))
	if p, _ := out["saved_path"].(string); filepath.Dir(p) != dir {
		t.Fatalf("%v", out)
	}
	if _, err := os.Stat(out["saved_path"].(string)); err != nil {
		t.Fatal(err)
	}
}

// TestCaptureNameAvoidsReservedNames: Windows device names get a prefix on every OS, so a file
// never goes to a device and stays portable (defect 7).
func TestCaptureNameAvoidsReservedNames(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 11, 12, 0, time.UTC)
	for _, tc := range []struct{ name, want string }{
		{"NUL", "openlamt-NUL.avi"},
		{"nul.txt", "openlamt-nul.avi"},
		{"con", "openlamt-con.avi"},
		{"Prn", "openlamt-Prn.avi"},
		{"AUX ", "openlamt-AUX.avi"},
		{"COM1", "openlamt-COM1.avi"},
		{"lpt9.avi", "openlamt-lpt9.avi"},
		{"CON.tar.gz", "openlamt-CON.tar.avi"},
		{"com¹", "openlamt-com¹.avi"},
		{"console", "console.avi"},
		{"COM10", "COM10.avi"},
		{"nullzwo", "nullzwo.avi"},
	} {
		got, err := captureName(tc.name, "NUC", now, "avi")
		if err != nil || got != tc.want {
			t.Errorf("%q: %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
}

// TestRecordingGapWarnings: each time without session is one warning with UTC times; the list
// is capped at maxGapWarnings plus a count, and a gap open at the end says so.
func TestRecordingGapWarnings(t *testing.T) {
	f, err := capture.CreateUnique(t.TempDir(), "gaps.avi")
	if err != nil {
		t.Fatal(err)
	}
	r, err := capture.StartRecorder(f, image.NewRGBA(image.Rect(0, 0, 16, 16)), capture.RecorderOptions{FPS: 1})
	if err != nil {
		t.Fatal(err)
	}
	rec := newRecording(r, 1)
	clock := time.Date(2026, 11, 28, 14, 2, 10, 0, time.FixedZone("CET", 3600))
	rec.now = func() time.Time { return clock }
	rec.lost(whyPower)
	clock = clock.Add(90 * time.Second)
	rec.resumed()
	for range maxGapWarnings + 4 {
		rec.lost(whyAMT)
		rec.because("the device asked for user consent")
		rec.resumed()
	}
	rec.lost(whyAMT) // open at the end: the 26th gap
	res := rec.end("stopped")
	if len(res.Warnings) != maxGapWarnings+1 {
		t.Fatalf("%d warnings: %q", len(res.Warnings), res.Warnings)
	}
	want := "KVM was closed from 2026-11-28 13:02:10 UTC to 13:03:40 UTC (power action); the video shows the last picture meanwhile."
	if res.Warnings[0] != want {
		t.Fatalf("first warning %q, want %q", res.Warnings[0], want)
	}
	if w := res.Warnings[1]; !strings.Contains(w, "(AMT ended the session; the device asked for user consent)") {
		t.Fatalf("second warning %q", w)
	}
	if last := res.Warnings[maxGapWarnings]; last != "KVM was closed 6 more times; the video shows the last picture meanwhile." {
		t.Fatalf("last warning %q", last)
	}
}

// reopenRun is a recording on NUC whose session dropped while the saved favorite changed (see
// changeFavoriteDuringReopen).
type reopenRun struct {
	h      *harness
	p      *feedProbe
	srv    *kvmtest.Server
	key    string // favKey of NUC before the change
	before int    // connects before the reopen
	step   string // what the feed did: "wait", "resumed" or "closed"
	path   string // the video (the first file under capture.record_always)
}

// changeFavoriteDuringReopen starts a recording on NUC (128x64 red screen; under
// capture.record_always if always), with setup run on the harness before it starts. It drops
// the session, changes the saved favorites with change while the feed waits before its reopen
// (as the OpenLAMT app does in the favorites file) and lets the reopen go on until the feed
// waits, resumed or closed the session.
func changeFavoriteDuringReopen(t *testing.T, always bool, setup func(h *harness), change func(favs favList)) reopenRun {
	t.Helper()
	fastReopen(t)
	h := newHarness(t)
	f := h.addDevice("NUC", "192.0.2.10", false)
	if err := h.keys.SetFingerprint("192.0.2.10", "admin", testFP); err != nil { // so TLS would work
		t.Fatal(err)
	}
	srv := addKVM(t, f, redScreen())
	dir := t.TempDir()
	h.cfg.KVMIdleTimeout = time.Hour
	if always {
		h.cfg.RecordAlways, h.cfg.CaptureFolder = true, dir
	}
	if setup != nil {
		setup(h)
	}
	h.start()
	home := t.TempDir()
	h.srv.s.home = func() (string, error) { return home, nil }
	r := reopenRun{h: h, srv: srv, key: h.key("NUC")}
	r.p = probeFeed(h)
	h.mustOK("kvm_connect", dev("NUC"))
	if always {
		r.path = aviFiles(t, dir)[0]
	} else {
		r.path = h.mustOK("kvm_record_start", dev("NUC", "folder", dir))["path"].(string)
	}
	release := r.p.hold("delay")
	dropKVM(h)
	r.p.wait("delay")
	r.before = len(h.connectCalls())
	change(h.favs)
	release()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case s := <-r.p.events:
			if s == "wait" || s == "resumed" || s == "closed" {
				r.step = s
				return r
			}
		case <-deadline:
			t.Fatal("the recording neither opened the session again, nor waited, nor closed it")
		}
	}
}

// TestKVMRecordingReopenFollowsTheFavorite (#220): a recording that opens its dropped session
// again by itself never does so with a favorite that changed in the OpenLAMT app meanwhile. A
// changed TLS setting makes it wait, and the next tool call opens the session with the current
// favorite; a favorite that no longer reaches the device (host or user changed, removed, not
// allowed) ends the recording and closes the session. A favorite that still reaches the device
// the same way (only renamed) is opened again.
func TestKVMRecordingReopenFollowsTheFavorite(t *testing.T) {
	for _, always := range []bool{false, true} {
		mode := map[bool]string{false: "agent recording", true: "record_always"}[always]
		t.Run(mode+"/TLS turned on", func(t *testing.T) {
			r := changeFavoriteDuringReopen(t, always, nil, func(favs favList) { favs[0].UseTLS = true })
			h := r.h
			if r.step != "wait" {
				t.Fatalf("the recording opened the session again after TLS was turned on (step %q)", r.step)
			}
			for _, c := range h.connectCalls()[r.before:] {
				if !c.UseTLS {
					t.Fatal("the recording connected without TLS")
				}
			}
			// The next tool call opens the session with the current favorite, and the recording
			// goes on with it.
			h.screenshot(dev("NUC"))
			r.p.wait("resumed")
			calls := h.connectCalls()
			if last := calls[len(calls)-1]; !last.UseTLS {
				t.Fatal("the tool call opened the session without TLS")
			}
			// The session drops again: now the recording opens it again by itself, with TLS, and
			// knows that the session uses it.
			dropKVM(h)
			r.p.wait("resumed")
			calls = h.connectCalls()
			if last := calls[len(calls)-1]; !last.UseTLS {
				t.Fatal("the recording opened the session again without TLS")
			}
			if n := r.srv.Connections(); n != 3 {
				t.Fatalf("%d KVM connections", n)
			}
			if tls, ok := h.srv.s.kvm.sessionTLS(h.favs[0]); !ok || !tls {
				t.Fatalf("session TLS %v, running %v", tls, ok)
			}
			if !always {
				out := h.mustOK("kvm_record_stop", dev("NUC"))
				if w := warningsOf(out); !strings.Contains(w, "TLS setting of the favorite changed") {
					t.Fatalf("warnings %q", w)
				}
			}
		})
		for _, tc := range []struct {
			name   string
			setup  func(h *harness)
			change func(favs favList)
			// what the next kvm_screenshot and kvm_record_stop say
			wantShot, wantStop string
		}{
			{"host changed", nil, func(favs favList) { favs[0].Host = "192.0.2.11" }, "No KVM session is open", "No recording"},
			{"user changed", nil, func(favs favList) { favs[0].Username = "bob" }, "No KVM session is open", "No recording"},
			{"renamed to a name not allowed", func(h *harness) { h.cfg.AllowedDevices = []string{"NUC"} },
				func(favs favList) { favs[0].Name = "Other" }, "No favorite named", "No favorite named"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				r := changeFavoriteDuringReopen(t, always, tc.setup, tc.change)
				h := r.h
				if r.step != "closed" {
					t.Fatalf("the recording did not close the session (step %q)", r.step)
				}
				if n := len(h.connectCalls()) - r.before; n != 0 {
					t.Fatalf("%d connects after the favorite changed", n)
				}
				if n := r.srv.Connections(); n != 1 {
					t.Fatalf("%d KVM connections to the old device", n)
				}
				h.srv.s.kvm.mu.Lock()
				e := h.srv.s.kvm.entries[r.key]
				h.srv.s.kvm.mu.Unlock()
				if e != nil {
					t.Fatal("the session of the old favorite stays")
				}
				readAVI(t, r.path) // finished properly
				h.mustFail("kvm_screenshot", dev("NUC"), tc.wantShot)
				if !always {
					h.mustFail("kvm_record_stop", dev("NUC"), tc.wantStop)
				}
			})
		}
	}
	t.Run("renamed only", func(t *testing.T) {
		r := changeFavoriteDuringReopen(t, false, nil, func(favs favList) { favs[0].Name = "NUC 2" })
		if r.step != "resumed" {
			t.Fatalf("the recording did not open the session again (step %q)", r.step)
		}
		if n := r.srv.Connections(); n != 2 {
			t.Fatalf("connections %d", n)
		}
		out := r.h.mustOK("kvm_record_stop", dev("NUC 2"))
		if w := warningsOf(out); strings.Contains(w, "favorite") {
			t.Fatalf("warnings %q", w)
		}
	})
	// A hand-edited favorites file may hold the device twice: the recording opens it again while
	// all copies agree on TLS, and waits when they do not.
	twice := func(h *harness) {
		h.favs = append(h.favs, favorites.Favorite{Name: "NUC copy", Host: "192.0.2.10", Username: "admin"})
	}
	t.Run("saved twice, same TLS", func(t *testing.T) {
		r := changeFavoriteDuringReopen(t, false, twice, func(favs favList) { favs[1].Name = "NUC copy 2" })
		if r.step != "resumed" {
			t.Fatalf("the recording did not open the session again (step %q)", r.step)
		}
	})
	t.Run("saved twice, TLS differs", func(t *testing.T) {
		r := changeFavoriteDuringReopen(t, false, twice, func(favs favList) { favs[1].UseTLS = true })
		if r.step != "wait" {
			t.Fatalf("the recording did not wait (step %q)", r.step)
		}
		if n := len(r.h.connectCalls()) - r.before; n != 0 {
			t.Fatalf("%d connects", n)
		}
	})
}

// TestKVMRecordingReopenRetriesUnreadableFavorites (#220): when the saved favorites cannot be
// read before a reopen, the recording opens nothing and tries again later, as after a network
// error; once they can be read, it opens the session again.
func TestKVMRecordingReopenRetriesUnreadableFavorites(t *testing.T) {
	fastReopen(t)
	h, srv, _ := recHarness(t)
	p := probeFeed(h)
	h.mustOK("kvm_record_start", dev("NUC", "folder", t.TempDir()))
	release := p.hold("delay")
	dropKVM(h)
	p.wait("delay")
	var fail atomic.Bool
	fail.Store(true)
	saved := h.srv.s.kvm.current
	h.srv.s.kvm.current = func(key string) ([]favorites.Favorite, error) {
		if fail.Load() {
			return nil, errors.New("the favorites file is being written")
		}
		return saved(key)
	}
	before := len(h.connectCalls())
	release()
	seen := p.wait("unreadable")
	seen = append(seen, p.wait("unreadable")...) // tried again
	if n := count(seen, "open"); n != 0 || len(h.connectCalls()) != before {
		t.Fatalf("opened while the favorites were unreadable (steps %v)", seen)
	}
	fail.Store(false)
	p.wait("resumed")
	if n := srv.Connections(); n != 2 {
		t.Fatalf("connections %d", n)
	}
	if h.kvmEntry("NUC") == nil {
		t.Fatal("the session was closed")
	}
}
