package ui

import (
	"image/color"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/lang"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"github.com/Srv-02/openlamt/internal/kvm"
	"github.com/Srv-02/openlamt/internal/typing"
	"github.com/Srv-02/openlamt/internal/ui/icons"
	"github.com/Srv-02/openlamt/internal/ui/style"
)

// oskKeyboard is the on-screen keyboard of a device window (issue #245): the state of its
// modifiers (oskModel, ported from inputview), the legends of the layout chosen in the Keyboard
// menu and the panels that show it, docked below the picture and in a window of its own. Keys go
// out by their physical position, like live typing; the legends only name what the remote
// computer makes of them. Fyne thread only.
type oskKeyboard struct {
	model   oskModel
	layout  typing.Layout
	legends map[uint32][4]typing.Legend
	rows    []oskRow
	placed  []oskPlaced
	active  bool // a KVM session runs: keys go out
	macHost bool // the Win key's tooltip names the Cmd key

	// send presses keys in this order and releases them in reverse.
	send func(keys []kvm.Key)
	// compose, when set, takes the keys instead of send (the shortcut bar's Add field is open).
	compose func(keys []kvm.Key)
	// combo is told about keys that went out with Ctrl, Alt or Win (the bar suggests them).
	combo func(keys []kvm.Key)
	// changed runs after the layout changed (the bar names keys by their legends).
	changed func()
	// after runs after every click on a key: a click takes the focus, this gives it back.
	after func()

	panels []*oskPanel
	now    func() time.Time // the clock of double clicks; tests replace it
	// modKey is the key of each modifier state that goes out: the left or right key clicked last.
	modKey map[oskStateType]kvm.Key
}

func newOSKKeyboard(l typing.Layout) *oskKeyboard {
	kb := &oskKeyboard{now: time.Now, modKey: map[oskStateType]kvm.Key{}}
	kb.setLayout(l)
	return kb
}

// setLayout shows the legends of l; the grid changes between the ISO and the ANSI shape.
func (kb *oskKeyboard) setLayout(l typing.Layout) {
	if l == kb.layout && kb.legends != nil {
		return
	}
	kb.layout = l
	kb.legends = typing.Legends(l)
	kb.rows = oskRows(oskAnsi(l))
	kb.placed = oskPlace(kb.rows)
	for _, p := range kb.panels {
		p.rebuild()
	}
	if kb.changed != nil {
		kb.changed()
	}
}

// setActive enables the keys while a KVM session runs; held and locked modifiers end with it.
func (kb *oskKeyboard) setActive(on bool) {
	if kb.active == on {
		return
	}
	kb.active = on
	if !on { // held and locked modifiers end; Caps Lock stays on, as on the remote computer
		caps := kb.model.sm.hasState(oskCapsLock)
		kb.model.sm.reset()
		if caps {
			kb.model.changeState(oskCapsLock, true, true, true)
		}
	}
	kb.refresh()
}

// usable reports whether a key does something now: it goes out or into the Add field.
func (kb *oskKeyboard) usable() bool { return kb.active || kb.compose != nil }

func (kb *oskKeyboard) refresh() {
	for _, p := range kb.panels {
		p.refreshKeys()
	}
}

// hideTips hides the tooltip of every panel.
func (kb *oskKeyboard) hideTips() {
	for _, p := range kb.panels {
		p.tip.hide()
	}
}

// done refreshes the keys after a click and hands the focus back.
func (kb *oskKeyboard) done() {
	kb.refresh()
	kb.handBack()
}

// handBack gives the focus back after a click on the keyboard.
func (kb *oskKeyboard) handBack() {
	if kb.after != nil {
		kb.after()
	}
}

