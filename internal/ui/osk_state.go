// Ported from Chromium's inputview (third_party/google_input_tools/src/chrome/os/inputview):
// statetype.js, statemanager.js, controller.js (handlePointerEventForSoftKey_ for MODIFIER_KEY
// and CHARACTER_KEY, changeState_, clearUnstickyState_), handler/pointeractionbundle.js
// (maybeHandleDBLClick_, handlePointerDown, handlePointerUp) and
// elements/content/charactermodel.js, characterkey.js (getActiveCharacter, getContent,
// toReversedCase_), as of chromium/src tag 58.0.3029.1.
// Copyright 2014 The ChromeOS IME Authors. SPDX-License-Identifier: Apache-2.0
// Modifications Copyright 2026 Michael Mayer, Apache License 2.0: ported to Go; a state for the
// Win key (oskMeta), which inputview does not have; Caps Lock on a click without double click;
// the key events go to the KVM session instead of the input method (oskKeyboard), with every
// modifier pressed together with the key, AltGr included (inputview holds AltGr down while its
// state is on); the case of a letter is only reversed where the mapping goes both ways.

package ui

import (
	"time"
	"unicode"

	"github.com/Srv-02/openlamt/internal/typing"
)

// oskStateType is a state bit of the on-screen keyboard (statetype.js).
type oskStateType uint8

const (
	oskDefault  oskStateType = 0
	oskShift    oskStateType = 1
	oskAltGr    oskStateType = 2
	oskCapsLock oskStateType = 4
	oskCtrl     oskStateType = 8
	oskAlt      oskStateType = 16
	oskMeta     oskStateType = 32 // added: the Win key
)

// oskStates lists every state bit, in the order clearUnstickyState_ walks them.
var oskStates = []oskStateType{oskShift, oskAltGr, oskCapsLock, oskCtrl, oskAlt, oskMeta}

// oskDoubleClick is pointeractionbundle.js DOUBLE_CLICK_INTERVAL_.
const oskDoubleClick = 500 * time.Millisecond

// oskStateManager holds the state bits (statemanager.js). state is what is on; sticky marks
// states that a character key does not clear; finalSticky marks states fixed by a double click
// (shown as locked); keyDown and chording track a modifier held while another key is pressed.
type oskStateManager struct {
	state, sticky, keyDown, chording, finalSticky oskStateType
}

func (m *oskStateManager) setKeyDown(s oskStateType, down bool) {
	if down {
		m.keyDown |= s
	} else {
		m.keyDown &^= s
		m.chording &^= s
	}
}

func (m *oskStateManager) isKeyDown(s oskStateType) bool { return m.keyDown&s != 0 }

// triggerChording records every state key held down while another key is pressed.
func (m *oskStateManager) triggerChording() { m.chording |= m.keyDown }

func (m *oskStateManager) isChording(s oskStateType) bool { return m.chording&s != 0 }

func (m *oskStateManager) isFinalSticky(s oskStateType) bool { return m.finalSticky&s != 0 }

func (m *oskStateManager) setFinalSticky(s oskStateType, on bool) {
	if on {
		m.finalSticky |= s
	} else {
		m.finalSticky &^= s
	}
}

func (m *oskStateManager) setSticky(s oskStateType, on bool) {
	if on {
		m.sticky |= s
	} else {
		m.sticky &^= s
	}
}

func (m *oskStateManager) isSticky(s oskStateType) bool { return m.sticky&s != 0 }

func (m *oskStateManager) setState(s oskStateType, on bool) {
	if on {
		m.state |= s
	} else {
		m.state &^= s
	}
}

func (m *oskStateManager) hasState(s oskStateType) bool { return m.state&s != 0 }

func (m *oskStateManager) hasUnStickyState() bool { return m.state != m.sticky }

func (m *oskStateManager) reset() { m.state, m.sticky = 0, 0 }

// oskModel is the controller part of inputview for the on-screen keyboard: modifier keys, Caps
// Lock and character keys change the state; the legends follow it.
type oskModel struct {
	sm oskStateManager
}

