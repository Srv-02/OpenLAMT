// Package amt holds the AMT connection configuration and device operations.
package amt

import (
	"context"
	"errors"
	"net"
)

// ErrIncompleteResponse marks a WS-Man answer that lacks the expected element.
var ErrIncompleteResponse = errors.New("device response lacks expected data")

const (
	PortTLS   = "16993"
	PortPlain = "16992"

	RedirectionPortTLS   = "16995"
	RedirectionPortPlain = "16994"
)

// Config describes how to reach one AMT device.
type Config struct {
	Host        string
	Username    string
	Password    string
	UseTLS      bool
	Fingerprint string // hex SHA-256 of the pinned leaf certificate; empty = not pinned yet
	// LegacyEncryption allows legacy encryption (TLS 1.0 and 1.1, RSA key exchange) for this
	// device, as old AMT firmware needs it (see tlsConfig). It counts only together with
	// Fingerprint; Connect sets it on the device's config when the person allowed it meanwhile.
	LegacyEncryption bool

	// NeverEnable forbids switching a redirection feature on: OpenKVM, OpenSOL and OpenIDER
	// fail with *RedirectionOffError instead of writing when the listener, KVM, SOL or IDE-R is
	// off. openlamt-mcp sets it in read_only mode; the app never does.
	NeverEnable bool
	// NeverEnableListener forbids switching only the redirection listener (the redirection port)
	// on: OpenKVM, OpenSOL and OpenIDER fail with *RedirectionOffError{Feature: "redirection"}
	// when it is off, but may still switch their feature on. openlamt-mcp sets it when the person
	// agreed to turn on the feature only.
	NeverEnableListener bool

	dialContext func(ctx context.Context, network, addr string) (net.Conn, error) // tests only; nil = net.Dialer
}

// Address returns host:port for the configured transport.
func (c Config) Address() string {
	port := PortPlain
	if c.UseTLS {
		port = PortTLS
	}
	return net.JoinHostPort(c.Host, port)
}

// RedirectionAddress returns host:port of the redirection listener (KVM) for the configured transport.
func (c Config) RedirectionAddress() string {
	port := RedirectionPortPlain
	if c.UseTLS {
		port = RedirectionPortTLS
	}
	return net.JoinHostPort(c.Host, port)
}
