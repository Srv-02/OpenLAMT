package ui

import (
	"errors"
	"image/color"
	"slices"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/lang"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"github.com/Srv-02/openlamt/internal/kvm"
	"github.com/Srv-02/openlamt/internal/ui/icons"
	"github.com/Srv-02/openlamt/internal/ui/style"
	"github.com/Srv-02/openlamt/internal/ui/widgets"
)

// Geometry of the shortcut bar (issue #245, VariantA.dc.html): a bar on the toolbar background,
// 1 px border, radius 10, 5 x 7 px padding, 5 px between its items, at most 600 px wide (it
// wraps), 14 px above the bottom of the picture. Chips: 11.5 px monospaced text, 5 x 8 px
// padding, radius 7. The Add panel is 260 px wide, 8 px above the bar.
const (
	barMaxWidth     float32 = 600
	barBottom       float32 = 14
	barPadVS        float32 = 5
	barPadHS        float32 = 7
	barItemGap      float32 = 5
	barRadiusS      float32 = 10
	chipText        float32 = 11.5
	chipPadV        float32 = 5
	chipPadH        float32 = 8
	chipRadius      float32 = 7
	chipCloseWidth  float32 = 22
	barButtonSize   float32 = 26
	addPanelWidth   float32 = 260
	addPanelGap     float32 = 8
	addPanelPad     float32 = 12
	shortcutFlashOn         = 1400 * time.Millisecond
)

// flashTime is how long an existing chip lights up when its combination is added again;
// variable for tests.
var flashTime = shortcutFlashOn

// sameCombo reports whether a and b press the same keys, in any order.
func sameCombo(a, b []kvm.Key) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

// modifierOrder is the order of the modifiers in a stored combination.
var modifierOrder = []kvm.Key{kvm.ControlLeft, kvm.ControlRight, kvm.AltLeft, kvm.AltRight, kvm.ShiftLeft, kvm.ShiftRight, kvm.MetaLeft, kvm.MetaRight}

// normalCombo puts the modifiers of keys first, in the order Ctrl, Alt, AltGr, Shift, Win; the
// other keys keep their order. "Alt+Ctrl+F2" is stored as Ctrl+Alt+F2.
func normalCombo(keys []kvm.Key) []kvm.Key {
	var out []kvm.Key
	for _, m := range modifierOrder {
		if slices.Contains(keys, m) {
			out = append(out, m)
		}
	}
	for _, k := range keys {
		if !slices.Contains(modifierOrder, k) {
			out = append(out, k)
		}
	}
	return out
}

// shortcutBar is the small bar of favorite key combinations over the picture (issue #245): a
// grip, a chip per combination (a click sends it), "+ combination" after a combination on the
// on-screen keyboard, "+" for the Add panel and the pencil that switches to editing (every chip
// gets an ×, a click sends nothing). A right click removes a chip too. It starts at the bottom
// centre and can be dragged anywhere within the picture. The combinations are global (Settings)
// and stored by physical key; the chips name them with the legends of the current layout.
type shortcutBar struct {
	widget.BaseWidget
	settings Settings
	kb       *oskKeyboard
	send     func([]kvm.Key) // sends a combination; nil = nothing
	focus    func()          // gives the keyboard back to the picture

	favs    [][]kvm.Key
	suggest []kvm.Key // last combination of the on-screen keyboard; nil for none
	active  bool      // a session runs: chips send
	editing bool
	flash   int // index of the chip that lights up, -1 for none
	flashN  int // flashes started; a newer one ends the older

	grip                 *barGrip
	chips                []*shortcutChip
	suggestChip          *shortcutChip
	addBtn, editBtn      *barButton
	add                  *shortcutAdd
	tip                  *tipper   // tooltips of + and the pencil
	area                 fyne.Size // the picture
	pos                  fyne.Position
	moved                bool
	onChanged, onFlashed func() // test hooks
}

var _ fyne.Draggable = (*shortcutBar)(nil)

