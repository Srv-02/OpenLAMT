package configfile

import (
	"strings"
	"testing"

	"github.com/Srv-02/openlamt/internal/favorites"
)

// The consent to legacy encryption travels only with the pin it counts with.
func TestLegacyEncryptionGoesWithThePin(t *testing.T) {
	m, keys := seeded(t)
	if err := m.SetLegacyEncryption("lab.example.com", "admin", true); err != nil {
		t.Fatal(err)
	}
	list, _ := m.List()
	for _, o := range []Options{{Favorites: true, Fingerprints: true}, {Favorites: true}} {
		f, err := Build(list, keys, o)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := Encode(f)
		if got := strings.Contains(string(b), `"legacy_encryption": true`); got != o.Fingerprints {
			t.Errorf("pins %v: consent exported %v:\n%s", o.Fingerprints, got, b)
		}
	}

	file := File{Format: Format, Version: Version, Favorites: []Favorite{
		{Favorite: favorites.Favorite{Name: "Old", Host: "old.example.com", Username: "admin", UseTLS: true, LegacyEncryption: true}, Fingerprint: pinB},
		{Favorite: favorites.Favorite{Name: "No pin", Host: "nopin.example.com", Username: "admin", UseTLS: true, LegacyEncryption: true}},
		{Favorite: favorites.Favorite{Name: "Other pin", Host: "lab.example.com", Username: "root", UseTLS: true, LegacyEncryption: true}, Fingerprint: pinB},
	}}
	keys.SetFingerprint("lab.example.com", "root", pinA) // left over: the imported pin is dropped
	_, _, conflicts, err := Import(m, file)
	if err != nil || len(conflicts) != 1 {
		t.Fatalf("%v %+v", err, conflicts)
	}
	want := map[string]bool{"Old": true, "No pin": false, "Other pin": false}
	list, _ = m.List()
	for _, f := range list {
		if w, ok := want[f.Name]; ok && f.LegacyEncryption != w {
			t.Errorf("%s: consent %v, want %v", f.Name, f.LegacyEncryption, w)
		}
	}
}
