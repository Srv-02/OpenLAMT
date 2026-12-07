package ui

import (
	"context"
	"crypto/tls"
	"slices"
	"strings"
	"testing"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"
	models "github.com/device-management-toolkit/go-wsman-messages/v2/pkg/wsman/cim/models"

	"github.com/Srv-02/openlamt/internal/amt"
	"github.com/Srv-02/openlamt/internal/favorites"
	"github.com/Srv-02/openlamt/internal/session"
	"github.com/Srv-02/openlamt/internal/ui/style"
)

// Variant A of the design: the known trust dialog with the orange box; Enter never confirms and
// Cancel has the focus; "Trust and Allow" answers yes.
func TestTrustLegacyDialog(t *testing.T) {
	w, c := panelHarness(t)
	var got []bool
	p := showTrustLegacyDialog(w, "h.example.com", fp, true, testLegacyInfo, func(ok bool) { got = append(got, ok) })
	if c.Focused() != p.cancel || p.action.Text != "Trust and Allow" || p.action.Importance == widget.DangerImportance {
		t.Fatalf("focus %v, button %q", c.Focused(), p.action.Text)
	}
	box := strings.Join(richTexts(c.Overlays().Top()), "\n")
	for _, want := range []string{"This device only supports legacy encryption",
		"OpenLAMT can connect anyway and checks the certificate as usual. The connection has no forward secrecy",
		"Device: Intel AMT 12.0.95 (reported by the device)", "Connection: TLS 1.2 · TLS_RSA_WITH_AES_128_GCM_SHA256",
		"The device cannot do better."} {
		if !strings.Contains(box, want) {
			t.Errorf("box lacks %q:\n%s", want, box)
		}
	}
	findLabel(t, c.Overlays().Top(), "If you trust it, OpenLAMT remembers the certificate and the legacy encryption for this device. It warns you if the certificate ever changes.")
	c.OnTypedKey()(ret())
	if len(got) != 0 || !open(w) {
		t.Fatal("Enter answered")
	}
	test.Tap(p.action)
	if len(got) != 1 || !got[0] {
		t.Fatalf("%v", got)
	}

	// Quick Connect, TLS 1.0 and no version from the device.
	old := amt.LegacyInfo{Version: tls.VersionTLS10, CipherSuite: tls.TLS_RSA_WITH_AES_128_CBC_SHA}
	showTrustLegacyDialog(w, "h.example.com", fp, false, old, func(bool) {})
	top := c.Overlays().Top()
	box = strings.Join(richTexts(top), "\n")
	if strings.Contains(box, "Device:") || !strings.Contains(box, "uses an outdated TLS version") || !strings.Contains(box, "TLS 1.0 · TLS_RSA_WITH_AES_128_CBC_SHA") {
		t.Fatalf("box:\n%s", box)
	}
	findLabel(t, top, "If you trust it, OpenLAMT accepts both for this connection only. Save the device as a favorite so that OpenLAMT remembers them.")
}

// Board "Gerät schon vertraut": its own question with the orange tile, named after the favorite.
func TestLegacyDialogOfPinnedDevice(t *testing.T) {
	w, c := panelHarness(t)
	var got []bool
	p := showLegacyDialog(w, "Büro", testLegacyInfo, func(ok bool) { got = append(got, ok) })
	top := c.Overlays().Top()
	if c.Focused() != p.cancel || p.action.Text != "Allow" || !hasText(top, "Allow legacy encryption for Büro?") {
		t.Fatalf("focus %v, button %q", c.Focused(), p.action.Text)
	}
	text := strings.Join(richTexts(top), "\n")
	if !strings.Contains(text, "The device presents the certificate you trusted.") || !strings.Contains(text, "Connection: TLS 1.2") {
		t.Fatalf("%s", text)
	}
	findLabel(t, top, "OpenLAMT remembers your choice for this favorite. You can turn it off in its settings.")
	c.OnTypedKey()(ret())
	if len(got) != 0 {
		t.Fatal("Enter answered")
	}
	c.OnTypedKey()(esc())
	if len(got) != 1 || got[0] {
		t.Fatalf("%v", got)
	}
}

