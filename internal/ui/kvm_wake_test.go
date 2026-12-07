package ui

import (
	"bytes"
	"testing"
	"time"

	"github.com/Srv-02/openlamt/internal/amt"
	"github.com/Srv-02/openlamt/internal/kvm"
	"github.com/Srv-02/openlamt/internal/kvm/kvmtest"
)

// keysPerConnection returns the key messages (type 4) the server received, grouped by
// connection: every session starts with SetEncodings (type 2).
func keysPerConnection(srv *kvmtest.Server) [][][]byte {
	var out [][][]byte
	for _, m := range srv.ClientMessages() {
		switch m[0] {
		case 2:
			out = append(out, nil)
		case 4:
			if len(out) > 0 {
				out[len(out)-1] = append(out[len(out)-1], m)
			}
		}
	}
	return out
}

// setWakePlan shortens the wake plan for one test: F15 at 0, 1, 2 and 3 times step, Control
// at 4 steps; the timeout leaves a slow runner a second.
func setWakePlan(t *testing.T, step time.Duration) {
	t.Helper()
	old := wakePlan
	wakePlan = kvm.WakePlan{Keys: []time.Duration{0, step, 2 * step, 3 * step}, Ctrl: 4 * step, Timeout: 4*step + time.Second}
	t.Cleanup(func() { wakePlan = old })
}

func isKeyPair(keys [][]byte, sym uint32) bool {
	return len(keys) == 2 && bytes.Equal(keys[0], keyMsg(sym, true)) && bytes.Equal(keys[1], keyMsg(sym, false))
}

// isWakePair reports one wake key F15, pressed and released.
func isWakePair(keys [][]byte) bool { return isKeyPair(keys, 0xffcc) }

// isWakeThrice reports three wake keys, each pressed and released: a screen with a picture.
func isWakeThrice(keys [][]byte) bool {
	return len(keys) == 6 && isWakePair(keys[:2]) && isWakePair(keys[2:4]) && isWakePair(keys[4:])
}

// isWakeSequence reports the whole wake sequence of a black screen: F15 four times, then
// Control once, each pressed and released.
func isWakeSequence(keys [][]byte) bool {
	if len(keys) != 10 {
		return false
	}
	for i := 0; i < 8; i += 2 {
		if !isWakePair(keys[i : i+2]) {
			return false
		}
	}
	return isKeyPair(keys[8:], 0xffe3)
}

// "Connect KVM" to a black (sleeping) screen presses the wake key F15 at the first frame and
// three times more, then Control once (kvm.Wake); that is no local input and leaves the idle
// timeout alone.
func TestKVMConnectWakesBlackScreen(t *testing.T) {
	setWakePlan(t, 20*time.Millisecond)
	h := newKVMDevice(t, &sessionFake{}, kvmtest.Options{Updates: [][]byte{blackUpdate(128, 64)}})
	h.d.wake = wakeScreen
	h.d.idleTimeout = func() time.Duration { return time.Hour }
	h.connect(t, true)
	last := h.d.lastInput
	waitInput(t, h.srv, 10)
	uiSleep(150 * time.Millisecond)
	if keys := keysPerConnection(h.srv); len(keys) != 1 || !isWakeSequence(keys[0]) {
		t.Fatalf("keys %x", keys)
	}
	if n := len(inputMessages(h.srv)); n != 10 {
		t.Fatalf("%d input messages", n)
	}
	if !h.d.lastInput.Equal(last) {
		t.Fatal("the wake counted as input for the idle timeout")
	}
	h.disconnect(t)
}

// A screen that shows a picture gets the first three wake keys only.
func TestKVMConnectWakeStopsAtPicture(t *testing.T) {
	setWakePlan(t, 20*time.Millisecond)
	h := newKVMDevice(t, &sessionFake{}, kvmtest.Options{})
	h.d.wake = wakeScreen
	h.connect(t, true)
	waitInput(t, h.srv, 6)
	uiSleep(150 * time.Millisecond)
	if keys := keysPerConnection(h.srv); len(keys) != 1 || !isWakeThrice(keys[0]) {
		t.Fatalf("keys %x", keys)
	}
	h.disconnect(t)
}

// A session that ends before the second wake key gets no more.
func TestKVMDisconnectBeforeSecondWakeSendsNoMore(t *testing.T) {
	setWakePlan(t, 500*time.Millisecond)
	h := newKVMDevice(t, &sessionFake{}, kvmtest.Options{Updates: [][]byte{blackUpdate(128, 64)}})
	h.d.wake = wakeScreen
	h.connect(t, true)
	// Disconnect only after the first wake has arrived: the wake goroutine starts at the same
	// first frame as the disconnect, and a Close between its press and release cuts the pair.
	waitInput(t, h.srv, 2)
	h.disconnect(t)
	uiSleep(700 * time.Millisecond)
	if keys := keysPerConnection(h.srv); len(keys) != 1 || !isWakePair(keys[0]) {
		t.Fatalf("keys %x", keys)
	}
}

// Automatic reconnects (AMT drops a black session after about 31 s) send no wake: otherwise
// the host would never fall asleep again while the window is open.
func TestKVMReconnectDoesNotWakeScreen(t *testing.T) {
	setReconnect(t, 50*time.Millisecond, 10*time.Millisecond)
	setWakePlan(t, 10*time.Millisecond)
	h := newKVMDevice(t, &sessionFake{St: amt.Status{AMTVersion: "16.1.25"}},
		kvmtest.Options{Updates: [][]byte{blackUpdate(128, 64)}, UpdatesPerConn: true, CloseAfter: 150 * time.Millisecond, CloseConns: 2})
	h.d.wake = wakeScreen
	h.d.idleTimeout = func() time.Duration { return time.Hour }
	snaps := snapshots(h)
	tapKVM(h.d)
	next(t, snaps) // opened
	recv(t, h.frames)
	for i := 1; i <= 2; i++ {
		if s := next(t, snaps); !s.reconnecting {
			t.Fatalf("drop %d: %+v", i, s)
		}
		if s := next(t, snaps); s.client == nil {
			t.Fatalf("reconnect %d: %+v", i, s)
		}
		recv(t, h.frames) // every reconnected session gets its first frame
	}
	uiSleep(100 * time.Millisecond)
	keys := keysPerConnection(h.srv)
	if len(keys) != 3 || !isWakeSequence(keys[0]) || len(keys[1]) != 0 || len(keys[2]) != 0 {
		t.Fatalf("keys per connection %x", keys)
	}
	tapKVM(h.d)
	next(t, snaps)
}