func newShortcutBar(settings Settings, kb *oskKeyboard) *shortcutBar {
	b := &shortcutBar{settings: settings, kb: kb, flash: -1, tip: newTipper()}
	b.grip = newBarGrip()
	b.suggestChip = newShortcutChip(b, nil)
	b.suggestChip.suggestion = true
	b.addBtn = newBarButton(b.tip, "", lang.L("Add Shortcut"), b.toggleAdd)
	b.editBtn = newBarButton(b.tip, icons.Edit, lang.L("Edit: remove shortcuts"), b.toggleEdit)
	b.add = newShortcutAdd(b)
	b.ExtendBaseWidget(b)
	b.reload()
	return b
}

// reload reads the combinations; another window may have changed them.
func (b *shortcutBar) reload() {
	b.favs = b.settings.Shortcuts()
	b.rebuild()
}

func (b *shortcutBar) rebuild() {
	b.chips = b.chips[:0]
	for _, f := range b.favs {
		b.chips = append(b.chips, newShortcutChip(b, f))
	}
	b.syncChips()
}

// syncChips updates texts and states of every item and lays the bar out again.
func (b *shortcutBar) syncChips() {
	for i, c := range b.chips {
		c.keys = b.favs[i]
		c.flash = i == b.flash
	}
	b.suggestChip.keys = b.suggest
	b.editBtn.icon = icons.Edit
	b.editBtn.hint = lang.L("Edit: remove shortcuts")
	if b.editing {
		b.editBtn.icon = icons.Check
		b.editBtn.hint = lang.L("Done")
	}
	b.editBtn.on = b.editing
	b.Refresh()
	if b.onChanged != nil {
		b.onChanged()
	}
}

// setActive enables sending while a session runs.
func (b *shortcutBar) setActive(on bool) {
	if b.active != on {
		b.active = on
		b.Refresh()
	}
}

// items are the bar's objects in order; hidden ones are left out.
func (b *shortcutBar) items() []fyne.CanvasObject {
	objs := []fyne.CanvasObject{b.grip}
	for _, c := range b.chips {
		objs = append(objs, c)
	}
	if b.suggest != nil && !b.editing {
		objs = append(objs, b.suggestChip)
	}
	if !b.editing {
		objs = append(objs, b.addBtn)
	}
	return append(objs, b.editBtn)
}

// sendFav sends a combination of the bar (not while editing).
func (b *shortcutBar) sendFav(keys []kvm.Key) {
	if !b.editing && b.active && b.send != nil {
		b.send(keys)
	}
	b.done()
}

// done hands the keyboard back after a click on the bar, which took it: to the Add field while
// it is open, else to the picture.
func (b *shortcutBar) done() {
	switch {
	case b.add.open:
		b.add.focus()
	case b.focus != nil:
		b.focus()
	}
}

// addCombo stores keys at the end of the bar, unless the bar has them already: then nothing is
// stored and the existing chip lights up. It reports whether keys were added.
func (b *shortcutBar) addCombo(keys []kvm.Key) bool {
	keys = normalCombo(keys)
	b.favs = b.settings.Shortcuts() // another window may have changed them
	for i, f := range b.favs {
		if sameCombo(f, keys) {
			b.rebuild()
			b.lightUp(i)
			return false
		}
	}
	b.favs = append(b.favs, keys)
	b.settings.SetShortcuts(b.favs)
	b.rebuild()
	return true
}

// remove deletes the combination keys.
func (b *shortcutBar) remove(keys []kvm.Key) {
	favs := b.settings.Shortcuts()
	favs = slices.DeleteFunc(favs, func(f []kvm.Key) bool { return sameCombo(f, keys) })
	b.settings.SetShortcuts(favs)
	b.favs = favs
	b.flash = -1
	b.rebuild()
	b.done()
}

// lightUp marks chip i for flashTime.
func (b *shortcutBar) lightUp(i int) {
	b.flash = i
	b.flashN++
	n := b.flashN
	b.syncChips()
	time.AfterFunc(flashTime, func() {
		fyne.Do(func() {
			if b.flashN == n {
				b.flash = -1
				b.syncChips()
				if b.onFlashed != nil {
					b.onFlashed()
				}
			}
		})
	})
}

// suggestCombo shows "+ keys" after a combination on the on-screen keyboard.
func (b *shortcutBar) suggestCombo(keys []kvm.Key) {
	b.suggest = normalCombo(keys)
	b.syncChips()
}