// modifierKeys are the keys of the modifier states in s, in the order they go down: the key
// clicked for the state (right Ctrl, right Win, right Shift), else the left one.
func (kb *oskKeyboard) modifierKeys(s oskStateType) []kvm.Key {
	var keys []kvm.Key
	for _, m := range []struct {
		s oskStateType
		k kvm.Key
	}{{oskCtrl, kvm.ControlLeft}, {oskAlt, kvm.AltLeft}, {oskAltGr, kvm.AltRight}, {oskShift, kvm.ShiftLeft}, {oskMeta, kvm.MetaLeft}} {
		if s&m.s != 0 {
			k := m.k
			if c, ok := kb.modKey[m.s]; ok {
				k = c
			}
			keys = append(keys, k)
		}
	}
	return keys
}

// press is a click on a character or function key (inputview: POINTER_UP of a character key).
func (kb *oskKeyboard) press(spec oskKeySpec) {
	if !kb.usable() || spec.off {
		kb.handBack() // the click took the focus all the same
		return
	}
	s := kb.model.characterKey()
	keys := append(kb.modifierKeys(s), spec.key)
	switch {
	case kb.compose != nil:
		kb.compose(keys)
	case kb.send != nil:
		kb.send(keys)
	}
	if s&(oskCtrl|oskAlt|oskMeta) != 0 && kb.compose == nil && kb.combo != nil {
		kb.combo(keys)
	}
	kb.done()
}

// modifierDown, modifierUp and modifierDouble are the pointer events of a modifier key k.
// Caps Lock does nothing while the Add field takes the keys: it would not reach the remote
// computer, and the legends would show the wrong case afterwards.
func (kb *oskKeyboard) modifierDown(s oskStateType, k kvm.Key) {
	if kb.usable() && !(s == oskCapsLock && kb.compose != nil) {
		kb.modKey[s] = k
		kb.model.modifierDown(s)
		kb.done()
	}
}

func (kb *oskKeyboard) modifierUp(s oskStateType) {
	if !kb.usable() || s == oskCapsLock && kb.compose != nil {
		return
	}
	chording := kb.model.sm.isChording(s)
	kb.model.modifierUp(s)
	// Caps Lock goes to the remote computer like a key (inputview sends a key to the system).
	if s == oskCapsLock && !chording && kb.compose == nil && kb.send != nil {
		kb.send([]kvm.Key{kvm.CapsLock})
	}
	kb.done()
}

func (kb *oskKeyboard) modifierDouble(s oskStateType) {
	if kb.usable() {
		kb.model.modifierDoubleClick(s)
		kb.done()
	}
}

// keyLabel is the legend of a character key in the current state.
func (kb *oskKeyboard) keyLabel(spec oskKeySpec) typing.Legend {
	return oskLegend(kb.legends[spec.pos], kb.model.sm.state)
}

// modifierNames name the modifiers in combinations, as on the keys.
var modifierNames = map[kvm.Key]string{
	kvm.ControlLeft: "Ctrl", kvm.ControlRight: "Ctrl", kvm.AltLeft: "Alt", kvm.AltRight: "AltGr",
	kvm.ShiftLeft: "Shift", kvm.ShiftRight: "Shift", kvm.MetaLeft: "Win", kvm.MetaRight: "Win",
}

// keyNames are short names of keys without a character, all of them names kvm.ParseKeyName reads.
var keyShortNames = map[kvm.Key]string{
	kvm.Escape: "Esc", kvm.Insert: "Ins", kvm.Delete: "Del", kvm.PageUp: "PgUp", kvm.PageDown: "PgDn",
	kvm.ArrowUp: "Up", kvm.ArrowDown: "Down", kvm.ArrowLeft: "Left", kvm.ArrowRight: "Right",
	kvm.ContextMenu: "Menu", kvm.PrintScreen: "PrtSc",
}

