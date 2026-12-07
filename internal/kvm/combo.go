package kvm

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
)

// Key names and key combinations as people and agents write them ("Ctrl+Alt+Del", "Win+r"),
// shared by the MCP server (kvm_send_keys) and the app (shortcut bar).

// MaxComboKeys bounds one combination: Ctrl+Alt+Shift+Win and one key is the longest useful one.
const MaxComboKeys = 5

// keyAliases are short names, in lower case; everything else is a W3C KeyboardEvent.code name
// (Key.String) in any case, or a single character on the US layout.
var keyAliases = map[string]Key{
	"ctrl": ControlLeft, "control": ControlLeft, "lctrl": ControlLeft, "rctrl": ControlRight,
	"alt": AltLeft, "lalt": AltLeft, "ralt": AltRight, "altgr": AltRight, "option": AltLeft,
	"shift": ShiftLeft, "lshift": ShiftLeft, "rshift": ShiftRight,
	"win": MetaLeft, "windows": MetaLeft, "meta": MetaLeft, "super": MetaLeft, "cmd": MetaLeft, "command": MetaLeft,
	"esc": Escape, "return": Enter, "del": Delete, "ins": Insert, "bksp": Backspace,
	"up": ArrowUp, "down": ArrowDown, "left": ArrowLeft, "right": ArrowRight,
	"pgup": PageUp, "pgdn": PageDown, "pagedn": PageDown,
	"menu": ContextMenu, "apps": ContextMenu, "prtsc": PrintScreen, "print": PrintScreen,
	"capslock": CapsLock, "numlock": NumLock, "scrolllock": ScrollLock, "break": Pause,
}

// keyByLowerName holds every W3C code name in lower case. Built on first use: keys.go's init
// fills the names of letters, digits and function keys.
var keyByLowerName = sync.OnceValue(func() map[string]Key {
	m := map[string]Key{}
	for k := KeyUnknown + 1; k < keyCount; k++ {
		m[strings.ToLower(keyNames[k])] = k
	}
	return m
})

// ParseKeyName resolves one key of a combination: an alias ("ctrl", "altgr", "esc", "pgdn"), a
// W3C code name in any case ("KeyC", "arrowleft"), or a single character, which names its key on
// the US layout ("a", "7", "-", "[").
func ParseKeyName(name string) (Key, bool) {
	lower := strings.ToLower(name)
	if k, ok := keyAliases[lower]; ok {
		return k, true
	}
	if k, ok := keyByLowerName()[lower]; ok {
		return k, true
	}
	if len(lower) == 1 {
		return KeyForKeysym(uint32(lower[0]))
	}
	return KeyUnknown, false
}

// ComboProblem says what is wrong in a ComboError.
type ComboProblem int

const (
	ComboTooLong     ComboProblem = iota + 1 // more than MaxComboKeys keys
	ComboEmptyKey                            // an empty name between two "+"
	ComboUnknownKey                          // Part names no key
	ComboRepeatedKey                         // Key appears twice
)

// ComboError is a combination that ParseCombo refuses.
type ComboError struct {
	Problem ComboProblem
	Combo   string // the whole combination as written
	Part    string // the offending name (ComboUnknownKey)
	Key     Key    // the repeated key (ComboRepeatedKey)
}

func (e *ComboError) Error() string {
	switch e.Problem {
	case ComboTooLong:
		return fmt.Sprintf("%s has more than %d keys", strconv.Quote(e.Combo), MaxComboKeys)
	case ComboEmptyKey:
		return fmt.Sprintf("%s has an empty key name", strconv.Quote(e.Combo))
	case ComboUnknownKey:
		return fmt.Sprintf("unknown key %s in %s", strconv.Quote(e.Part), strconv.Quote(e.Combo))
	}
	return fmt.Sprintf("%s names the key %s twice", strconv.Quote(e.Combo), e.Key)
}

// ParseCombo splits a combination such as "Ctrl+Alt+Delete" into its keys, pressed in this
// order, with ParseKeyName for each name. The error is a *ComboError.
func ParseCombo(s string) ([]Key, error) { return ParseComboWith(s, ParseKeyName) }

// ParseComboWith is ParseCombo with name resolving each key name (the app resolves characters
// on the layout of the remote computer first).
func ParseComboWith(s string, name func(string) (Key, bool)) ([]Key, error) {
	parts := strings.Split(s, "+")
	if len(parts) > MaxComboKeys {
		return nil, &ComboError{Problem: ComboTooLong, Combo: s}
	}
	keys := make([]Key, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			return nil, &ComboError{Problem: ComboEmptyKey, Combo: s}
		}
		k, ok := name(p)
		if !ok {
			return nil, &ComboError{Problem: ComboUnknownKey, Combo: s, Part: p}
		}
		for _, have := range keys {
			if have == k {
				return nil, &ComboError{Problem: ComboRepeatedKey, Combo: s, Key: k}
			}
		}
		keys = append(keys, k)
	}
	return keys, nil
}

// ComboString writes keys with their W3C code names, joined by "+" ("ControlLeft+AltLeft+F2"):
// the stored form of a combination, which ParseCombo reads back.
func ComboString(keys []Key) string {
	names := make([]string, len(keys))
	for i, k := range keys {
		names[i] = k.String()
	}
	return strings.Join(names, "+")
}
