package amt

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	client "github.com/device-management-toolkit/go-wsman-messages/v2/pkg/wsman/client"
)

// ErrIPv6Unsupported is returned for IPv6 literal hosts (the WS-Man library builds URLs without brackets).
var ErrIPv6Unsupported = errors.New("IPv6 literal hosts are not supported")

// ConnectTimeout bounds TCP connect and TLS handshake, so an unreachable device fails fast
// instead of waiting for the operating system's connect timeout (about 75 s on macOS).
const ConnectTimeout = 10 * time.Second

// IdleConnTimeout closes kept-alive WS-Man sockets that nobody used for this long. It is the
// safety net for sockets that return to the pool after the window closed (a running power action).
const IdleConnTimeout = 90 * time.Second

// Connect builds a Device. With UseTLS and an empty Fingerprint it fetches the server
// fingerprint (ConnectTimeout) and asks prompt once; declining returns ErrTrustDeclined.
// With a configured pin the server certificate is checked right away (same deadline), so a
// changed certificate fails here with *FingerprintMismatchError, before any action is confirmed.
// A device that refuses the handshake like old AMT firmware is probed with legacy encryption
// (see LegacyPrompt); cfg.LegacyEncryption counts only together with a pin. No WS-Man call is
// made here.
func Connect(ctx context.Context, cfg Config, prompt TrustPrompt) (*Device, error) {
	if strings.Contains(cfg.Host, ":") {
		return nil, ErrIPv6Unsupported
	}

	fp, legacy := "", false
	if cfg.UseTLS {
		var err error
		if fp, legacy, err = resolvePin(ctx, cfg, prompt); err != nil {
			return nil, err
		}
	}
	cfg.LegacyEncryption = legacy
	dev := &Device{}
	dev.setClient(cfg, fp)
	return dev, nil
}

// newTransport returns the HTTP transport for cfg; with TLS it accepts only the pin fp.
func newTransport(cfg Config, fp string) (*http.Transport, *tls.Config) {
	dial := cfg.dialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: ConnectTimeout}).DialContext
	}
	transport := &http.Transport{DialContext: dial, TLSHandshakeTimeout: ConnectTimeout,
		IdleConnTimeout: IdleConnTimeout}
	var tlsCfg *tls.Config
	if cfg.UseTLS {
		tlsCfg = tlsConfigFor(cfg.Host, fp, cfg.LegacyEncryption)
		transport.TLSClientConfig = tlsCfg
	}
	return transport, tlsCfg
}

// newClient returns a Digest WS-Man client for cfg's login over transport.
func newClient(cfg Config, transport http.RoundTripper) *client.Target {
	return client.NewWsman(client.Parameters{
		Target:    cfg.Host,
		Username:  cfg.Username,
		Password:  cfg.Password,
		UseDigest: true,
		UseTLS:    cfg.UseTLS,
		Transport: transport,
	})
}

// setClient builds transport and WS-Man client for cfg and pin fp. The library keeps the login
// of a client private, so a changed login or pin needs a new client.
func (d *Device) setClient(cfg Config, fp string) {
	transport, tlsCfg := newTransport(cfg, fp)
	d.msgs = messagesFor(newClient(cfg, transport))
	d.cfg, d.fingerprint, d.tlsCfg, d.transport = cfg, fp, tlsCfg, transport
}

// relogin switches the device to cfg and pin fp after an accepted change of its own login or
// certificate. Idle sockets of the old client are closed; open KVM, SOL and IDE-R sessions keep
// their own sockets. A device built on a test client (no transport) only takes the values.
func (d *Device) relogin(cfg Config, fp string) {
	if d.transport == nil {
		d.cfg, d.fingerprint = cfg, fp
		return
	}
	old := d.transport
	d.setClient(cfg, fp)
	old.CloseIdleConnections()
}

// tlsConfigFor is the pinned TLS config Connect uses for WS-Man and OpenKVM, OpenSOL and
// OpenIDER for redirection; legacy adds legacy encryption (see tlsConfig).
func tlsConfigFor(host, fp string, legacy bool) *tls.Config {
	c := tlsConfig(legacy)
	c.VerifyConnection = pinVerifier(host, fp)
	return c
}

// resolvePin returns the normalized pin: the configured one, or the one the user confirms (TOFU),
// and whether the connection uses legacy encryption: the stored consent (only with a pin) or the
// one the user gives now after a probe found a device that only supports it.
func resolvePin(parent context.Context, cfg Config, prompt TrustPrompt) (string, bool, error) {
	pinned := strings.TrimSpace(cfg.Fingerprint) != ""
	var pin string
	if pinned {
		var err error
		if pin, err = NormalizeFingerprint(cfg.Fingerprint); err != nil {
			return "", false, err
		}
	}
	legacy := pinned && cfg.LegacyEncryption
	ctx, cancel := context.WithTimeout(parent, ConnectTimeout)
	defer cancel()
	fp, err := fetchFingerprint(ctx, cfg.Address(), legacy, cfg.dialContext)
	if err != nil {
		if legacy {
			return "", false, err
		}
		return resolveLegacy(parent, cfg, pin, prompt, err)
	}
	if pinned {
		if fp != pin {
			return "", false, &FingerprintMismatchError{Host: cfg.Host, Expected: pin, Actual: fp}
		}
		return pin, legacy, nil
	}
	if prompt == nil {
		return "", false, ErrTrustDeclined
	}
	ok, err := prompt.ConfirmFingerprint(cfg.Host, fp)
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, ErrTrustDeclined
	}
	return fp, false, nil
}

// resolveLegacy follows a default handshake that failed with herr: when a probe finds a device
// that only supports legacy encryption, it asks prompt (a LegacyPrompt) whether to allow it, on
// first contact together with the certificate. Otherwise it returns herr.
func resolveLegacy(ctx context.Context, cfg Config, pin string, prompt TrustPrompt, herr error) (string, bool, error) {
	fp, info, ok, err := legacyProbe(ctx, cfg.Address(), cfg.Host, pin, cfg.dialContext, herr)
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, herr
	}
	lp, can := prompt.(LegacyPrompt)
	if !can {
		return "", false, &LegacyRequiredError{Host: cfg.Host, Info: info, Fingerprint: fp}
	}
	var yes bool
	if pin != "" { // the probe checked the pin
		yes, err = lp.ConfirmLegacy(cfg.Host, info)
	} else {
		yes, err = lp.ConfirmTrustLegacy(cfg.Host, fp, info)
	}
	if err != nil {
		return "", false, err
	}
	if !yes {
		return "", false, ErrTrustDeclined
	}
	return fp, true, nil
}
