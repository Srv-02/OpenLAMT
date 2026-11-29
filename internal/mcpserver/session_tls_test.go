package mcpserver

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Srv-02/openlamt/internal/kvm/kvmtest"
)

// TestConnectNamesATLSChange (#226): a KVM or SOL session keeps the TLS state it was opened with.
// When the favorite's TLS setting changed in the app while the session is alive, the next
// kvm_connect or sol_connect still returns the open session (nothing is interrupted) and says
// that it does not match the favorite any more; an unchanged favorite adds no warning.
func TestConnectNamesATLSChange(t *testing.T) {
	for _, tool := range []string{"kvm_connect", "sol_connect"} {
		for _, c := range []struct {
			name      string
			tls, now  bool
			want, not []string
		}{
			{"TLS turned on", false, true,
				[]string{"now uses TLS", "opened without TLS", strings.Replace(tool, "connect", "disconnect", 1)},
				[]string{"TLS is off in the favorite"}},
			{"TLS turned off", true, false, []string{"no longer uses TLS", "stays encrypted until it ends"}, nil},
			{"unchanged without TLS", false, false, nil, []string{"uses TLS"}},
			{"unchanged with TLS", true, true, nil, []string{"uses TLS"}},
		} {
			t.Run(tool+"/"+c.name, func(t *testing.T) {
				h := newHarness(t)
				f := h.addDevice("NUC", "192.0.2.10", c.tls)
				var conns func() int
				if tool == "kvm_connect" {
					srv := addKVM(t, f, kvmtest.Options{})
					conns = srv.Connections
				} else {
					d := addSOL(t, f)
					d.accept()
				}
				h.start()
				first := h.mustOK(tool, dev("NUC"))
				h.favs[0].UseTLS = c.now // changed in the app; the session stays as it is
				again := h.mustOK(tool, dev("NUC"))
				if again["already_open"] != true {
					t.Fatalf("the session was not kept: %v", again)
				}
				if conns != nil && conns() != 1 {
					t.Fatalf("%d KVM connections: the session was interrupted", conns())
				}
				b, _ := json.Marshal(again["warnings"])
				for _, s := range c.want {
					if !strings.Contains(string(b), s) {
						t.Errorf("warnings %s lack %q", b, s)
					}
				}
				for _, s := range c.not {
					if strings.Contains(string(b), s) {
						t.Errorf("warnings %s hold %q", b, s)
					}
				}
				if c.tls == c.now {
					a, _ := json.Marshal(first["warnings"])
					if !slices.Equal(a, b) {
						t.Errorf("warnings changed with an unchanged favorite: %s, then %s", a, b)
					}
				}
			})
		}
	}
}
