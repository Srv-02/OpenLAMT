package mcpserver

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Srv-02/openlamt/internal/favorites"
)

// confirmKey names the confirmation in the input requests of a tool call.
const confirmKey = "openlamt_confirm"

// confirm asks the person in the MCP client before the call of tool with the decoded input in
// runs on the device of fav, when the config requires it. It returns (nil, nil) when the call may
// go ahead and a result carrying the input request when the client has to ask first. The SDK
// turns that request into an elicitation (on older protocol versions the server sends it itself)
// and calls the handler again with the answer. A client without elicitation support and every
// answer but an accepted confirm:true refuse. The question is bound to the call (callState): an
// answer that comes back for another tool, with other arguments, or for a favorite that was
// renamed or now has another host, user or TLS setting is refused (#217). An answer counts once:
// its request state carries a nonce that the server takes when the answer comes back (#221).
func (s *server) confirm(req *mcp.CallToolRequest, fav favorites.Favorite, tool string, in any, message string) (*mcp.CallToolResult, error) {
	return s.confirmFor(req, fav, message, callKey(tool, in), staleCall)
}

// staleCall refuses an answer that was given for another call (see confirm).
const staleCall = "The arguments of the call or the favorite changed while the question was open, so the answer was for another call. " +
	"Nothing was sent to the device; call the tool again."

// confirmFor is confirm for an action on something that may change while the question is open
// (the mounted image, the file to mount). state names it; the question carries it, bound to the
// favorite, as the request state, and an answer whose request state is not the current one is
// refused with stale: the person agreed to something else.
func (s *server) confirmFor(req *mcp.CallToolRequest, fav favorites.Favorite, message, state, stale string) (*mcp.CallToolResult, error) {
	if !s.cfg.RequireClientConfirmation {
		return nil, nil
	}
	return s.ask(req, question{message: message, state: s.bindState(fav, state), stale: stale})
}

// secretNoTLSWarning is the warning for a secret text typed on a device without TLS.
const secretNoTLSWarning = "The connection to this device has no TLS. The text is sent unencrypted: anyone who captures it on " +
	"the network can read it."

// errSessionChanged refuses input whose call was checked for a session of the device of fav with
// another TLS state: the session of kind ("KVM", "serial console") was opened again meanwhile,
// now with tls. The no-TLS question and its warning were decided for the other state (#216).
func errSessionChanged(kind string, fav favorites.Favorite, tls bool) error {
	how := "without TLS"
	if tls {
		how = "with TLS"
	}
	return refuse("The %s session of %q changed while the call waited: it was opened again %s. Nothing was sent; call the tool again.",
		kind, fav.DisplayName(), how)
}

// confirmText is confirm for an input call (tool, input in) that sends keys, text or mouse
// events. A text the agent marked secret, typed on a device without TLS, asks regardless of
// require_client_confirmation, with the TLS warning, as the app asks before it sends a password
// without TLS (#37); a client that cannot ask gets a refusal. Otherwise it is confirm.
//
// tls is the TLS state of the connection that carries the input (the open session, not the
// favorite); the question is bound to it and to the call.
func (s *server) confirmText(req *mcp.CallToolRequest, fav favorites.Favorite, tool string, in any, what string, secret, tls bool) (*mcp.CallToolResult, error) {
	fav.UseTLS = tls
	msg := confirmMessage(what, fav)
	if !secret || tls {
		return s.confirm(req, fav, tool, in, msg)
	}
	return s.ask(req, question{message: msg + "\n\n" + secretNoTLSWarning, state: s.callState(tool, in, fav), noTLS: true, stale: staleCall})
}

