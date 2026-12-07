package ui

import (
	"github.com/Srv-02/openlamt/internal/kvm"
	"github.com/Srv-02/openlamt/internal/typing"
)

// Geometry of the on-screen keyboard (issue #245, VariantA.dc.html): keys on a grid of units, a
// unit being one key plus the gap to the next. At oskUnit a key is 44 x 38 with 4 px between
// keys, 8 px below the function key row and 4 px between the other rows; the block of Insert,
// Home and the arrows sits half a unit right of the main block, which is 15 units wide. The
// sizes scale with the unit.
const (
	oskUnit        float32 = 48
	oskKeyGap      float32 = 4
	oskKeyHeight   float32 = 38
	oskFnRowGap    float32 = 8
	oskRowGap      float32 = 4
	oskMainWidth   float32 = 15
	oskNavGap      float32 = 0.5
	oskWidthUnits  float32 = oskMainWidth + oskNavGap + 3 // 18.5
	oskKeyRadius   float32 = 6
	oskTextSize    float32 = 14
	oskSmallText   float32 = 12
	oskEnterNotch  float32 = 0.25 // ISO Enter: the lower part starts this many units right of the upper one
	oskFloatUnit   float32 = 44   // the keyboard in its own window
	oskMinUnit     float32 = 30   // the docked keyboard shrinks to this in a narrow window
	oskDockPadTop  float32 = 8
	oskDockPadSide float32 = 16
	oskDockPadBot  float32 = 12
	oskFloatPadTop float32 = 6
	oskFloatPadH   float32 = 12
	oskHeadHeight  float32 = 24
	oskHeadGap     float32 = 4
)

// oskKind is what a key of the on-screen keyboard does.
type oskKind uint8

const (
	oskChar oskKind = iota // prints what the layout has at pos
	oskFunc                // a key without a character: Esc, F1, Enter, arrows
	oskMod                 // Ctrl, Alt, Shift, Win, AltGr: held for the next key or locked
	oskCaps                // Caps Lock
	oskGap                 // free space
)

// oskKeySpec is one key of the grid.
type oskKeySpec struct {
	kind  oskKind
	w     float32      // width in units
	pos   uint32       // oskChar: the unshifted US keysym of the key, typing.KeyISO for the ISO key
	key   kvm.Key      // the key that goes out (oskChar, oskFunc, oskCaps); the modifier's for oskMod
	label string       // oskFunc, oskMod, oskCaps
	state oskStateType // oskMod
	enter bool         // ISO Enter: two rows high, the lower part narrower
	off   bool         // not tested with AMT yet: shown, but greyed and without effect (PrintScreen)
}

// oskRow is one row: the main block and the block right of it.
type oskRow struct {
	gap       float32 // space above the row at oskUnit
	main, nav []oskKeySpec
}

func oskCharKey(pos uint32, w float32) oskKeySpec {
	k, _ := kvm.KeyForKeysym(pos)
	return oskKeySpec{kind: oskChar, w: w, pos: pos, key: k}
}

func oskChars(s string) []oskKeySpec {
	var out []oskKeySpec
	for _, r := range s {
		out = append(out, oskCharKey(uint32(r), 1))
	}
	return out
}

func oskFn(k kvm.Key, w float32, label string) oskKeySpec {
	return oskKeySpec{kind: oskFunc, w: w, key: k, label: label}
}

func oskModKey(s oskStateType, k kvm.Key, w float32, label string) oskKeySpec {
	return oskKeySpec{kind: oskMod, w: w, key: k, label: label, state: s}
}

func oskSpace(w float32) oskKeySpec { return oskKeySpec{kind: oskGap, w: w} }

