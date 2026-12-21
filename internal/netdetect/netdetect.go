// Package netdetect holds the pure logic behind the tray's tailnet
// address refresh: finding this machine's current Tailscale IPv4
// (100.64.0.0/10) from an injected interface list, deciding whether
// the configured agent address (tray.json "addr") is stale, and
// rewriting a pairing code to the current address.
//
// The agent itself keeps listening on "tailnet:8765" and resolves
// the address when it starts; only the tray's copy of the address
// is refreshed here. If the tailnet IP changes while the agent is
// running, the agent must restart to rebind (the tray watchdog
// attempts that when the agent becomes unreachable); the tray
// updating its own addr first is what lets it notice and recover.
package netdetect

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"museme/internal/pairing"
)

// DefaultPort is the agent port, used when a configured address has
// no usable port to preserve.
const DefaultPort = 8765

// Interface is one network interface and its addresses, abstracted
// from net.Interface so detection is testable with injected lists.
type Interface struct {
	Name string
	Up   bool
	IPs  []net.IP
}

// SystemInterfaces snapshots the machine's interfaces for Detect.
// Interfaces whose addresses cannot be read are skipped, matching
// the agent's own tailnetIP scan.
func SystemInterfaces() ([]Interface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]Interface, 0, len(ifaces))
	for _, iface := range ifaces {
		entry := Interface{Name: iface.Name, Up: iface.Flags&net.FlagUp != 0}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			switch v := addr.(type) {
			case *net.IPNet:
				entry.IPs = append(entry.IPs, v.IP)
			case *net.IPAddr:
				entry.IPs = append(entry.IPs, v.IP)
			}
		}
		out = append(out, entry)
	}
	return out, nil
}

// IsTailnetIPv4 reports whether ip is an IPv4 address in the
// Tailscale CGNAT range 100.64.0.0/10.
func IsTailnetIPv4(ip net.IP) bool {
	ip4 := ip.To4()
	return ip4 != nil && ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127
}

// DetectTailnetIPv4 returns the current tailnet IPv4 from ifaces.
// Down interfaces are ignored (a disconnected Tailscale adapter may
// keep a stale address). An interface whose name mentions Tailscale
// wins over other 100.64.0.0/10 addresses (another CGNAT VPN could
// share the range); within a tier the first address in list order
// wins, matching the agent's own scan. ok is false when no tailnet
// address exists right now — callers must keep their old address
// rather than clearing it (Tailscale may just be reconnecting).
func DetectTailnetIPv4(ifaces []Interface) (string, bool) {
	fallback := ""
	for _, iface := range ifaces {
		if !iface.Up {
			continue
		}
		for _, ip := range iface.IPs {
			if !IsTailnetIPv4(ip) {
				continue
			}
			addr := ip.To4().String()
			if strings.Contains(strings.ToLower(iface.Name), "tailscale") {
				return addr, true
			}
			if fallback == "" {
				fallback = addr
			}
		}
	}
	return fallback, fallback != ""
}

// Changed decides the address the tray should use given the
// configured addr ("100.x.y.z:8765") and a freshly detected tailnet
// IP. The configured port is preserved (the agent stays on
// tailnet:8765; a non-default port in tray.json is the user's
// choice), falling back to DefaultPort when addr has no valid port.
// changed is false when the detected IP already matches, or when
// detectedIP is empty/not a tailnet IPv4 — no detection must never
// move the tray off a working address.
func Changed(currentAddr, detectedIP string) (newAddr string, changed bool) {
	ip := net.ParseIP(strings.TrimSpace(detectedIP))
	if !IsTailnetIPv4(ip) {
		return currentAddr, false
	}
	host, portText, err := net.SplitHostPort(strings.TrimSpace(currentAddr))
	port := DefaultPort
	if err == nil {
		if p, perr := strconv.Atoi(portText); perr == nil && p > 0 && p <= 65535 {
			port = p
		}
		if host == ip.To4().String() {
			return currentAddr, false
		}
	}
	return net.JoinHostPort(ip.To4().String(), strconv.Itoa(port)), true
}

// RewritePairingCodeAddr returns code with its embedded agent
// address replaced by addr, leaving fingerprint, token and expiry
// untouched. The pairing code is minted by the agent, whose copy
// of its address dates from agent start; after a tailnet IP change
// (and agent rebind) the tray has just proven addr reachable by
// opening the pairing window through it, so the code the user
// copies must point there too, not at the agent's stale address.
// Only the address changes: the client still pins TLS by the
// code's fingerprint and presents the same single-use token.
// An undecodable code or a code already carrying addr is returned
// unchanged.
func RewritePairingCodeAddr(code, addr string) (string, error) {
	decoded, err := pairing.Decode(code)
	if err != nil {
		return code, err
	}
	if decoded.Addr == addr {
		return code, nil
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return code, fmt.Errorf("invalid replacement addr %q", addr)
	}
	decoded.Addr = addr
	rewritten, err := decoded.Encode()
	if err != nil {
		return code, err
	}
	return rewritten, nil
}
