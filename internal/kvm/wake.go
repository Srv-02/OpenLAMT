package kvm

import (
	"context"
	"time"
)

// Waking a sleeping host screen after a connect is an OpenLAMT addition: neither MeshCommander
// nor MeshCentral send anything on connect. AMT plugs its virtual USB keyboard into the host
// only when KVM starts, so a key sent right at the first frame can get lost while the host has
// not bound the keyboard yet (measured on a Linux host with AMT 16.1: about 0.5 s). AMT itself
// also drops every key event in the first second of a KVM session (measured on AMT 16.1), so
// the first two presses can both be lost. Wake therefore always sends the first three presses
// (the third comes after that second), then repeats the wake key until the picture shows the
// host is awake, and tries Control once when F15 had no effect.

// wakeKeysAlways is how many F15 presses Wake sends whatever the screen shows: a screen saver
// is not black, and the first two presses fall into the first second of the session.
const wakeKeysAlways = 3

// Waker is a KVM session as Wake needs it: a *Client, or a wrapper that passes the keys through
// a gate (the MCP server's kvmInput).
type Waker interface {
	WaitFrame(ctx context.Context, after uint64) (uint64, error)
	Done() <-chan struct{}
	Size() (w, h int)
	ScreenBlack() bool
	UserInput() bool
	WakeScreen() error
	WakeCtrl() error
}

// WakePlan is when Wake sends its keys, counted from the first frame.
type WakePlan struct {
	Keys    []time.Duration // the F15 presses, ascending; the first three go out whatever the screen shows
	Ctrl    time.Duration   // the one Control press, after the last F15; 0 = none
	Timeout time.Duration   // from then on nothing is sent any more
}

// DefaultWakePlan is F15 at the first frame and 0.5 s, 1.5 s and 3 s later, then Control at
// 4.5 s, all within 6 s. Control and not Shift: Shift interrupts a hidden GRUB menu and five
// Shift presses open the Windows Sticky Keys dialog; a single Control types nothing.
func DefaultWakePlan() WakePlan {
	return WakePlan{
		Keys:    []time.Duration{0, 500 * time.Millisecond, 1500 * time.Millisecond, 3 * time.Second},
		Ctrl:    4500 * time.Millisecond,
		Timeout: 6 * time.Second,
	}
}

// wakeClock is the time source of wake; tests replace it.
type wakeClock interface {
	Now() time.Time
	// Timer returns a channel that fires after d and a function that stops it.
	Timer(d time.Duration) (<-chan time.Time, func() bool)
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Timer(d time.Duration) (<-chan time.Time, func() bool) {
	t := time.NewTimer(d)
	return t.C, t.Stop
}

// Wake wakes a sleeping host screen after a connect the user asked for. It waits for the first
// frame and presses F15 (WakeScreen) at the first three times of p whatever the screen shows
// (AMT drops keys in the first second of a session, and a screen saver is not black), then at
// the other times until the picture shows the host is awake: the screen size changed since the
// first frame, or it is no longer all black. If the screen is still black after the last F15,
// it presses Control once (WakeCtrl). It stops for good as soon as the user typed or clicked
// (UserInput), after p.Timeout, when ctx ends or the session ends (Done), and when a key cannot
// be sent; user input and the end of the session also stop the first three presses. Keys are
// never sent while the user holds a key (WakeScreen, WakeCtrl). It returns when it is done;
// callers run it in a goroutine.
func Wake(ctx context.Context, w Waker, p WakePlan) { wake(ctx, w, p, realClock{}) }

func wake(ctx context.Context, w Waker, p WakePlan, clk wakeClock) {
	if _, err := w.WaitFrame(ctx, 0); err != nil {
		return
	}
	start := clk.Now()
	w0, h0 := w.Size()
	type step struct {
		at   time.Duration
		ctrl bool
	}
	steps := make([]step, 0, len(p.Keys)+1)
	for _, at := range p.Keys {
		steps = append(steps, step{at: at})
	}
	if p.Ctrl > 0 {
		steps = append(steps, step{at: p.Ctrl, ctrl: true})
	}
	for i, s := range steps {
		if d := s.at - clk.Now().Sub(start); d > 0 {
			fire, stop := clk.Timer(d)
			select {
			case <-fire:
			case <-ctx.Done():
				stop()
				return
			case <-w.Done():
				stop()
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-w.Done():
			return
		default:
		}
		if clk.Now().Sub(start) >= p.Timeout || w.UserInput() {
			return
		}
		if i >= wakeKeysAlways || s.ctrl {
			if w1, h1 := w.Size(); w1 != w0 || h1 != h0 || !w.ScreenBlack() {
				return // awake
			}
		}
		send := w.WakeScreen
		if s.ctrl {
			send = w.WakeCtrl
		}
		if err := send(); err != nil {
			return
		}
	}
}
