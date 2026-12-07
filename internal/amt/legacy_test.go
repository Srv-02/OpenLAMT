package amt

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// legacyCert is a self-signed RSA certificate: RSA key exchange needs an RSA key.
var legacyCert = sync.OnceValue(func() tls.Certificate {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "device.example.com"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, k.Public(), k)
	if err != nil {
		panic(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
})

// oldAMTTLS is the TLS of AMT 11.8 to CSME 15.0.2x: TLS 1.2 with RSA key exchange only.
func oldAMTTLS() *tls.Config {
	return &tls.Config{Certificates: []tls.Certificate{legacyCert()}, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12,
		CipherSuites: legacySuites}
}

// tls10TLS is the TLS of older AMT: TLS 1.0 only, AES-CBC with RSA key exchange.
func tls10TLS() *tls.Config {
	return &tls.Config{Certificates: []tls.Certificate{legacyCert()}, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS10,
		CipherSuites: []uint16{tls.TLS_RSA_WITH_AES_128_CBC_SHA}}
}

// legacyServer is an AMT test server whose TLS is srv. It answers with the Server header of AMT
// 12 and records the requests that carried credentials and those that did not.
type legacyServer struct {
	*httptest.Server
	mu                sync.Mutex
	anonymous, signed int
}

func newLegacyServer(t *testing.T, srv *tls.Config) *legacyServer {
	t.Helper()
	ls := &legacyServer{}
	inner := amtHandler("admin", "secret-1", statusRoutes())
	ls.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ls.mu.Lock()
		if r.Header.Get("Authorization") == "" {
			ls.anonymous++
		} else {
			ls.signed++
		}
		ls.mu.Unlock()
		w.Header().Set("Server", "Intel(R) Active Management Technology 12.0.95")
		inner.ServeHTTP(w, r)
	}))
	ls.TLS = srv
	ls.StartTLS()
	t.Cleanup(ls.Close)
	return ls
}

func (ls *legacyServer) counts() (anonymous, signed int) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.anonymous, ls.signed
}

func (ls *legacyServer) fp() string { return fingerprintOf(legacyCert().Certificate[0]) }

// legacyPrompt records the questions of a LegacyPrompt and answers them with answer.
type legacyPrompt struct {
	answer             bool
	trust, legacy, fps int
	fp                 string
	info               LegacyInfo
}

func (p *legacyPrompt) ConfirmFingerprint(string, string) (bool, error) {
	p.fps++
	return p.answer, nil
}
func (p *legacyPrompt) ConfirmTrustLegacy(_, fp string, info LegacyInfo) (bool, error) {
	p.trust++
	p.fp, p.info = fp, info
	return p.answer, nil
}
func (p *legacyPrompt) ConfirmLegacy(_ string, info LegacyInfo) (bool, error) {
	p.legacy++
	p.info = info
	return p.answer, nil
}

func TestLegacyTLSConfig(t *testing.T) {
	def := tlsConfig(false)
	if def.MinVersion != tls.VersionTLS12 || def.CipherSuites != nil || def.MaxVersion != 0 || !def.InsecureSkipVerify {
		t.Fatalf("default config changed: %+v", def)
	}
	c := LegacyTLSConfig()
	if c.MinVersion != tls.VersionTLS10 || c.MaxVersion != 0 {
		t.Fatalf("versions %x-%x, want TLS 1.0 up to Go's maximum", c.MinVersion, c.MaxVersion)
	}
	for _, s := range tls.CipherSuites() {
		if !slices.Contains(c.CipherSuites, s.ID) {
			t.Errorf("default suite %s missing: legacy mode must never offer less", s.Name)
		}
	}
	for _, s := range legacySuites {
		if !slices.Contains(c.CipherSuites, s) {
			t.Errorf("legacy suite %s missing", tls.CipherSuiteName(s))
		}
	}
	for _, s := range c.CipherSuites {
		name := tls.CipherSuiteName(s)
		if strings.Contains(name, "RC4") || strings.Contains(name, "3DES") || strings.Contains(name, "NULL") {
			t.Errorf("weak suite %s offered", name)
		}
	}
	if len(c.CipherSuites) != len(tls.CipherSuites())+len(legacySuites) {
		t.Errorf("%d suites, want the defaults and %d legacy ones", len(c.CipherSuites), len(legacySuites))
	}
}