// bindState is what a question about state on the device of fav is bound to: an HMAC over the
// favorite's name, host, user and TLS setting and state, with the server's own key. The request
// state of the question carries it together with a nonce (requestState).
func (s *server) bindState(fav favorites.Favorite, state string) string {
	mac := hmac.New(sha256.New, s.stateKey)
	for _, p := range []string{fav.DisplayName(), fav.Host, fav.Username, strconv.FormatBool(fav.UseTLS), state} {
		mac.Write([]byte(p))
		mac.Write([]byte{0})
	}
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// question is what ask puts to the person in the MCP client.
type question struct {
	message string
	state   string // what the answer is bound to (bindState); the request state carries it (requestState)
	stale   string // refusal for an answer whose question was bound to something else
	title   string // title of the checkbox; "" for "Run this action"
	// risk: the OpenLAMT app asks with an orange or red warning, so the question is asked even
	// without require_client_confirmation.
	risk bool
	// noTLS: the call sends a password or secret text over a connection without TLS. The app
	// asks before it does (#37), so the question is asked even without require_client_confirmation.
	noTLS bool
}

// ask puts q to the person in the MCP client. It returns (nil, nil) for an accepted confirm:true
// to a question bound to q.state that was not answered before, a result carrying the input
// request when the client has to ask first, and a refusal otherwise (also for a client without
// elicitation support). A handler calls it at most once per call (round): the answer counts once.
func (s *server) ask(req *mcp.CallToolRequest, q question) (*mcp.CallToolResult, error) {
	if _, answered, err := s.checkAnswer(req, q.stale, q.state); answered {
		return nil, err
	}
	if p := req.Session.InitializeParams(); p == nil || p.Capabilities == nil || p.Capabilities.Elicitation == nil {
		if q.noTLS {
			return nil, refuse("This call sends a password or secret text to a device whose connection has no TLS, so it travels " +
				"unencrypted. The OpenLAMT app asks before it does that, so a person has to confirm it in the MCP client, but this " +
				"MCP client cannot ask for confirmation (it does not support elicitation). Nothing was sent to the device. " +
				"Turn on TLS for the favorite, or make the change in the OpenLAMT app, or use an MCP client that supports elicitation.")
		}
		if q.risk {
			return nil, refuse("The OpenLAMT app asks before this change with a risk warning, so a person has to confirm it in the " +
				"MCP client, but this MCP client cannot ask for confirmation (it does not support elicitation). " +
				"Nothing was sent to the device. Make the change in the OpenLAMT app, or use an MCP client that supports elicitation.")
		}
		return nil, refuse("A question is required here (require_client_confirmation is on in the openlamt-mcp config), but this MCP client " +
			"cannot ask for confirmation (it does not support elicitation). Nothing was sent to the device.")
	}
	title := q.title
	if title == "" {
		title = "Run this action"
	}
	return &mcp.CallToolResult{RequestState: s.requestState(q.state), InputRequests: mcp.InputRequestMap{confirmKey: &mcp.ElicitParams{
		Message: q.message,
		RequestedSchema: &jsonschema.Schema{
			Type: "object",
			Properties: map[string]*jsonschema.Schema{
				"confirm": {Type: "boolean", Title: title, Description: "The AI agent asks to run this action on the device."},
			},
			Required: []string{"confirm"},
		},
	}}}, nil
}

// checkAnswer checks the answer to a confirmation that req carries; answered is false when it
// carries none. For an accepted confirm:true, i is the index of the binding in bindings its
// question was bound to. Every other answer is refused: one that is not an accepted
// confirm:true, one whose question was bound to none of bindings (stale), and one whose
// question was answered already or has expired. Whatever it says, the answer uses up its
// question first, so no answer counts twice (#221).
func (s *server) checkAnswer(req *mcp.CallToolRequest, stale string, bindings ...string) (i int, answered bool, err error) {
	resp, ok := req.Params.InputResponses[confirmKey]
	if !ok {
		return 0, false, nil
	}
	open := s.takeQuestion(req.Params.RequestState)
	if r, ok := resp.(*mcp.ElicitResult); !ok || r.Action != "accept" || r.Content["confirm"] != true {
		return 0, true, refuse("The action was not confirmed in the MCP client. Nothing was sent to the device.")
	}
	i, err = s.matchAnswer(req.Params.RequestState, open, stale, bindings...)
	return i, true, err
}

// answerUsed refuses an answer whose question was answered already or has expired (#221).
var answerUsed = fmt.Sprintf("The answer is for a question that was answered already or has expired (questions expire after %d minutes), "+
	"so it does not count again. Nothing was done; call the tool again.", int(questionTTL/time.Minute))

// requestState is the request state of a new question bound to binding (bindState): a fresh
// nonce, kept in s.questions until the answer comes back, and an HMAC over the nonce and
// binding with the server's own key.
func (s *server) requestState(binding string) string {
	nonce := s.questions.add()
	return nonce + "." + s.stateMAC(nonce, binding)
}

func (s *server) stateMAC(nonce, binding string) string {
	mac := hmac.New(sha256.New, s.stateKey)
	mac.Write([]byte(nonce))
	mac.Write([]byte{0})
	mac.Write([]byte(binding))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// answerFor checks the request state of an answer: i is the index of the binding in bindings
// its question was bound to. The answer uses up its question first, whatever comes next, so
// the same request state never counts twice, also not for an identical call or after a stale
// or declined answer (#221). A state bound to none of bindings is refused with stale; a
// question answered already or expired with answerUsed.
func (s *server) answerFor(state, stale string, bindings ...string) (int, error) {
	return s.matchAnswer(state, s.takeQuestion(state), stale, bindings...)
}

// takeQuestion takes the question whose request state is state out of the open questions and
// reports whether it was open (not answered before and not expired).
func (s *server) takeQuestion(state string) bool {
	nonce, _, ok := strings.Cut(state, ".")
	return ok && s.questions.take(nonce)
}

// matchAnswer is answerFor after takeQuestion: open says whether the question was still open.
func (s *server) matchAnswer(state string, open bool, stale string, bindings ...string) (int, error) {
	nonce, mac, ok := strings.Cut(state, ".")
	if ok {
		for i, b := range bindings {
			if hmac.Equal([]byte(mac), []byte(s.stateMAC(nonce, b))) {
				if !open {
					return 0, refuse("%s", answerUsed)
				}
				return i, nil
			}
		}
	}
	return 0, refuse("%s", stale)
}

// Open questions: an unanswered question is kept questionTTL long, which leaves a person time to
// answer (on older protocol versions the server waits for the answer itself), and at most
// maxOpenQuestions at a time, so an agent that asks without end cannot grow the server's memory.
// An agent that calls one tool at a time has one question open; when more are open, a new one
// drops the oldest, whose answer is then refused like an expired one.
const (
	questionTTL      = 30 * time.Minute
	maxOpenQuestions = 64
)

// openQuestions keeps the nonces of the questions that wait for their answer, each with its
// expiry. Taking a nonce removes it: each answer counts once.
type openQuestions struct {
	mu  sync.Mutex
	m   map[string]time.Time // nonce -> expiry
	now func() time.Time     // nil: time.Now; tests replace it
}

func (q *openQuestions) clock() time.Time {
	if q.now == nil {
		return time.Now()
	}
	return q.now()
}

// add keeps a new random nonce and returns it.
func (q *openQuestions) add() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	nonce := base64.RawURLEncoding.EncodeToString(b)
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.clock()
	if q.m == nil {
		q.m = map[string]time.Time{}
	}
	for n, exp := range q.m {
		if !now.Before(exp) {
			delete(q.m, n)
		}
	}
	for len(q.m) >= maxOpenQuestions {
		oldest, first := "", time.Time{}
		for n, exp := range q.m {
			if oldest == "" || exp.Before(first) {
				oldest, first = n, exp
			}
		}
		delete(q.m, oldest)
	}
	q.m[nonce] = now.Add(questionTTL)
	return nonce
}

// take removes nonce and reports whether it was kept and has not expired.
func (q *openQuestions) take(nonce string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	exp, ok := q.m[nonce]
	delete(q.m, nonce)
	return ok && q.clock().Before(exp)
}

// visible shows text in a confirmation prompt as it is, so a control or format character
// cannot hide or reorder what the person reads: line breaks as ⏎, tabs as ⇥, carriage returns
// as ␍, other C0 controls and DEL as their control pictures, C1 controls and format characters
// (bidi overrides, zero-width characters) as <U+XXXX>.
func visible(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString("⏎")
		case r == '\t':
			b.WriteString("⇥")
		case r == '\r':
			b.WriteString("␍")
		case r < 0x20:
			b.WriteRune(0x2400 + r)
		case r == 0x7f:
			b.WriteString("␡")
		case r >= 0x80 && r <= 0x9f, unicode.Is(unicode.Cf, r):
			fmt.Fprintf(&b, "<U+%04X>", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// maxQuoted is how many characters of an agent's value an error message repeats.
const maxQuoted = 40

// Limits of what the action log and stderr keep of a call: maxLogged characters of the device
// name the agent sent, maxLoggedMessage of a message or error text (a backstop: the texts
// quote agent values shortened already).
const (
	maxLogged        = 80
	maxLoggedMessage = 2000
)

// shorten cuts s after max characters and says how long it was, so a huge value cannot flood
// the action log or stderr.
func shorten(s string, max int) string {
	i, n := 0, 0
	for i < len(s) && n < max {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
		n++
	}
	if i == len(s) {
		return s
	}
	return s[:i] + fmt.Sprintf("… (%d characters)", utf8.RuneCountInString(s))
}

// quoteShort quotes a value the agent sent, for an error message and so for the action log: Go
// quoting (control and format characters escaped), at most maxQuoted characters, then the
// length, so a huge or crafted value cannot flood the log or hide in it.
func quoteShort(s string) string {
	n := utf8.RuneCountInString(s)
	if n <= maxQuoted {
		return strconv.Quote(s)
	}
	return strconv.Quote(string([]rune(s)[:maxQuoted])) + fmt.Sprintf("… (%d characters)", n)
}
