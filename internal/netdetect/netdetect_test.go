package netdetect

import (
	"net"
	"strings"
	"testing"
	"time"

	"museme/internal/pairing"
)

func ips(list ...string) []net.IP {
	out := make([]net.IP, len(list))
	for i, s := range list {
		out[i] = net.ParseIP(s)
	}
	return out
}

func TestIsTailnetIPv4Bounds(t *testing.T) {
	cases := map[string]bool{
		"100.63.255.255":    false, // just below /10
		"100.64.0.1":        true,
		"100.100.1.2":       true,
		"100.127.255.1":     true,
		"100.128.0.1":       false, // just above /10
		"192.168.1.5":       false,
		"10.0.0.5":          false,
		"fd7a:115c:a1e0::1": false, // Tailscale IPv6 is not the IPv4 we bind
	}
	for text, want := range cases {
		if got := IsTailnetIPv4(net.ParseIP(text)); got != want {
			t.Errorf("IsTailnetIPv4(%s) = %v, want %v", text, got, want)
		}
	}
	if IsTailnetIPv4(nil) {
		t.Error("nil IP must not be tailnet")
	}
}

func TestDetectTailnetIPv4(t *testing.T) {
	ifaces := []Interface{
		{Name: "Ethernet", Up: true, IPs: ips("192.168.1.5", "fe80::1")},
		{Name: "Tailscale", Up: true, IPs: ips("fd7a:115c:a1e0::5", "100.101.2.3")},
	}
	if got, ok := DetectTailnetIPv4(ifaces); !ok || got != "100.101.2.3" {
		t.Fatalf("detect = %q,%v", got, ok)
	}

	// A Tailscale-named interface beats another CGNAT-range address
	// listed earlier.
	ifaces = []Interface{
		{Name: "OtherVPN", Up: true, IPs: ips("100.70.0.9")},
		{Name: "Tailscale Tunnel", Up: true, IPs: ips("100.101.2.3")},
	}
	if got, ok := DetectTailnetIPv4(ifaces); !ok || got != "100.101.2.3" {
		t.Fatalf("tailscale preference = %q,%v", got, ok)
	}

	// Down interfaces are ignored even if they keep an address.
	ifaces = []Interface{
		{Name: "Tailscale", Up: false, IPs: ips("100.101.2.3")},
		{Name: "Ethernet", Up: true, IPs: ips("192.168.1.5")},
	}
	if got, ok := DetectTailnetIPv4(ifaces); ok || got != "" {
		t.Fatalf("down interface must not detect: %q,%v", got, ok)
	}

	if got, ok := DetectTailnetIPv4(nil); ok || got != "" {
		t.Fatalf("no interfaces: %q,%v", got, ok)
	}
}

func TestChanged(t *testing.T) {
	cases := []struct {
		current, detected string
		wantAddr          string
		wantChanged       bool
	}{
		{"100.101.2.3:8765", "100.101.2.3", "100.101.2.3:8765", false},
		{"100.101.2.3:8765", "100.99.8.7", "100.99.8.7:8765", true},
		// Configured port is preserved.
		{"100.101.2.3:9999", "100.99.8.7", "100.99.8.7:9999", true},
		// Broken/missing port falls back to the agent port.
		{"100.101.2.3", "100.99.8.7", "100.99.8.7:8765", true},
		{"", "100.99.8.7", "100.99.8.7:8765", true},
		// No detection / non-tailnet detection never moves the tray.
		{"100.101.2.3:8765", "", "100.101.2.3:8765", false},
		{"100.101.2.3:8765", "192.168.1.5", "100.101.2.3:8765", false},
		{"100.101.2.3:8765", "not-an-ip", "100.101.2.3:8765", false},
	}
	for _, c := range cases {
		addr, changed := Changed(c.current, c.detected)
		if addr != c.wantAddr || changed != c.wantChanged {
			t.Errorf("Changed(%q,%q) = %q,%v want %q,%v",
				c.current, c.detected, addr, changed, c.wantAddr, c.wantChanged)
		}
	}
}

func TestRewritePairingCodeAddr(t *testing.T) {
	orig := pairing.Code{
		Addr:        "100.101.2.3:8765", // agent's stale address
		Fingerprint: strings.Repeat("ab", 32),
		Token:       strings.Repeat("cd", 16),
		ExpiresAt:   time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339),
	}
	code, err := orig.Encode()
	if err != nil {
		t.Fatal(err)
	}
	rewritten, err := RewritePairingCodeAddr(code, "100.99.8.7:8765")
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := pairing.Decode(rewritten)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Addr != "100.99.8.7:8765" {
		t.Fatalf("addr not rewritten: %q", decoded.Addr)
	}
	if decoded.Fingerprint != orig.Fingerprint || decoded.Token != orig.Token ||
		decoded.ExpiresAt != orig.ExpiresAt {
		t.Fatalf("rewrite must touch addr only: %+v", decoded)
	}

	// Already current: unchanged, byte for byte.
	same, err := RewritePairingCodeAddr(code, orig.Addr)
	if err != nil || same != code {
		t.Fatalf("same addr: %q,%v", same, err)
	}
	// Garbage code: returned unchanged with an error, never invented.
	if got, err := RewritePairingCodeAddr("!!!", "100.99.8.7:8765"); err == nil || got != "!!!" {
		t.Fatalf("garbage code: %q,%v", got, err)
	}
	// Garbage replacement addr is refused.
	if got, err := RewritePairingCodeAddr(code, "no-port"); err == nil || got != code {
		t.Fatalf("garbage addr: %q,%v", got, err)
	}
}