// keyName names k in a combination: the modifier, the short name, or for a key that prints a
// character the legend of its base level on the current layout (a letter in upper case). Keys
// without such a legend keep their W3C name; so does a key whose legend is "+", which would read
// as a separator.
func (kb *oskKeyboard) keyName(k kvm.Key) string {
	if n, ok := modifierNames[k]; ok {
		return n
	}
	if n, ok := keyShortNames[k]; ok {
		return n
	}
	if sym, ok := kvm.Keysym(k, false); ok && k != kvm.Space && !strings.HasPrefix(k.String(), "Numpad") {
		if l := kb.legends[sym][0]; l.Char != 0 && l.Char != '+' && !unicode.IsSpace(l.Char) {
			return string(unicode.ToUpper(l.Char))
		}
	}
	return k.String()
}

// comboText writes keys the way the shortcut bar shows them: "Ctrl+Alt+F2".
func (kb *oskKeyboard) comboText(keys []kvm.Key) string {
	names := make([]string, len(keys))
	for i, k := range keys {
		names[i] = kb.keyName(k)
	}
	return strings.Join(names, "+")
}

// parseKeyName reads one key name of the Add field: a single character is the key that prints it
// on the current layout (base level, any case), everything else a name of kvm.ParseKeyName.
func (kb *oskKeyboard) parseKeyName(name string) (kvm.Key, bool) {
	if utf8.RuneCountInString(name) == 1 {
		r := unicode.ToLower([]rune(name)[0])
		for pos, lv := range kb.legends {
			if lv[0].Char != 0 && unicode.ToLower(lv[0].Char) == r {
				if k, ok := kvm.KeyForKeysym(pos); ok {
					return k, true
				}
			}
		}
	}
	return kvm.ParseKeyName(name)
}

// tooltip is the hint of a key; empty for none.
func (kb *oskKeyboard) tooltip(spec oskKeySpec) string {
	switch {
	case spec.off:
		return lang.L("Not tested with Intel AMT yet.")
	case spec.kind == oskMod && spec.state == oskMeta && kb.macHost:
		return lang.L("Click: for the next key. Double-click: keep pressed until clicked again.") + " (= ⌘ Cmd)"
	case spec.kind == oskMod:
		return lang.L("Click: for the next key. Double-click: keep pressed until clicked again.")
	case spec.kind == oskChar && kb.keyLabel(spec).Dead:
		return lang.L("Accent: type the letter next.")
	}
	return ""
}

// oskLook is how a key is drawn.
type oskLook int

const (
	oskLookNormal  oskLook = iota
	oskLookLatched         // a modifier for the next key: accent tint
	oskLookLocked          // a locked modifier or Caps Lock: accent
)

// oskKey is one key of a board.
type oskKey struct {
	widget.BaseWidget
	kb      *oskKeyboard
	b       *oskBoard
	spec    oskKeySpec
	ptr     oskPointer
	hovered bool
	held    bool // a modifier pressed, not yet released
}

var (
	_ fyne.Tappable     = (*oskKey)(nil)
	_ desktop.Mouseable = (*oskKey)(nil)
	_ desktop.Hoverable = (*oskKey)(nil)
)

func newOSKKey(b *oskBoard, spec oskKeySpec) *oskKey {
	k := &oskKey{kb: b.kb, b: b, spec: spec}
	k.ExtendBaseWidget(k)
	return k
}

func (k *oskKey) modifier() bool { return k.spec.kind == oskMod || k.spec.kind == oskCaps }

func (k *oskKey) state() oskStateType {
	if k.spec.kind == oskCaps {
		return oskCapsLock
	}
	return k.spec.state
}

// enabled reports whether the key reacts.
func (k *oskKey) enabled() bool { return k.kb.usable() && !k.spec.off }

// Tapped is the last event of a click. The glfw driver takes the focus from the KVM view at the
// press and at the release of a click on anything that is not focusable (window.go,
// processMouseClicked), after MouseDown and MouseUp handed it back, so a modifier hands it back
// here once more.
func (k *oskKey) Tapped(*fyne.PointEvent) {
	if !k.modifier() {
		k.kb.press(k.spec)
		return
	}
	k.kb.handBack()
}

