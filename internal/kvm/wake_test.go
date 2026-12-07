package kvm

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Srv-02/openlamt/internal/kvm/kvmtest"
)

// fakeClock is virtual time: a Timer moves the time forward at once and fires, unless the
// session ends first (closeAt), then it never fires.
type fakeClock struct {
	t0      time.Time
	now     time.Duration
	closeAt time.Duration // 0 = never
	cancel  func()        // at closeAt: cancel this instead of ending the session
	done    chan struct{}
	waits   []time.Duration
}

func (c *fakeClock) Now() time.Time { return c.t0.Add(c.now) }

func (c *fakeClock) Timer(d time.Duration) (<-chan time.Time, func() bool) {
	c.waits = append(c.waits, d)
	if c.closeAt > 0 && c.now+d >= c.closeAt {
		c.now = c.closeAt
		if c.cancel != nil {
			c.cancel()
		} else {
			close(c.done)
		}
		return make(chan time.Time), func() bool { return true }
	}
	c.now += d
	ch := make(chan time.Time, 1)
	ch <- c.Now()
	return ch, func() bool { return false }
}

type sentKey struct {
	at  time.Duration
	sym uint32
}

// fakeWaker is a session in virtual time: the screen wakes at awakeAt (0 = never), the size
// changes at resizeAt, the user types at inputAt; a send takes sendTakes.
type fakeWaker struct {
	clk                        *fakeClock
	awakeAt, resizeAt, inputAt time.Duration
	sendTakes                  time.Duration
	failSend                   bool
	noFrame                    bool
	sent                       []sentKey
}

func newFakeWaker() *fakeWaker {
	return &fakeWaker{clk: &fakeClock{t0: time.Unix(1000, 0), done: make(chan struct{})}}
}

func (w *fakeWaker) WaitFrame(ctx context.Context, after uint64) (uint64, error) {
	if w.noFrame {
		<-w.clk.done
		return 0, ErrClosed
	}
	return 1, nil
}

func (w *fakeWaker) Done() <-chan struct{} { return w.clk.done }

func (w *fakeWaker) Size() (int, int) {
	if w.resizeAt > 0 && w.clk.now >= w.resizeAt {
		return 1024, 768
	}
	return 640, 480
}

func (w *fakeWaker) ScreenBlack() bool { return w.awakeAt == 0 || w.clk.now < w.awakeAt }
func (w *fakeWaker) UserInput() bool   { return w.inputAt > 0 && w.clk.now >= w.inputAt }
func (w *fakeWaker) WakeScreen() error { return w.send(wakeKeysym) }
func (w *fakeWaker) WakeCtrl() error   { return w.send(wakeCtrlKeysym) }

func (w *fakeWaker) send(sym uint32) error {
	if w.failSend {
		return ErrClosed
	}
	w.sent = append(w.sent, sentKey{w.clk.now, sym})
	w.clk.now += w.sendTakes
	return nil
}

func (w *fakeWaker) run(ctx context.Context) {
	wake(ctx, w, DefaultWakePlan(), w.clk)
}

const ms = time.Millisecond

func f15(at time.Duration) sentKey  { return sentKey{at, wakeKeysym} }
func ctrl(at time.Duration) sentKey { return sentKey{at, wakeCtrlKeysym} }

func checkSent(t *testing.T, w *fakeWaker, want ...sentKey) {
	t.Helper()
	if !slices.Equal(w.sent, want) {
		t.Fatalf("sent %v, want %v", w.sent, want)
	}
}

// A screen that stays black gets F15 at 0, 0.5, 1.5 and 3 s and Control once at 4.5 s, then
// nothing more.
func TestWakeSequenceOnBlackScreen(t *testing.T) {
	w := newFakeWaker()
	w.run(context.Background())
	checkSent(t, w, f15(0), f15(500*ms), f15(1500*ms), f15(3000*ms), ctrl(4500*ms))
	if w.clk.now != 4500*ms {
		t.Fatalf("returned at %v, want 4.5 s", w.clk.now)
	}
}

// The first three F15 go out whatever the screen shows (AMT drops keys in the first second of a
// session, a screen saver is not black); from then on a picture stops the rest.
func TestWakeStopsWhenScreenShowsPicture(t *testing.T) {
	for _, tc := range []struct {
		awakeAt time.Duration
		want    []sentKey
	}{
		{1 * ms, []sentKey{f15(0), f15(500 * ms), f15(1500 * ms)}},
		{1 * time.Second, []sentKey{f15(0), f15(500 * ms), f15(1500 * ms)}},                 // the third F15 still goes out
		{2 * time.Second, []sentKey{f15(0), f15(500 * ms), f15(1500 * ms)}},                 // the third F15 woke it: no fourth
		{4 * time.Second, []sentKey{f15(0), f15(500 * ms), f15(1500 * ms), f15(3000 * ms)}}, // no Control
	} {
		w := newFakeWaker()
		w.awakeAt = tc.awakeAt
		w.run(context.Background())
		checkSent(t, w, tc.want...)
	}
}