// takeSuggestion adds the suggested combination (or lights up the chip that has it).
func (b *shortcutBar) takeSuggestion() {
	if b.suggest == nil {
		return
	}
	keys := b.suggest
	b.suggest = nil
	b.addCombo(keys)
	b.done()
}

func (b *shortcutBar) toggleEdit() {
	b.editing = !b.editing
	b.add.close()
	b.syncChips()
	b.done()
}

func (b *shortcutBar) toggleAdd() {
	if b.add.open {
		b.add.close() // gives the keyboard back
		return
	}
	b.editing = false
	b.syncChips()
	b.add.show()
}

// recentre forgets a dragged position.
func (b *shortcutBar) recentre() { b.moved = false; b.place() }

// place sizes the bar and puts it at the bottom centre of the picture or where it was dragged,
// inside the picture.
func (b *shortcutBar) place() {
	s := b.MinSize()
	b.Resize(s)
	if !b.moved {
		b.pos = fyne.NewPos((b.area.Width-s.Width)/2, b.area.Height-s.Height-barBottom)
	}
	b.pos = fyne.NewPos(max(0, min(b.pos.X, b.area.Width-s.Width)), max(0, min(b.pos.Y, b.area.Height-s.Height)))
	b.Move(b.pos)
	b.add.place()
}

func (b *shortcutBar) Dragged(e *fyne.DragEvent) {
	b.moved = true
	b.pos = b.Position().Add(e.Dragged)
	b.place()
}

func (b *shortcutBar) DragEnd() {}

// maxWidth is the widest the bar gets in the current picture.
func (b *shortcutBar) maxWidth() float32 {
	if b.area.Width <= 0 {
		return barMaxWidth
	}
	return max(barButtonSize*3, min(barMaxWidth, b.area.Width-2*barBottom))
}

// wrap places objs in rows of at most width w (the padding inside), each row centred
// vertically; it returns the size the rows take and, with place, moves the objects.
func wrapRows(objs []fyne.CanvasObject, w float32, place bool) fyne.Size {
	type row struct {
		from, to int
		h        float32
	}
	var rows []row
	x, maxW := float32(0), float32(0)
	cur := row{}
	for i, o := range objs {
		m := o.MinSize()
		if i > cur.from && x+barItemGap+m.Width > w {
			cur.to = i
			rows = append(rows, cur)
			cur, x = row{from: i}, 0
		}
		if i > cur.from {
			x += barItemGap
		}
		x += m.Width
		maxW = max(maxW, x)
		cur.h = max(cur.h, m.Height)
	}
	cur.to = len(objs)
	rows = append(rows, cur)
	y := float32(0)
	for ri, r := range rows {
		if ri > 0 {
			y += barItemGap
		}
		if place {
			x := float32(0)
			for _, o := range objs[r.from:r.to] {
				m := o.MinSize()
				o.Move(fyne.NewPos(barPadHS+x, barPadVS+y+(r.h-m.Height)/2))
				o.Resize(m)
				x += m.Width + barItemGap
			}
		}
		y += r.h
	}
	return fyne.NewSize(maxW, y)
}

func (b *shortcutBar) CreateRenderer() fyne.WidgetRenderer {
	bg := style.BindRect(&canvas.Rectangle{StrokeWidth: 1, CornerRadius: barRadiusS,
		Shadow: canvas.Shadow{BlurRadius: 20, Offset: fyne.NewPos(0, 6), Variant: canvas.DropShadow}},
		style.ColorNameToolbar, style.ColorNameGroupDivider)
	return &shortcutBarRenderer{b: b, bg: bg}
}

type shortcutBarRenderer struct {
	b  *shortcutBar
	bg *canvas.Rectangle
}

func (r *shortcutBarRenderer) MinSize() fyne.Size {
	s := wrapRows(r.b.items(), r.b.maxWidth()-2*barPadHS, false)
	return fyne.NewSize(s.Width+2*barPadHS, s.Height+2*barPadVS)
}

func (r *shortcutBarRenderer) Layout(size fyne.Size) {
	r.bg.Resize(size)
	r.bg.Shadow.Color = style.Color(style.ColorNameMenuShadow)
	wrapRows(r.b.items(), r.b.maxWidth()-2*barPadHS, true)
}