// MouseDown and MouseUp drive the modifiers (pointeractionbundle.js): a second press within
// oskDoubleClick is a double click, and its release ends it without a POINTER_UP. Caps Lock
// toggles on every click.
func (k *oskKey) MouseDown(*desktop.MouseEvent) {
	k.b.panel.tip.hide()
	if !k.modifier() || !k.enabled() {
		return
	}
	k.held = true
	if k.spec.kind == oskMod && k.ptr.down(k.kb.now()) {
		k.kb.modifierDouble(k.state())
		return
	}
	k.kb.modifierDown(k.state(), k.spec.key)
}

func (k *oskKey) MouseUp(*desktop.MouseEvent) { k.release() }

func (k *oskKey) release() {
	if !k.held {
		return
	}
	k.held = false
	if k.ptr.up() {
		return // DOUBLE_CLICK_END: nothing for a modifier
	}
	k.kb.modifierUp(k.state())
}

func (k *oskKey) MouseIn(*desktop.MouseEvent) {
	k.hovered = true
	k.Refresh()
	if t := k.kb.tooltip(k.spec); t != "" {
		k.b.panel.tip.show(k, t)
	}
}

func (k *oskKey) MouseMoved(*desktop.MouseEvent) {}

// MouseOut ends a held modifier like a release (inputview: POINTER_OUT).
func (k *oskKey) MouseOut() {
	k.hovered = false
	k.b.panel.tip.hide()
	k.release()
	k.Refresh()
}

func (k *oskKey) Cursor() desktop.Cursor { return desktop.PointerCursor }

// label and look of the key in the current state.
func (k *oskKey) face() (text string, look oskLook, empty, small bool) {
	sp := k.spec
	switch sp.kind {
	case oskChar:
		l := k.kb.keyLabel(sp)
		return string(l.Char), oskLookNormal, l.Char == 0, false
	case oskMod, oskCaps:
		switch {
		case k.kb.model.locked(k.state()):
			look = oskLookLocked
		case k.kb.model.latched(k.state()):
			look = oskLookLatched
		}
		return sp.label, look, false, false
	}
	return sp.label, oskLookNormal, false, utf8.RuneCountInString(sp.label) > 3 && sp.w <= 1
}

func (k *oskKey) CreateRenderer() fyne.WidgetRenderer {
	r := &oskKeyRenderer{k: k, text: canvas.NewText("", nil)}
	n := 1
	if k.spec.enter {
		n = 4 // upper part, lower part, two patches over the inner borders
	}
	for i := 0; i < n; i++ {
		r.rects = append(r.rects, &canvas.Rectangle{})
	}
	r.Refresh()
	return r
}

type oskKeyRenderer struct {
	k     *oskKey
	rects []*canvas.Rectangle
	text  *canvas.Text
}

// scale is the size of the key's unit relative to oskUnit.
func (r *oskKeyRenderer) scale() float32 { return r.k.b.unit / oskUnit }

func (r *oskKeyRenderer) Layout(size fyne.Size) {
	s := r.scale()
	radius := oskKeyRadius * s
	for _, rc := range r.rects {
		rc.CornerRadius = radius
	}
	top := oskKeyHeight * s
	if r.k.spec.enter {
		// ISO Enter: an upper part over the whole width and a lower part over both rows; two
		// patches without border hide the lines where they meet.
		notch := oskEnterNotch * oskUnit * s
		for _, rc := range r.rects {
			rc.CornerRadius = 0
		}
		up, low := r.rects[0], r.rects[1] // the corners where the two meet stay square
		up.TopLeftCornerRadius, up.TopRightCornerRadius, up.BottomLeftCornerRadius = radius, radius, radius
		low.TopRightCornerRadius, low.BottomLeftCornerRadius, low.BottomRightCornerRadius = radius, radius, radius
		r.rects[0].Move(fyne.NewPos(0, 0))
		r.rects[0].Resize(fyne.NewSize(size.Width, top))
		r.rects[1].Move(fyne.NewPos(notch, 0))
		r.rects[1].Resize(fyne.NewSize(size.Width-notch, size.Height))
		r.rects[2].Move(fyne.NewPos(notch-1, 1.5))
		r.rects[2].Resize(fyne.NewSize(size.Width-notch-0.5, top-3))
		r.rects[3].Move(fyne.NewPos(notch+1.5, top-2))
		r.rects[3].Resize(fyne.NewSize(size.Width-notch-3, 4))
	} else {
		r.rects[0].Move(fyne.NewPos(0, 0))
		r.rects[0].Resize(size)
		top = size.Height
	}
	ts := r.text.MinSize()
	r.text.Move(fyne.NewPos((size.Width-ts.Width)/2, (top-ts.Height)/2))
	r.text.Resize(ts)
}