// handshake connects cli to a TLS server with srv and returns the client's state.
func handshake(t *testing.T, srv, cli *tls.Config) (tls.ConnectionState, error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		tc := tls.Server(c, srv)
		if tc.Handshake() == nil {
			_ = tc.SetReadDeadline(time.Now().Add(time.Second))
			_, _ = tc.Read(make([]byte, 1)) // the client's Finished (TLS 1.3)
		}
	}()
	c, err := tls.Dial("tcp", ln.Addr().String(), cli)
	if err != nil {
		return tls.ConnectionState{}, err
	}
	defer c.Close()
	_, _ = c.Write([]byte("x"))
	return c.ConnectionState(), nil
}

// TestLegacyConfigKeepsModernCrypto: legacy mode is no downgrade for a device that can do better.
func TestLegacyConfigKeepsModernCrypto(t *testing.T) {
	cert := []tls.Certificate{legacyCert()}
	modern := &tls.Config{Certificates: cert}
	st, err := handshake(t, modern, LegacyTLSConfig())
	if err != nil || st.Version != tls.VersionTLS13 {
		t.Fatalf("TLS 1.3 server: %s %v", tls.VersionName(st.Version), err)
	}
	both := &tls.Config{Certificates: cert, MaxVersion: tls.VersionTLS12,
		CipherSuites: append([]uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}, legacySuites...)}
	st, err = handshake(t, both, LegacyTLSConfig())
	if err != nil || st.CipherSuite != tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256 || usesLegacy(st) {
		t.Fatalf("TLS 1.2 server with ECDHE and RSA: %s %v", tls.CipherSuiteName(st.CipherSuite), err)
	}
}

func TestLegacyConfigReachesOldFirmware(t *testing.T) {
	for name, srv := range map[string]*tls.Config{"TLS 1.2 RSA": oldAMTTLS(), "TLS 1.0": tls10TLS()} {
		if _, err := handshake(t, srv, tlsConfig(false)); !refusedByOldFirmware(err) {
			t.Errorf("%s: default config: %v, want a refusal that starts the probe", name, err)
		}
		st, err := handshake(t, srv, LegacyTLSConfig())
		if err != nil || !usesLegacy(st) {
			t.Errorf("%s: legacy config: %s %v", name, tls.CipherSuiteName(st.CipherSuite), err)
		}
	}
}

// oldServerHello answers every ClientHello with a TLS 1.0 ServerHello, as a TLS stack without
// TLS 1.2 does; the Go client then aborts locally.
func oldServerHello(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = c.Read(make([]byte, 4096))
				body := append([]byte{0x03, 0x01}, make([]byte, 32)...) // version, random
				body = append(body, 0x00, 0x00, 0x2f, 0x00)             // no session id, AES128-SHA, no compression
				msg := append([]byte{0x02, 0x00, 0x00, byte(len(body))}, body...)
				_, _ = c.Write(append([]byte{0x16, 0x03, 0x01, 0x00, byte(len(msg))}, msg...))
				_, _ = c.Read(make([]byte, 64))
			}()
		}
	}()
	return ln.Addr().String()
}

func TestRefusedByOldFirmware(t *testing.T) {
	addr := oldServerHello(t)
	c, err := tls.Dial("tcp", addr, tlsConfig(false))
	if err == nil {
		c.Close()
	}
	if !refusedByOldFirmware(err) {
		t.Errorf("TLS 1.0 ServerHello: %v", err)
	}
	for _, err := range []error{
		nil,
		io.EOF,
		&net.OpError{Op: "read", Err: errors.New("connection reset by peer")},
		&net.OpError{Op: "remote error", Err: errors.New("tls: bad record MAC")},
		&net.OpError{Op: "remote error", Err: errors.New("tls: bad certificate")},
		context.DeadlineExceeded,
		errors.New("tls: downgrade attempt detected, possibly due to a MitM attack or a broken middlebox"),
	} {
		if refusedByOldFirmware(err) {
			t.Errorf("%v starts the probe", err)
		}
	}
	for _, alert := range []string{"tls: handshake failure", "tls: protocol version not supported"} {
		if !refusedByOldFirmware(&net.OpError{Op: "remote error", Err: errors.New(alert)}) {
			t.Errorf("%s does not start the probe", alert)
		}
	}
}