func (r *shortcutBarRenderer) Refresh() {
	for _, o := range r.b.items() {
		o.Refresh()
	}
	r.b.place()
	r.Layout(r.b.Size())
	canvas.Refresh(r.b)
}

func (r *shortcutBarRenderer) Objects() []fyne.CanvasObject {
	return append([]fyne.CanvasObject{r.bg}, r.b.items()...)
}

func (r *shortcutBarRenderer) Destroy() {}

// layer returns the container over the picture that holds the bar and its Add panel.
func (b *shortcutBar) layer() *fyne.Container {
	l := container.New(shortcutLayout{b}, b, b.add.panel, b.tip.box)
	b.tip.host = l
	return l
}

// shortcutLayout records the size of the picture and places the bar in it.
type shortcutLayout struct{ b *shortcutBar }

func (l shortcutLayout) Layout(_ []fyne.CanvasObject, size fyne.Size) {
	l.b.area = size
	l.b.place()
}

func (l shortcutLayout) MinSize([]fyne.CanvasObject) fyne.Size { return fyne.Size{} }

// shortcutChip is a combination of the bar (or the suggestion "+ combination", dashed in the
// design: here with an accent border). While the bar is edited it ends in an × that removes it.
type shortcutChip struct {
	widget.BaseWidget
	b          *shortcutBar
	keys       []kvm.Key
	suggestion bool
	flash      bool
	hovered    bool
	overClose  bool
}

var (
	_ fyne.Tappable          = (*shortcutChip)(nil)
	_ fyne.SecondaryTappable = (*shortcutChip)(nil)
	_ desktop.Hoverable      = (*shortcutChip)(nil)
)

func newShortcutChip(b *shortcutBar, keys []kvm.Key) *shortcutChip {
	c := &shortcutChip{b: b, keys: keys}
	c.ExtendBaseWidget(c)
	return c
}

func (c *shortcutChip) text() string {
	t := c.b.kb.comboText(c.keys)
	if c.suggestion {
		return "+ " + t
	}
	return t
}

func (c *shortcutChip) closable() bool { return c.b.editing && !c.suggestion }

func (c *shortcutChip) Tapped(e *fyne.PointEvent) {
	switch {
	case c.suggestion:
		c.b.takeSuggestion()
	case c.closable():
		if e == nil || e.Position.X >= c.Size().Width-chipCloseWidth {
			c.b.remove(c.keys)
		}
	default:
		c.b.sendFav(c.keys)
	}
}

// TappedSecondary removes the chip (right click), in and out of editing.
func (c *shortcutChip) TappedSecondary(*fyne.PointEvent) {
	if !c.suggestion {
		c.b.remove(c.keys)
	}
}

func (c *shortcutChip) MouseIn(e *desktop.MouseEvent) {
	c.hovered = true
	c.overClose = c.overX(e)
	c.Refresh()
}

func (c *shortcutChip) MouseMoved(e *desktop.MouseEvent) {
	if over := c.overX(e); over != c.overClose {
		c.overClose = over
		c.Refresh()
	}
}

// overX reports whether the pointer is on the × of an edited chip.
func (c *shortcutChip) overX(e *desktop.MouseEvent) bool {
	return e != nil && c.closable() && e.Position.X >= c.Size().Width-chipCloseWidth
}
func (c *shortcutChip) MouseOut()              { c.hovered, c.overClose = false, false; c.Refresh() }
func (c *shortcutChip) Cursor() desktop.Cursor { return desktop.PointerCursor }

func (c *shortcutChip) CreateRenderer() fyne.WidgetRenderer {
	r := &shortcutChipRenderer{c: c, bg: &canvas.Rectangle{CornerRadius: chipRadius, StrokeWidth: 1},
		text: canvas.NewText("", nil), sep: &canvas.Rectangle{},
		closeBg: &canvas.Rectangle{}, close: widgets.NewSymbol(nil, 12)}
	r.text.TextSize = chipText
	r.text.TextStyle = fyne.TextStyle{Monospace: true}
	r.Refresh()
	return r
}

type shortcutChipRenderer struct {
	c       *shortcutChip
	bg, sep *canvas.Rectangle
	closeBg *canvas.Rectangle
	text    *canvas.Text
	close   *widgets.Symbol
}

