package mcpserver

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// solLineWait is how long an unfinished output line (a prompt) waits for its line end before it
// is written. A variable for tests; newSOLTranscript copies it into the transcript.
var solLineWait = 2 * time.Second

const (
	solStamp     = "2006-01-02T15:04:05.000Z" // of now().UTC()
	solMaxLine   = 8192                       // text bytes of one output record
	solGateChunk = 1000                       // bytes per DATA_TO_HOST message
)

// errSOLInputClosed means the transcript no longer takes input: the session is closing or ended.
var errSOLInputClosed = errors.New("sol transcript: input closed")

// solInputKind says how the gate records input.
type solInputKind int

const (
	solKindText   solInputKind = iota // "text: " and the bytes sent
	solKindSecret                     // "secret: *** (<len(p)> characters)"
	solKindKeys                       // "keys: " and the key names of the caller
)

// solTranscriptError is the first write error of a transcript. Its text carries no path.
type solTranscriptError struct {
	path string
	err  error
}

func (e *solTranscriptError) Error() string {
	cause := e.err
	var pe *fs.PathError
	if errors.As(cause, &pe) {
		cause = pe.Err
	}
	return "a write error: " + cause.Error()
}

func (e *solTranscriptError) Unwrap() error { return e.err }

// solTranscript is the text file of one serial console session: device output ("<"), agent
// input (">") and server notes ("#"), one record per line, each with a UTC time stamp. The
// gate (input) and the pump (output) share mu, so the order in the file is the order on the wire.
type solTranscript struct {
	mu              sync.Mutex
	f               *os.File // set once and never reassigned; finish and discard close it
	path            string
	now             func() time.Time
	wait            time.Duration       // solLineWait when the transcript started
	pend            []byte              // raw output consoleText held back
	line            []byte              // text of the output line that has not ended
	lineAt          time.Time           // when its first byte arrived
	flushed         bool                // part of the current line was written already
	timer           *time.Timer         // the one timer: Reset when a line starts, Stop when it ends
	inputOff, ended bool                //
	why             string              // set by closing
	err             *solTranscriptError // set by the first write error
	onFail          func()              // called once, without mu, in a new goroutine
	onChunk         func(sent int)      // tests: after each chunk, without mu
}

// newSOLTranscript writes the header into f; on error it closes and removes f.
func newSOLTranscript(f *os.File, device string, now func() time.Time) (*solTranscript, error) {
	t := &solTranscript{f: f, path: f.Name(), now: now, wait: solLineWait}
	t.timer = time.AfterFunc(t.wait, t.flushLine)
	t.timer.Stop()
	var buf []byte
	buf = appendSOLRecord(buf, now(), '#', fmt.Sprintf("OpenLAMT transcript of the serial console (SOL) of %q, written by capture.record_always. "+
		`"<" device output, ">" agent input, "#" server note. Times are UTC.`, device))
	if _, err := f.Write(buf); err != nil {
		_ = f.Close()
		_ = os.Remove(t.path)
		return nil, err
	}
	return t, nil
}

// appendSOLRecord adds "<stamp> <marker> <text>\n". text has no line end.
func appendSOLRecord(buf []byte, at time.Time, marker byte, text string) []byte {
	buf = append(buf, at.UTC().Format(solStamp)...)
	buf = append(buf, ' ', marker, ' ')
	buf = append(buf, text...)
	return append(buf, '\n')
}

// solNote makes text safe for a "#" record: no control characters, so no second record.
func solNote(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || r == ' ' || r == ' ' {
			return ' '
		}
		return r
	}, s)
}

// write writes b once. The first error is kept and starts onFail. mu is held.
func (t *solTranscript) write(b []byte) bool {
	if t.err != nil {
		return false
	}
	if len(b) == 0 {
		return true
	}
	if _, err := t.f.Write(b); err != nil {
		t.err = &solTranscriptError{path: t.path, err: err}
		if t.onFail != nil {
			go t.onFail()
		}
		return false
	}
	return true
}

// takeText feeds console text into the line state and appends the records that end or fill up.
// mu is held.
func (t *solTranscript) takeText(buf []byte, text string, at time.Time) []byte {
	for text != "" {
		seg, rest, ended := strings.Cut(text, "\n")
		text = rest
		if seg != "" {
			if len(t.line) == 0 {
				t.lineAt = at
				t.timer.Reset(t.wait)
			}
			t.line = append(t.line, seg...)
			for len(t.line) > solMaxLine {
				cut := solMaxLine
				for cut > 0 && !utf8.RuneStart(t.line[cut]) {
					cut--
				}
				buf = appendSOLRecord(buf, t.lineAt, '<', string(t.line[:cut]))
				t.line = append(t.line[:0], t.line[cut:]...)
				t.lineAt = at
				t.flushed = true
				t.timer.Reset(t.wait)
			}
		}
		if !ended {
			break
		}
		t.timer.Stop()
		if len(t.line) > 0 || !t.flushed {
			if len(t.line) == 0 {
				t.lineAt = at
			}
			buf = appendSOLRecord(buf, t.lineAt, '<', string(t.line))
		}
		t.line, t.flushed = t.line[:0], false
	}
	return buf
}

