package mcpserver

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Srv-02/openlamt/internal/kvm/kvmtest"
)

// exactHarness is a harness on protocol proto with require_client_confirmation whose client
// accepts every question. On 2026-07-28 the test sends the answer itself (manualAnswers); on
// oldProtocol the server asks by itself, and between runs inside that question.
type exactHarness struct {
	*harness
	proto   string
	between func()
	asked   []string // the questions the server asked by itself (oldProtocol)
}

func newExactHarness(t *testing.T, proto string) *exactHarness {
	h := &exactHarness{harness: newHarness(t), proto: proto}
	h.cfg.RequireClientConfirmation = true
	h.protocol = proto
	h.manualAnswers = proto == ""
	h.elicit = func(r *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		if proto == "" {
			t.Error("the server asked by itself: the client answers on protocol 2026-07-28")
		}
		h.asked = append(h.asked, r.Params.Message)
		if f := h.between; f != nil {
			h.between = nil
			f()
		}
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}
	return h
}

// callWithChange runs tool with args and an accepted answer and runs change while the question
// is open, after it was asked and before the answer comes back.
func (h *exactHarness) callWithChange(tool string, args map[string]any, change func()) (text string, isError bool) {
	h.t.Helper()
	if h.proto == "" {
		state := h.question(tool, args)
		change()
		return h.answer(tool, args, state)
	}
	h.between = change
	text, _, isError = h.call(tool, args)
	if h.between != nil {
		h.t.Fatalf("%s %v asked nothing", tool, args)
	}
	return text, isError
}

// TestTypeTextAnswerIsBoundToTheLayout (#219): kvm_type_text without layout types with the
// favorite's layout, which the question shows. If the layout of the favorite changes while the
// question is open, the answer is refused and nothing is typed; the next call asks with the
// new layout.
func TestTypeTextAnswerIsBoundToTheLayout(t *testing.T) {
	for _, proto := range protocols {
		t.Run(protoName(proto), func(t *testing.T) {
			h := newExactHarness(t, proto)
			f := h.addDevice("NUC", "192.0.2.10", true)
			h.favs[0].Layout = "us"
			srv := addKVM(t, f, kvmtest.Options{})
			h.start()
			h.mustOK("kvm_connect", dev("NUC"))
			time.Sleep(200 * time.Millisecond) // the wake key of kvm_connect has gone out
			before := len(keyEvents(srv))

			args := dev("NUC", "text", "zy")
			text, isErr := h.callWithChange("kvm_type_text", args, func() { h.favs[0].Layout = "de" })
			if !isErr || !strings.Contains(text, "changed while the question was open") {
				t.Fatalf("layout changed while asked: isError=%v %q", isErr, text)
			}
			time.Sleep(200 * time.Millisecond)
			if n := len(keyEvents(srv)); n != before {
				t.Fatalf("typed after a refused answer: %v", keyEvents(srv)[before:])
			}
			text, isErr = h.callWithChange("kvm_type_text", args, func() {})
			if isErr || !strings.Contains(text, `"layout":"de"`) {
				t.Fatalf("the next call: isError=%v %q", isErr, text)
			}
		})
	}
}

// TestMouseAnswerIsBoundToTheScreenshotSize (#222): kvm_mouse maps x and y through the size of
// the last screenshot, which the question shows. A screenshot of another size while the
// question is open refuses the answer, and no pointer event goes out.
func TestMouseAnswerIsBoundToTheScreenshotSize(t *testing.T) {
	for _, proto := range protocols {
		t.Run(protoName(proto), func(t *testing.T) {
			h := newExactHarness(t, proto)
			f := h.addDevice("NUC", "192.0.2.10", true)
			srv := addKVM(t, f, kvmtest.Options{Width: 200, Height: 100, Updates: [][]byte{solidUpdate(200, 100, red565)}})
			h.start()
			h.mustOK("kvm_connect", dev("NUC"))
			h.screenshot(dev("NUC", "max_width", 100))

			args := dev("NUC", "action", "click", "x", 50, "y", 25)
			text, isErr := h.callWithChange("kvm_mouse", args, func() {
				if proto == "" {
					h.screenshot(dev("NUC"))
					return
				}
				// The server waits for the answer here, so no tool call can run: change the
				// size as a parallel kvm_screenshot would.
				e := h.kvmEntry("NUC")
				e.mu.Lock()
				e.imgW, e.imgH = 200, 100
				e.mu.Unlock()
			})
			if !isErr || !strings.Contains(text, "changed while the question was open") {
				t.Fatalf("screenshot size changed while asked: isError=%v %q", isErr, text)
			}
			if proto != "" && (len(h.asked) != 1 || !strings.Contains(h.asked[0], "click at 50,25 in the last screenshot (100x50 pixels)")) {
				t.Fatalf("asked %q", h.asked)
			}
			time.Sleep(200 * time.Millisecond)
			if ev := pointerEvents(srv); len(ev) != 0 {
				t.Fatalf("pointer events after a refused answer: %v", ev)
			}
			// The next call asks about the new size and clicks there.
			if text, isErr := h.callWithChange("kvm_mouse", args, func() {}); isErr || !strings.Contains(text, `"screen_x":50`) {
				t.Fatalf("the next call: isError=%v %q", isErr, text)
			}
		})
	}
}