func (r *shortcutChipRenderer) MinSize() fyne.Size {
	ts := r.text.MinSize()
	w := ts.Width + 2*chipPadH
	if r.c.closable() {
		w += chipCloseWidth
	}
	return fyne.NewSize(w, ts.Height+2*chipPadV)
}

func (r *shortcutChipRenderer) Layout(size fyne.Size) {
	r.bg.Resize(size)
	ts := r.text.MinSize()
	r.text.Move(fyne.NewPos(chipPadH, (size.Height-ts.Height)/2))
	r.text.Resize(ts)
	x := size.Width - chipCloseWidth
	r.sep.Move(fyne.NewPos(x, 0))
	r.sep.Resize(fyne.NewSize(1, size.Height))
	r.closeBg.Move(fyne.NewPos(x+1, 1))
	r.closeBg.Resize(fyne.NewSize(chipCloseWidth-2, size.Height-2))
	r.close.Move(fyne.NewPos(x+(chipCloseWidth-12)/2, (size.Height-12)/2))
	r.close.Resize(fyne.NewSquareSize(12))
}

func (r *shortcutChipRenderer) Refresh() {
	c := r.c
	r.text.Text = c.text()
	fill, stroke, fg := style.Color(style.ColorNameKeyCap), style.Color(style.ColorNameKeyBorder), style.Color(theme.ColorNameForeground)
	switch {
	case c.suggestion:
		fill, stroke, fg = color.Transparent, style.Color(theme.ColorNamePrimary), style.Color(style.ColorNameAccentText)
	case c.flash:
		fill, stroke = style.Color(style.ColorNameAccentTint), style.Color(style.ColorNameAccentText)
	case c.hovered:
		stroke = style.Color(theme.ColorNamePrimary)
		if !c.closable() && c.b.active {
			fg = style.Color(style.ColorNameAccentText)
		}
	}
	if !c.suggestion && !c.b.active && !c.closable() {
		bg := style.Color(style.ColorNameToolbar)
		fill, stroke, fg = dim(fill, bg), dim(stroke, bg), dim(fg, bg)
	}
	r.bg.FillColor, r.bg.StrokeColor = fill, stroke
	r.bg.StrokeWidth = 1
	if c.flash {
		r.bg.StrokeWidth = 2
	}
	r.bg.Refresh()
	r.text.Color = fg
	r.text.Refresh()
	r.sep.FillColor = style.Color(style.ColorNameKeyBorder)
	r.closeBg.FillColor = color.Transparent
	variant := icons.Secondary
	if c.overClose {
		r.closeBg.FillColor = style.Color(style.ColorNameDanger)
		variant = icons.White
	}
	r.closeBg.Refresh()
	r.sep.Refresh()
	r.close.SetResource(icons.Get(icons.Close, variant))
	r.Layout(c.Size())
}

func (r *shortcutChipRenderer) Objects() []fyne.CanvasObject {
	if r.c.closable() {
		return []fyne.CanvasObject{r.bg, r.text, r.sep, r.closeBg, r.close}
	}
	return []fyne.CanvasObject{r.bg, r.text}
}

func (r *shortcutChipRenderer) Destroy() {}

// barButton is "+" or the pencil of the bar: 26 x 26, 1 px border, radius 7; on (editing) it is
// filled with the accent and shows a check mark.
type barButton struct {
	widget.BaseWidget
	icon    icons.Name // "" draws "+"
	hint    string
	on      bool
	hovered bool
	tapped  func()
	tip     *tipper
}

var (
	_ fyne.Tappable     = (*barButton)(nil)
	_ desktop.Hoverable = (*barButton)(nil)
)

func newBarButton(tip *tipper, icon icons.Name, hint string, tapped func()) *barButton {
	b := &barButton{tip: tip, icon: icon, hint: hint, tapped: tapped}
	b.ExtendBaseWidget(b)
	return b
}

func (b *barButton) Tapped(*fyne.PointEvent) {
	b.tip.hide()
	if b.tapped != nil {
		b.tapped()
	}
}