func (r *oskKeyRenderer) MinSize() fyne.Size { return fyne.Size{} }

func (r *oskKeyRenderer) Refresh() {
	k := r.k
	label, look, empty, small := k.face()
	s := r.scale()
	fill, stroke, fg := style.Color(style.ColorNameKeyCap), style.Color(style.ColorNameKeyBorder), style.Color(theme.ColorNameForeground)
	bold := false
	switch {
	case look == oskLookLocked:
		fill, stroke, fg, bold = style.Color(theme.ColorNamePrimary), style.Color(theme.ColorNamePrimary), style.Color(style.ColorNameWhite), true
	case look == oskLookLatched:
		fill, stroke, fg, bold = style.Color(style.ColorNameAccentTint), style.Color(style.ColorNameAccentText), style.Color(style.ColorNameAccentText), true
	case k.hovered && k.enabled():
		fill, stroke = style.Color(style.ColorNameKeyHover), style.Color(theme.ColorNamePrimary)
	}
	if empty && look == oskLookNormal && !k.hovered {
		fill = color.Transparent
	}
	if !k.enabled() {
		bg := style.Color(style.ColorNameToolbar)
		fill, stroke, fg = dim(fill, bg), dim(stroke, bg), dim(fg, bg)
	}
	for i, rc := range r.rects {
		rc.FillColor = fill
		if i < 2 {
			rc.StrokeColor, rc.StrokeWidth = stroke, 1
		}
		rc.Refresh()
	}
	r.text.Text = label
	r.text.Color = fg
	r.text.TextSize = oskTextSize * s
	if small {
		r.text.TextSize = oskSmallText * s
	}
	r.text.TextStyle = fyne.TextStyle{Bold: bold}
	r.text.Refresh()
	r.Layout(k.Size())
}

// dim is c at the disabled opacity of the design (.38) over bg; transparent stays transparent.
func dim(c, bg color.Color) color.Color {
	if _, _, _, a := c.RGBA(); a == 0 {
		return c
	}
	return style.Over(c, 0.38, bg)
}

func (r *oskKeyRenderer) Objects() []fyne.CanvasObject {
	objs := make([]fyne.CanvasObject, 0, len(r.rects)+1)
	for _, rc := range r.rects {
		objs = append(objs, rc)
	}
	return append(objs, r.text)
}

func (r *oskKeyRenderer) Destroy() {}

// oskBoard places the keys of the grid at its unit.
type oskBoard struct {
	widget.BaseWidget
	kb    *oskKeyboard
	panel *oskPanel
	unit  float32
	keys  []*oskKey
}

func newOSKBoard(kb *oskKeyboard, unit float32) *oskBoard {
	b := &oskBoard{kb: kb, unit: unit}
	b.ExtendBaseWidget(b)
	b.rebuild()
	return b
}

// rebuild creates the keys of the current grid.
func (b *oskBoard) rebuild() {
	b.keys = b.keys[:0]
	for _, p := range b.kb.placed {
		b.keys = append(b.keys, newOSKKey(b, p.spec))
	}
	b.Refresh()
}