func legacyCfg(ls *legacyServer) Config {
	return Config{Host: "device.example.com", Username: "admin", Password: "secret-1", UseTLS: true, dialContext: dialTo(ls.Server)}
}

func TestConnect_LegacyFirstContact(t *testing.T) {
	ls := newLegacyServer(t, oldAMTTLS())
	p := &legacyPrompt{answer: true}
	d, err := Connect(context.Background(), legacyCfg(ls), p)
	if err != nil {
		t.Fatal(err)
	}
	if p.trust != 1 || p.fps != 0 || p.legacy != 0 || p.fp != ls.fp() {
		t.Fatalf("questions: %+v", p)
	}
	if p.info.Version != tls.VersionTLS12 || !strings.HasPrefix(tls.CipherSuiteName(p.info.CipherSuite), "TLS_RSA_") || p.info.AMTVersion != "12.0.95" {
		t.Fatalf("info %+v (%s)", p.info, p.info.Connection())
	}
	if anon, signed := ls.counts(); anon != 1 || signed != 0 {
		t.Fatalf("before the login: %d requests without and %d with credentials, want the probe's GET only", anon, signed)
	}
	if !d.LegacyEncryption() || d.Fingerprint() != ls.fp() {
		t.Fatalf("legacy %v, fingerprint %s", d.LegacyEncryption(), d.Fingerprint())
	}
	// WS-Man, KVM, SOL and IDE-R share this config: pinned and with legacy encryption.
	if d.tlsCfg.MinVersion != tls.VersionTLS10 || d.tlsCfg.VerifyConnection == nil || !slices.Contains(d.tlsCfg.CipherSuites, tls.TLS_RSA_WITH_AES_128_CBC_SHA) {
		t.Fatalf("device TLS config %+v", d.tlsCfg)
	}
	if st, err := d.Status(); err != nil || st.AMTVersion != "16.1.25" {
		t.Fatalf("%+v %v", st, err)
	}
}

func TestConnect_LegacyTLS10(t *testing.T) {
	ls := newLegacyServer(t, tls10TLS())
	p := &legacyPrompt{answer: true}
	d, err := Connect(context.Background(), legacyCfg(ls), p)
	if err != nil || p.trust != 1 || !p.info.OldVersion() {
		t.Fatalf("%v %+v", err, p)
	}
	if _, err := d.Status(); err != nil {
		t.Fatal(err)
	}
}

func TestConnect_LegacyDeclined(t *testing.T) {
	ls := newLegacyServer(t, oldAMTTLS())
	p := &legacyPrompt{answer: false}
	d, err := Connect(context.Background(), legacyCfg(ls), p)
	if !errors.Is(err, ErrTrustDeclined) || d != nil || p.trust != 1 {
		t.Fatalf("%v %+v", err, p)
	}
	if _, signed := ls.counts(); signed != 0 {
		t.Fatal("credentials sent")
	}
}

func TestConnect_LegacyPinnedAsksOnce(t *testing.T) {
	ls := newLegacyServer(t, oldAMTTLS())
	cfg := legacyCfg(ls)
	cfg.Fingerprint = ls.fp()
	p := &legacyPrompt{answer: true}
	d, err := Connect(context.Background(), cfg, p)
	if err != nil || p.legacy != 1 || p.trust != 0 || p.fps != 0 || !d.LegacyEncryption() {
		t.Fatalf("%v %+v", err, p)
	}
	if _, err := d.Status(); err != nil {
		t.Fatal(err)
	}
	// With the stored consent nobody is asked and nothing is probed.
	cfg.LegacyEncryption = true
	before, _ := ls.counts()
	d, err = Connect(context.Background(), cfg, noPrompt(t))
	if err != nil || !d.LegacyEncryption() {
		t.Fatal(err)
	}
	if after, _ := ls.counts(); after != before {
		t.Fatal("probed despite the stored consent")
	}
}

// TestConnect_LegacyConsentNeedsPin: a consent without a pin does not count; first contact asks
// for both.
func TestConnect_LegacyConsentNeedsPin(t *testing.T) {
	ls := newLegacyServer(t, oldAMTTLS())
	cfg := legacyCfg(ls)
	cfg.LegacyEncryption = true
	p := &legacyPrompt{answer: true}
	if _, err := Connect(context.Background(), cfg, p); err != nil || p.trust != 1 {
		t.Fatalf("%v %+v", err, p)
	}
}