func (b *barButton) MouseIn(*desktop.MouseEvent) {
	b.hovered = true
	b.Refresh()
	b.tip.show(b, b.hint)
}
func (b *barButton) MouseMoved(*desktop.MouseEvent) {}
func (b *barButton) MouseOut()                      { b.hovered = false; b.tip.hide(); b.Refresh() }
func (b *barButton) Cursor() desktop.Cursor         { return desktop.PointerCursor }

func (b *barButton) CreateRenderer() fyne.WidgetRenderer {
	r := &barButtonRenderer{b: b, bg: &canvas.Rectangle{CornerRadius: chipRadius, StrokeWidth: 1},
		plus: canvas.NewText("+", nil), icon: widgets.NewSymbol(nil, 14)}
	r.plus.TextSize = 15
	r.Refresh()
	return r
}

type barButtonRenderer struct {
	b    *barButton
	bg   *canvas.Rectangle
	plus *canvas.Text
	icon *widgets.Symbol
}

func (r *barButtonRenderer) MinSize() fyne.Size { return fyne.NewSquareSize(barButtonSize) }

func (r *barButtonRenderer) Layout(size fyne.Size) {
	r.bg.Resize(size)
	ps := r.plus.MinSize()
	r.plus.Move(fyne.NewPos((size.Width-ps.Width)/2, (size.Height-ps.Height)/2))
	r.plus.Resize(ps)
	r.icon.Move(fyne.NewPos((size.Width-14)/2, (size.Height-14)/2))
	r.icon.Resize(fyne.NewSquareSize(14))
}

func (r *barButtonRenderer) Refresh() {
	b := r.b
	r.bg.FillColor, r.bg.StrokeColor = color.Transparent, style.Color(style.ColorNameKeyBorder)
	variant := icons.Foreground
	switch {
	case b.on:
		r.bg.FillColor, r.bg.StrokeColor, variant = style.Color(theme.ColorNamePrimary), style.Color(theme.ColorNamePrimary), icons.White
	case b.hovered:
		r.bg.FillColor = style.Color(theme.ColorNameHover)
	}
	r.bg.Refresh()
	r.plus.Color = style.Color(theme.ColorNameForeground)
	r.plus.Refresh()
	if b.icon != "" {
		r.icon.SetResource(icons.Get(b.icon, variant))
	}
	r.Layout(b.Size())
}

func (r *barButtonRenderer) Objects() []fyne.CanvasObject {
	if r.b.icon == "" {
		return []fyne.CanvasObject{r.bg, r.plus}
	}
	return []fyne.CanvasObject{r.bg, r.icon}
}

func (r *barButtonRenderer) Destroy() {}

// barGrip is the handle at the start of the bar: two columns of three dots.
type barGrip struct{ widget.BaseWidget }

func newBarGrip() *barGrip {
	g := &barGrip{}
	g.ExtendBaseWidget(g)
	return g
}

func (g *barGrip) CreateRenderer() fyne.WidgetRenderer {
	var dots []fyne.CanvasObject
	for _, y := range []float32{3, 8, 13} {
		for _, x := range []float32{3, 9} {
			c := style.BindCircle(&canvas.Circle{}, style.ColorNameTextSecondary, "")
			c.Move(fyne.NewPos(x-1.3, y-1.3))
			c.Resize(fyne.NewSquareSize(2.6))
			dots = append(dots, c)
		}
	}
	return &gripRenderer{dots: dots}
}

type gripRenderer struct{ dots []fyne.CanvasObject }

func (r *gripRenderer) MinSize() fyne.Size           { return fyne.NewSize(14, 16) }
func (r *gripRenderer) Layout(fyne.Size)             {}
func (r *gripRenderer) Refresh()                     {}
func (r *gripRenderer) Objects() []fyne.CanvasObject { return r.dots }
func (r *gripRenderer) Destroy()                     {}

// shortcutAdd is the Add panel above the bar: a field for the combination (key names as in the
// MCP server's kvm_send_keys; a click on the on-screen keyboard writes its combination there),
// Cancel and Add. A combination the bar has already is not added twice: the existing chip
// lights up instead.
type shortcutAdd struct {
	b       *shortcutBar
	entry   *addEntry
	panel   fyne.CanvasObject
	open    bool
	badText string // text the last Add refused, with badErr; marked until it changes
	badErr  error
}