// Control alone, right after the first frame, still needs a black screen.
func TestWakeCtrlNeedsBlackScreen(t *testing.T) {
	w := newFakeWaker()
	w.awakeAt = 1 * ms
	wake(context.Background(), w, WakePlan{Keys: []time.Duration{0}, Ctrl: 100 * ms, Timeout: time.Second}, w.clk)
	checkSent(t, w, f15(0))
}

func TestWakeStopsWhenScreenSizeChanges(t *testing.T) {
	w := newFakeWaker()
	w.resizeAt = 1 * time.Second
	w.run(context.Background())
	checkSent(t, w, f15(0), f15(500*ms), f15(1500*ms))
}

func TestWakeStopsAtUserInput(t *testing.T) {
	for _, tc := range []struct {
		inputAt time.Duration
		want    []sentKey
	}{
		{1 * time.Second, []sentKey{f15(0), f15(500 * ms)}}, // stops the always-sent keys too
		{2 * time.Second, []sentKey{f15(0), f15(500 * ms), f15(1500 * ms)}},
		{4 * time.Second, []sentKey{f15(0), f15(500 * ms), f15(1500 * ms), f15(3000 * ms)}}, // no Control
	} {
		w := newFakeWaker()
		w.inputAt = tc.inputAt
		w.run(context.Background())
		checkSent(t, w, tc.want...)
	}
}

// Slow sends push the keys back; nothing goes out from the timeout (6 s) on.
func TestWakeSendsNothingAfterTimeout(t *testing.T) {
	w := newFakeWaker()
	w.sendTakes = 2 * time.Second // F15 at 0, 2, 4, then 6 s is the timeout
	w.run(context.Background())
	checkSent(t, w, f15(0), f15(2000*ms), f15(4000*ms))
	for _, d := range w.clk.waits {
		if d <= 0 {
			t.Fatalf("waited %v", d)
		}
	}
}

// The end of the session stops the sequence while it waits; Wake returns.
func TestWakeStopsWhenSessionEnds(t *testing.T) {
	w := newFakeWaker()
	w.clk.closeAt = 1 * time.Second
	w.run(context.Background())
	checkSent(t, w, f15(0), f15(500*ms))

	w = newFakeWaker() // ended before the first frame
	w.noFrame = true
	close(w.clk.done)
	w.run(context.Background())
	checkSent(t, w)
}

func TestWakeStopsWhenContextEnds(t *testing.T) {
	w := newFakeWaker()
	ctx, cancel := context.WithCancel(context.Background())
	w.clk.closeAt, w.clk.cancel = 2*time.Second, cancel
	w.run(ctx)
	checkSent(t, w, f15(0), f15(500*ms), f15(1500*ms))

	w = newFakeWaker() // ended before the first key
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	w.run(ctx)
	checkSent(t, w)
}

func TestWakeStopsWhenSendFails(t *testing.T) {
	w := newFakeWaker()
	w.failSend = true
	w.run(context.Background())
	if w.clk.now != 0 || len(w.clk.waits) != 0 {
		t.Fatalf("went on after a failed send: now %v, waits %v", w.clk.now, w.clk.waits)
	}
}

// solidRawUpdate is a raw 128x64 frame (the fake's default size, RGB565) of one pixel value, in
// tiles of 64x64.
func solidRawUpdate(pixel []byte) []byte {
	var rects []kvmtest.Rect
	for x := 0; x < 128; x += 64 {
		rects = append(rects, kvmtest.RawRect(x, 0, 64, 64, bytes.Repeat(pixel, 64*64)))
	}
	return kvmtest.FramebufferUpdate(rects...)
}

func blackUpdate() []byte { return solidRawUpdate([]byte{0x00, 0x00}) }
func redUpdate() []byte   { return solidRawUpdate([]byte{0x00, 0xf8}) }

