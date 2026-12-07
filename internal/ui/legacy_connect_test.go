package ui

import (
	"crypto/tls"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Srv-02/openlamt/internal/amt"
	"github.com/Srv-02/openlamt/internal/favorites"
	"github.com/Srv-02/openlamt/internal/keychain"
	"github.com/Srv-02/openlamt/internal/ui/widgets"
)

var testLegacyInfo = amt.LegacyInfo{Version: tls.VersionTLS12, CipherSuite: tls.TLS_RSA_WITH_AES_128_GCM_SHA256, AMTVersion: "12.0.95"}

// legacyAsks records the legacy questions of the connector and answers them with answer.
type legacyAsks struct {
	trust, legacy []string // host and fp, or name
	answer        bool
}

func (h *harness) legacyDevice(t *testing.T, answer bool) *legacyAsks {
	t.Helper()
	h.dev.Legacy = &testLegacyInfo
	a := &legacyAsks{answer: answer}
	h.c.askTrustLegacy = func(host, got string, _ bool, info amt.LegacyInfo, answer func(bool)) {
		if info != testLegacyInfo {
			t.Errorf("info %+v", info)
		}
		a.trust = append(a.trust, host+" "+got)
		answer(a.answer)
	}
	h.c.askLegacy = func(name string, _ amt.LegacyInfo, answer func(bool)) {
		a.legacy = append(a.legacy, name)
		answer(a.answer)
	}
	return a
}

func (h *harness) storedLegacy(t *testing.T) bool {
	t.Helper()
	f, ok, err := h.mgr.Find("device.example.com", "admin")
	if err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	return f.LegacyEncryption
}

// First contact with an old device: one dialog, then pin and consent are stored together.
func TestConnectLegacyFirstContactStoresPinAndConsent(t *testing.T) {
	h := newHarness(t)
	h.addFavorite(t)
	a := h.legacyDevice(t, true)
	h.c.start(favRequest())
	o := h.waitOpened(t)
	h.waitDone(t)
	if len(a.trust) != 1 || a.trust[0] != "device.example.com "+fp || len(a.legacy) != 0 || len(h.trusted) != 0 {
		t.Fatalf("questions %+v, plain trust %d", a, len(h.trusted))
	}
	if !o.s.Config().LegacyEncryption {
		t.Fatal("session without legacy encryption")
	}
	if got, _ := h.keys.GetFingerprint("device.example.com", "admin"); got != fp || !h.storedLegacy(t) {
		t.Fatalf("pin %q, consent %v", got, h.storedLegacy(t))
	}
}

func TestConnectLegacyDeclinedStoresNothing(t *testing.T) {
	h := newHarness(t)
	h.addFavorite(t)
	a := h.legacyDevice(t, false)
	h.c.start(favRequest())
	h.waitDone(t)
	h.expectNothing(t) // no error dialog, as for a declined certificate
	if len(a.trust) != 1 {
		t.Fatalf("%+v", a)
	}
	if _, err := h.keys.GetFingerprint("device.example.com", "admin"); !errors.Is(err, keychain.ErrNotFound) || h.storedLegacy(t) {
		t.Fatal("stored something after Cancel")
	}
}

// A pinned favorite gets its own question, named after the favorite; only the consent is new.
func TestConnectLegacyPinnedAsksAndStoresConsent(t *testing.T) {
	h := newHarness(t)
	h.addFavorite(t)
	h.keys.SetFingerprint("device.example.com", "admin", fp)
	a := h.legacyDevice(t, true)
	h.c.start(favRequest())
	o := h.waitOpened(t)
	if len(a.legacy) != 1 || a.legacy[0] != "Büro" || len(a.trust) != 0 || !o.s.Config().LegacyEncryption || !h.storedLegacy(t) {
		t.Fatalf("questions %+v, consent %v", a, h.storedLegacy(t))
	}
	// The next connection uses the consent without asking.
	o.s.Close()
	h.waitDone(t)
	h.c.start(favRequest())
	h.waitOpened(t)
	if len(a.legacy) != 1 {
		t.Fatalf("asked again: %+v", a)
	}
	if cfgs := h.dev.Configs(); !cfgs[len(cfgs)-1].LegacyEncryption || cfgs[len(cfgs)-1].Fingerprint != fp {
		t.Fatalf("%+v", cfgs[len(cfgs)-1])
	}
}

