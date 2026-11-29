package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Srv-02/openlamt/internal/kvm/kvmtest"
)

// question runs name with args on a harness with manualAnswers and returns the request state of
// the question the call asks; it fails when the call asks nothing.
func (h *harness) question(name string, args map[string]any) string {
	h.t.Helper()
	res, err := h.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		h.t.Fatalf("%s: protocol error %v", name, err)
	}
	if res.InputRequests[confirmKey] == nil || res.RequestState == "" {
		h.t.Fatalf("%s %v asked nothing: %+v", name, args, res)
	}
	return res.RequestState
}

// answer runs name with args and an accepted confirmation that carries the request state
// state, as a client that reuses answers would send it.
func (h *harness) answer(name string, args map[string]any, state string) (text string, isError bool) {
	h.t.Helper()
	res, err := h.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args, RequestState: state,
		InputResponses: mcp.InputResponseMap{confirmKey: &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}}})
	if err != nil {
		h.t.Fatalf("%s: protocol error %v", name, err)
	}
	if res.InputRequests != nil {
		h.t.Fatalf("%s %v asked again instead of taking the answer", name, args)
	}
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n"), res.IsError
}

// boundCalls are the tools whose question was bound only to the device (#217), each with the
// arguments it is asked for and other arguments for the same tool.
var boundCalls = []struct {
	tool         string
	asked, other map[string]any
}{
	{"kvm_send_keys", dev("NUC", "keys", []string{"Enter"}), dev("NUC", "keys", []string{"Ctrl+Alt+Delete"})},
	{"kvm_mouse", dev("NUC", "action", "click", "x", 10, "y", 10), dev("NUC", "action", "click", "x", 20, "y", 10)},
	{"kvm_type_text", dev("NUC", "text", "hello"), dev("NUC", "text", "hello", "layout", "de")},
	{"sol_type_text", dev("NUC", "text", "hello"), dev("NUC", "text", "reboot\n")},
	{"sol_send_keys", dev("NUC", "keys", []string{"Enter"}), dev("NUC", "keys", []string{"Ctrl+C"})},
	{"power_action", dev("NUC", "action", "reset"), dev("NUC", "action", "off")},
	{"boot_to_bios", dev("NUC"), dev("NUC", "consent_code", "123456")},
}

// TestEveryAnswerIsBoundToItsCall (#217): with require_client_confirmation, an answer accepted
// for one call of an input or power tool holds only for that tool with exactly these arguments.
// A client that reuses it for other arguments, or for another tool on the same device, is
// refused and nothing reaches the device; the call it was asked for still runs.
func TestEveryAnswerIsBoundToItsCall(t *testing.T) {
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
			if text, isErr := h.answer(c.tool, c.other, state); !isErr || !strings.Contains(text, "changed while the question was open") {
				t.Fatalf("other arguments: isError=%v %q", isErr, text)
			}
			for _, o := range boundCalls {
				if o.tool == c.tool {
					continue
				}
				if text, isErr := h.answer(o.tool, o.asked, state); !isErr || !strings.Contains(text, "changed while the question was open") {
					t.Fatalf("the answer for %s ran %s: isError=%v %q", c.tool, o.tool, isErr, text)
				}
			}
			if ev := inputEvents(kvmSrv); len(ev) != 0 {
				t.Fatalf("KVM input after refused answers: %v", ev)
			}
			if pw := f.Powered(); len(pw) != 0 {
				t.Fatalf("power actions after refused answers: %v", pw)
			}

			// Each refused answer used up its question (#221): the asked call needs a new one.
			state = h.question(c.tool, c.asked)
			if text, isErr := h.answer(c.tool, c.asked, state); isErr {
				t.Fatalf("the asked call: %q", text)
			}
			switch c.tool {
			case "sol_type_text":
				if got := expectData(t, p); got != "hello" {
					t.Fatalf("SOL got %q first", got)
				}
			case "sol_send_keys":
				if got := expectData(t, p); got != "\r" {
					t.Fatalf("SOL got %q first", got)
				}
			case "power_action":
				if pw := f.Powered(); len(pw) != 1 {
					t.Fatalf("power actions %v", pw)
				}
			}
		})
	}
}

