package mcpserver

import (
	"context"
	"errors"
	"strings"

	"github.com/Srv-02/openlamt/internal/favorites"
	"github.com/Srv-02/openlamt/internal/sol"
)

// The gate of capture.record_always for the serial console. Every byte the SOL tools send to a
// device passes solConn.send, the only code that writes to the raw *sol.Client: without
// capture.record_always it writes as before; with it, the input goes through
// solTranscript.input (sol_transcript.go), the locked check-and-send step, which refuses when
// the transcript failed, is closing or has ended, writes the input record and sends under the
// transcript's lock, so no change of the transcript falls between the check and the send.
// input gets the one write function of send for the call and never stores it. Nothing outside
// this file touches the fields of solConn or package sol beyond its sentinel errors, and in this
// file the one raw Write sits in send. TestSOLInputOnlyThroughTheGate checks that on the
// type-checked package: every expression and variable of this package that is or yields a
// *sol.Client, its conversions to interfaces, the methods of sol.Client and generic instances
// with the client in their type arguments. It does not look into other packages. This file, at
// the places the check allows, and solTranscript.input, which gets the write function and must
// not keep it, are the trusted base; review them as part of the gate.

// solOpener opens a SOL session to the host and user of fav with the consent code (may be
// empty). agreed: what the person in the MCP client agreed to turn on (see server.mayEnable).
type solOpener func(ctx context.Context, fav favorites.Favorite, code consentCode, agreed grant) (*solConn, []string, error)

// solConn is the SOL session of an entry. Only this file touches its fields
// (TestSOLInputOnlyThroughTheGate); input reaches the device through send alone.
type solConn struct {
	solRaw    *sol.Client
	solLog    *solTranscript // nil without capture.record_always
	solStrict bool           // capture.record_always
	solName   string         // favorite name, for messages
}

// newSOLConn makes the gate of client c; a failure of the transcript t closes c.
func newSOLConn(c *sol.Client, t *solTranscript, strict bool, device string) *solConn {
	if t != nil {
		t.onFail = func() { _ = c.Close() }
	}
	return &solConn{solRaw: c, solLog: t, solStrict: strict, solName: device}
}

// openSOL opens a SOL session to the device of fav: login check, consent with code. The WS-Man
// session is closed again; the SOL client has its own socket. Under capture.record_always the
// transcript starts first, before the device is touched: without it no session opens, and a
// session that does not open removes its new file again.
func (s *server) openSOL(ctx context.Context, fav favorites.Favorite, code consentCode, agreed grant) (*solConn, []string, error) {
	var t *solTranscript
	if s.cfg.RecordAlways {
		var err error
		if t, err = s.startTranscript(fav); err != nil {
			return nil, nil, errNoTranscript(err)
		}
	}
	discard := func() {
		if t != nil {
			t.discard()
		}
	}
	sess, warnings, err := s.openRedirection(ctx, fav, agreed)
	if err != nil {
		discard()
		return nil, nil, err
	}
	defer sess.Close()
	c, err := sess.OpenSOL(ctx, code)
	if err != nil {
		discard()
		return nil, nil, &redirOpenError{kind: "sol", err: s.offError(err, "sol_connect")}
	}
	return newSOLConn(c, t, s.cfg.RecordAlways, fav.DisplayName()), warnings, nil
}

// startTranscript creates the transcript of a new session of fav in the capture folder under
// the default name.
func (s *server) startTranscript(fav favorites.Favorite) (*solTranscript, error) {
	dir, err := s.captureDir("")
	if err != nil {
		return nil, err
	}
	f, err := s.createCapture(dir, "", fav.DisplayName(), "log")
	if err != nil {
		return nil, err
	}
	return newSOLTranscript(f, fav.DisplayName(), s.sol.now)
}

// errNoTranscript refuses sol_connect when the transcript of capture.record_always cannot start.
func errNoTranscript(why error) error {
	cause := why.Error()
	if isRefusal(why) {
		cause = explain(why)
	}
	return refuse("The server configuration writes a transcript of every serial console (SOL) session (capture.record_always), "+
		"and the transcript could not start: %s. No serial console session was opened.", strings.TrimSuffix(cause, "."))
}

// solFailedRefusal refuses input to a session whose transcript failed with te.
func solFailedRefusal(device string, te *solTranscriptError) error {
	return refuse("The serial console session of %q was closed because its transcript failed (%s); "+
		"the server configuration (capture.record_always) allows no serial console session without a transcript. "+
		"The transcript so far: %s. Nothing more was sent. Call sol_connect to open a new session with a new transcript.",
		device, te.Error(), te.path)
}

// send is the gate: it writes p to the device and returns the bytes sent. Under
// capture.record_always it refuses without a running transcript; kind says how the transcript
// records p, keys are the key names for solKindKeys.
func (c *solConn) send(p []byte, kind solInputKind, keys []string) (int, error) {
	write := func(b []byte) (int, error) { return c.solRaw.Write(b) }
	if !c.solStrict {
		return write(p)
	}
	if c.solLog == nil { // cannot happen: openSOL starts the transcript with the session
		return 0, refuse("The serial console session of %q has no transcript, and the server configuration (capture.record_always) "+
			"allows no input without one. Nothing was sent. Call sol_connect.", c.solName)
	}
	n, err := c.solLog.input(kind, keys, p, write)
	var te *solTranscriptError
	switch {
	case errors.As(err, &te):
		return n, solFailedRefusal(c.solName, te)
	case errors.Is(err, errSOLInputClosed):
		return n, solClosedRefusal(c.solName, n, len(p))
	}
	return n, err
}

// solClosedRefusal refuses input to a session that is closing or has ended; sent of total bytes
// went out before.
func solClosedRefusal(device string, sent, total int) error {
	if sent == 0 {
		return refuse("The serial console session of %q is closing or has ended. Nothing was sent. Call sol_connect to open it again.", device)
	}
	return refuse("The serial console session of %q is closing or has ended. %d of %d bytes were sent; nothing more was sent. "+
		"Call sol_connect to open it again.", device, sent, total)
}

func (c *solConn) Read(p []byte) (int, error) { return c.solRaw.Read(p) }
func (c *solConn) Done() <-chan struct{}      { return c.solRaw.Done() }
func (c *solConn) Err() error                 { return c.solRaw.Err() }

// The methods below are safe on a nil receiver (an entry before its first open).

// Close closes the client; nil for a nil receiver.
func (c *solConn) Close() error {
	if c == nil {
		return nil
	}
	return c.solRaw.Close()
}

// output records device output in the transcript; true without one. False: keep p out of the
// read buffer, the transcript does not hold it.
func (c *solConn) output(p []byte) bool {
	if c == nil || c.solLog == nil {
		return true
	}
	return c.solLog.output(p)
}

// closing turns the transcript's input off before the session ends; no-op without one.
func (c *solConn) closing(why string) {
	if c != nil && c.solLog != nil {
		c.solLog.closing(why)
	}
}

// finish ends the transcript after the last output; no-op without one.
func (c *solConn) finish(reason string) {
	if c != nil && c.solLog != nil {
		c.solLog.finish(reason)
	}
}

// transcript is the path of the transcript; "" without one.
func (c *solConn) transcript() string {
	if c == nil || c.solLog == nil {
		return ""
	}
	return c.solLog.path
}

// failure is the first write error of the transcript; nil without one.
func (c *solConn) failure() *solTranscriptError {
	if c == nil || c.solLog == nil {
		return nil
	}
	return c.solLog.failure()
}