func newShortcutAdd(b *shortcutBar) *shortcutAdd {
	a := &shortcutAdd{b: b, entry: newAddEntry()}
	a.entry.onEscape = a.close
	a.entry.SetPlaceHolder(lang.L("e.g. Ctrl+Alt+F2"))
	a.entry.OnSubmitted = func(string) { a.submit() }
	a.entry.AlwaysShowValidationError = true
	a.entry.Validator = func(s string) error {
		if s == a.badText {
			return a.badErr
		}
		return nil
	}
	title := designText(lang.L("Add Shortcut"), 12, theme.ColorNameForeground, true)
	hint := widgets.NewParagraph(lang.L("Or click the keys on the on-screen keyboard."), 11.5, addPanelWidth-2*addPanelPad, 16, style.ColorNameTextSecondary)
	cancel := dialogButton(lang.L("Cancel"), false, 14, a.close)
	add := dialogButton(lang.L("Add"), true, 14, a.submit)
	buttons := container.New(layout.NewCustomPaddedHBoxLayout(8), layout.NewSpacer(), cancel, add)
	field := container.New(layout.NewCustomPaddedVBoxLayout(4), title, a.entry)
	box := container.New(&fixedWidthStack{width: addPanelWidth - 2*addPanelPad},
		container.New(layout.NewCustomPaddedVBoxLayout(8), field, hint, buttons))
	a.panel = widgets.NewPanel(style.ColorNameMenuPanel, style.ColorNameDialogBorder, barRadiusS, box, addPanelPad, addPanelPad, addPanelPad, addPanelPad)
	a.panel.Hide()
	return a
}

// show opens the panel with an empty field and gives it the keyboard; the on-screen keyboard
// writes into it until it closes.
func (a *shortcutAdd) show() {
	a.open = true
	a.badText, a.badErr = "", nil
	a.entry.SetText("")
	a.entry.SetValidationError(nil)
	a.panel.Show()
	a.place()
	a.b.kb.compose = a.compose
	a.b.kb.refresh()
	a.focus()
}

func (a *shortcutAdd) focus() {
	if c := fyne.CurrentApp().Driver().CanvasForObject(a.entry); c != nil {
		c.Focus(a.entry)
	}
}

func (a *shortcutAdd) close() {
	if !a.open {
		return
	}
	a.open = false
	a.panel.Hide()
	a.b.kb.compose = nil
	a.b.kb.refresh()
	if a.b.focus != nil {
		a.b.focus()
	}
}

// compose writes a combination of the on-screen keyboard into the field.
func (a *shortcutAdd) compose(keys []kvm.Key) {
	a.entry.SetText(a.b.kb.comboText(keys))
	a.focus()
}

// submit adds the combination of the field; a field that names no combination is marked.
func (a *shortcutAdd) submit() {
	keys, err := kvm.ParseComboWith(a.entry.Text, a.b.kb.parseKeyName)
	if err == nil && slices.Contains(keys, kvm.PrintScreen) {
		err = errors.New(lang.L("Not tested with Intel AMT yet."))
	}
	if err != nil {
		a.badText, a.badErr = a.entry.Text, err
		_ = a.entry.Validate()
		a.focus()
		return
	}
	a.close()
	a.b.addCombo(keys)
}

// place puts the panel centred above the bar, inside the picture.
func (a *shortcutAdd) place() {
	if !a.open {
		return
	}
	s := a.panel.MinSize()
	a.panel.Resize(s)
	b := a.b
	x := b.pos.X + (b.Size().Width-s.Width)/2
	x = max(0, min(x, b.area.Width-s.Width))
	y := b.pos.Y - addPanelGap - s.Height
	if y < 0 {
		y = b.pos.Y + b.Size().Height + addPanelGap
	}
	a.panel.Move(fyne.NewPos(x, y))
}

// addEntry is the field of the Add panel: Escape closes the panel.
type addEntry struct {
	widget.Entry
	onEscape func()
}

func newAddEntry() *addEntry {
	e := &addEntry{}
	e.ExtendBaseWidget(e)
	return e
}

func (e *addEntry) TypedKey(k *fyne.KeyEvent) {
	if k.Name == fyne.KeyEscape && e.onEscape != nil {
		e.onEscape()
		return
	}
	e.Entry.TypedKey(k)
}
