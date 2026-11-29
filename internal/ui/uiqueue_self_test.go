package ui

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"github.com/Srv-02/openlamt/internal/ui/style"
)

func posted(q *uiQueue) int { q.mu.Lock(); defer q.mu.Unlock(); return len(q.pending) }

// waitQueued waits, without running callbacks, until n callbacks are queued in q.
func waitQueued(t *testing.T, q *uiQueue, n int) {
	t.Helper()
	for end := time.Now().Add(uiTimeout); posted(q) < n; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d callbacks posted, want %d", posted(q), n)
		}
	}
}

// waitPosted waits, without running callbacks, until n callbacks are queued.
func waitPosted(t *testing.T, n int) {
	t.Helper()
	waitQueued(t, uiq, n)
}

func TestUIQueueRunsDoOnTestGoroutine(t *testing.T) {
	newTestApp(t)
	var ran atomic.Bool
	go fyne.Do(func() { ran.Store(true) })
	waitPosted(t, 1)
	if ran.Load() {
		t.Fatal("callback ran on the posting goroutine")
	}
	uiDrain()
	if !ran.Load() {
		t.Fatal("uiDrain did not run the callback")
	}
}

func TestUIQueueDoAndWaitBlocksUntilRun(t *testing.T) {
	newTestApp(t)
	var ran atomic.Bool
	returned := make(chan struct{})
	go func() { fyne.DoAndWait(func() { ran.Store(true) }); close(returned) }()
	waitPosted(t, 1)
	select {
	case <-returned:
		t.Fatal("DoAndWait returned before its callback ran")
	case <-time.After(20 * time.Millisecond):
	}
	take(t, returned)
	if !ran.Load() {
		t.Fatal("callback did not run")
	}
}

// A fyne.Do from the test goroutine is queued too, and a nested one runs behind what is queued.
func TestUIQueueNestedDoRunsInOrder(t *testing.T) {
	newTestApp(t)
	var got []int
	fyne.Do(func() { got = append(got, 1); fyne.Do(func() { got = append(got, 3) }); got = append(got, 2) })
	if len(got) != 0 {
		t.Fatalf("ran before the drain: %v", got)
	}
	uiDrain()
	if !slices.Equal(got, []int{1, 2, 3}) {
		t.Fatalf("order %v", got)
	}
}

func TestUIQueueAfterTestEnd(t *testing.T) {
	var pendingRan atomic.Bool
	var d fyne.Driver
	t.Run("test", func(t *testing.T) {
		newTestApp(t)
		d = fyne.CurrentApp().Driver()
		fyne.Do(func() { pendingRan.Store(true) }) // never drained by the test
	})
	if !pendingRan.Load() || uiq != nil {
		t.Fatalf("pending callback ran %v, queue left %v", pendingRan.Load(), uiq != nil)
	}
	if _, queued := fyne.CurrentApp().(*queueApp); queued {
		t.Fatal("the queue app outlived its test")
	}
	done := make(chan struct{})
	go func() { d.DoFromGoroutine(func() {}, true); close(done) }() // the closed queue runs inline
	take(t, done)
}

// A callback that ends the goroutine (t.Fatal in a hook) must leave the queue closed and
// release the callers of DoAndWait behind it.
func TestUIQueueCloseSurvivesGoexit(t *testing.T) {
	q := &uiQueue{ready: make(chan struct{}, 1)}
	q.post(func() { runtime.Goexit() }, false)
	waiter := make(chan struct{})
	go func() { q.post(func() { t.Error("callback behind the exit ran") }, true); close(waiter) }()
	waitQueued(t, q, 2)
	closer := make(chan struct{})
	go func() { defer close(closer); q.close() }()
	take(t, closer)
	take(t, waiter)
	ran := false
	q.post(func() { ran = true }, true)
	if !ran {
		t.Fatal("closed queue did not run inline")
	}
}

func TestUIQueueReleasesWaiterAtTestEnd(t *testing.T) {
	returned := make(chan struct{})
	t.Run("test", func(t *testing.T) {
		newTestApp(t)
		go func() { fyne.DoAndWait(func() {}); close(returned) }()
		waitPosted(t, 1)
	})
	take(t, returned)
}

func TestUIQueuePanicReleasesWaiter(t *testing.T) {
	newTestApp(t)
	returned := make(chan struct{})
	go func() { fyne.DoAndWait(func() { panic("boom") }); close(returned) }()
	waitPosted(t, 1)
	func() { defer func() { _ = recover() }(); uiDrain() }()
	take(t, returned)
}