// The favorite shows the consent in the header and as a switch; turning it on asks with the
// orange warning, turning it off is free, and a reset fingerprint takes it along.
func TestFavoriteLegacySwitch(t *testing.T) {
	h := newStart(t)
	s := h.s
	addFavorites(t, h, favorites.Favorite{Name: "Büro", Host: "device.example.com", Username: "admin", UseTLS: true})
	var asked []string
	answer := false
	s.confirmLegacy = func(name, host string, reply func(bool)) { asked = append(asked, name+" "+host); reply(answer) }
	test.Tap(s.rows[deviceKey("device.example.com", "admin")])
	if !hasText(s.card2, "Allow legacy encryption") || s.legacy.Checked() || !s.legacy.Disabled() || hasText(s.meta, "Legacy encryption") {
		t.Fatal("view without consent")
	}
	test.Tap(s.editBtn)
	test.Tap(s.legacy) // Cancel in the warning: off again
	if len(asked) != 1 || asked[0] != "Büro device.example.com" || s.legacy.Checked() {
		t.Fatalf("asked %v, on %v", asked, s.legacy.Checked())
	}
	answer = true
	test.Tap(s.legacy)
	if !s.legacy.Checked() || !hasRichTextPart(s.card2, "If you turn it off, OpenLAMT asks again") {
		t.Fatal("switch or note missing after Allow")
	}
	test.Tap(s.editSaveBtn)
	h.waitReload(t)
	if !s.items[0].LegacyEncryption || !s.legacy.Checked() || !hasText(s.meta, "Legacy encryption") || hasText(s.meta, "TLS") {
		t.Fatalf("saved %+v", s.items[0])
	}
	// Reset fingerprint says that it takes the consent along, and does.
	test.Tap(s.editBtn)
	test.Tap(s.resetFP)
	if !hasRichTextPart(s.card3, "Also removes “Allow legacy encryption”.") {
		t.Fatal("no note at Reset fingerprint")
	}
	test.Tap(s.editSaveBtn)
	h.waitReload(t)
	if s.items[0].LegacyEncryption {
		t.Fatal("consent kept after Reset fingerprint")
	}
	// Turning it off asks nothing.
	if err := s.mgr.SetLegacyEncryption("device.example.com", "admin", true); err != nil {
		t.Fatal(err)
	}
	h.reload(t)
	test.Tap(s.editBtn)
	test.Tap(s.legacy)
	test.Tap(s.editSaveBtn)
	h.waitReload(t)
	if len(asked) != 2 || s.items[0].LegacyEncryption {
		t.Fatalf("asked %v, %+v", asked, s.items[0])
	}
}

// A consent given by a connection while edit mode is open survives saving the form.
func TestFavoriteEditKeepsConsentGivenMeanwhile(t *testing.T) {
	h := newStart(t)
	s := h.s
	addFavorites(t, h, favorites.Favorite{Name: "Büro", Host: "device.example.com", Username: "admin", UseTLS: true})
	test.Tap(s.rows[deviceKey("device.example.com", "admin")])
	test.Tap(s.editBtn)
	if err := s.mgr.SetLegacyEncryption("device.example.com", "admin", true); err != nil {
		t.Fatal(err)
	}
	h.reload(t)
	s.name.SetText("Lab")
	test.Tap(s.editSaveBtn)
	h.waitReload(t)
	if !s.items[0].LegacyEncryption || s.items[0].Name != "Lab" {
		t.Fatalf("%+v", s.items[0])
	}
}

// hasRichTextPart reports whether a RichText below o contains part.
func hasRichTextPart(o fyne.CanvasObject, part string) bool {
	return slices.ContainsFunc(richTexts(o), func(s string) bool { return strings.Contains(s, part) })
}

// The device window marks legacy encryption in orange in the status bar.
func TestStatusBarShowsLegacyEncryption(t *testing.T) {
	englishUI(t)
	a := newTestApp(t)
	a.Settings().SetTheme(style.Theme{})
	dev := &session.Fake{St: amt.Status{PowerState: models.PowerStateOn, AMTVersion: "12.0.95"}, FP: fp, Legacy: &testLegacyInfo}
	cfg := amt.Config{Host: "device.example.com", Username: "admin", UseTLS: true, Fingerprint: fp, LegacyEncryption: true}
	s, st, err := session.Open(context.Background(), cfg, nil, session.ConnectFake(dev))
	if err != nil {
		t.Fatal(err)
	}
	d := NewDeviceWindow(a, s, "Büro", st, NewSettings(a.Preferences()), func() {})
	t.Cleanup(func() { d.win.Close(); d.poller.Stop() })
	if d.tls.Text != "Legacy encryption" || d.tls.color != style.ColorNameWarningIcon || d.warning.Visible() {
		t.Fatalf("status bar %q %q", d.tls.Text, d.tls.color)
	}
}

// A consent given while connecting reaches the start window at once: header, switch and a
// later save in edit mode keep it.
func TestStartWindowFollowsConsentFromConnect(t *testing.T) {
	h := newStart(t)
	s := h.s
	addFavorites(t, h, favorites.Favorite{Name: "Büro", Host: "device.example.com", Username: "admin", UseTLS: true})
	h.keys.Set("device.example.com", "admin", "secret-1")
	h.dev.Legacy = &testLegacyInfo
	s.conn.askTrustLegacy = func(_, _ string, _ bool, _ amt.LegacyInfo, answer func(bool)) { answer(true) }
	test.Tap(s.rows[deviceKey("device.example.com", "admin")])
	test.Tap(s.connectBtn)
	if cfg := h.waitCfg(t); !cfg.LegacyEncryption {
		t.Fatalf("%+v", cfg)
	}
	h.waitEnded(t)
	h.waitReload(t)
	if !s.items[0].LegacyEncryption || !hasText(s.meta, "Legacy encryption") {
		t.Fatalf("%+v", s.items[0])
	}
	test.Tap(s.editBtn)
	s.name.SetText("Lab")
	test.Tap(s.editSaveBtn)
	h.waitReload(t)
	if !s.items[0].LegacyEncryption {
		t.Fatal("saving the form dropped the consent")
	}
}