// TestSecretAnswerIsBoundToItsText (#217): the question for a secret text without TLS, asked
// without require_client_confirmation, holds only for that text: an answer reused for another
// secret is refused and nothing is sent.
func TestSecretAnswerIsBoundToItsText(t *testing.T) {
	for _, name := range []string{"kvm_type_text", "sol_type_text"} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.manualAnswers = true
			h.elicit = func(*mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				t.Error("the server asked by itself: the client answers on protocol 2026-07-28")
				return &mcp.ElicitResult{Action: "decline"}, nil
			}
			received := secretTextSetup(t, h, name)
			asked := dev("NUC", "text", "Hunter2", "secret", true)
			state := h.question(name, asked)
			if text, isErr := h.answer(name, dev("NUC", "text", "Other-Secret", "secret", true), state); !isErr ||
				!strings.Contains(text, "changed while the question was open") {
				t.Fatalf("other secret: isError=%v %q", isErr, text)
			}
			if name == "kvm_type_text" && received() != 0 {
				t.Fatal("typed with an answer for another text")
			}
			state = h.question(name, asked) // the refused answer used up its question (#221)
			if text, isErr := h.answer(name, asked, state); isErr {
				t.Fatalf("the asked text: %q", text)
			}
			if received() == 0 {
				t.Fatal("the asked text was not sent")
			}
		})
	}
}

// TestMediaAnswersAreBoundToTheirTool (#217): media_boot_next (boot from the image at the next
// start) and boot_from_iso (restart from it now) ask about the same mount. An answer for one is
// refused for the other, and a media_mount answer holds for neither; each still runs with its
// own answer.
func TestMediaAnswersAreBoundToTheirTool(t *testing.T) {
	files := newMediaFiles(t)
	h := newHarness(t)
	h.cfg.RequireClientConfirmation = true
	h.manualAnswers = true
	h.elicit = func(*mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		t.Error("the server asked by itself: the client answers on protocol 2026-07-28")
		return &mcp.ElicitResult{Action: "decline"}, nil
	}
	f := h.addDevice("NUC", "192.0.2.10", false)
	srv := addIDER(t, f)
	h.start()

	mountArgs := dev("NUC", "path", files.iso)
	mountState := h.question("media_mount", mountArgs)
	type answered struct {
		text  string
		isErr bool
	}
	ch := make(chan answered, 1)
	go func() {
		text, isErr := h.answer("media_mount", mountArgs, mountState)
		ch <- answered{text, isErr}
	}()
	p := srv.AcceptSession(t)
	t.Cleanup(p.Disconnect)
	if r := <-ch; r.isErr {
		t.Fatalf("media_mount: %s", r.text)
	}

	next, now := dev("NUC", "enabled", true), dev("NUC")
	nextState := h.question("media_boot_next", next)
	nowState := h.question("boot_from_iso", now)
	for _, c := range []struct {
		tool  string
		args  map[string]any
		state string
	}{
		{"boot_from_iso", now, nextState},
		{"media_boot_next", next, nowState},
		{"boot_from_iso", now, mountState},
		{"media_boot_next", next, mountState},
	} {
		if text, isErr := h.answer(c.tool, c.args, c.state); !isErr || !strings.Contains(text, "changed while the question was open") {
			t.Fatalf("%s ran with another call's answer: isError=%v %q", c.tool, isErr, text)
		}
	}
	if pw := f.Powered(); len(pw) != 0 {
		t.Fatalf("power actions after refused answers: %v", pw)
	}
	if e := h.mediaEntry("NUC"); e.bootNext {
		t.Fatal("the boot option was set after a refused answer")
	}

	// The refused answers used up their questions (#221): each call asks again.
	nextState, nowState = h.question("media_boot_next", next), h.question("boot_from_iso", now)
	if text, isErr := h.answer("media_boot_next", next, nextState); isErr {
		t.Fatalf("media_boot_next: %q", text)
	}
	if text, isErr := h.answer("boot_from_iso", now, nowState); isErr {
		t.Fatalf("boot_from_iso: %q", text)
	}
	if pw := f.Powered(); len(pw) != 1 {
		t.Fatalf("power actions %v", pw)
	}
}
