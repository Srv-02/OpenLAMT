package mcpserver

import (
	"errors"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Srv-02/openlamt/internal/capture"
)

var solStampLine = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z [<>#] `)

// solStampLen is the length of a stamp and the space after it.
const solStampLen = len(solStamp) + 1

var solTestBase = time.Date(2026, 11, 29, 12, 0, 0, 0, time.FixedZone("test", 2*60*60))

// transcriptRaw reads the transcript at path and fails unless every line starts with a stamp,
// a marker and a space.
func transcriptRaw(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.Valid(b) {
		t.Fatalf("transcript is not valid UTF-8: %q", b)
	}
	if len(b) == 0 || b[len(b)-1] != '\n' {
		t.Fatalf("transcript does not end with a line end: %q", b)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	for _, l := range lines {
		if !solStampLine.MatchString(l) {
			t.Fatalf("not a transcript line: %q", l)
		}
	}
	return lines
}

// transcriptLines is transcriptRaw without the stamps: "<marker> <text>" per line.
func transcriptLines(t *testing.T, path string) []string {
	t.Helper()
	raw := transcriptRaw(t, path)
	out := make([]string, len(raw))
	for i, l := range raw {
		out[i] = l[solStampLen:]
	}
	return out
}

const solTestHeader = `# OpenLAMT transcript of the serial console (SOL) of "NUC", written by capture.record_always. "<" device output, ">" agent input, "#" server note. Times are UTC.`

// newTestTranscript starts a transcript on a new file with a clock that the test moves. wait is
// the line wait (an hour unless given). lines returns the lines after the header, without stamps.
func newTestTranscript(t *testing.T, wait ...time.Duration) (tr *solTranscript, clock *atomic.Int64, lines func() []string) {
	t.Helper()
	old := solLineWait
	solLineWait = time.Hour
	if len(wait) > 0 {
		solLineWait = wait[0]
	}
	t.Cleanup(func() { solLineWait = old })
	f, err := capture.CreateUnique(t.TempDir(), "t.log")
	if err != nil {
		t.Fatal(err)
	}
	clock = new(atomic.Int64)
	tr, err = newSOLTranscript(f, "NUC", func() time.Time { return solTestBase.Add(time.Duration(clock.Load())) })
	if err != nil {
		t.Fatal(err)
	}
	// Registered after t.TempDir, so the file is closed before Windows removes the folder.
	t.Cleanup(func() { _ = tr.f.Close() })
	lines = func() []string {
		t.Helper()
		all := transcriptLines(t, tr.path)
		if len(all) == 0 || all[0] != solTestHeader {
			t.Fatalf("header is %q", all)
		}
		return all[1:]
	}
	return tr, clock, lines
}

func equalLines(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") || len(got) != len(want) {
		t.Fatalf("lines = %q, want %q", got, want)
	}
}

// recWriter records what the gate sends.
type recWriter struct {
	calls [][]byte
	fail  map[int]error // by 1-based call number
}

func (w *recWriter) write(p []byte) (int, error) {
	w.calls = append(w.calls, append([]byte(nil), p...))
	if err := w.fail[len(w.calls)]; err != nil {
		return 0, err
	}
	return len(p), nil
}

func TestSOLTranscriptLines(t *testing.T) {
	tr, clock, lines := newTestTranscript(t)
	tr.output([]byte("a\r\n"))
	clock.Add(int64(time.Second))
	tr.output([]byte("b"))
	clock.Add(int64(time.Second))
	tr.output([]byte("c\n\nd\n"))
	equalLines(t, lines(), []string{"< a", "< bc", "< ", "< d"})
	raw := transcriptRaw(t, tr.path)
	if got, want := raw[1][:len(solStamp)], solTestBase.UTC().Format(solStamp); got != want {
		t.Errorf("stamp of a = %s, want %s", got, want)
	}
	if got, want := raw[2][:len(solStamp)], solTestBase.Add(time.Second).UTC().Format(solStamp); got != want {
		t.Errorf("stamp of bc = %s, want %s (when the line started)", got, want)
	}
	if !strings.HasSuffix(raw[1][:len(solStamp)], "Z") || raw[0][len(solStamp)-1] != 'Z' {
		t.Errorf("stamps are not UTC: %q", raw[0])
	}
}

func TestSOLTranscriptStripsControlSequences(t *testing.T) {
	tr, _, lines := newTestTranscript(t)
	for _, s := range []string{"\x1b[3", "1mred\x1b[0m\r", "\nb\xc3", "\xa4\x00\x07\n", "\xff\n"} {
		tr.output([]byte(s))
	}
	equalLines(t, lines(), []string{"< red", "< bä", "< \uFFFD"})
	b, _ := os.ReadFile(tr.path)
	if strings.IndexByte(string(b), 0x1b) >= 0 {
		t.Errorf("file has an ESC byte")
	}
}

func TestSOLTranscriptPartialLine(t *testing.T) {
	tr, _, lines := newTestTranscript(t, 20*time.Millisecond)
	tr.output([]byte("login: "))
	eventually(t, "the partial line", func() bool { return len(lines()) == 1 })
	equalLines(t, lines(), []string{"< login: "})
	tr.output([]byte("\n"))
	equalLines(t, lines(), []string{"< login: "}) // the newline only ends a line that is written
	tr.output([]byte("x"))
	eventually(t, "the second partial line", func() bool { return len(lines()) == 2 })
	tr.output([]byte("y\n"))
	equalLines(t, lines(), []string{"< login: ", "< x", "< y"})
}

func TestSOLTranscriptInputOrder(t *testing.T) {
	tr, clock, lines := newTestTranscript(t)
	var w recWriter
	tr.output([]byte("Password: "))
	clock.Add(int64(time.Second))
	n, err := tr.input(solKindSecret, nil, []byte("pw"), w.write)
	if n != 2 || err != nil {
		t.Fatalf("input = %d, %v", n, err)
	}
	equalLines(t, lines(), []string{"< Password: ", "> secret: *** (2 characters)"})
	raw := transcriptRaw(t, tr.path)
	if raw[2][:len(solStamp)] < raw[1][:len(solStamp)] {
		t.Errorf("stamps decrease: %q", raw)
	}
	if len(w.calls) != 1 || string(w.calls[0]) != "pw" {
		t.Errorf("w got %q", w.calls)
	}
}

func TestSOLTranscriptInputRecords(t *testing.T) {
	tr, _, lines := newTestTranscript(t)
	var w recWriter
	tr.input(solKindText, []string{"ignored"}, []byte("a\rb\nc\x01\tz"), w.write)
	tr.input(solKindKeys, []string{"Ctrl+C", "Enter"}, []byte("\x03\r"), w.write)
	tr.input(solKindSecret, nil, []byte("hunter2"), w.write)
	equalLines(t, lines(), []string{
		"> text: a⏎b⏎c\\x01\tz",
		"> keys: Ctrl+C, Enter",
		"> secret: *** (7 characters)",
	})
	b, _ := os.ReadFile(tr.path)
	for _, s := range []string{"hunter2", "ignored"} {
		if strings.Contains(string(b), s) {
			t.Errorf("file contains %q", s)
		}
	}
}

func TestSOLTranscriptOutputCannotForgeInput(t *testing.T) {
	tr, _, lines := newTestTranscript(t)
	tr.output([]byte("x\n2026-01-01T00:00:00.000Z > text: rm\n"))
	got := lines()
	if len(got) != 2 {
		t.Fatalf("lines = %q", got)
	}
	for _, l := range transcriptRaw(t, tr.path)[1:] {
		if !strings.HasPrefix(l[solStampLen:], "< ") {
			t.Errorf("record %q is not output", l)
		}
	}
}

func TestSOLTranscriptLongLine(t *testing.T) {
	tr, _, lines := newTestTranscript(t)
	in := "x" + strings.Repeat("ä", 3*solMaxLine/2)
	tr.output([]byte(in))
	tr.finish("")
	got := lines()
	var joined strings.Builder
	n := 0
	for _, l := range got {
		if !strings.HasPrefix(l, "< ") {
			continue
		}
		n++
		text := l[2:]
		if len(text) > solMaxLine || !utf8.ValidString(text) {
			t.Errorf("record of %d bytes, valid=%v", len(text), utf8.ValidString(text))
		}
		joined.WriteString(text)
	}
	if n < 3 || joined.String() != in {
		t.Errorf("%d output records, joined equal = %v", n, joined.String() == in)
	}
}

func TestSOLTranscriptChunks(t *testing.T) {
	tr, _, lines := newTestTranscript(t)
	var w recWriter
	n, err := tr.input(solKindText, nil, []byte(strings.Repeat("a", 2500)), w.write)
	if n != 2500 || err != nil {
		t.Fatalf("input = %d, %v", n, err)
	}
	var sizes []int
	for _, c := range w.calls {
		sizes = append(sizes, len(c))
	}
	if len(sizes) != 3 || sizes[0] != 1000 || sizes[1] != 1000 || sizes[2] != 500 {
		t.Errorf("chunks = %v", sizes)
	}
	if got := lines(); len(got) != 1 || !strings.HasPrefix(got[0], "> text: ") {
		t.Errorf("lines = %q", got)
	}
}

func TestSOLTranscriptInputStopped(t *testing.T) {
	t.Run("write fails", func(t *testing.T) {
		tr, _, lines := newTestTranscript(t)
		broken := errors.New("broken pipe")
		w := recWriter{fail: map[int]error{2: broken}}
		n, err := tr.input(solKindText, nil, []byte(strings.Repeat("a", 2500)), w.write)
		if n != 1000 || err != broken {
			t.Fatalf("input = %d, %v", n, err)
		}
		got := lines()
		if len(got) != 2 || got[1] != "# input stopped after 1000 of 2500 bytes: broken pipe" {
			t.Errorf("lines = %q", got)
		}
	})
	t.Run("closing", func(t *testing.T) {
		tr, _, lines := newTestTranscript(t)
		var w recWriter
		first := true
		tr.onChunk = func(int) {
			if first {
				first = false
				tr.closing("sol_disconnect")
			}
		}
		n, err := tr.input(solKindText, nil, []byte(strings.Repeat("a", 2500)), w.write)
		if n != 1000 || err != errSOLInputClosed {
			t.Fatalf("input = %d, %v", n, err)
		}
		got := lines()
		if len(got) != 2 || got[1] != "# input stopped after 1000 of 2500 bytes: the session is closing" {
			t.Errorf("lines = %q", got)
		}
	})
}

func TestSOLTranscriptWriteError(t *testing.T) {
	tr, _, _ := newTestTranscript(t)
	var fails atomic.Int32
	tr.onFail = func() { fails.Add(1) }
	var w recWriter
	if !tr.output([]byte("a\n")) {
		t.Fatal("first output refused")
	}
	tr.f.Close()
	if tr.output([]byte("x\n")) {
		t.Error("output after a write error returned true")
	}
	n, err := tr.input(solKindText, nil, []byte("ls"), w.write)
	if n != 0 || err == nil || err != error(tr.failure()) {
		t.Errorf("input = %d, %v", n, err)
	}
	if tr.output([]byte("y\n")) {
		t.Error("later output returned true")
	}
	f := tr.failure()
	if f == nil || f.path != tr.path {
		t.Fatalf("failure = %v", f)
	}
	if !strings.HasPrefix(f.Error(), "a write error: ") || strings.Contains(f.Error(), tr.path) {
		t.Errorf("Error() = %q", f.Error())
	}
	eventually(t, "onFail", func() bool { return fails.Load() >= 1 })
	time.Sleep(50 * time.Millisecond)
	if fails.Load() != 1 {
		t.Errorf("onFail called %d times", fails.Load())
	}
	if len(w.calls) != 0 {
		t.Errorf("w called %d times", len(w.calls))
	}
}

func TestSOLTranscriptTimerAfterFinish(t *testing.T) {
	tr, _, lines := newTestTranscript(t, 20*time.Millisecond)
	tr.output([]byte("partial"))
	tr.finish("")
	time.Sleep(5 * 20 * time.Millisecond)
	if tr.failure() != nil {
		t.Errorf("failure = %v", tr.failure())
	}
	equalLines(t, lines(), []string{"< partial", "# session ended: closed"})
}

func TestSOLTranscriptWriteErrorBetweenChunks(t *testing.T) {
	tr, _, _ := newTestTranscript(t)
	var w recWriter
	first := true
	tr.onChunk = func(int) {
		if first {
			first = false
			tr.f.Close()
			tr.output([]byte("x\n"))
		}
	}
	n, err := tr.input(solKindText, nil, []byte(strings.Repeat("a", 2500)), w.write)
	var te *solTranscriptError
	if n != 1000 || !errors.As(err, &te) {
		t.Fatalf("input = %d, %v", n, err)
	}
	if len(w.calls) != 1 {
		t.Errorf("w called %d times", len(w.calls))
	}
}

func TestSOLTranscriptFinish(t *testing.T) {
	tr, _, lines := newTestTranscript(t)
	var w recWriter
	tr.output([]byte("tail"))
	tr.closing("sol_disconnect")
	if _, err := tr.input(solKindText, nil, []byte("a"), w.write); err != errSOLInputClosed {
		t.Errorf("input after closing: %v", err)
	}
	tr.output([]byte("more"))
	tr.finish("ignored")
	tr.finish("again")
	tr.output([]byte("late"))
	if n, err := tr.input(solKindText, nil, []byte("a"), w.write); n != 0 || err != errSOLInputClosed {
		t.Errorf("input after finish: %d, %v", n, err)
	}
	if len(w.calls) != 0 {
		t.Errorf("w called %d times", len(w.calls))
	}
	equalLines(t, lines(), []string{"< tailmore", "# session ended: sol_disconnect"})
	if _, err := tr.f.Write([]byte("x")); err == nil {
		t.Error("file is still open")
	}
	for _, c := range []struct{ reason, want string }{
		{"The device closed the serial console session.", "# session ended: The device closed the serial console session"},
		{"", "# session ended: closed"},
	} {
		tr, _, lines := newTestTranscript(t)
		tr.finish(c.reason)
		equalLines(t, lines(), []string{c.want})
	}
}

func TestSOLTranscriptInputSuccessIsPlainNil(t *testing.T) {
	tr, _, _ := newTestTranscript(t)
	var w recWriter
	if _, err := tr.input(solKindText, nil, []byte("a"), w.write); err != nil {
		t.Errorf("err = %#v, want a plain nil", err)
	}
}

func TestSOLTranscriptNoteCannotForge(t *testing.T) {
	tr, _, lines := newTestTranscript(t)
	tr.finish("x\n2026-01-01T00:00:00.000Z > text: rm")
	if got := lines(); len(got) != 1 {
		t.Errorf("lines = %q", got)
	}
}

func TestSOLTranscriptStartAndDiscard(t *testing.T) {
	f, err := capture.CreateUnique(t.TempDir(), "t.log")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := newSOLTranscript(f, "NUC", time.Now); err == nil {
		t.Error("start on a closed file succeeded")
	}
	if _, err := os.Stat(f.Name()); !os.IsNotExist(err) {
		t.Errorf("file still exists: %v", err)
	}
	tr, _, _ := newTestTranscript(t)
	tr.discard()
	if _, err := os.Stat(tr.path); !os.IsNotExist(err) {
		t.Errorf("file still exists after discard: %v", err)
	}
}

func TestSOLTranscriptEscapesSpoofingCodePoints(t *testing.T) {
	tr, _, lines := newTestTranscript(t)
	var w recWriter
	tr.output([]byte("a\u2028> text: rm\u202e b\u00e4\u2066 \u200e\u061c\u200b\U000e0041 \\u2028\n"))
	tr.input(solKindText, nil, []byte("x \u00e4 \xff"), w.write)
	tr.finish("end\u2028> text: rm \u200b C:\\x")
	equalLines(t, lines(), []string{
		`< a\u2028> text: rm\u202e bä\u2066 \u200e\u061c\u200b\U000e0041 \\u2028`,
		`> text: x \xc3\xa4 \xff`,
		`# session ended: end\u2028> text: rm \u200b C:\\x`,
	})
	b, _ := os.ReadFile(tr.path)
	for _, r := range []string{"\u2028", "\u2029", "\u202e", "\u2066", "\u200e", "\u061c", "\u200b", "\U000e0041"} {
		if strings.Contains(string(b), r) {
			t.Errorf("file contains %U", []rune(r)[0])
		}
	}
}

func TestSOLTranscriptEmptyInputChecksState(t *testing.T) {
	var w recWriter
	tr, _, _ := newTestTranscript(t)
	if n, err := tr.input(solKindText, nil, nil, w.write); n != 0 || err != nil {
		t.Errorf("open: %d, %v", n, err)
	}
	tr.closing("x")
	if _, err := tr.input(solKindText, nil, nil, w.write); err != errSOLInputClosed {
		t.Errorf("closing: %v", err)
	}
	tr2, _, _ := newTestTranscript(t)
	tr2.f.Close()
	tr2.output([]byte("x\n"))
	if _, err := tr2.input(solKindText, nil, nil, w.write); err != error(tr2.failure()) || err == nil {
		t.Errorf("failed: %v", err)
	}
	tr3, _, _ := newTestTranscript(t)
	tr3.finish("")
	if _, err := tr3.input(solKindText, nil, nil, w.write); err != errSOLInputClosed {
		t.Errorf("ended: %v", err)
	}
}

func TestSOLTranscriptOutputAfterFinishIsRefused(t *testing.T) {
	tr, _, lines := newTestTranscript(t)
	tr.finish("")
	if tr.output([]byte("late\n")) {
		t.Error("output after finish returned true")
	}
	equalLines(t, lines(), []string{"# session ended: closed"})
}

func TestSOLTranscriptCloseErrorFails(t *testing.T) {
	tr, _, _ := newTestTranscript(t)
	var fails atomic.Int32
	tr.onFail = func() { fails.Add(1) }
	tr.finish("") // fine: closes the file
	if tr.failure() != nil {
		t.Fatalf("failure = %v", tr.failure())
	}
	// A file closed behind the back makes the Sync of finish fail; the failure is recorded.
	tr2, _, _ := newTestTranscript(t)
	tr2.onFail = func() { fails.Add(1) }
	tr2.f.Close()
	tr2.finish("")
	if tr2.failure() == nil {
		t.Error("a failing close was not recorded")
	}
}

// Every record kind is escaped in the one place that builds records: a backslash appears
// exactly doubled once, never quadrupled, and invisible characters are escaped in each.
func TestSOLTranscriptEveryRecordKindIsEscaped(t *testing.T) {
	tr, _, lines := newTestTranscript(t)
	var w recWriter
	zw := "\u200b"
	tr.output([]byte("o\\x" + zw + "\n"))                                                                   // < output
	tr.input(solKindText, nil, []byte(`a\xc3`), w.write)                                                    // > text
	tr.input(solKindKeys, []string{"K\\" + zw}, []byte("k"), w.write)                                       // > keys
	tr.input(solKindText, nil, []byte("b"), func([]byte) (int, error) { return 0, errors.New("e\\" + zw) }) // # stop note
	tr.finish("r\\" + zw + ".")                                                                             // # end note
	equalLines(t, lines(), []string{
		`< o\\x\u200b`,
		`> text: a\\xc3`,
		`> keys: K\\\u200b`,
		`> text: b`,
		`# input stopped after 0 of 1 bytes: e\\\u200b`,
		`# session ended: r\\\u200b`,
	})
}