func dialUpdates(t *testing.T, updates ...[]byte) (*Client, *kvmtest.Server) {
	t.Helper()
	srv := kvmtest.Start(t, kvmtest.Options{Username: "admin", Password: "pw", Updates: updates})
	c, err := Dial(context.Background(), Config{Addr: srv.Addr, Username: "admin", Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, srv
}

// keyMessages returns the key events (type 4) among msgs.
func keyMessages(msgs [][]byte) [][]byte {
	var out [][]byte
	for _, m := range msgs {
		if m[0] == 4 {
			out = append(out, m)
		}
	}
	return out
}

// keysUpToMarker sends a pointer move to (6, 6) as a marker and returns the key events the
// fake received before it: everything sent earlier on the connection.
func keysUpToMarker(t *testing.T, c *Client, srv *kvmtest.Server) [][]byte {
	t.Helper()
	if err := c.PointerEvent(6, 6, 0); err != nil {
		t.Fatal(err)
	}
	return keyMessages(waitPointerMarker(t, srv))
}

func wakePairs(syms ...uint32) [][]byte {
	var out [][]byte
	for _, s := range syms {
		out = append(out, keyEvent(s, true), keyEvent(s, false))
	}
	return out
}

func shortPlan() WakePlan {
	return WakePlan{Keys: []time.Duration{0, 20 * ms, 40 * ms, 60 * ms}, Ctrl: 80 * ms, Timeout: 2 * time.Second}
}

// The real client: a black screen gets every key of the plan, each pressed and released.
func TestWakeClientBlackScreen(t *testing.T) {
	c, srv := dialUpdates(t, blackUpdate())
	Wake(context.Background(), c, shortPlan())
	if !c.ScreenBlack() {
		t.Fatal("the black frame is not black")
	}
	want := wakePairs(wakeKeysym, wakeKeysym, wakeKeysym, wakeKeysym, wakeCtrlKeysym)
	if got := keysUpToMarker(t, c, srv); !slices.EqualFunc(got, want, bytes.Equal) {
		t.Fatalf("keys %x, want %x", got, want)
	}
	if c.UserInput() {
		t.Fatal("the wake keys counted as user input")
	}
}

// A picture stops the rest after the first three F15.
func TestWakeClientPicture(t *testing.T) {
	c, srv := dialUpdates(t, redUpdate())
	Wake(context.Background(), c, shortPlan())
	if c.ScreenBlack() {
		t.Fatal("the red frame counts as black")
	}
	if got, want := keysUpToMarker(t, c, srv), wakePairs(wakeKeysym, wakeKeysym, wakeKeysym); !slices.EqualFunc(got, want, bytes.Equal) {
		t.Fatalf("keys %x, want %x", got, want)
	}
}

// Closing the session during the wait stops the sequence at once.
func TestWakeClientClose(t *testing.T) {
	c, srv := dialUpdates(t, blackUpdate())
	p := shortPlan()
	p.Keys[1], p.Keys[2], p.Keys[3], p.Ctrl, p.Timeout = time.Hour, time.Hour+1, time.Hour+2, time.Hour+3, 2*time.Hour
	done := make(chan struct{})
	go func() { Wake(context.Background(), c, p); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(keyMessages(srv.ClientMessages())) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("no first wake key")
		}
		time.Sleep(5 * time.Millisecond)
	}
	c.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Wake did not return after Close")
	}
	if got, want := keyMessages(srv.ClientMessages()), wakePairs(wakeKeysym); !slices.EqualFunc(got, want, bytes.Equal) {
		t.Fatalf("keys %x, want %x", got, want)
	}
}

// Key presses and clicks are user input; pointer moves, key releases alone, ReleaseAll and the
// wake keys are not. After user input the wake keys send nothing.
func TestUserInputAndWakeKeys(t *testing.T) {
	for name, act := range map[string]func(c *Client) error{
		"key":          func(c *Client) error { return errors.Join(c.KeyEvent(KeyA, true), c.KeyEvent(KeyA, false)) },
		"typed key":    func(c *Client) error { return errors.Join(c.SendKey('a', true), c.SendKey('a', false)) },
		"click":        func(c *Client) error { return c.PointerEvent(1, 1, ButtonLeft) },
		"Ctrl+Alt+Del": func(c *Client) error { return c.CtrlAltDel() },
	} {
		t.Run(name, func(t *testing.T) {
			c, srv := dialTest(t)
			if err := c.PointerEvent(5, 5, 0); err != nil {
				t.Fatal(err)
			}
			if err := c.ReleaseAll(); err != nil {
				t.Fatal(err)
			}
			if err := c.KeyEvent(KeyB, false); err != nil { // the release of a key pressed before
				t.Fatal(err)
			}
			if err := c.WakeCtrl(); err != nil {
				t.Fatal(err)
			}
			if c.UserInput() {
				t.Fatal("move, release, ReleaseAll or the wake key counted as user input")
			}
			if err := act(c); err != nil {
				t.Fatal(err)
			}
			if !c.UserInput() {
				t.Fatal("no user input")
			}
			if err := errors.Join(c.WakeScreen(), c.WakeCtrl()); err != nil {
				t.Fatal(err)
			}
			if err := c.PointerEvent(6, 6, 0); err != nil { // a marker after the wake keys
				t.Fatal(err)
			}
			var keys [][]byte
			for _, m := range waitPointerMarker(t, srv) {
				if m[0] == 4 && (bytes.Equal(m[4:], []byte{0, 0, 0xff, 0xcc}) || bytes.Equal(m[4:], []byte{0, 0, 0xff, 0xe3})) {
					keys = append(keys, m)
				}
			}
			want := wakePairs(wakeCtrlKeysym) // the one before the user input
			if name == "Ctrl+Alt+Del" {       // its own Control, pressed first and released last
				want = append(want, keyEvent(0xffe3, true), keyEvent(0xffe3, false))
			}
			if !slices.EqualFunc(keys, want, bytes.Equal) {
				t.Fatalf("keys %x, want %x", keys, want)
			}
		})
	}
}

// waitPointerMarker waits for the pointer event at (6, 6) and returns the messages up to it.
func waitPointerMarker(t *testing.T, srv *kvmtest.Server) [][]byte {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		msgs := srv.ClientMessages()
		for i, m := range msgs {
			if bytes.Equal(m, pointerEvent(6, 6, 0)) {
				return msgs[:i+1]
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no marker")
	return nil
}
