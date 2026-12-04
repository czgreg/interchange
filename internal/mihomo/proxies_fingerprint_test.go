package mihomo

import (
	"testing"

	"github.com/leap-gateway/leap-gateway/internal/subscribe"
)

// TestCertificateFingerprintRoundTrip verifies that a clash proxy with a
// certificate fingerprint (for pinning self-signed certs) survives the
// clash → outbound → clash round trip without data loss.
func TestCertificateFingerprintRoundTrip(t *testing.T) {
	// A minimal anytls node with certificate fingerprint (nekolink pattern).
	// This represents what subscribe/clash.go would build from a Clash YAML.
	outbound := subscribe.Outbound{
		"type":        "anytls",
		"tag":         "nekolink/美国[1]",
		"server":      "154.29.144.134",
		"server_port": 39101,
		"password":    "testpass",
		"tls": map[string]any{
			"enabled":            true,
			"server_name":        "apiv2-liveupdate.fnnas.com",
			"certificate_sha256": "edf06eae92b5ff0329cb1bb4e2ad6b3aa827f99e961c41c4226adb3835a11729",
		},
	}

	// Outbound → Clash (what proxies.go does for mihomo config rendering)
	clashOut := outboundToProxy(outbound)
	if clashOut == nil {
		t.Fatal("outboundToProxy returned nil")
	}

	// Verify fingerprint is restored
	got, ok := clashOut["fingerprint"].(string)
	if !ok {
		t.Fatalf("fingerprint missing in output: %#v", clashOut)
	}
	want := "edf06eae92b5ff0329cb1bb4e2ad6b3aa827f99e961c41c4226adb3835a11729"
	if got != want {
		t.Errorf("fingerprint mismatch: got %q want %q", got, want)
	}

	// Verify other fields are intact
	if clashOut["name"] != "nekolink/美国[1]" {
		t.Errorf("name: got %q want %q", clashOut["name"], "nekolink/美国[1]")
	}
	if clashOut["type"] != "anytls" {
		t.Errorf("type: got %q want %q", clashOut["type"], "anytls")
	}
	if clashOut["sni"] != "apiv2-liveupdate.fnnas.com" {
		t.Errorf("sni: got %q want %q", clashOut["sni"], "apiv2-liveupdate.fnnas.com")
	}
}