// size is the board at unit u: the grid without the gap after the last key.
func oskBoardSize(rows []oskRow, u float32) fyne.Size {
	return fyne.NewSize(oskWidthUnits*u-oskKeyGap*u/oskUnit, oskGridHeight(rows, u))
}

func (b *oskBoard) CreateRenderer() fyne.WidgetRenderer { return &oskBoardRenderer{b: b} }

type oskBoardRenderer struct{ b *oskBoard }

func (r *oskBoardRenderer) Layout(fyne.Size) {
	b := r.b
	u := b.unit
	s := u / oskUnit
	gap, h := oskKeyGap*s, oskKeyHeight*s
	ys := make([]float32, len(b.kb.rows)+1)
	y := float32(0)
	for i, row := range b.kb.rows {
		y += row.gap * s
		ys[i] = y
		y += h
	}
	ys[len(b.kb.rows)] = y + oskRowGap*s
	for i, k := range b.keys {
		p := b.kb.placed[i]
		height := h
		if p.spec.enter {
			height = ys[p.row+1] + h - ys[p.row]
		}
		k.Move(fyne.NewPos(p.x*u, ys[p.row]))
		k.Resize(fyne.NewSize(p.spec.w*u-gap, height))
	}
}

func (r *oskBoardRenderer) MinSize() fyne.Size { return oskBoardSize(r.b.kb.rows, r.b.unit) }

func (r *oskBoardRenderer) Refresh() {
	for _, k := range r.b.keys {
		k.Refresh()
	}
	r.Layout(r.b.Size())
}

func (r *oskBoardRenderer) Objects() []fyne.CanvasObject {
	objs := make([]fyne.CanvasObject, len(r.b.keys))
	for i, k := range r.b.keys {
		objs[i] = k
	}
	return objs
}

func (r *oskBoardRenderer) Destroy() {}

// oskPanel is the keyboard with its head: docked below the picture (head "On-Screen Keyboard ·
// layout" with Undock and Hide on the toolbar background, a line above) or in its own window
// (head with the layout and Dock). The docked keys shrink with a narrow window.
type oskPanel struct {
	widget.BaseWidget
	kb       *oskKeyboard
	tip      *tipper
	floating bool
	board    *oskBoard
	title    *canvas.Text
	buttons  []*managerButton
}

func newOSKPanel(kb *oskKeyboard, tip *tipper, floating bool, buttons ...*managerButton) *oskPanel {
	p := &oskPanel{kb: kb, tip: tip, floating: floating, buttons: buttons}
	tip.host = p
	unit := oskUnit
	if floating {
		unit = oskFloatUnit
	}
	p.board = newOSKBoard(kb, unit)
	p.board.panel = p
	p.title = designText("", 12, style.ColorNameTextSecondary, false)
	p.setTitle()
	p.ExtendBaseWidget(p)
	kb.panels = append(kb.panels, p)
	return p
}

// Tapped is a click between the keys: the glfw driver took the focus from the KVM view (see
// oskKey.Tapped), the panel hands it back.
func (p *oskPanel) Tapped(*fyne.PointEvent) { p.kb.handBack() }

// remove takes the panel out of its keyboard (its window closed).
func (p *oskPanel) remove() {
	for i, q := range p.kb.panels {
		if q == p {
			p.kb.panels = append(p.kb.panels[:i], p.kb.panels[i+1:]...)
			return
		}
	}
}

func (p *oskPanel) setTitle() {
	name := layoutLabel(p.kb.layout)
	if p.floating {
		p.title.Text = name
	} else {
		p.title.Text = lang.L("On-Screen Keyboard") + " · " + name
	}
	p.title.Refresh()
}

func (p *oskPanel) rebuild() {
	p.setTitle()
	p.board.rebuild()
	p.Refresh()
}

func (p *oskPanel) refreshKeys() {
	for _, k := range p.board.keys {
		k.Refresh()
	}
}