// TestMouseRefusesAScreenshotSizeChangedBeforeSending (#222): the size the call was checked for
// is checked again when the events go out; a screenshot of another size in between refuses.
func TestMouseRefusesAScreenshotSizeChangedBeforeSending(t *testing.T) {
	h := newHarness(t)
	f := h.addDevice("NUC", "192.0.2.10", true)
	srv := addKVM(t, f, kvmtest.Options{Width: 200, Height: 100, Updates: [][]byte{solidUpdate(200, 100, red565)}})
	h.start()
	h.mustOK("kvm_connect", dev("NUC"))
	h.screenshot(dev("NUC", "max_width", 100))
	h.srv.s.kvm.onCall = func(step string) {
		if step != "input" {
			return
		}
		e := h.kvmEntry("NUC") // the entry's mu is held: set the size as a screenshot would
		e.imgW, e.imgH = 200, 100
	}
	h.mustFail("kvm_mouse", dev("NUC", "action", "click", "x", 50, "y", 25), "kvm_screenshot of another size")
	time.Sleep(200 * time.Millisecond)
	if ev := pointerEvents(srv); len(ev) != 0 {
		t.Fatalf("pointer events after the size changed: %v", ev)
	}
}

// TestConnectTurnsOnOnlyWhatWasConfirmed (#223): kvm_connect and sol_connect ask before they
// turn their feature on. When the redirection port is turned off while the question "turn KVM
// on" is open, the answer does not turn the port on: the call is refused and nothing changes.
// The next call asks about both and turns on both.
func TestConnectTurnsOnOnlyWhatWasConfirmed(t *testing.T) {
	for _, proto := range protocols {
		for _, c := range []struct{ tool, feature, asked string }{
			{"kvm_connect", "KVM", "turn on KVM, which is off"},
			{"sol_connect", "SOL", "turn on Serial over LAN (SOL), which is off"},
		} {
			t.Run(protoName(proto)+"/"+c.tool, func(t *testing.T) {
				h := newExactHarness(t, proto)
				f := h.addDevice("NUC", "192.0.2.10", true)
				addKVM(t, f, kvmtest.Options{})
				d := addSOL(t, f)
				if c.feature == "KVM" {
					f.Redirection().KVMOff = true
				} else {
					f.Redirection().SOLOff = true
				}
				h.start()

				text, isErr := h.callWithChange(c.tool, dev("NUC"), func() { f.Redirection().ListenerOff = true })
				if !isErr || !strings.Contains(text, "turned off while the question was open") {
					t.Fatalf("port turned off while asked: isError=%v %q", isErr, text)
				}
				if proto != "" && (len(h.asked) != 1 || !strings.Contains(h.asked[0], c.asked)) {
					t.Fatalf("asked %q", h.asked)
				}
				if got := f.RedirectionEnabled(); len(got) != 0 {
					t.Fatalf("turned on %v with an answer for %s only", got, c.feature)
				}

				h.asked = nil
				if c.feature == "SOL" {
					d.accept()
				}
				if text, isErr := h.callWithChange(c.tool, dev("NUC"), func() {}); isErr {
					t.Fatalf("the next call: %q", text)
				}
				if c.feature == "SOL" {
					d.peer()
				}
				if proto != "" && (len(h.asked) != 1 || !strings.Contains(h.asked[0], "turn on the redirection port (needed for KVM, Serial over LAN and IDE-R), which is off on the device, and ")) {
					t.Fatalf("asked %q", h.asked)
				}
				if got := f.RedirectionEnabled(); !reflect.DeepEqual(got, []string{"redirection", c.feature}) {
					t.Fatalf("turned on %v", got)
				}
			})
		}
	}
}

// TestQuestionsDoNotReadOnOn: the device comes first in a question, so a change that ends in
// "on" (power on, turn SOL on, turn the ping response on) never reads "on on device".
func TestQuestionsDoNotReadOnOn(t *testing.T) {
	h := newHarness(t)
	h.cfg.RequireClientConfirmation = true
	var asked []string
	h.elicit = func(r *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		asked = append(asked, r.Params.Message)
		return &mcp.ElicitResult{Action: "decline"}, nil
	}
	f := h.addDevice("NUC", "192.0.2.10", true)
	f.Cfg.Settings = deviceSettings()
	f.Redirection().ListenerOff, f.Redirection().KVMOff = true, true
	addKVM(t, f, kvmtest.Options{})
	h.start()
	h.mustFail("power_action", dev("NUC", "action", "on"), "not confirmed")
	h.mustFail("set_remote_features", dev("NUC", "sol", true), "not confirmed")
	h.mustFail("set_general", dev("NUC", "ping_response", true), "not confirmed")
	h.mustFail("kvm_connect", dev("NUC"), "not confirmed")
	if len(asked) != 4 {
		t.Fatalf("asked %q", asked)
	}
	for _, q := range asked {
		if strings.Contains(q, "on on") || !strings.HasPrefix(q, `On device "NUC" (192.0.2.10), the AI agent asks OpenLAMT to `) {
			t.Errorf("question %q", q)
		}
	}
}
