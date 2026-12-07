package amt

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Legacy encryption (issue #244): AMT firmware up to CSME 15.0.2x offers only RSA key exchange
// for TLS, AMT 11 and older partly only TLS 1.0 or 1.1. Go no longer offers either by default.
// With the person's consent for one device (Config.LegacyEncryption), OpenLAMT adds them to its
// offer. The offer still starts with Go's default suites and goes up to TLS 1.3: the device picks,
// so a device that can do better still negotiates TLS 1.3 or ECDHE, and the downgrade protection
// of TLS (the Finished messages, the downgrade sentinel of TLS 1.3) stays in place. The pin is
// checked on every connection as before.

// legacySuites are the RSA key exchange suites old AMT firmware speaks, added to Go's default
// suites in legacy mode. Never RC4, 3DES or NULL.
var legacySuites = []uint16{
	tls.TLS_RSA_WITH_AES_128_GCM_SHA256,
	tls.TLS_RSA_WITH_AES_128_CBC_SHA,
	tls.TLS_RSA_WITH_AES_256_CBC_SHA,
}

// tlsConfig is the TLS config of a connection to a device, without any certificate check: the
// callers set VerifyConnection (the pin) or send nothing secret. legacy adds the RSA key exchange
// suites and TLS 1.0 and 1.1 to Go's defaults; MaxVersion stays Go's default.
func tlsConfig(legacy bool) *tls.Config {
	// AMT certificates cannot be checked against system CAs; the pin replaces chain verification.
	c := &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}
	if legacy {
		c.MinVersion = tls.VersionTLS10
		for _, s := range tls.CipherSuites() {
			c.CipherSuites = append(c.CipherSuites, s.ID)
		}
		c.CipherSuites = append(c.CipherSuites, legacySuites...)
	}
	return c
}

// LegacyTLSConfig returns the TLS config of legacy encryption. It checks no certificate: use it
// only for a connection that sends nothing secret (the banner of a network scan).
func LegacyTLSConfig() *tls.Config { return tlsConfig(true) }

// LegacyInfo describes the connection of a device that only supports legacy encryption, as a
// probe with legacy encryption negotiated it.
type LegacyInfo struct {
	Version     uint16 // negotiated TLS version (tls.VersionTLS10 …)
	CipherSuite uint16 // negotiated cipher suite
	// AMTVersion is the version from the HTTP Server header, read without signing in ("12.0.95");
	// a hint only, empty when the device does not name one.
	AMTVersion string
}

// OldVersion reports whether the connection uses a TLS version below 1.2.
func (i LegacyInfo) OldVersion() bool { return i.Version < tls.VersionTLS12 }

// Connection names version and cipher suite, e.g. "TLS 1.2 · TLS_RSA_WITH_AES_128_GCM_SHA256".
func (i LegacyInfo) Connection() string {
	return tls.VersionName(i.Version) + " · " + tls.CipherSuiteName(i.CipherSuite)
}

// usesLegacy reports whether a connection negotiated what only legacy mode offers: a TLS version
// below 1.2 or RSA key exchange.
func usesLegacy(cs tls.ConnectionState) bool {
	return cs.Version < tls.VersionTLS12 || strings.HasPrefix(tls.CipherSuiteName(cs.CipherSuite), "TLS_RSA_")
}

// LegacyPrompt is implemented by a TrustPrompt that can also allow legacy encryption (the app).
// Without it, a device that only supports legacy encryption and has no stored consent fails with
// *LegacyRequiredError: openlamt-mcp and the background status check never ask.
type LegacyPrompt interface {
	// ConfirmTrustLegacy replaces ConfirmFingerprint on first contact with a device that only
	// supports legacy encryption: yes pins fp and allows legacy encryption together.
	ConfirmTrustLegacy(host, fp string, info LegacyInfo) (bool, error)
	// ConfirmLegacy asks whether to allow legacy encryption for a device that presented its
	// pinned certificate.
	ConfirmLegacy(host string, info LegacyInfo) (bool, error)
}

// LegacyRequiredError reports a device that only supports legacy encryption when nobody allowed
// it for this connection.
type LegacyRequiredError struct {
	Host string
	Info LegacyInfo
	// Fingerprint is the certificate the probe saw (normalized). With a pin it matches the pin;
	// without one it is unchecked, for a person to confirm (openlamt-mcp trust).
	Fingerprint string
}