// changeState is controller.js changeState_ (without AltGr's key event, see the file header).
func (o *oskModel) changeState(s oskStateType, enable, sticky, finalSticky bool) {
	o.sm.setState(s, enable)
	o.sm.setSticky(s, sticky)
	o.sm.setFinalSticky(s, finalSticky)
}

// modifierDown is POINTER_DOWN on a modifier key: the state toggles, sticky while held.
func (o *oskModel) modifierDown(s oskStateType) {
	o.changeState(s, !o.sm.hasState(s), true, false)
	o.sm.setKeyDown(s, true)
}

// modifierUp is POINTER_UP (or POINTER_OUT) on a modifier key: a state used while held
// (chording) goes off; Caps Lock stays as toggled; otherwise the state stays for the next key
// only.
func (o *oskModel) modifierUp(s oskStateType) {
	enabled := o.sm.hasState(s)
	switch {
	case o.sm.isChording(s):
		o.changeState(s, false, false, false)
	case s == oskCapsLock:
		o.changeState(s, enabled, true, true)
	case o.sm.isKeyDown(s):
		o.changeState(s, enabled, false, false)
	}
	o.sm.setKeyDown(s, false)
}

// modifierDoubleClick is DOUBLE_CLICK on a modifier key: the state stays as it is, fixed until
// the next click.
func (o *oskModel) modifierDoubleClick(s oskStateType) {
	o.changeState(s, o.sm.hasState(s), true, true)
}

// characterKey is POINTER_UP on any other key: it returns the state the key goes out with and
// then clears every state that is not sticky.
func (o *oskModel) characterKey() oskStateType {
	o.sm.triggerChording()
	s := o.sm.state
	o.clearUnstickyState()
	return s
}

// clearUnstickyState is controller.js clearUnstickyState_.
func (o *oskModel) clearUnstickyState() {
	if !o.sm.hasUnStickyState() {
		return
	}
	for _, s := range oskStates {
		if o.sm.hasState(s) && !o.sm.isSticky(s) {
			o.changeState(s, false, false, false)
		}
	}
}

// latched reports a state that is on for the next key (light blue), locked one fixed by a
// double click or Caps Lock (blue).
func (o *oskModel) latched(s oskStateType) bool {
	return o.sm.hasState(s) && !o.sm.isFinalSticky(s)
}

func (o *oskModel) locked(s oskStateType) bool {
	return o.sm.hasState(s) && o.sm.isFinalSticky(s)
}

// oskPointer is pointeractionbundle.js for one key: a pointer down within oskDoubleClick of the
// previous one is a double click, and its pointer up ends it (DOUBLE_CLICK_END).
type oskPointer struct {
	downAt time.Time
	double bool
}

// down reports whether the press at now is the second of a double click.
func (p *oskPointer) down(now time.Time) bool {
	p.double = !p.downAt.IsZero() && now.Sub(p.downAt) < oskDoubleClick
	p.downAt = now
	return p.double
}

// up reports whether the release ends a double click.
func (p *oskPointer) up() bool {
	d := p.double
	p.double = false
	return d
}

// oskLegend is what a key with the levels lv shows in state s (characterkey.js
// getActiveCharacter): the level of Shift and AltGr, and with Caps Lock the case reversed
// (charactermodel.js getContent, toReversedCase_).
func oskLegend(lv [4]typing.Legend, s oskStateType) typing.Legend {
	i := 0
	if s&oskShift != 0 {
		i |= 1
	}
	if s&oskAltGr != 0 {
		i |= 2
	}
	l := lv[i]
	if s&oskCapsLock != 0 && l.Char != 0 {
		l.Char = reversedCase(l.Char)
	}
	return l
}

// reversedCase is toReversedCase_ for one rune. A mapping that does not lead back (µ would
// become the Greek capital Mu) leaves the rune as it is.
func reversedCase(r rune) rune {
	up, low := unicode.ToUpper(r), unicode.ToLower(r)
	switch {
	case up != r && unicode.ToLower(up) == r:
		return up
	case low != r && unicode.ToUpper(low) == r:
		return low
	}
	return r
}
