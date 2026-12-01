package ui

import (
	"errors"
	"fmt"
	"testing"

	"fyne.io/fyne/v2/test"

	"github.com/Srv-02/openlamt/internal/favorites"
	"github.com/Srv-02/openlamt/internal/keychain"
)

// A keychain lookup that started before the password was saved and answers afterwards must
// not overwrite the fresh state (it would stay wrong until the next restart).
func TestStaleKeychainLookupDoesNotOverwriteFreshState(t *testing.T) {
	h := newStart(t)
	s := h.s
	s.mgr.Upsert(favorites.Favorite{Host: "device.example.com", Username: "admin"})
	h.reload(t)
	var late func()
	calls := 0
	s.lookupPassword = func(host, user string, answer func(bool)) {
		calls++
		pw, err := h.keys.Get(host, user)
		saved := err == nil && pw != ""
		if calls == 1 { // the first lookup reads before the save and answers after everything
			late = func() { answer(saved) }
			return
		}
		answer(saved)
	}
	test.Tap(s.rows[deviceKey("device.example.com", "admin")]) // lookup 1 starts, stays pending
	if late == nil {
		t.Fatal("precondition: first lookup should be pending")
	}
	editFavorite(t, h, "device.example.com", "admin")
	s.savePassword.SetChecked(true)
	s.password.SetText("new-secret")
	test.Tap(s.editSaveBtn)
	h.waitReload(t)
	if !s.saved[deviceKey("device.example.com", "admin")] {
		t.Fatal("precondition: fresh state should be saved")
	}
	late() // the stale answer "not saved" arrives now
	if !s.saved[deviceKey("device.example.com", "admin")] || s.values["password"].Text != "Saved in keychain" {
		t.Fatalf("stale answer overwrote the cache: %v, %q", s.saved, s.values["password"].Text)
	}
}

// Connecting with "Save password" through the real start window path updates the detail view.
func TestConnectWithSavePasswordUpdatesDetail(t *testing.T) {
	h := newStart(t)
	s := h.s
	s.mgr.Upsert(favorites.Favorite{Host: "device.example.com", Username: "admin"})
	h.reload(t)
	test.Tap(s.rows[deviceKey("device.example.com", "admin")])
	if s.values["password"].Text != "Not saved" {
		t.Fatal("precondition")
	}
	s.conn.askPassword = func(_, _ string, offerSave, _ bool, answer func(string, bool, bool)) {
		if !offerSave {
			t.Error("save not offered")
		}
		answer("secret-1", true, true)
	}
	test.Tap(s.connectBtn)
	h.waitCfg(t)
	h.waitEnded(t)
	if s.values["password"].Text != "Saved in keychain" || !s.saved[deviceKey("device.example.com", "admin")] {
		t.Fatalf("detail not updated: %q", s.values["password"].Text)
	}
}

// cancelAfterSet cancels the running attempts once the password is in the keychain, like a
// click on Cancel between persist and the end of the attempt.
type cancelAfterSet struct {
	keychain.Store
	cancel func()
}

func (c cancelAfterSet) Set(host, user, pw string) error {
	err := c.Store.Set(host, user, pw)
	c.cancel()
	return err
}

// An attempt cancelled after persist skips onOpened, but the password is saved: the cache
// must not stay on "Not saved".
func TestCancelAfterPersistRefreshesSavedState(t *testing.T) {
	h := newStart(t)
	s := h.s
	s.mgr.Upsert(favorites.Favorite{Host: "device.example.com", Username: "admin"})
	h.reload(t)
	test.Tap(s.rows[deviceKey("device.example.com", "admin")])
	s.conn.keys = cancelAfterSet{Store: h.keys, cancel: s.conn.cancelAll}
	looked := make(chan struct{}, 4)
	s.lookupPassword = func(host, user string, answer func(bool)) {
		pw, err := h.keys.Get(host, user)
		answer(err == nil && pw != "")
		signal(looked)
	}
	s.conn.askPassword = func(_, _ string, _, _ bool, answer func(string, bool, bool)) { answer("secret-1", true, true) }
	test.Tap(s.connectBtn)
	// the refresh after the cancelled attempt (the channel orders the reads below)
	if _, ok := takeWithin(looked, uiTimeout); !ok {
		t.Fatal("no keychain refresh after the cancelled attempt")
	}
	if s.values["password"].Text != "Saved in keychain" || !s.saved[deviceKey("device.example.com", "admin")] {
		t.Fatalf("cache stayed stale: %q", s.values["password"].Text)
	}
}

// staleSaved sets up a selected favorite whose saved password the device rejects.
func staleSaved(t *testing.T, h *startHarness) {
	t.Helper()
	s := h.s
	s.mgr.Upsert(favorites.Favorite{Host: "device.example.com", Username: "admin"})
	h.keys.Set("device.example.com", "admin", "old-1")
	h.dev.SetStatusErr(fmt.Errorf("%w: 401 Unauthorized", errors.New("wsman.Client post received")))
	h.reload(t)
	test.Tap(s.rows[deviceKey("device.example.com", "admin")])
	if s.values["password"].Text != "Saved in keychain" {
		t.Fatal("precondition")
	}
}

// Connecting without "Save password" after a rejected saved password updates the detail view.
func TestConnectStalePasswordUncheckedUpdatesDetail(t *testing.T) {
	h := newStart(t)
	s := h.s
	staleSaved(t, h)
	s.conn.askPassword = func(_, _ string, _, _ bool, answer func(string, bool, bool)) {
		h.dev.SetStatusErr(nil)
		answer("new-1", false, true)
	}
	test.Tap(s.connectBtn)
	h.waitCfg(t)
	h.waitEnded(t)
	if s.values["password"].Text != "Not saved" || s.saved[deviceKey("device.example.com", "admin")] {
		t.Fatalf("detail not updated: %q", s.values["password"].Text)
	}
}

// cancelAfterDelete cancels the running attempts once the password is removed, like a click
// on Cancel between persist and the end of the attempt.
type cancelAfterDelete struct {
	keychain.Store
	cancel func()
}

func (c cancelAfterDelete) Delete(host, user string) error {
	err := c.Store.Delete(host, user)
	c.cancel()
	return err
}

// An attempt cancelled after the stale password was removed skips onOpened, but the cache
// must not stay on "Saved in keychain".
func TestCancelAfterDeleteRefreshesSavedState(t *testing.T) {
	h := newStart(t)
	s := h.s
	staleSaved(t, h)
	s.conn.keys = cancelAfterDelete{Store: h.keys, cancel: s.conn.cancelAll}
	looked := make(chan struct{}, 4)
	s.lookupPassword = func(host, user string, answer func(bool)) {
		pw, err := h.keys.Get(host, user)
		answer(err == nil && pw != "")
		signal(looked)
	}
	s.conn.askPassword = func(_, _ string, _, _ bool, answer func(string, bool, bool)) {
		h.dev.SetStatusErr(nil)
		answer("new-1", false, true)
	}
	test.Tap(s.connectBtn)
	if _, ok := takeWithin(looked, uiTimeout); !ok {
		t.Fatal("no keychain refresh after the cancelled attempt")
	}
	if s.values["password"].Text != "Not saved" || s.saved[deviceKey("device.example.com", "admin")] {
		t.Fatalf("cache stayed stale: %q", s.values["password"].Text)
	}
}
