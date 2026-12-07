package mcpserver

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Srv-02/openlamt/internal/amt"
)

var testLegacy = amt.LegacyInfo{Version: tls.VersionTLS12, CipherSuite: tls.TLS_RSA_WITH_AES_128_GCM_SHA256, AMTVersion: "12.0.95"}

// TestLegacyDeviceWithoutConsentIsRefused: the MCP server never allows legacy encryption; the
// refusal tells the agent what a person does.
func TestLegacyDeviceWithoutConsentIsRefused(t *testing.T) {
	h := newHarness(t)
	f := h.addDevice("Lab Server", "lab.example.com", true)
	f.Legacy = &testLegacy
	h.start()
	text := h.mustFail("device_status", dev("Lab Server"), "only supports legacy encryption (TLS 1.2 · TLS_RSA_WITH_AES_128_GCM_SHA256)")
	if !strings.Contains(text, "allows it in the OpenLAMT app or runs `openlamt-mcp trust \"Lab Server\"`") {
		t.Fatalf("%s", text)
	}
	if c := h.connectCalls(); len(c) != 1 || c[0].LegacyEncryption {
		t.Fatalf("connect %+v", c)
	}
	out := h.mustOK("list_devices", nil)
	if b, _ := json.Marshal(out); strings.Contains(string(b), "legacy_encryption") {
		t.Fatalf("list_devices claims a consent: %s", b)
	}
}

// TestLegacyDeviceWithStoredConsent: the consent stored in the favorite is used.
func TestLegacyDeviceWithStoredConsent(t *testing.T) {
	h := newHarness(t)
	f := h.addDevice("Lab Server", "lab.example.com", true)
	f.Legacy = &testLegacy
	h.favs[0].LegacyEncryption = true
	h.start()
	h.mustOK("device_status", dev("Lab Server"))
	if c := h.connectCalls(); len(c) != 1 || !c[0].LegacyEncryption || c[0].Fingerprint != testFP {
		t.Fatalf("connect %+v", c)
	}
	out := h.mustOK("list_devices", nil)
	devs, _ := out["devices"].([]any)
	if d, _ := devs[0].(map[string]any); d["legacy_encryption"] != true {
		t.Fatalf("%v", out)
	}
}

// TestAddFavoriteOfLegacyDevice: add_favorite asks nothing about legacy encryption and pins
// nothing; the answer names openlamt-mcp trust.
func TestAddFavoriteOfLegacyDevice(t *testing.T) {
	h := newFavHarness(t)
	h.fetchFP = func(context.Context, string) (string, error) {
		return "", &amt.LegacyRequiredError{Host: "lab.example.com", Info: testLegacy, Fingerprint: testFP}
	}
	asked := 0
	h.elicit = func(*mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		asked++
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{trustField: true}}, nil
	}
	h.start()
	out := h.mustOK("add_favorite", map[string]any{"name": "Lab Server", "host": "lab.example.com", "tls": true})
	b, _ := json.Marshal(out["warnings"])
	if !strings.Contains(string(b), "only supports legacy encryption") || !strings.Contains(string(b), "openlamt-mcp trust \\\"Lab Server\\\"") {
		t.Fatalf("warnings %s", b)
	}
	if asked != 0 || out["certificate_pinned"] != false {
		t.Fatalf("asked %d, %v", asked, out)
	}
	if list := h.managed(); len(list) != 1 || list[0].LegacyEncryption {
		t.Fatalf("%+v", list)
	}
}
