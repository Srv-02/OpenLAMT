package mcpserver

import (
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
}

func newExactHarness(t *testing.T, proto string) *exactHarness {
	h := &exactHarness{harness: newHarness(t), proto: proto}
	h.cfg.RequireClientConfirmation = true
	h.protocol = proto
	h.manualAnswers = proto == ""
	h.elicit = func(*mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		if proto == "" {
			t.Error("the server asked by itself: the client answers on protocol 2026-07-28")
		}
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