func (e *LegacyRequiredError) Error() string {
	return fmt.Sprintf("%s only supports legacy encryption (%s)", e.Host, e.Info.Connection())
}

// refusedByOldFirmware reports whether a failed handshake looks like a device that does not speak
// the current TLS settings: the device answered with the alert "handshake failure" or "protocol
// version not supported", or it chose a TLS version below 1.2. Anything else (bad record MAC, a
// timeout, a reset) is no reason to try legacy encryption.
func refusedByOldFirmware(err error) bool {
	if err == nil {
		return false
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "remote error" && op.Err != nil {
		// crypto/tls keeps the alert type unexported; its text is stable.
		switch op.Err.Error() {
		case "tls: handshake failure", "tls: protocol version not supported":
			return true
		}
		return false
	}
	// A server without TLS 1.2 answers with an older version; the client then aborts locally.
	return strings.Contains(err.Error(), "tls: server selected unsupported protocol version")
}

// probeLegacy connects to addr with legacy encryption, after the default handshake failed with
// refusedByOldFirmware. With a pin, VerifyConnection checks it before anything is sent. It never
// sends credentials: when the connection uses legacy encryption it reads the Server header of
// "GET /" for the AMT version. old is false when the device negotiated current encryption.
func probeLegacy(ctx context.Context, addr, host, pin string, dial dialFunc) (fp string, info LegacyInfo, old bool, err error) {
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	conn, err := dial(ctx, "tcp", addr)
	if err != nil {
		return "", LegacyInfo{}, false, err
	}
	defer conn.Close()
	cfg := tlsConfig(true)
	if pin != "" {
		cfg.VerifyConnection = pinVerifier(host, pin)
	}
	tc := tls.Client(conn, cfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		return "", LegacyInfo{}, false, err
	}
	cs := tc.ConnectionState()
	if len(cs.PeerCertificates) == 0 {
		return "", LegacyInfo{}, false, errors.New("no peer certificate presented")
	}
	fp = fingerprintOf(cs.PeerCertificates[0].Raw)
	info = LegacyInfo{Version: cs.Version, CipherSuite: cs.CipherSuite}
	if !usesLegacy(cs) {
		return fp, info, false, nil
	}
	info.AMTVersion = serverVersion(ctx, tc, host)
	return fp, info, true, nil
}

// maxBannerBytes caps what serverVersion reads: the status line and the headers.
const maxBannerBytes = 16 << 10

var amtVersionRE = regexp.MustCompile(`\d+(?:\.\d+)+`)

// serverVersion sends "GET /" without credentials over c and returns the version of the Server
// header ("Intel(R) Active Management Technology 12.0.95" gives "12.0.95"); empty when there is
// none or the request fails.
func serverVersion(ctx context.Context, c net.Conn, host string) string {
	deadline := time.Now().Add(ConnectTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = c.SetDeadline(deadline)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
	if err != nil {
		return ""
	}
	req.Host = host
	req.Header.Set("User-Agent", "OpenLAMT")
	req.Header.Set("Connection", "close")
	if err := req.Write(c); err != nil {
		return ""
	}
	resp, err := http.ReadResponse(bufio.NewReader(io.LimitReader(c, maxBannerBytes)), req)
	if err != nil {
		return ""
	}
	resp.Body.Close()
	server := resp.Header.Get("Server")
	if !strings.Contains(strings.ToLower(server), "intel") {
		return ""
	}
	return amtVersionRE.FindString(server)
}

// legacyProbe runs probeLegacy after the default handshake to addr failed with err and returns
// the result when the device only supports legacy encryption; ok is false otherwise and the
// caller reports err. A probe that finds a certificate other than the pin returns the
// *FingerprintMismatchError instead.
func legacyProbe(parent context.Context, addr, host, pin string, dial dialFunc, err error) (fp string, info LegacyInfo, ok bool, perr error) {
	if !refusedByOldFirmware(err) {
		return "", LegacyInfo{}, false, nil
	}
	ctx, cancel := context.WithTimeout(parent, ConnectTimeout)
	defer cancel()
	fp, info, old, perr := probeLegacy(ctx, addr, host, pin, dial)
	var mm *FingerprintMismatchError
	if errors.As(perr, &mm) {
		return "", LegacyInfo{}, false, mm
	}
	if perr != nil || !old {
		return "", LegacyInfo{}, false, nil
	}
	return fp, info, true, nil
}