// oskRows returns the rows of a 105-key ISO keyboard without the numeric keypad (it sends the
// same codes as the digits above the letters), or of a 104-key ANSI one for ansi (English (US),
// Japanese): no ISO key, a wide Shift, the backslash above Enter.
func oskRows(ansi bool) []oskRow {
	fn := func(from, to int) []oskKeySpec {
		var out []oskKeySpec
		for i := from; i <= to; i++ {
			k := kvm.F1 + kvm.Key(i-1)
			out = append(out, oskFn(k, 1, k.String()))
		}
		return out
	}
	row1 := append([]oskKeySpec{oskFn(kvm.Escape, 1, "Esc"), oskSpace(1)}, fn(1, 4)...)
	row1 = append(append(append(append(row1, oskSpace(0.5)), fn(5, 8)...), oskSpace(0.5)), fn(9, 12)...)

	row3 := append([]oskKeySpec{oskFn(kvm.Tab, 1.5, "Tab")}, oskChars("qwertyuiop[]")...)
	row4 := append([]oskKeySpec{{kind: oskCaps, w: 1.75, key: kvm.CapsLock, label: "Caps"}}, oskChars("asdfghjkl;'")...)
	var row5 []oskKeySpec
	if ansi {
		row3 = append(row3, oskCharKey('\\', 1.5))
		row4 = append(row4, oskFn(kvm.Enter, 2.25, "Enter"))
		row5 = []oskKeySpec{oskModKey(oskShift, kvm.ShiftLeft, 2.25, "Shift")}
	} else {
		row3 = append(row3, oskKeySpec{kind: oskFunc, w: 1.5, key: kvm.Enter, label: "Enter", enter: true})
		row4 = append(row4, oskCharKey('\\', 1), oskSpace(1.25))
		row5 = []oskKeySpec{oskModKey(oskShift, kvm.ShiftLeft, 1.25, "Shift"), oskCharKey(typing.KeyISO, 1)}
	}
	row5 = append(append(row5, oskChars("zxcvbnm,./")...), oskModKey(oskShift, kvm.ShiftRight, 2.75, "Shift"))

	return []oskRow{
		{main: row1, nav: []oskKeySpec{{kind: oskFunc, w: 1, key: kvm.PrintScreen, label: "PrtSc", off: true},
			oskFn(kvm.ScrollLock, 1, "ScrLk"), oskFn(kvm.Pause, 1, "Pause")}},
		{gap: oskFnRowGap, main: append(oskChars("`1234567890-="), oskFn(kvm.Backspace, 2, "⟵")),
			nav: []oskKeySpec{oskFn(kvm.Insert, 1, "Ins"), oskFn(kvm.Home, 1, "Home"), oskFn(kvm.PageUp, 1, "PgUp")}},
		{gap: oskRowGap, main: row3, nav: []oskKeySpec{oskFn(kvm.Delete, 1, "Del"), oskFn(kvm.End, 1, "End"), oskFn(kvm.PageDown, 1, "PgDn")}},
		{gap: oskRowGap, main: row4},
		{gap: oskRowGap, main: row5, nav: []oskKeySpec{oskSpace(1), oskFn(kvm.ArrowUp, 1, "↑")}},
		{gap: oskRowGap, main: []oskKeySpec{oskModKey(oskCtrl, kvm.ControlLeft, 1.25, "Ctrl"), oskModKey(oskMeta, kvm.MetaLeft, 1.25, "Win"),
			oskModKey(oskAlt, kvm.AltLeft, 1.25, "Alt"), oskFn(kvm.Space, 6.25, "Space"), oskModKey(oskAltGr, kvm.AltRight, 1.25, "AltGr"),
			oskModKey(oskMeta, kvm.MetaRight, 1.25, "Win"), oskFn(kvm.ContextMenu, 1.25, "Menu"), oskModKey(oskCtrl, kvm.ControlRight, 1.25, "Ctrl")},
			nav: []oskKeySpec{oskFn(kvm.ArrowLeft, 1, "←"), oskFn(kvm.ArrowDown, 1, "↓"), oskFn(kvm.ArrowRight, 1, "→")}},
	}
}

// oskAnsi reports whether layout l has the ANSI shape (no ISO key).
func oskAnsi(l typing.Layout) bool { return l == typing.LayoutUS || l == typing.LayoutJP }

// oskPlaced is a key of the grid at its place, in units: x from the left, row from the top.
type oskPlaced struct {
	spec oskKeySpec
	x    float32
	row  int
}

// oskPlace lays the rows out: every key at its x in units, gaps dropped. The ISO Enter comes
// first, so the key below its upper part wins where both overlap.
func oskPlace(rows []oskRow) []oskPlaced {
	var out, first []oskPlaced
	for r, row := range rows {
		x := float32(0)
		for _, k := range row.main {
			if k.kind != oskGap {
				p := oskPlaced{spec: k, x: x, row: r}
				if k.enter {
					first = append(first, p)
				} else {
					out = append(out, p)
				}
			}
			x += k.w
		}
		x = oskMainWidth + oskNavGap
		for _, k := range row.nav {
			if k.kind != oskGap {
				out = append(out, oskPlaced{spec: k, x: x, row: r})
			}
			x += k.w
		}
	}
	return append(first, out...)
}

// oskGridHeight is the height of the rows at unit u.
func oskGridHeight(rows []oskRow, u float32) float32 {
	s := u / oskUnit
	h := float32(0)
	for _, r := range rows {
		h += (r.gap + oskKeyHeight) * s
	}
	return h
}