// flushPartial writes the unfinished output line as a record; its rest follows as the next one.
// mu is held.
func (t *solTranscript) flushPartial(buf []byte) []byte {
	if len(t.line) == 0 {
		return buf
	}
	buf = appendSOLRecord(buf, t.lineAt, '<', string(t.line))
	t.line, t.flushed = t.line[:0], true
	t.timer.Stop()
	return buf
}

// flushLine is the timer: a prompt that waited long enough is written.
func (t *solTranscript) flushLine() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ended || t.err != nil || len(t.line) == 0 {
		return
	}
	t.write(t.flushPartial(nil))
}

// output takes console output from the pump. It returns false once the transcript failed (also
// when this very write failed): the pump then keeps p out of the read buffer.
func (t *solTranscript) output(p []byte) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.err != nil {
		return false
	}
	if t.ended {
		return true
	}
	t.pend = append(t.pend, p...)
	text, used, _ := consoleText(t.pend, len(t.pend), false)
	t.pend = append(t.pend[:0], t.pend[used:]...)
	return t.write(t.takeText(nil, text, t.now())) && t.err == nil
}

// solInputText is the text of a "text:" record: CR and LF as a symbol, tab kept, every other
// byte outside printable ASCII as \xNN.
func solInputText(p []byte) string {
	var b strings.Builder
	for _, c := range p {
		switch {
		case c == '\r' || c == '\n':
			b.WriteString("⏎")
		case c == '\t' || (c >= 0x20 && c < 0x7f):
			b.WriteByte(c)
		default:
			b.WriteString(`\x`)
			if c < 0x10 {
				b.WriteByte('0')
			}
			b.WriteString(strconv.FormatUint(uint64(c), 16))
		}
	}
	return b.String()
}

// input is the locked check-and-send step of the gate: the record first, then p in chunks of
// solGateChunk through write, which it never stores. keys is used for solKindKeys only. It
// returns the bytes sent; the error is t.err, errSOLInputClosed or that of write.
func (t *solTranscript) input(kind solInputKind, keys []string, p []byte, write func([]byte) (int, error)) (int, error) {
	sent, recorded := 0, false
	var stop error
	for sent < len(p) && stop == nil {
		chunk := p[sent:min(sent+solGateChunk, len(p))]
		t.mu.Lock()
		switch {
		case t.err != nil:
			err := t.err
			t.mu.Unlock()
			return sent, err
		case t.inputOff || t.ended:
			stop = errSOLInputClosed
		case !recorded:
			var text string
			switch kind {
			case solKindSecret:
				text = fmt.Sprintf("secret: *** (%d characters)", len(p))
			case solKindKeys:
				text = "keys: " + solNote(strings.Join(keys, ", "))
			default:
				text = "text: " + solInputText(p)
			}
			at := t.now()
			buf := t.flushPartial(nil)
			buf = appendSOLRecord(buf, at, '>', text)
			if !t.write(buf) {
				err := t.err
				t.mu.Unlock()
				return sent, err
			}
			recorded = true
		}
		if stop == nil {
			n, err := write(chunk)
			sent += n
			switch {
			case err != nil:
				stop = err
			case n < len(chunk):
				stop = io.ErrShortWrite
			}
		}
		t.mu.Unlock()
		if stop == nil && t.onChunk != nil {
			t.onChunk(sent)
		}
	}
	if stop == nil {
		return sent, nil
	}
	if recorded {
		reason := stop.Error()
		if stop == errSOLInputClosed {
			reason = "the session is closing"
		}
		t.mu.Lock()
		if t.err == nil && !t.ended {
			t.write(appendSOLRecord(nil, t.now(), '#',
				solNote(fmt.Sprintf("input stopped after %d of %d bytes: %s", sent, len(p), reason))))
		}
		t.mu.Unlock()
	}
	return sent, stop
}

// closing turns input off; output is still recorded until finish.
func (t *solTranscript) closing(why string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.inputOff = true
	if t.why == "" {
		t.why = why
	}
}

// finish writes the rest of the output and the end note and closes the file. Later calls do
// nothing. why of closing wins over reason.
func (t *solTranscript) finish(reason string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ended {
		return
	}
	t.ended = true
	t.timer.Stop()
	defer func() { _ = t.f.Close() }()
	if t.err != nil {
		return
	}
	now := t.now()
	text, _, _ := consoleText(t.pend, len(t.pend), true)
	t.pend = nil
	buf := t.takeText(nil, text, now)
	buf = t.flushPartial(buf)
	why := t.why
	if why == "" {
		why = reason
	}
	why = strings.TrimSuffix(solNote(why), ".")
	if why == "" {
		why = "closed"
	}
	buf = appendSOLRecord(buf, now, '#', "session ended: "+why)
	if t.write(buf) {
		if err := t.f.Sync(); err != nil && t.err == nil {
			t.err = &solTranscriptError{path: t.path, err: err}
			if t.onFail != nil {
				go t.onFail()
			}
		}
	}
}

// discard closes and removes the file; for a session that never opened.
func (t *solTranscript) discard() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ended = true
	t.timer.Stop()
	_ = t.f.Close()
	_ = os.Remove(t.path)
}

// failure is the first write error, or nil.
func (t *solTranscript) failure() *solTranscriptError {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}