func TestConnect_LegacyWithoutPrompt(t *testing.T) {
	ls := newLegacyServer(t, oldAMTTLS())
	cfg := legacyCfg(ls)
	cfg.Fingerprint = ls.fp()
	var le *LegacyRequiredError
	for _, prompt := range []TrustPrompt{nil, promptFunc(func(string, string) (bool, error) { return true, nil })} {
		_, err := Connect(context.Background(), cfg, prompt)
		if !errors.As(err, &le) || le.Fingerprint != ls.fp() || le.Info.AMTVersion != "12.0.95" {
			t.Fatalf("%v", err)
		}
	}
	if _, signed := ls.counts(); signed != 0 {
		t.Fatal("credentials sent")
	}
}

func TestConnect_LegacyProbeChecksPin(t *testing.T) {
	ls := newLegacyServer(t, oldAMTTLS())
	cfg := legacyCfg(ls)
	cfg.Fingerprint = strings.Repeat("00", 32)
	p := &legacyPrompt{answer: true}
	_, err := Connect(context.Background(), cfg, p)
	var mm *FingerprintMismatchError
	if !errors.As(err, &mm) || mm.Actual != ls.fp() || p.legacy+p.trust != 0 {
		t.Fatalf("%v %+v", err, p)
	}
	if anon, signed := ls.counts(); anon+signed != 0 {
		t.Fatal("the probe sent a request to a certificate other than the pin")
	}
	// The stored consent checks the pin as well.
	cfg.LegacyEncryption = true
	if _, err := Connect(context.Background(), cfg, p); !errors.As(err, &mm) {
		t.Fatal(err)
	}
}

// TestConnect_ProbeFindsModernCrypto: a probe that negotiates current crypto asks nothing and
// reports the original error.
func TestConnect_ProbeFindsModernCrypto(t *testing.T) {
	var n atomic.Int32
	srv := &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		if n.Add(1) == 1 { // the first handshake fails like old firmware
			return oldAMTTLS(), nil
		}
		return &tls.Config{Certificates: []tls.Certificate{legacyCert()}}, nil
	}}
	ls := newLegacyServer(t, srv)
	p := &legacyPrompt{answer: true}
	_, err := Connect(context.Background(), legacyCfg(ls), p)
	if !refusedByOldFirmware(err) || p.trust+p.legacy+p.fps != 0 || n.Load() != 2 {
		t.Fatalf("%v %+v handshakes=%d", err, p, n.Load())
	}
}

// TestConnect_NoProbeAfterOtherErrors: a connection closed in the handshake is no reason to
// try legacy encryption.
func TestConnect_NoProbeAfterOtherErrors(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			c.Close()
		}
	}()
	cfg := Config{Host: "device.example.com", UseTLS: true,
		dialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, ln.Addr().String())
		}}
	p := &legacyPrompt{answer: true}
	if _, err := Connect(context.Background(), cfg, p); err == nil || p.trust+p.legacy+p.fps != 0 {
		t.Fatalf("%v %+v", err, p)
	}
	if accepted.Load() != 1 {
		t.Fatalf("%d connections, want no probe", accepted.Load())
	}
}

func TestFetchFingerprint_Legacy(t *testing.T) {
	ls := newLegacyServer(t, oldAMTTLS())
	_, err := FetchFingerprint(context.Background(), ls.Listener.Addr().String())
	var le *LegacyRequiredError
	if !errors.As(err, &le) || le.Fingerprint != ls.fp() || le.Host != "127.0.0.1" || le.Info.AMTVersion != "12.0.95" {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(le.Error(), "legacy encryption (TLS 1.2 · TLS_RSA_") {
		t.Fatalf("error text %q", le.Error())
	}
}

func TestServerVersion(t *testing.T) {
	for header, want := range map[string]string{
		"Intel(R) Active Management Technology 12.0.95": "12.0.95",
		"Intel(R) AMT 7.1.20.1100":                      "7.1.20.1100",
		"Intel(R) AMT":                                  "",
		"nginx/1.25.3":                                  "",
	} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Server", header)
		}))
		c, err := net.Dial("tcp", ts.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		if got := serverVersion(context.Background(), c, "device.example.com"); got != want {
			t.Errorf("%q: %q, want %q", header, got, want)
		}
		c.Close()
		ts.Close()
	}
}
