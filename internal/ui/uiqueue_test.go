package ui

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
)

// Fyne's test driver runs fyne.Do callbacks inline on the calling goroutine, so UI code that
// posts from a background goroutine touches the window next to the test goroutine (#203). The
// queue app below behaves like the running app: callbacks are queued and run on the test
// goroutine while it waits (uiWait and the helpers built on it).

type uiQueue struct {
	mu      sync.Mutex
	pending []uiCall
	closed  bool
	ready   chan struct{} // cap 1: something was posted
}

type uiCall struct {
	fn   func()
	done chan struct{} // DoAndWait: closed after fn ran; nil for Do
}

// post is DoFromGoroutine: queue fn; with wait block until the test goroutine ran it.
func (q *uiQueue) post(fn func(), wait bool) {
	q.mu.Lock()
	if q.closed { // the test is over: run inline, as Fyne's test driver does, so nothing deadlocks
		q.mu.Unlock()
		fn()
		return
	}
	c := uiCall{fn: fn}
	if wait {
		c.done = make(chan struct{})
	}
	q.pending = append(q.pending, c)
	q.mu.Unlock()
	select {
	case q.ready <- struct{}{}:
	default:
	}
	if wait {
		<-c.done
	}
}

// step runs the oldest callback on the calling goroutine; false when none is queued (or q is nil).
func (q *uiQueue) step() bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	if len(q.pending) == 0 {
		q.mu.Unlock()
		return false
	}
	c := q.pending[0]
	q.pending = q.pending[1:]
	q.mu.Unlock()
	if c.done != nil {
		defer close(c.done) // also when fn panics: the waiting goroutine must not hang
	}
	c.fn()
	return true
}

// close runs what is queued, then lets later callbacks run inline.
func (q *uiQueue) close() {
	// Also when a callback ends the goroutine (t.Fatal in a hook) or panics: the queue must
	// end closed, and callers of DoAndWait are released without running their callbacks.
	defer func() {
		q.mu.Lock()
		q.closed = true
		rest := q.pending
		q.pending = nil
		q.mu.Unlock()
		for _, c := range rest {
			if c.done != nil {
				close(c.done)
			}
		}
	}()
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			q.closed = true // under the lock: no post can slip in between the check and the close
			q.mu.Unlock()
			return
		}
		q.mu.Unlock()
		q.step()
	}
}

type queueDriver struct {
	fyne.Driver
	q *uiQueue
}

func (d queueDriver) DoFromGoroutine(fn func(), wait bool) { d.q.post(fn, wait) }

type queueApp struct {
	fyne.App
	drv fyne.Driver
}

func (a *queueApp) Driver() fyne.Driver { return a.drv }

var uiq *uiQueue // the running test's queue; nil in tests without newTestApp. Test goroutine only.

// newTestApp replaces test.NewTempApp in package ui.
func newTestApp(t testing.TB) fyne.App {
	t.Helper()
	if uiq == nil {
		q := &uiQueue{ready: make(chan struct{}, 1)}
		uiq = q
		t.Cleanup(func() {
			defer func() { uiq = nil; test.NewApp() }() // also after t.Fatal or a panic in a queued callback
			q.close()
		})
	}
	base := test.NewApp()
	a := &queueApp{App: base, drv: queueDriver{base.Driver(), uiq}}
	fyne.SetCurrentApp(a)
	return a
}

const uiTimeout = 2 * time.Second * raceScale // raceScale: 10 with -race (race_on_test.go), else 1 (race_off_test.go)

// uiWait runs queued callbacks until cond is true (checked before every callback) or limit is over.
func uiWait(limit time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(limit)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		if uiq.step() {
			continue
		}
		var ready chan struct{}
		if uiq != nil {
			ready = uiq.ready
		}
		select {
		case <-ready:
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// takeWithin receives from ch like uiWait: callbacks keep running while it waits.
func takeWithin[T any](ch <-chan T, limit time.Duration) (v T, ok bool) {
	ok = uiWait(limit, func() bool {
		select {
		case v = <-ch:
			return true
		default:
			return false
		}
	})
	return v, ok
}

// take is takeWithin with uiTimeout; a timeout fails the test.
func take[T any](t testing.TB, ch <-chan T) T {
	t.Helper()
	v, ok := takeWithin(ch, uiTimeout)
	if !ok {
		t.Fatal("timeout")
	}
	return v
}

// uiSleep waits for d and runs the queued callbacks meanwhile.
func uiSleep(d time.Duration) { uiWait(d, func() bool { return false }) }

// uiDrain runs everything that is queued, including what the callbacks queue.
func uiDrain() {
	for uiq.step() {
	}
}

// signal sends without blocking: a full channel means a signal is already waiting.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

type errorfer interface {
	Errorf(format string, args ...any)
}

// hook sends without blocking. A full channel fails the test instead: on the test goroutine,
// the only reader, a blocking send would hang the test against itself; from a background
// goroutine (prober reports) it turns a silent block into a reported failure.
func hook[T any](t errorfer, ch chan<- T, v T) {
	select {
	case ch <- v:
	default:
		t.Errorf("hook channel full (cap %d)", cap(ch))
	}
}

// Every test of this package builds its app with newTestApp: with Fyne's own test app a
// background goroutine runs its fyne.Do callbacks itself, next to the test goroutine (#203).
func TestUITestsUseQueueApp(t *testing.T) {
	files, err := filepath.Glob("*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no test files: %v", err)
	}
	for _, f := range files {
		if f == "uiqueue_test.go" {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			if strings.Contains(line, "test.NewTempApp(") || strings.Contains(line, "test.NewApp(") {
				t.Errorf("%s:%d: use newTestApp(t)", f, i+1)
			}
		}
	}
}
