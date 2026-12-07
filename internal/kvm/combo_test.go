package kvm

import (
	"errors"
	"reflect"
	"testing"
)

// TestParseCombo: W3C code names, aliases, single characters, any case, spaces around "+".
func TestParseCombo(t *testing.T) {
	for in, want := range map[string][]Key{
		"Ctrl+Alt+Delete":   {ControlLeft, AltLeft, Delete},
		"ctrl + alt + del":  {ControlLeft, AltLeft, Delete},
		"ControlLeft+KeyC":  {ControlLeft, KeyC},
		"Alt+F4":            {AltLeft, F4},
		"Shift+Tab":         {ShiftLeft, Tab},
		"Win+r":             {MetaLeft, KeyR},
		"AltGr+q":           {AltRight, KeyQ},
		"Enter":             {Enter},
		"return":            {Enter},
		"Esc":               {Escape},
		"PgDn":              {PageDown},
		"up":                {ArrowUp},
		"ArrowLeft":         {ArrowLeft},
		"7":                 {Digit7},
		"Numpad7":           {Numpad7},
		"-":                 {Minus},
		"Space":             {Space},
		"F12":               {F12},
		"Menu":              {ContextMenu},
		"PrintScreen":       {PrintScreen},
		"IntlBackslash":     {IntlBackslash},
		"Ctrl+Shift+Escape": {ControlLeft, ShiftLeft, Escape},
	} {
		got, err := ParseCombo(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %v %v, want %v", in, got, err, want)
		}
	}
	for in, want := range map[string]ComboProblem{"": ComboEmptyKey, "Ctrl+": ComboEmptyKey, "Bogus": ComboUnknownKey,
		"Ctrl+Ctrl": ComboRepeatedKey, "A+B+C+D+E+F+G": ComboTooLong, "ä": ComboUnknownKey, "Ctrl++": ComboEmptyKey} {
		_, err := ParseCombo(in)
		var ce *ComboError
		if !errors.As(err, &ce) || ce.Problem != want || ce.Combo != in {
			t.Errorf("%q: %v, want problem %d", in, err, want)
		}
	}
}

// TestComboStringRoundTrip: the stored form names every key with its W3C code and reads back.
func TestComboStringRoundTrip(t *testing.T) {
	keys := []Key{ControlLeft, AltRight, IntlBackslash}
	s := ComboString(keys)
	if s != "ControlLeft+AltRight+IntlBackslash" {
		t.Fatalf("ComboString = %q", s)
	}
	if got, err := ParseCombo(s); err != nil || !reflect.DeepEqual(got, keys) {
		t.Fatalf("ParseCombo(%q) = %v %v", s, got, err)
	}
}

// TestParseComboWith: the resolver decides every name, so the app can read characters on the
// layout of the remote computer.
func TestParseComboWith(t *testing.T) {
	german := func(name string) (Key, bool) {
		if name == "z" || name == "Z" {
			return KeyY, true
		}
		return ParseKeyName(name)
	}
	if got, err := ParseComboWith("Ctrl+Z", german); err != nil || !reflect.DeepEqual(got, []Key{ControlLeft, KeyY}) {
		t.Fatalf("got %v %v", got, err)
	}
}
