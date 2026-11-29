package mcpserver

import (
	"go/ast"
	"go/parser"
	"go/types"
	"strings"
	"testing"
)

// kvmSinkSrc is a package of another module whose functions return something that takes a KVM
// client: a function, a channel, a pointer, a slice, a map. Handing a client to one is a bypass
// (rule 2), as handing it to a parameter is. Press is shaped like a helper package kvm could get.
const kvmSinkSrc = `package kvmsink
import "github.com/Srv-02/openlamt/internal/kvm"
func Press(k kvm.Key) func(*kvm.Client) error { return func(c *kvm.Client) error { return c.KeyEvent(k, true) } }
func Waker() func(*kvm.Client) error { return func(c *kvm.Client) error { return c.WakeScreen() } }
func Sink() chan<- *kvm.Client { ch := make(chan *kvm.Client, 1); go func() { _ = (<-ch).WakeScreen() }(); return ch }
var slot *kvm.Client
func Slot() **kvm.Client { return &slot }
var slots = make([]*kvm.Client, 1)
func Slots() []*kvm.Client { return slots }
func NewReg() map[string]*kvm.Client { return map[string]*kvm.Client{} }
type T struct{}
func (T) Waker() func(*kvm.Client) error { return Waker() }
var Factory = func() func(*kvm.Client) error { return Waker() }`

// TestKVMGateCheckCatchesStateBypasses: next to the real package, the source check fails for
// handing a client to what another package returns (rule 2), for changing what the gate trusts
// outside the places that do it today (rule 7), and for a picture of the feed taken out of it
// (rule 1).
func TestKVMGateCheckCatchesStateBypasses(t *testing.T) {
	c := newKVMGateChecker(t)
	sf, err := parser.ParseFile(c.fset, "kvmsink/sink.go", kvmSinkSrc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if c.imp.fake["example.com/kvmsink"], err = (&types.Config{Importer: c.imp}).Check("example.com/kvmsink", c.fset, []*ast.File{sf}, nil); err != nil {
		t.Fatal(err)
	}
	const sinkImp = `import "example.com/kvmsink"` + "\n"
	const kvmImp = `import "github.com/Srv-02/openlamt/internal/kvm"` + "\n"
	bypasses := map[string]struct{ rule, src string }{
		"result: a function that sends a key": {"2", sinkImp + kvmImp + `func f(e *kvmEntry) error { return kvmsink.Press(kvm.Key(0))(e.client) }`},
		"result: a function":                  {"2", sinkImp + `func f(e *kvmEntry) error { return kvmsink.Waker()(e.client) }`},
		"result: a function, stored":          {"2", sinkImp + `func f(e *kvmEntry) error { w := kvmsink.Waker(); return w(e.client) }`},
		"result: a channel":                   {"2", sinkImp + `func f(e *kvmEntry) { kvmsink.Sink() <- e.client }`},
		"result: a pointer":                   {"2", sinkImp + `func f(e *kvmEntry) { *kvmsink.Slot() = e.client }`},
		"result: a slice":                     {"2", sinkImp + `func f(e *kvmEntry) { kvmsink.Slots()[0] = e.client }`},
		"result: a map":                       {"2", sinkImp + `func f(e *kvmEntry) { kvmsink.NewReg()["x"] = e.client }`},
		"result of a method":                  {"2", sinkImp + `func f(e *kvmEntry) error { return kvmsink.T{}.Waker()(e.client) }`},
		"result of a function variable":       {"2", sinkImp + `func f(e *kvmEntry) error { return kvmsink.Factory()(e.client) }`},

		"record_always switched off":    {"7", `func f(m *kvmManager) { m.recordAlways = false }`},
		"config switched off":           {"7", `func (s *server) relax() { s.cfg.RecordAlways = false }`},
		"config replaced":               {"7", `func (s *server) relax() { s.cfg = Config{} }`},
		"KVM manager replaced":          {"7", `func (s *server) relax() { s.kvm = newKVMManager(0, s.openKVM) }`},
		"gate state reset":              {"7", `func f(e *kvmEntry) { e.rec.gate.halted, e.rec.gate.failed, e.rec.gate.inputOff = false, false, false }`},
		"gate replaced":                 {"7", `func f(e *kvmEntry) { e.rec.gate = recGate{}; e.rec.gate.init() }`},
		"recording made mandatory":      {"7", `func f(e *kvmEntry) { e.rec.mandatory = true }`},
		"recording overwritten":         {"7", `func f(e *kvmEntry) { *e.rec = recording{} }`},
		"recording's file replaced":     {"7", `func f(e *kvmEntry) { e.rec.recorder = nil }`},
		"fed without a frame":           {"7", `func f(e *kvmEntry) { e.handoff.Load().markFed() }`},
		"fed channel closed":            {"7", `func f(h *kvmHandoff) { close(h.fed) }`},
		"fed once taken":                {"7", `func f(h *kvmHandoff) { h.fedOnce.Do(func() {}) }`},
		"recording of another entry":    {"7", `func f(a, b *kvmEntry) { a.setRec(b.rec) }`},
		"handoff swapped":               {"7", kvmImp + `func f(e *kvmEntry, c *kvm.Client) { e.handoff.Store(newHandoff(c)) }`},
		"client swapped":                {"7", kvmImp + `func f(e *kvmEntry, c *kvm.Client) { e.client = c }`},
		"handoff's client swapped":      {"7", kvmImp + `func f(h *kvmHandoff, c *kvm.Client) { h.c = c }`},
		"a picture offered to the file": {"7", `import "image"` + "\n" + `func f(e *kvmEntry) { e.rec.current().Offer(image.NewRGBA(image.Rect(0, 0, 1, 1))) }`},
		"the last picture as a screen":  {"7", `import "image"` + "\n" + `func f(e *kvmEntry) *image.RGBA { return e.rec.current().Last() }`},
	}
	for name, b := range bypasses {
		v := c.check(t, true, map[string]string{"bypass.go": "package mcpserver\n" + b.src})
		if !caught(v, "bypass.go", b.rule) {
			t.Errorf("%s: not caught by rule %s (%v)", name, b.rule, v)
		}
	}

	// A function literal of the feed that takes a picture, handed to other code of the package.
	src := c.source(t, "record.go")
	const snap = "img = h.c.SnapshotInto(img)"
	if !strings.Contains(src, snap) {
		t.Fatalf("edit %q does not apply", snap)
	}
	src = strings.Replace(src, snap, snap+"\n\t\tgrab = keepSnap(func(d *image.RGBA) *image.RGBA { return h.c.SnapshotInto(d) })", 1)
	const keep = "package mcpserver\nimport \"image\"\nvar grab func(*image.RGBA) *image.RGBA\n" +
		"func keepSnap(f func(*image.RGBA) *image.RGBA) func(*image.RGBA) *image.RGBA { return f }\n"
	if v := c.check(t, true, map[string]string{"record.go": src, "bypass.go": keep}); !caught(v, "record.go", "1") {
		t.Errorf("SnapshotInto in a literal handed to keepSnap: not caught by rule 1 (%v)", v)
	}
}