func (p *oskPanel) pads() (top, side, bottom float32) {
	if p.floating {
		return oskFloatPadTop, oskFloatPadH, oskFloatPadH
	}
	return oskDockPadTop, oskDockPadSide, oskDockPadBot
}

// unitFor is the unit of the keys at panel width w: fixed in the window, shrinking down to
// oskMinUnit below the picture.
func (p *oskPanel) unitFor(w float32) float32 {
	if p.floating {
		return oskFloatUnit
	}
	_, side, _ := p.pads()
	return max(oskMinUnit, min(oskUnit, (w-2*side)/oskWidthUnits))
}

// heightFor is the height of the panel at width w.
func (p *oskPanel) heightFor(w float32) float32 {
	top, _, bottom := p.pads()
	return top + oskHeadHeight + oskHeadGap + oskGridHeight(p.kb.rows, p.unitFor(w)) + bottom
}

func (p *oskPanel) CreateRenderer() fyne.WidgetRenderer {
	r := &oskPanelRenderer{p: p}
	if !p.floating {
		r.bg = style.BindRect(canvas.NewRectangle(nil), style.ColorNameToolbar, "")
		r.line = style.BindRect(canvas.NewRectangle(nil), style.ColorNameGroupDivider, "")
	}
	return r
}

type oskPanelRenderer struct {
	p        *oskPanel
	bg, line *canvas.Rectangle
}

func (r *oskPanelRenderer) Layout(size fyne.Size) {
	p := r.p
	if r.bg != nil {
		r.bg.Resize(size)
		r.line.Resize(fyne.NewSize(size.Width, 1))
	}
	top, _, _ := p.pads()
	u := p.unitFor(size.Width)
	if p.board.unit != u {
		p.board.unit = u
		p.board.Refresh() // text sizes follow the unit
	}
	bs := oskBoardSize(p.kb.rows, u)
	x := (size.Width - bs.Width) / 2
	ts := p.title.MinSize()
	p.title.Move(fyne.NewPos(x, top+(oskHeadHeight-ts.Height)/2))
	p.title.Resize(ts)
	right := x + bs.Width
	for i := len(p.buttons) - 1; i >= 0; i-- {
		b := p.buttons[i]
		bsz := b.MinSize()
		right -= bsz.Width
		b.Move(fyne.NewPos(right, top+(oskHeadHeight-bsz.Height)/2))
		b.Resize(bsz)
	}
	p.board.Move(fyne.NewPos(x, top+oskHeadHeight+oskHeadGap))
	p.board.Resize(bs)
}

func (r *oskPanelRenderer) MinSize() fyne.Size {
	p := r.p
	_, side, _ := p.pads()
	u := oskMinUnit
	if p.floating {
		u = oskFloatUnit
	}
	w := oskBoardSize(p.kb.rows, u).Width + 2*side
	return fyne.NewSize(w, p.heightFor(w))
}

func (r *oskPanelRenderer) Refresh() {
	r.p.setTitle()
	for _, b := range r.p.buttons {
		b.Refresh()
	}
	r.Layout(r.p.Size())
}

func (r *oskPanelRenderer) Objects() []fyne.CanvasObject {
	var objs []fyne.CanvasObject
	if r.bg != nil {
		objs = append(objs, r.bg, r.line)
	}
	objs = append(objs, r.p.title)
	for _, b := range r.p.buttons {
		objs = append(objs, b)
	}
	return append(objs, r.p.board, r.p.tip.box)
}

func (r *oskPanelRenderer) Destroy() {}

// newOSKIconButton is a 26 x 24 symbol button of the keyboard's head, with a tooltip; hint is
// read when the pointer enters, so a locked button can say why. A click on the locked button
// calls back (the glfw driver took the focus from the KVM view); nil = nothing.
func newOSKIconButton(tip *tipper, icon icons.Name, hint func() string, back, fn func()) *managerButton {
	b := &managerButton{icon: icon, iconSize: 16, size: fyne.NewSize(26, 24)}
	b.OnTapped = func() { tip.hide(); fn() }
	b.onTapDisabled = back
	b.onHover = func(in bool) {
		if in {
			tip.show(b, hint())
		} else {
			tip.hide()
		}
	}
	b.ExtendBaseWidget(b)
	return b
}

