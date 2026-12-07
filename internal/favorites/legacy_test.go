package favorites

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// seededLegacy is seeded with the consent to legacy encryption stored.
func seededLegacy(t *testing.T) (*Manager, func() Favorite) {
	t.Helper()
	m, _ := seeded(t)
	if err := m.SetLegacyEncryption(fav.Host, fav.Username, true); err != nil {
		t.Fatal(err)
	}
	get := func() Favorite {
		t.Helper()
		list, err := m.List()
		if err != nil || len(list) != 1 {
			t.Fatalf("%+v %v", list, err)
		}
		return list[0]
	}
	if !get().LegacyEncryption {
		t.Fatal("consent not stored")
	}
	return m, get
}

func TestLegacyEncryptionStored(t *testing.T) {
	m, get := seededLegacy(t)
	b, err := os.ReadFile(m.store.path)
	if err != nil || !strings.Contains(string(b), `"legacy_encryption": true`) {
		t.Fatalf("file %s %v", b, err)
	}
	if err := m.SetLegacyEncryption(fav.Host, fav.Username, false); err != nil || get().LegacyEncryption {
		t.Fatalf("%v", err)
	}
	if err := m.SetLegacyEncryption("other.example.com", "admin", true); err != ErrNotFound {
		t.Fatalf("unknown favorite: %v", err)
	}
	// Files written before the field existed load without the consent.
	path := filepath.Join(t.TempDir(), "favorites.json")
	if err := os.WriteFile(path, []byte(`[{"name":"A","host":"device.example.com","username":"admin","use_tls":true}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if list, err := NewStore(path).Load(); err != nil || list[0].LegacyEncryption {
		t.Fatalf("%+v %v", list, err)
	}
}

func TestLegacyEncryptionSurvivesUpsertAndPlainEdit(t *testing.T) {
	m, get := seededLegacy(t)
	if err := m.Upsert(Favorite{Name: "Lager", Host: fav.Host, Username: fav.Username, UseTLS: true}); err != nil || !get().LegacyEncryption {
		t.Fatalf("Upsert dropped the consent: %v", err)
	}
	f := get()
	f.Name = "Neu"
	if err := m.Edit(fav.Host, fav.Username, f, false); err != nil || !get().LegacyEncryption {
		t.Fatalf("Edit of the name dropped the consent: %v", err)
	}
}

func TestLegacyEncryptionGoesWithThePin(t *testing.T) {
	cases := map[string]func(m *Manager, f Favorite) error{
		"reset fingerprint": func(m *Manager, f Favorite) error { return m.Edit(fav.Host, fav.Username, f, true) },
		"edit host": func(m *Manager, f Favorite) error {
			f.Host = "other.example.com"
			return m.Edit(fav.Host, fav.Username, f, false)
		},
		"edit user": func(m *Manager, f Favorite) error {
			f.Username = "root"
			return m.Edit(fav.Host, fav.Username, f, false)
		},
		"update host": func(m *Manager, _ Favorite) error {
			_, err := m.Update(fav.Host, fav.Username, func(f *Favorite) { f.Host = "other.example.com" })
			return err
		},
	}
	for name, change := range cases {
		m, get := seededLegacy(t)
		if err := change(m, get()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if get().LegacyEncryption {
			t.Errorf("%s kept the consent", name)
		}
	}
	m, get := seededLegacy(t)
	if _, err := m.Update(fav.Host, fav.Username, func(f *Favorite) { f.Name = "Neu" }); err != nil || !get().LegacyEncryption {
		t.Fatalf("update of the name dropped the consent: %v", err)
	}
	if err := m.ChangeFingerprint(fav.Host, fav.Username, fp, strings.Repeat("cd", 32)); err != nil || !get().LegacyEncryption {
		t.Fatalf("a certificate change the device accepted dropped the consent: %v", err)
	}
	if err := m.ChangeLogin(fav.Host, fav.Username, "root", "secret-2"); err != nil || !get().LegacyEncryption {
		t.Fatalf("a login change dropped the consent: %v", err)
	}
}