// Quick Connect: the consent holds for this connection only.
func TestConnectLegacyQuickConnectStoresNothing(t *testing.T) {
	h := newHarness(t)
	a := h.legacyDevice(t, true)
	h.c.start(favRequest())
	o := h.waitOpened(t)
	if len(a.trust) != 1 || !o.s.Config().LegacyEncryption {
		t.Fatalf("%+v", a)
	}
	if list, _ := h.mgr.List(); len(list) != 0 {
		t.Fatalf("%+v", list)
	}
	if _, err := h.keys.GetFingerprint("device.example.com", "admin"); !errors.Is(err, keychain.ErrNotFound) {
		t.Fatal("pin stored for Quick Connect")
	}
}

// pinFails is a keychain whose pins cannot be written.
type pinFails struct{ *keychain.Memory }

func (pinFails) SetFingerprint(string, string, string) error { return errors.New("keychain locked") }

// Pin and consent are stored together or not at all.
func TestConnectLegacyPinFailureTakesConsentBack(t *testing.T) {
	h := newHarness(t)
	h.addFavorite(t)
	h.legacyDevice(t, true)
	h.c.keys = pinFails{h.keys}
	h.c.start(favRequest())
	h.waitDone(t) // after the window and the error
	if len(h.opened) != 1 {
		t.Fatal("no session")
	}
	if err := take(t, h.errs); !strings.Contains(err.Error(), "keychain locked") {
		t.Fatalf("err = %v", err)
	}
	if h.storedLegacy(t) {
		t.Fatal("consent stored without the pin")
	}
}

// A consent without a pin (written by an older import, say) asks again with the certificate.
func TestConnectLegacyConsentWithoutPinAsksAgain(t *testing.T) {
	h := newHarness(t)
	if err := h.mgr.Upsert(favorites.Favorite{Name: "Büro", Host: "device.example.com", Username: "admin", UseTLS: true}); err != nil {
		t.Fatal(err)
	}
	if err := h.mgr.SetLegacyEncryption("device.example.com", "admin", true); err != nil {
		t.Fatal(err)
	}
	a := h.legacyDevice(t, true)
	h.c.start(favRequest())
	h.waitOpened(t)
	if len(a.trust) != 1 {
		t.Fatalf("%+v", a)
	}
	if got, _ := h.keys.GetFingerprint("device.example.com", "admin"); got != fp || !h.storedLegacy(t) {
		t.Fatalf("pin %q", got)
	}
}

// The background status check never asks: it uses the stored consent, and without one the dot
// stays neutral.
func TestProberUsesStoredLegacyConsentOnly(t *testing.T) {
	h := newProbeHarness(t, 2, time.Hour, nil)
	h.dev.Legacy = &testLegacyInfo
	favs := []favorites.Favorite{
		{Host: "old.example.com", Username: "admin", UseTLS: true, LegacyEncryption: true},
		{Host: "asks.example.com", Username: "admin", UseTLS: true},
	}
	for _, f := range favs {
		h.keys.Set(f.Host, f.Username, "secret-1")
		h.keys.SetFingerprint(f.Host, f.Username, fp)
	}
	h.p.SetFavorites(favs)
	h.p.Start()
	r := h.next(t)
	if got := r[deviceKey("old.example.com", "admin")]; got.dot != widgets.DotOn {
		t.Fatalf("with consent: %+v", got)
	}
	if got := r[deviceKey("asks.example.com", "admin")]; got.dot != widgets.DotUnknown || got.known() {
		t.Fatalf("without consent: %+v", got)
	}
}
