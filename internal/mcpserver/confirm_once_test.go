package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Srv-02/openlamt/internal/kvm/kvmtest"
)

// answerUsedText is part of the refusal of an answer whose question was answered already or
// has expired (#221).
const answerUsedText = "answered already or has expired"

// TestAnswerCountsOnce (#221): on protocol 2026-07-28 the client sends the answer and the
// request state itself. An accepted answer runs its call once; a client that sends the same
// answer again with an identical call is refused and nothing more reaches the device.
func TestAnswerCountsOnce(t *testing.T) {
	for _, c := range boundCalls {
		t.Run(c.tool, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.RequireClientConfirmation = true
			h.manualAnswers = true
			h.elicit = func(*mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				t.Error("the server asked by itself: the client answers on protocol 2026-07-28")
				return &mcp.ElicitResult{Action: "decline"}, nil
			}
			f := h.addDevice("NUC", "192.0.2.10", true)
			kvmSrv := addKVM(t, f, kvmtest.Options{})
			d := addSOL(t, f)
			d.accept()
			h.start()
			h.mustOK("kvm_connect", dev("NUC"))
			h.mustOK("sol_connect", dev("NUC"))
			p := d.peer()

			state := h.question(c.tool, c.asked)
			if text, isErr := h.answer(c.tool, c.asked, state); isErr {
				t.Fatalf("first answer: %q", text)
			}
			switch c.tool {
			case "sol_type_text", "sol_send_keys":
				expectData(t, p)
			case "kvm_send_keys", "kvm_mouse", "kvm_type_text":
				eventually(t, "input", func() bool { return len(inputEvents(kvmSrv)) > 0 })
			}
			time.Sleep(100 * time.Millisecond) // the input of the first answer has arrived
			events, powered := len(inputEvents(kvmSrv)), len(f.Powered())

			if text, isErr := h.answer(c.tool, c.asked, state); !isErr || !strings.Contains(text, answerUsedText) {
				t.Fatalf("the same answer again: isError=%v %q", isErr, text)
			}
			time.Sleep(100 * time.Millisecond)
			if n := len(inputEvents(kvmSrv)); n != events {
				t.Fatalf("KVM input after the reused answer: %d events, before %d", n, events)
			}
			if n := len(f.Powered()); n != powered {
				t.Fatalf("power actions after the reused answer: %d, before %d", n, powered)
			}
			if m, err := p.TryRead(200 * time.Millisecond); err == nil {
				t.Fatalf("SOL got %+v after the reused answer", m)
			}

			// An honest client asks again and gets a new question that holds once.
			state = h.question(c.tool, c.asked)
			if text, isErr := h.answer(c.tool, c.asked, state); isErr {
				t.Fatalf("the new answer: %q", text)
			}
		})
	}
}

// TestSettingsAnswerCountsOnce (#221): a settings change and add_favorite (which checks its
// request state itself) take an answer once.
func TestSettingsAnswerCountsOnce(t *testing.T) {
	h := newFavHarness(t)
	h.cfg.RequireClientConfirmation = true
	h.manualAnswers = true
	h.elicit = func(*mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		t.Error("the server asked by itself: the client answers on protocol 2026-07-28")
		return &mcp.ElicitResult{Action: "decline"}, nil
	}
	h.saved("NUC", "192.0.2.10", false)
	f := h.addDevice("NUC", "192.0.2.10", false)
	f.Cfg.Settings = deviceSettings()
	h.start()

	args := dev("NUC", "ping_response", false)
	state := h.question("set_general", args)
	if text, isErr := h.answer("set_general", args, state); isErr {
		t.Fatalf("set_general: %q", text)
	}
	if text, isErr := h.answer("set_general", args, state); !isErr || !strings.Contains(text, answerUsedText) {
		t.Fatalf("set_general again: isError=%v %q", isErr, text)
	}

	add := map[string]any{"name": "Lab", "host": "lab.example.com", "tls": false}
	state = h.question("add_favorite", add)
	if text, isErr := h.answer("add_favorite", add, state); isErr {
		t.Fatalf("add_favorite: %q", text)
	}
	// Deleted in the app meanwhile, so the same call would add it again.
	if err := h.mgr.Delete("lab.example.com", "admin", true); err != nil {
		t.Fatal(err)
	}
	if text, isErr := h.answer("add_favorite", add, state); !isErr || !strings.Contains(text, answerUsedText) {
		t.Fatalf("add_favorite again: isError=%v %q", isErr, text)
	}
	for _, fav := range h.managed() {
		if fav.Name == "Lab" {
			t.Fatal("the reused answer added the favorite again")
		}
	}
}

