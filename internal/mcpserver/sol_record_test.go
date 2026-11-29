package mcpserver

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Srv-02/openlamt/internal/amt"
	"github.com/Srv-02/openlamt/internal/favorites"
	"github.com/Srv-02/openlamt/internal/redir"
	"github.com/Srv-02/openlamt/internal/session"
	"github.com/Srv-02/openlamt/internal/sol/soltest"
	"github.com/device-management-toolkit/go-wsman-messages/v2/pkg/wsman/cim/models"
)

// solAlwaysHarness starts a harness with capture.record_always on, one device NUC with a fake
// SOL server and capture.folder in a temp dir; no session is open yet. It returns the folder.
func solAlwaysHarness(t *testing.T) (*harness, *solDevice, string) {
	t.Helper()
	return solCaptureHarness(t, true, nil)
}

// solCaptureHarness is solAlwaysHarness with record_always set to always; prep runs on the
// harness before it starts. The folders are made before the harness, so their cleanup runs after
// the server closed the transcripts (Windows cannot remove an open file).
func solCaptureHarness(t *testing.T, always bool, prep func(h *harness)) (*harness, *solDevice, string) {
	t.Helper()
	dir, home := t.TempDir(), t.TempDir()
	h := newHarness(t)
	f := h.addDevice("NUC", "192.0.2.10", false)
	d := addSOL(t, f)
	h.cfg.SOLIdleTimeout = time.Hour // the real timer never fires during a test
	h.cfg.RecordAlways, h.cfg.CaptureFolder = always, dir
	if prep != nil {
		prep(h)
	}
	h.start()
	h.srv.s.home = func() (string, error) { return home, nil }
	return h, d, dir
}