// staticHint is a tooltip that does not change.
func staticHint(text string) func() string { return func() string { return text } }

// oskDockLayout puts the picture above the docked keyboard (objs[1]), which is as high as its
// width needs; hidden, the picture takes everything.
type oskDockLayout struct{}

func (oskDockLayout) Layout(objs []fyne.CanvasObject, size fyne.Size) {
	h := float32(0)
	if objs[1].Visible() {
		h = min(size.Height, objs[1].(*oskPanel).heightFor(size.Width))
		objs[1].Move(fyne.NewPos(0, size.Height-h))
		objs[1].Resize(fyne.NewSize(size.Width, h))
	}
	objs[0].Move(fyne.NewPos(0, 0))
	objs[0].Resize(fyne.NewSize(size.Width, size.Height-h))
}

func (oskDockLayout) MinSize(objs []fyne.CanvasObject) fyne.Size {
	s := objs[0].MinSize()
	if objs[1].Visible() {
		m := objs[1].MinSize()
		s = fyne.NewSize(max(s.Width, m.Width), s.Height+m.Height)
	}
	return s
}

// tipper shows one tooltip at a time: a short text below an object once the pointer rested on it
// for tipDelay (above it where the host ends); any click or leaving the object hides it. The
// tooltip is part of its host's objects, not an overlay: an overlay takes the keyboard focus
// from the KVM view, and a key released meanwhile would stay pressed on the remote computer.
type tipper struct {
	host  fyne.CanvasObject // the tooltip's coordinates are the host's
	box   *fyne.Container
	label *canvas.Text
	text  string // shown text (tests)
	gen   int    // hide and every new show make a pending show stale
}

// tipDelay is the rest before a tooltip shows; tests set 0 (shown at once, no timer).
var tipDelay = 600 * time.Millisecond

func newTipper() *tipper {
	t := &tipper{label: designText("", 12, theme.ColorNameForeground, false)}
	bg := style.BindRect(&canvas.Rectangle{StrokeWidth: 1, CornerRadius: 6}, style.ColorNameMenuPanel, style.ColorNameCardBorder)
	t.box = container.NewStack(bg, container.New(layout.NewCustomPaddedLayout(4, 4, 8, 8), t.label))
	t.box.Hide()
	return t
}

func (t *tipper) show(o fyne.CanvasObject, text string) {
	t.hide()
	if tipDelay <= 0 {
		t.showNow(o, text)
		return
	}
	gen := t.gen
	time.AfterFunc(tipDelay, func() {
		fyne.Do(func() {
			if t.gen == gen {
				t.showNow(o, text)
			}
		})
	})
}

func (t *tipper) showNow(o fyne.CanvasObject, text string) {
	d := fyne.CurrentApp().Driver()
	if t.host == nil || d.CanvasForObject(o) == nil || d.CanvasForObject(t.host) == nil {
		return
	}
	t.label.Text, t.text = text, text
	t.label.Refresh()
	s := t.box.MinSize()
	pos := d.AbsolutePositionForObject(o).Subtract(d.AbsolutePositionForObject(t.host))
	host := t.host.Size()
	x := max(0, min(pos.X, host.Width-s.Width))
	y := pos.Y + o.Size().Height + 4
	if y+s.Height > host.Height {
		y = pos.Y - s.Height - 4
	}
	t.box.Move(fyne.NewPos(x, y))
	t.box.Resize(s)
	t.box.Show()
	t.box.Refresh()
}

func (t *tipper) hide() {
	t.gen++
	if t.box.Visible() {
		t.box.Hide()
	}
	t.text = ""
}