// TestConfirmationsOnBothProtocols (#221): an honest client gets one question per call on both
// protocols (on older ones the server asks by itself and calls the handler again with the
// answer), and two identical calls run with an answer each.
func TestConfirmationsOnBothProtocols(t *testing.T) {
	for _, proto := range protocols {
		for _, c := range boundCalls {
			t.Run(fmt.Sprintf("%s/%s", protoName(proto), c.tool), func(t *testing.T) {
				h := newHarness(t)
				h.cfg.RequireClientConfirmation = true
				h.protocol = proto
				asked := 0
				h.elicit = func(*mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					asked++
					return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
				}
				f := h.addDevice("NUC", "192.0.2.10", true)
				addKVM(t, f, kvmtest.Options{})
				d := addSOL(t, f)
				d.accept()
				h.start()
				h.mustOK("kvm_connect", dev("NUC"))
				h.mustOK("sol_connect", dev("NUC"))
				p := d.peer()
				for i := 1; i <= 2; i++ {
					h.mustOK(c.tool, c.asked)
					if asked != i {
						t.Fatalf("call %d: asked %d times", i, asked)
					}
					if strings.HasPrefix(c.tool, "sol_") {
						expectData(t, p)
					}
				}
				if c.tool == "power_action" || c.tool == "boot_to_bios" {
					if n := len(f.Powered()); n != 2 {
						t.Fatalf("power actions %d", n)
					}
				}
			})
		}
	}
}

func protoName(p string) string {
	if p == "" {
		return "2026-07-28"
	}
	return p
}

// TestEveryAnswerCountsOnce (#221): an answer counts once whatever it says: one that was
// refused as stale (sent with other arguments) or that declined cannot be sent again for the
// call its question was about.
func TestEveryAnswerCountsOnce(t *testing.T) {
	h := newHarness(t)
	h.cfg.RequireClientConfirmation = true
	h.manualAnswers = true
	h.elicit = func(*mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		t.Error("the server asked by itself: the client answers on protocol 2026-07-28")
		return &mcp.ElicitResult{Action: "decline"}, nil
	}
	f := h.addDevice("NUC", "192.0.2.10", false)
	h.start()

	asked, other := dev("NUC", "action", "reset"), dev("NUC", "action", "off")
	state := h.question("power_action", asked)
	if text, isErr := h.answer("power_action", other, state); !isErr || !strings.Contains(text, "changed while the question was open") {
		t.Fatalf("other arguments: isError=%v %q", isErr, text)
	}
	if text, isErr := h.answer("power_action", asked, state); !isErr || !strings.Contains(text, answerUsedText) {
		t.Fatalf("the stale answer again, now for its own call: isError=%v %q", isErr, text)
	}

	state = h.question("power_action", asked)
	res, err := h.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "power_action", Arguments: asked, RequestState: state,
		InputResponses: mcp.InputResponseMap{confirmKey: &mcp.ElicitResult{Action: "decline"}}})
	if err != nil || !res.IsError {
		t.Fatalf("declined: %v %+v", err, res)
	}
	if text, isErr := h.answer("power_action", asked, state); !isErr || !strings.Contains(text, answerUsedText) {
		t.Fatalf("accepted after a declined answer to the same question: isError=%v %q", isErr, text)
	}
	if pw := f.Powered(); len(pw) != 0 {
		t.Fatalf("power actions %v", pw)
	}
}