// logFiles lists the transcripts in dir.
func logFiles(t *testing.T, dir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// awaitOutput waits until the read buffer of NUC holds n bytes; the pump puts output there only
// after the transcript took it.
func awaitOutput(t *testing.T, h *harness, n int64) {
	t.Helper()
	eventually(t, "the console output", func() bool {
		e := h.solEntry("NUC")
		return e != nil && e.out.end() >= n
	})
}

// collectPeer owns the reading side of p from now on: it collects the data of every
// DATA_TO_HOST message, answers END_SOL like answerEnd and, when the connection ends, sends all
// collected bytes on the channel. It never calls t.Fatal.
func collectPeer(p *soltest.Peer) <-chan []byte { return collectPeerLocked(p, new(sync.Mutex), nil) }

// collectPeerLocked is collectPeer for a peer that other goroutines write to as well: its
// answer to END_SOL (and the sequence number of p) is written under mu, which those writers
// hold too. onData, if not nil, gets the data of each DATA_TO_HOST message as it arrives.
func collectPeerLocked(p *soltest.Peer, mu *sync.Mutex, onData func([]byte)) <-chan []byte {
	got := make(chan []byte, 1)
	go func() {
		var all []byte
		for {
			m, err := p.TryRead(10 * time.Second)
			if err != nil {
				break
			}
			switch m.Cmd {
			case 0x28:
				all = append(all, m.Data()...)
				if onData != nil {
					onData(m.Data())
				}
			case 0x22:
				mu.Lock()
				_, _ = p.Conn().Write(p.Message(0x23, nil))
				mu.Unlock()
			}
		}
		got <- all
	}()
	return got
}

// transcriptEnded reports whether finish ran on tr.
func transcriptEnded(tr *solTranscript) bool {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.ended
}

// recordAlwaysWarnings are the warnings of a sol_connect result that name capture.record_always.
func recordAlwaysWarnings(out map[string]any) []string {
	var w []string
	list, _ := out["warnings"].([]any)
	for _, x := range list {
		if s, _ := x.(string); strings.Contains(s, "capture.record_always") {
			w = append(w, s)
		}
	}
	return w
}

// seenFiles makes the transcript of the next sessions record how many files dir holds when the
// transcript starts (the clock is read right after the file is created); it returns the maximum.
func seenFiles(t *testing.T, h *harness, dir string) *atomic.Int64 {
	t.Helper()
	var seen atomic.Int64
	now := h.srv.s.sol.now
	h.srv.s.sol.now = func() time.Time {
		if n := int64(len(logFiles(t, dir))); n > seen.Load() {
			seen.Store(n)
		}
		return now()
	}
	return &seen
}

var solLogName = regexp.MustCompile(`^openlamt-NUC-\d{4}-\d\d-\d\d-\d{6}(-\d+)?\.log$`)

// TestSOLTranscriptRecordsOutputAndInput: the whole session is in the file, also output the
// agent never read; secret text is masked; control sequences are gone (#210).
func TestSOLTranscriptRecordsOutputAndInput(t *testing.T) {
	h, d, dir := solCaptureHarness(t, true, func(h *harness) {
		h.elicit = func(*mcp.ElicitRequest) (*mcp.ElicitResult, error) { // secret text without TLS asks first
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
		}
	})
	d.accept()
	out := h.mustOK("sol_connect", dev("NUC"))
	p := d.peer()
	path, _ := out["transcript"].(string)
	if filepath.Dir(path) != dir || !regexp.MustCompile(`^openlamt-NUC-\d{4}-\d\d-\d\d-\d{6}\.log$`).MatchString(filepath.Base(path)) {
		t.Fatalf("transcript %q", path)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !isWindows() && fi.Mode().Perm() != 0o600 {
		t.Fatalf("transcript mode %v", fi.Mode().Perm())
	}
	if w := recordAlwaysWarnings(out); len(w) != 1 || !strings.Contains(w[0], path) {
		t.Fatalf("warnings %v", out["warnings"])
	}

	p.Data(t, []byte("login: "))
	awaitOutput(t, h, 7)
	// Calling it again returns the open session with the same transcript and one warning about it.
	again := h.mustOK("sol_connect", dev("NUC"))
	if again["already_open"] != true || again["transcript"] != path {
		t.Fatalf("%v", again)
	}
	if w := recordAlwaysWarnings(again); len(w) != 1 || !strings.Contains(w[0], path) {
		t.Fatalf("warnings %v", again["warnings"])
	}
	h.mustOK("sol_type_text", dev("NUC", "text", "root"))
	expectData(t, p)
	h.mustOK("sol_send_keys", dev("NUC", "keys", []string{"Enter"}))
	expectData(t, p)
	p.Data(t, []byte("\x1b[31mPassword:\x1b[0m "))
	awaitOutput(t, h, 7+19)
	h.mustOK("sol_type_text", dev("NUC", "text", "hunter2", "secret", true))
	expectData(t, p)
	p.Data(t, []byte("\r\nWelcome\r\n"))
	awaitOutput(t, h, 7+19+11)
	answerEnd(p)
	h.mustOK("sol_disconnect", dev("NUC"))

	equalLines(t, transcriptLines(t, path)[1:], []string{
		"< login: ", "> text: root", "> keys: Enter", "< Password: ",
		"> secret: *** (7 characters)", "< Welcome", "# session ended: sol_disconnect",
	})
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "hunter2") || strings.ContainsRune(string(b), 0x1b) {
		t.Fatalf("transcript holds the secret or an escape: %q", b)
	}
	for _, e := range h.logEntries() {
		if e["tool"] == "sol_read" {
			t.Fatal("sol_read was called")
		}
	}
}

// TestSOLTranscriptSessionIsStrict: under capture.record_always a connected session has its
// transcript and a strict gate; without it neither (automated security review, #210).
func TestSOLTranscriptSessionIsStrict(t *testing.T) {
	for _, always := range []bool{true, false} {
		h, d, _ := solCaptureHarness(t, always, nil)
		d.accept()
		h.mustOK("sol_connect", dev("NUC"))
		answerEnd(d.peer())
		c := h.solEntry("NUC").client
		if (c.solLog != nil) != always || c.solStrict != always {
			t.Fatalf("record_always %v: transcript %v, strict %v", always, c.solLog != nil, c.solStrict)
		}
		h.mustOK("sol_disconnect", dev("NUC"))
	}
}

// TestSOLTranscriptRefusesConnectWithoutTranscript: no SOL session without its transcript; a
// device that refuses the session leaves no file behind (#210, fail closed like #205).
func TestSOLTranscriptRefusesConnectWithoutTranscript(t *testing.T) {
	t.Run("folder", func(t *testing.T) {
		h, _, dir := solAlwaysHarness(t)
		f := h.devices["192.0.2.10"]
		file := filepath.Join(dir, "a-file")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		h.srv.s.cfg.CaptureFolder = filepath.Join(file, "logs") // under a file: cannot be created
		h.mustFail("sol_connect", dev("NUC"), "capture.record_always), and the transcript could not start")
		text := h.mustFail("sol_connect", dev("NUC"), "No serial console session was opened.")
		if !strings.Contains(text, "logs") {
			t.Fatalf("no folder in %q", text)
		}
		if n := f.SOL.Calls(); n != 0 || h.solEntry("NUC") != nil {
			t.Fatalf("%d SOL opens, entry %v", n, h.solEntry("NUC"))
		}
		h.mustFail("sol_type_text", dev("NUC", "text", "ls"), "call sol_connect first")
	})
	t.Run("device refuses", func(t *testing.T) {
		h, _, dir := solAlwaysHarness(t)
		seen := seenFiles(t, h, dir)
		h.devices["192.0.2.10"].SOL.Err = &redir.RedirectionError{Stage: "start", Status: 1}
		h.mustFail("sol_connect", dev("NUC"), "Another SOL session")
		if seen.Load() != 1 {
			t.Fatalf("the transcript file existed %d times during the open", seen.Load())
		}
		if n := len(logFiles(t, dir)); n != 0 || h.solEntry("NUC") != nil {
			t.Fatalf("%d files, entry %v", n, h.solEntry("NUC"))
		}
	})
	t.Run("device unreachable", func(t *testing.T) { // openRedirection fails: the new file goes away again
		h, _, dir := solAlwaysHarness(t)
		seen := seenFiles(t, h, dir)
		delete(h.devices, "192.0.2.10")
		h.mustFail("sol_connect", dev("NUC"), "no route to host")
		if seen.Load() != 1 {
			t.Fatalf("the transcript file existed %d times during the open", seen.Load())
		}
		if n := len(logFiles(t, dir)); n != 0 || h.solEntry("NUC") != nil {
			t.Fatalf("%d files, entry %v", n, h.solEntry("NUC"))
		}
	})
	t.Run("consent", func(t *testing.T) {
		h, d, dir := solCaptureHarness(t, true, func(h *harness) {
			f := h.devices["192.0.2.10"]
			f.Consent, f.ConsentCode = true, "123456"
			f.St.ControlMode = amt.ControlModeClient
		})
		h.mustFail("sol_connect", dev("NUC"), "call sol_connect again with consent_code")
		if n := len(logFiles(t, dir)); n != 0 {
			t.Fatalf("%d files after the consent question", n)
		}
		d.accept()
		out := h.mustOK("sol_connect", dev("NUC", "consent_code", "123456"))
		answerEnd(d.peer())
		if files := logFiles(t, dir); len(files) != 1 || files[0] != out["transcript"] {
			t.Fatalf("files %v, transcript %v", files, out["transcript"])
		}
	})
}

// TestSOLTranscriptEndsWithTheSession: every end of a session completes its transcript with the
// output so far and a note why.
func TestSOLTranscriptEndsWithTheSession(t *testing.T) {
	// do ends the session of e; skew moves the clock of the idle timeout.
	type end struct {
		name, note string
		fav        bool // a harness with the favorites manager
		do         func(t *testing.T, h *harness, p *soltest.Peer, e *solEntry, skew *atomic.Int64)
	}
	ends := []end{
		{name: "sol_disconnect", note: "sol_disconnect", do: func(t *testing.T, h *harness, p *soltest.Peer, _ *solEntry, _ *atomic.Int64) {
			answerEnd(p)
			h.mustOK("sol_disconnect", dev("NUC"))
		}},
		{name: "idle", note: "the idle timeout", do: func(t *testing.T, h *harness, p *soltest.Peer, e *solEntry, skew *atomic.Int64) {
			answerEnd(p)
			skew.Store(int64(2 * time.Hour)) // as TestSOLIdleTimeoutAndClose: move the clock, run the expiry
			h.srv.s.sol.expire(e)
		}},
		{name: "server stop", note: "the server stopped", do: func(t *testing.T, h *harness, p *soltest.Peer, _ *solEntry, _ *atomic.Int64) {
			answerEnd(p)
			h.srv.Close()
		}},
		{name: "device ends", note: "The device closed the serial console session", do: func(t *testing.T, _ *harness, p *soltest.Peer, _ *solEntry, _ *atomic.Int64) {
			p.EndReply(t)
		}},
		{name: "connection lost", note: "The connection to the device was closed", do: func(t *testing.T, _ *harness, p *soltest.Peer, _ *solEntry, _ *atomic.Int64) {
			p.Disconnect()
		}},
		{name: "update_favorite", note: "the favorite was changed with update_favorite", fav: true,
			do: func(t *testing.T, h *harness, p *soltest.Peer, _ *solEntry, _ *atomic.Int64) {
				answerEnd(p)
				h.mustOK("update_favorite", dev("NUC", "host", "192.0.2.11"))
			}},
		{name: "delete_favorite", note: "the favorite was deleted with delete_favorite", fav: true,
			do: func(t *testing.T, h *harness, p *soltest.Peer, _ *solEntry, _ *atomic.Int64) {
				answerEnd(p)
				h.mustOK("delete_favorite", dev("NUC"))
			}},
	}
	for _, c := range ends {
		t.Run(c.name, func(t *testing.T) {
			var (
				h *harness
				d *solDevice
			)
			if c.fav {
				h, d = solFavHarness(t)
			} else {
				h, d, _ = solAlwaysHarness(t)
			}
			clock, skew := skewClock()
			h.srv.s.sol.now = clock
			d.accept()
			h.mustOK("sol_connect", dev("NUC"))
			p := d.peer()
			e := h.solEntry("NUC")
			tr := e.client.solLog // kept: most ends remove the entry
			p.Data(t, []byte("partial"))
			awaitOutput(t, h, 7)
			c.do(t, h, p, e, skew)
			eventually(t, "the end of the transcript", func() bool { return transcriptEnded(tr) })
			lines := transcriptLines(t, tr.path)
			if n := len(lines); n < 3 || lines[n-2] != "< partial" || lines[n-1] != "# session ended: "+c.note {
				t.Fatalf("lines %q", lines)
			}
		})
	}
}

// solFavHarness is solAlwaysHarness with a real favorites manager, so update_favorite and
// delete_favorite run (they ask the person, who agrees).
func solFavHarness(t *testing.T) (*harness, *solDevice) {
	t.Helper()
	dir, home := t.TempDir(), t.TempDir()
	h := newFavHarness(t)
	// h.favs only gives h.solEntry the key: the manager is the favorite source.
	h.favs = append(h.favs, h.saved("NUC", "192.0.2.10", false))
	f := &session.Fake{FP: testFP, St: amt.Status{PowerState: models.PowerStateOn, AMTVersion: "16.1.25", ControlMode: amt.ControlModeAdmin}}
	h.devices["192.0.2.10"] = f
	d := addSOL(t, f)
	h.elicit = func(*mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}
	h.cfg.SOLIdleTimeout = time.Hour
	h.cfg.RecordAlways, h.cfg.CaptureFolder = true, dir
	h.start()
	h.srv.s.home = func() (string, error) { return home, nil }
	return h, d
}

// TestSOLTranscriptNewFilePerSession: a new session after the device ended the last one writes
// a new file, also in the same second; the old file stays complete.
func TestSOLTranscriptNewFilePerSession(t *testing.T) {
	h, d, _ := solAlwaysHarness(t)
	d.accept()
	first := h.mustOK("sol_connect", dev("NUC"))["transcript"].(string)
	p := d.peer()
	tr := h.solEntry("NUC").client.solLog
	p.EndReply(t)
	eventually(t, "the end of the first transcript", func() bool { return transcriptEnded(tr) })
	d.accept()
	second, _ := h.mustOK("sol_connect", dev("NUC"))["transcript"].(string)
	p = d.peer()
	if second == "" || second == first || !solLogName.MatchString(filepath.Base(second)) {
		t.Fatalf("transcripts %q and %q", first, second)
	}
	if got := h.solEntry("NUC").client.transcript(); got != second {
		t.Fatalf("session writes to %q, sol_connect said %q", got, second)
	}
	p.Data(t, []byte("two\n"))
	awaitOutput(t, h, 4)
	answerEnd(p)
	h.mustOK("sol_disconnect", dev("NUC"))
	one := transcriptLines(t, first)
	if one[len(one)-1] != "# session ended: The device closed the serial console session" || strings.Contains(strings.Join(one, "\n"), "two") {
		t.Fatalf("first %q", one)
	}
	two := transcriptLines(t, second)
	if !strings.Contains(strings.Join(two, "\n"), "\n< two\n") {
		t.Fatalf("second %q", two)
	}
}

// TestSOLTranscriptWithoutInputGroup: read_only offers no SOL input, and the output is still
// written.
func TestSOLTranscriptWithoutInputGroup(t *testing.T) {
	h, d, _ := solCaptureHarness(t, true, func(h *harness) { h.cfg.ReadOnly = true })
	d.accept()
	path := h.mustOK("sol_connect", dev("NUC"))["transcript"].(string)
	p := d.peer()
	p.Data(t, []byte("boot\n"))
	awaitOutput(t, h, 5)
	answerEnd(p)
	h.mustOK("sol_disconnect", dev("NUC"))
	equalLines(t, transcriptLines(t, path)[1:], []string{"< boot", "# session ended: sol_disconnect"})
}

// TestSOLTranscriptDefaultFolder: without capture.folder the transcript goes to OpenLAMT in the
// home folder.
func TestSOLTranscriptDefaultFolder(t *testing.T) {
	h, d, _ := solCaptureHarness(t, true, func(h *harness) { h.cfg.CaptureFolder = "" })
	home, _ := h.srv.s.home()
	d.accept()
	path, _ := h.mustOK("sol_connect", dev("NUC"))["transcript"].(string)
	answerEnd(d.peer())
	if filepath.Dir(path) != filepath.Join(home, "OpenLAMT") {
		t.Fatalf("transcript %q", path)
	}
	h.mustOK("sol_disconnect", dev("NUC"))
}

// TestSOLTranscriptOffChangesNothing: without capture.record_always there is no transcript, no
// warning about one and no file.
func TestSOLTranscriptOffChangesNothing(t *testing.T) {
	h, d, dir := solCaptureHarness(t, false, nil)
	home, _ := h.srv.s.home()
	d.accept()
	out := h.mustOK("sol_connect", dev("NUC"))
	got := collectPeer(d.peer())
	if _, ok := out["transcript"]; ok || len(recordAlwaysWarnings(out)) != 0 {
		t.Fatalf("%v", out)
	}
	h.mustOK("sol_type_text", dev("NUC", "text", "ls"))
	h.mustOK("sol_disconnect", dev("NUC"))
	if b := <-got; string(b) != "ls" {
		t.Fatalf("device got %q", b)
	}
	if n := len(logFiles(t, dir)) + len(logFiles(t, filepath.Join(home, "OpenLAMT"))); n != 0 {
		t.Fatalf("%d transcript files", n)
	}
}

// failTranscript makes the transcript of the open session of NUC fail at its next write.
func failTranscript(h *harness) *solConn {
	c := h.solEntry("NUC").client
	_ = c.solLog.f.Close() // f is never reassigned: closing it here is no data race
	return c
}

// solEnded reports whether the session of NUC ended.
func solEnded(h *harness) bool {
	e := h.solEntry("NUC")
	if e == nil {
		return false
	}
	ended, _ := e.out.state()
	return ended
}

// TestSOLTranscriptWriteErrorClosesSession: a transcript that fails closes the session: no input
// reaches the device, the agent reads why, and sol_connect opens a new session (#210).
func TestSOLTranscriptWriteErrorClosesSession(t *testing.T) {
	const closed = "was closed because its transcript failed"
	t.Run("output", func(t *testing.T) {
		h, d, _ := solAlwaysHarness(t)
		d.accept()
		path := h.mustOK("sol_connect", dev("NUC"))["transcript"].(string)
		p := d.peer()
		got := collectPeer(p)
		failTranscript(h)
		p.Data(t, []byte("x\n"))
		eventually(t, "the end of the session", func() bool { return solEnded(h) })
		for _, tool := range []struct {
			name string
			args map[string]any
		}{{"sol_type_text", dev("NUC", "text", "ls")}, {"sol_send_keys", dev("NUC", "keys", []string{"Enter"})}} {
			text := h.mustFail(tool.name, tool.args, closed)
			if !strings.Contains(text, "a write error") || strings.Count(text, path) != 1 || !strings.Contains(text, "Call sol_connect") {
				t.Fatalf("%s: %q", tool.name, text)
			}
		}
		_, out := h.solRead(dev("NUC", "offset", 0))
		if out["ended"] != true || out["text"] != nil && out["text"] != "" || !strings.Contains(out["end_reason"].(string), "Its transcript failed") {
			t.Fatalf("sol_read %v", out)
		}
		if b := <-got; len(b) != 0 {
			t.Fatalf("device got %q", b)
		}
		d.accept()
		again := h.mustOK("sol_connect", dev("NUC"))
		if again["already_open"] != false || again["transcript"] == path {
			t.Fatalf("%v", again)
		}
		p = d.peer()
		h.mustOK("sol_type_text", dev("NUC", "text", "ok"))
		if s := expectData(t, p); s != "ok" {
			t.Fatalf("new peer got %q", s)
		}
		answerEnd(p)
		h.mustOK("sol_disconnect", dev("NUC"))
	})
	t.Run("input", func(t *testing.T) {
		h, d, _ := solAlwaysHarness(t)
		d.accept()
		h.mustOK("sol_connect", dev("NUC"))
		got := collectPeer(d.peer())
		failTranscript(h)
		h.mustFail("sol_type_text", dev("NUC", "text", "ls"), "transcript failed")
		eventually(t, "the end of the session", func() bool { return solEnded(h) })
		if b := <-got; len(b) != 0 {
			t.Fatalf("device got %q", b)
		}
	})
	t.Run("reconnect while failed", func(t *testing.T) {
		h, d, _ := solAlwaysHarness(t)
		d.accept()
		first := h.mustOK("sol_connect", dev("NUC"))["transcript"].(string)
		p := d.peer()
		go collectPeer(p)
		c := h.solEntry("NUC").client
		// Hold onFail back: the client provably still runs while the transcript has failed.
		release := make(chan struct{})
		c.solLog.mu.Lock()
		old := c.solLog.onFail
		c.solLog.onFail = func() { <-release; old() }
		c.solLog.mu.Unlock()
		released := false
		free := func() {
			if !released {
				released = true
				close(release)
			}
		}
		defer free()
		failTranscript(h)
		p.Data(t, []byte("x\n"))
		eventually(t, "the failure", func() bool { return c.failure() != nil })
		select {
		case <-c.Done():
			t.Fatal("the client ended before sol_connect")
		default:
		}
		d.accept()
		// Bounded: a sol_connect that waited for the held-back onFail would hang; the deferred
		// free releases it after the t.Fatal.
		ch := h.callAsync("sol_connect", dev("NUC"))
		var r callResult
		select {
		case r = <-ch:
		case <-time.After(3 * time.Second):
			t.Fatal("sol_connect waits for the failed client")
		}
		again := r.out
		if r.err != nil || r.isError || again["already_open"] != false || again["transcript"] == first {
			t.Fatalf("%v %v: %s %v", r.err, r.isError, r.text, again)
		}
		select {
		case <-c.Done():
		default:
			t.Fatal("the failed client still runs after sol_connect")
		}
		free()
		answerEnd(d.peer())
		h.mustOK("sol_disconnect", dev("NUC"))
	})
	t.Run("still broken", func(t *testing.T) {
		h, d, dir := solAlwaysHarness(t)
		d.accept()
		h.mustOK("sol_connect", dev("NUC"))
		p := d.peer()
		go collectPeer(p)
		p.Data(t, []byte("old\n"))
		awaitOutput(t, h, 4)
		failTranscript(h)
		p.Data(t, []byte("x\n"))
		eventually(t, "the end of the session", func() bool { return solEnded(h) })
		file := filepath.Join(dir, "a-file")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		h.srv.s.cfg.CaptureFolder = filepath.Join(file, "logs")
		h.mustFail("sol_connect", dev("NUC"), "could not start")
		_, out := h.solRead(dev("NUC", "offset", 0))
		if out["text"] != "old\n" {
			t.Fatalf("sol_read %v", out)
		}
	})
}

// TestSOLTranscriptWriteErrorStopsTypingAtTheNextChunk: input in progress stops at the chunk
// after the failure; the device got only the first chunk.
func TestSOLTranscriptWriteErrorStopsTypingAtTheNextChunk(t *testing.T) {
	h, d, _ := solAlwaysHarness(t)
	d.accept()
	h.mustOK("sol_connect", dev("NUC"))
	p := d.peer()
	got := collectPeer(p)
	c := h.solEntry("NUC").client
	first := true
	c.solLog.onChunk = func(int) {
		if !first {
			return
		}
		first = false
		_ = c.solLog.f.Close()
		_, _ = p.Conn().Write(p.DataMsg([]byte("x\n")))
		for end := time.Now().Add(10 * time.Second); c.failure() == nil && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
	}
	h.mustFail("sol_type_text", dev("NUC", "text", strings.Repeat("a", 2500)), "transcript failed")
	if b := <-got; string(b) != strings.Repeat("a", 1000) {
		t.Fatalf("device got %d bytes", len(b))
	}
}

// TestSOLEndedErrorWithoutClient: an entry before its first open is not alive and shuts without
// a client.
func TestSOLEndedErrorWithoutClient(t *testing.T) {
	e := &solEntry{device: "NUC", out: newSOLBuffer(solBufferSize)}
	if e.alive() {
		t.Fatal("alive without client")
	}
	if err := e.endedError(); err == nil || !isRefusal(err) || !strings.Contains(err.Error(), "has ended") {
		t.Fatalf("%v", err)
	}
	e.shut("x")
}

// TestSOLTypeTextWhileDisconnecting: sol_type_text and sol_disconnect at the same time. Both
// hold the entry's lock, so the text goes out whole before the end, or the call finds no session
// and sends nothing; whatever reached the device is in the transcript, which ends with the note
// of sol_disconnect (#210).
func TestSOLTypeTextWhileDisconnecting(t *testing.T) {
	const rounds = 50
	h, d, _ := solAlwaysHarness(t)
	typed := 0
	for i := range rounds {
		d.accept()
		path, _ := h.mustOK("sol_connect", dev("NUC"))["transcript"].(string)
		got := collectPeer(d.peer()) // answers END_SOL: no disconnect waits for the close timeout
		prefix := fmt.Sprintf("round-%02d-", i)
		token := prefix + strings.Repeat("x", 2500-len(prefix)) // three DATA_TO_HOST messages
		// The typing call checks the session twice (confirmSOL, then the send): a staggered
		// start of the disconnect lets both orders happen.
		typing := h.callAsync("sol_type_text", dev("NUC", "text", token))
		time.Sleep(time.Duration(i%10) * 100 * time.Microsecond)
		closing := h.callAsync("sol_disconnect", dev("NUC"))
		tr, dr := h.await(typing), h.await(closing)
		if dr.isError {
			t.Fatalf("round %d: sol_disconnect: %s", i, dr.text)
		}
		if tr.isError && !strings.Contains(tr.text, "call sol_connect first") {
			t.Fatalf("round %d: sol_type_text: %s", i, tr.text)
		}
		var b []byte
		select {
		case b = <-got:
		case <-time.After(10 * time.Second):
			t.Fatalf("round %d: the device connection did not end", i)
		}
		lines := transcriptLines(t, path)
		var inputs []string
		for _, l := range lines {
			if strings.HasPrefix(l, "> ") {
				inputs = append(inputs, l)
			}
		}
		if lines[len(lines)-1] != "# session ended: sol_disconnect" {
			t.Fatalf("round %d: transcript ends with %q", i, lines[len(lines)-1])
		}
		if tr.isError {
			if len(b) != 0 || len(inputs) != 0 {
				t.Fatalf("round %d: refused, but the device got %d bytes and the transcript has %d input records", i, len(b), len(inputs))
			}
			continue
		}
		typed++
		if string(b) != token || len(inputs) != 1 || inputs[0] != "> text: "+token {
			t.Fatalf("round %d: the device got %d bytes of %d, input records %d", i, len(b), len(token), len(inputs))
		}
	}
	t.Logf("%d of %d texts went out before the disconnect, the others were refused", typed, rounds)
}

// TestSOLTranscriptChaosSendsNothingUnrecorded: sol_connect and sol_disconnect in a loop, typing,
// keys, device output and transcripts that fail, all at once (like
// TestRecordAlwaysChaosSendsNothingUnrecorded for KVM). Every text that reached a device is in a
// "> text:" record of a transcript, every Enter press in a "> keys:" record, and every
// transcript that did not fail ends with its end note (#210).
func TestSOLTranscriptChaosSendsNothingUnrecorded(t *testing.T) {
	run := 2 * time.Second
	if testing.Short() {
		run = 300 * time.Millisecond
	}
	h, d, dir := solAlwaysHarness(t)

	// Every session the server opens, in order. Only this slice hands a *solConn to the test:
	// no goroutine reads the entry's client, which connect sets.
	var (
		mu    sync.Mutex
		conns []*solConn
	)
	open := h.srv.s.sol.open
	h.srv.s.sol.open = func(ctx context.Context, fav favorites.Favorite, code consentCode, agreed grant) (*solConn, []string, error) {
		c, w, err := open(ctx, fav, code, agreed)
		if err == nil {
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
		return c, w, err
	}

	// The device side of the current session; writes to it go under its lock.
	type livePeer struct {
		p  *soltest.Peer
		mu *sync.Mutex
	}
	var (
		peerMu sync.Mutex
		peer   livePeer
		tokens atomic.Int64 // typed texts that reached a device so far
	)
	countTokens := func(b []byte) { tokens.Add(int64(bytes.Count(b, []byte("cmd-")))) }

	// try runs a tool and ignores refusals; it never calls t.Fatal.
	try := func(name string, args map[string]any) {
		_, _ = h.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	seed := uint64(0)
	worker := func(f func(rng *rand.Rand)) {
		seed++
		rng := rand.New(rand.NewPCG(210, seed))
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				f(rng)
			}
		})
	}
	pause := func(rng *rand.Rand, ms int) { time.Sleep(time.Duration(rng.IntN(ms)) * time.Millisecond) }
	for g := range 2 {
		n := 0
		worker(func(rng *rand.Rand) {
			n++
			try("sol_type_text", dev("NUC", "text", fmt.Sprintf("cmd-%d-%d", g, n)))
			pause(rng, 5)
		})
	}
	worker(func(rng *rand.Rand) {
		try("sol_send_keys", dev("NUC", "keys", []string{"Enter"}))
		pause(rng, 5)
	})
	lineNo := 0
	worker(func(rng *rand.Rand) { // the device prints
		pause(rng, 10)
		peerMu.Lock()
		lp := peer
		peerMu.Unlock()
		if lp.p == nil {
			return
		}
		lineNo++
		lp.mu.Lock()
		_ = lp.p.Conn().SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, _ = lp.p.Conn().Write(lp.p.DataMsg(fmt.Appendf(nil, "line %d\r\n", lineNo))) // a closed peer fails: fine
		lp.mu.Unlock()
	})
	worker(func(rng *rand.Rand) { // the transcript of the newest session fails now and then
		pause(rng, 200)
		mu.Lock()
		if len(conns) > 0 {
			_ = conns[len(conns)-1].solLog.f.Close() // f is never reassigned
		}
		mu.Unlock()
	})

	// This goroutine connects and disconnects. It goes on after run until a text reached a
	// device, for at most ten times run.
	rng := rand.New(rand.NewPCG(210, 0))
	var gots []<-chan []byte
	start := time.Now()
	for time.Since(start) < run || tokens.Load() == 0 && time.Since(start) < 10*run {
		d.accept()
		if out := h.mustOK("sol_connect", dev("NUC")); out["already_open"] != false {
			t.Fatalf("sol_connect %v", out)
		}
		lp := livePeer{p: d.peer(), mu: new(sync.Mutex)}
		gots = append(gots, collectPeerLocked(lp.p, lp.mu, countTokens))
		peerMu.Lock()
		peer = lp
		peerMu.Unlock()
		pause(rng, 50)
		h.mustOK("sol_disconnect", dev("NUC"))
	}
	close(stop)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		buf := make([]byte, 1<<20)
		t.Fatalf("the calls did not return\n%s", buf[:runtime.Stack(buf, true)])
	}
	h.srv.Close()

	var all []byte
	for _, got := range gots {
		select {
		case b := <-got:
			all = append(all, b...)
		case <-time.After(10 * time.Second):
			t.Fatal("a device connection did not end")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	byPath := map[string]*solConn{}
	for _, c := range conns {
		byPath[c.transcript()] = c
	}
	files := logFiles(t, dir)
	if len(files) != len(conns) || len(conns) != len(gots) {
		t.Fatalf("%d files, %d sessions opened, %d device connections", len(files), len(conns), len(gots))
	}
	texts, enters, failed := map[string]bool{}, 0, 0
	for _, f := range files {
		c := byPath[f]
		if c == nil {
			t.Fatalf("file %s belongs to no session", f)
		}
		if !transcriptEnded(c.solLog) {
			t.Fatalf("transcript %s did not end", f)
		}
		lines := transcriptLines(t, f)
		for _, l := range lines {
			if s, ok := strings.CutPrefix(l, "> text: "); ok {
				texts[s] = true
			}
			if l == "> keys: Enter" {
				enters++
			}
		}
		if c.failure() != nil {
			failed++
			continue
		}
		if last := lines[len(lines)-1]; !strings.HasPrefix(last, "# session ended: ") {
			t.Fatalf("transcript %s ends with %q", f, last)
		}
	}
	sent := regexp.MustCompile(`cmd-\d+-\d+`).FindAll(all, -1)
	var unrecorded []string
	for _, tok := range sent {
		if !texts[string(tok)] {
			unrecorded = append(unrecorded, string(tok))
		}
	}
	if len(unrecorded) > 0 {
		t.Fatalf("%d of %d texts reached a device without a transcript record, e.g. %q", len(unrecorded), len(sent), unrecorded[0])
	}
	if n := bytes.Count(all, []byte("\r")); n > enters {
		t.Fatalf("%d Enter presses reached a device, %d are in a transcript", n, enters)
	}
	if len(sent) == 0 {
		t.Fatalf("no text reached a device in %v", time.Since(start).Round(time.Millisecond))
	}
	t.Logf("%d sessions (%d transcripts failed): %d texts and %d Enter presses reached a device, all recorded",
		len(conns), failed, len(sent), bytes.Count(all, []byte("\r")))
}