func TestUIQueueAppKeepsTestAppBehaviour(t *testing.T) {
	a := newTestApp(t)
	w := test.NewTempWindow(t, widget.NewLabel("x"))
	if fyne.CurrentApp() != a || !slices.Contains(a.Driver().AllWindows(), w) || a.Driver().CanvasForObject(w.Content()) != w.Canvas() {
		t.Fatal("window not created in the wrapped app")
	}
	a.Settings().SetTheme(style.Theme{})
	if _, ok := a.Settings().Theme().(style.Theme); !ok {
		t.Fatalf("theme %T", a.Settings().Theme())
	}
	q := uiq
	b := newTestApp(t)                                    // device_chrome_test.go builds two apps in one test
	fyne.SetCurrentApp(variantApp{b, theme.VariantLight}) // shot_series_test.go wraps the app again
	t.Cleanup(func() { fyne.SetCurrentApp(b) })
	var ran bool
	before := posted(q)
	fyne.Do(func() { ran = true })
	if ran || uiq != q || posted(q) != before+1 {
		t.Fatalf("second or re-wrapped app left the queue: ran %v, posted %d", ran, posted(q))
	}
}

func TestWaitHelpers(t *testing.T) {
	ch := make(chan int, 1)
	go func() { ch <- 7 }() // no queue yet: the helpers only wait
	if v := take(t, ch); v != 7 {
		t.Fatalf("got %d", v)
	}
	if _, ok := takeWithin(ch, 10*time.Millisecond); ok {
		t.Fatal("value from an empty channel")
	}
	newTestApp(t)
	n := 0 // touched by callbacks only: they run on this goroutine
	go fyne.Do(func() { n++; ch <- 8 })
	if v := take(t, ch); v != 8 || n != 1 {
		t.Fatalf("got %d, n %d", v, n)
	}
	go fyne.Do(func() { n++ })
	waitFor(t, func() bool { return n == 2 })
	// Deterministic: the callback is queued before the sleep starts, so only a uiSleep that
	// runs the queue can have executed it when it returns.
	posted := make(chan struct{})
	n0 := n
	go func() { fyne.Do(func() { n++ }); close(posted) }()
	<-posted
	uiSleep(50 * time.Millisecond * raceScale)
	if n != n0+1 {
		t.Fatal("uiSleep did not run the queued callback")
	}
	n0 = n
	start := time.Now()
	time.AfterFunc(10*time.Millisecond, func() { fyne.Do(func() { n++ }) })
	uiSleep(50 * time.Millisecond)
	if time.Since(start) < 50*time.Millisecond {
		t.Fatalf("uiSleep returned after %v", time.Since(start))
	}
	// The timer may fire late on a loaded runner: wait for it instead of assuming 10 ms.
	waitFor(t, func() bool { return n == n0+1 })
	full := make(chan struct{}, 1)
	signal(full)
	signal(full) // must not block
	var rec errRecorder
	errs := make(chan error, 1)
	hook(&rec, errs, errors.New("first"))
	if len(full) != 1 || len(errs) != 1 || len(rec) != 0 {
		t.Fatalf("len %d, errs %d, reported %v", len(full), len(errs), rec)
	}
	hook(&rec, errs, errors.New("second")) // must not block, must report
	if len(errs) != 1 || len(rec) != 1 || !strings.Contains(rec[0], "hook channel full") {
		t.Fatalf("errs %d, reported %v", len(errs), rec)
	}
}

type errRecorder []string

func (r *errRecorder) Errorf(format string, args ...any) {
	*r = append(*r, fmt.Sprintf(format, args...))
}

// Race regression test for #203; it only means something under -race (local race_run and
// the CI job race-ui). With Fyne's own test driver (test.NewTempApp) it fails there: the
// goroutines lay out a ThemeOverride while the test goroutine does, on Fyne's
// unsynchronized theme stack.
func TestUIQueueSerializesBackgroundLayout(t *testing.T) {
	newTestApp(t)
	box := container.NewThemeOverride(widget.NewLabel("x"), style.Theme{})
	test.NewTempWindow(t, box)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				fyne.DoAndWait(func() { _ = box.MinSize() })
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	for {
		_ = box.MinSize()
		if _, ok := takeWithin(done, time.Millisecond); ok {
			return
		}
	}
}
