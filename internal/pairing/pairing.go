// Package pairing holds the pure (no I/O) logic behind MuseME
// pairing: the pairing-code format a user copies from the tray into
// their Muse, and the short-lived pairing window the agent opens
// while waiting for that Muse to present the code's token.
//
// Pairing flow (see cmd/museme-agent for the HTTP side):
//
//  1. The user clicks "Pair a Muse..." in the tray. The agent opens
//     a 10-minute window with a fresh 128-bit token and returns a
//     pairing code: base64url(JSON{addr, fingerprint, token,
//     expires_at}).
//  2. The user pastes the code into their Muse, which runs
//     `museme-client pair <code>`: it generates an Ed25519
//     keypair and POSTs {token, public_key} to /v1/pair over TLS
//     pinned to the fingerprint from the code.
//  3. The agent checks the token (constant-time, attempt-limited,
//     single-use, expiring — the Window type below), then asks the
//     user to confirm in a tray popup showing the client key
//     fingerprint. Only on approval is the key persisted.
//
// The token never touches disk: window state lives in agent memory
// only, so an agent restart closes any open window.
package pairing

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"time"
)

// WindowTTL is how long a pairing window stays open.
const WindowTTL = 10 * time.Minute

// MaxAttempts bounds token guesses per window; the window closes
// when the limit is reached, even for the correct token afterwards.
const MaxAttempts = 5

// Code is the payload of a pairing code. ExpiresAt is RFC 3339 UTC.
type Code struct {
	Addr        string `json:"addr"`        // agent tailnet address host:port
	Fingerprint string `json:"fingerprint"` // agent TLS cert SHA256, hex
	Token       string `json:"token"`       // 128-bit pairing token, hex
	ExpiresAt   string `json:"expires_at"`  // RFC 3339
}

// Encode renders the code as the copyable string shown in the tray:
// base64url (no padding) of the JSON payload.
func (c Code) Encode() (string, error) {
	if err := c.validate(); err != nil {
		return "", err
	}
	data, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

// Decode parses a pairing code pasted by the user. Surrounding
// whitespace/newlines from copy-paste are tolerated; padded and
// unpadded base64url are both accepted.
func Decode(s string) (Code, error) {
	s = strings.Join(strings.Fields(s), "")
	if s == "" {
		return Code{}, fmt.Errorf("empty pairing code")
	}
	data, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		// Tolerate padded encoding from other tools.
		data, err = base64.URLEncoding.DecodeString(s)
		if err != nil {
			return Code{}, fmt.Errorf("pairing code is not valid base64url")
		}
	}
	var c Code
	if err := json.Unmarshal(data, &c); err != nil {
		return Code{}, fmt.Errorf("pairing code payload is not valid JSON")
	}
	if err := c.validate(); err != nil {
		return Code{}, err
	}
	return c, nil
}

func (c Code) validate() error {
	if _, _, err := net.SplitHostPort(c.Addr); err != nil {
		return fmt.Errorf("pairing code has invalid addr %q", c.Addr)
	}
	if len(c.Fingerprint) != 64 {
		return fmt.Errorf("pairing code fingerprint must be 64 hex chars")
	}
	if _, err := hex.DecodeString(c.Fingerprint); err != nil {
		return fmt.Errorf("pairing code fingerprint is not hex")
	}
	if len(c.Token) < 32 {
		return fmt.Errorf("pairing code token too short")
	}
	if _, err := time.Parse(time.RFC3339, c.ExpiresAt); err != nil {
		return fmt.Errorf("pairing code expires_at is not RFC 3339")
	}
	return nil
}

// Expiry returns the parsed expiry time.
func (c Code) Expiry() time.Time {
	t, _ := time.Parse(time.RFC3339, c.ExpiresAt)
	return t
}

// Expired reports whether the code is past its expiry at now.
func (c Code) Expired(now time.Time) bool {
	return !now.Before(c.Expiry())
}

// KeyFingerprint is the SHA256 hex fingerprint of a raw Ed25519
// public key — the value shown in the tray confirmation popup and
// written to the audit log (never the key material itself beyond
// the public key, and never the token).
func KeyFingerprint(publicKey []byte) string {
	sum := sha256.Sum256(publicKey)
	return hex.EncodeToString(sum[:])
}

// ShortFingerprint truncates a hex fingerprint for compact display
// (menu/status lines). The full value is used wherever the user is
// asked to verify identity.
func ShortFingerprint(fp string) string {
	if len(fp) > 16 {
		return fp[:16]
	}
	return fp
}

// ClaimResult is the outcome of presenting a token to a Window.
type ClaimResult int

const (
	// ClaimOK: token correct; the window is now consumed (single-use)
	// regardless of what the caller does next (e.g. tray denial).
	ClaimOK ClaimResult = iota
	// ClaimWrongToken: token incorrect; counts against MaxAttempts.
	ClaimWrongToken
	// ClaimExpired: window past its expiry; now closed.
	ClaimExpired
	// ClaimClosed: no window, already consumed, revoked, or the
	// attempt limit was reached.
	ClaimClosed
)

func (r ClaimResult) String() string {
	switch r {
	case ClaimOK:
		return "ok"
	case ClaimWrongToken:
		return "wrong token"
	case ClaimExpired:
		return "expired"
	default:
		return "closed"
	}
}

// Window is one open pairing window. It is not safe for concurrent
// use; the agent guards it with a mutex so token claims are atomic
// (two parallel correct presentations cannot both succeed).
type Window struct {
	token     string
	expiresAt time.Time
	attempts  int
	closed    bool
}

// NewWindow opens a window for token expiring ttl after now.
func NewWindow(token string, now time.Time, ttl time.Duration) *Window {
	return &Window{token: token, expiresAt: now.Add(ttl)}
}

// ExpiresAt returns the window expiry.
func (w *Window) ExpiresAt() time.Time { return w.expiresAt }

// Open reports whether the window can still accept a token at now.
func (w *Window) Open(now time.Time) bool {
	return w != nil && !w.closed && now.Before(w.expiresAt)
}

// Attempts returns how many wrong tokens have been presented.
func (w *Window) Attempts() int { return w.attempts }

// Close shuts the window immediately (revoke, replacement, shutdown
// of the pairing flow). Idempotent.
func (w *Window) Close() {
	if w != nil {
		w.closed = true
		w.token = ""
	}
}

// Claim presents a candidate token. The comparison is constant-time.
// A correct token consumes the window (single-use) and returns
// ClaimOK. A wrong token increments the attempt counter; reaching
// MaxAttempts closes the window. An expired window reports
// ClaimExpired once and is closed thereafter.
func (w *Window) Claim(candidate string, now time.Time) ClaimResult {
	if w == nil || w.closed {
		return ClaimClosed
	}
	if !now.Before(w.expiresAt) {
		w.Close()
		return ClaimExpired
	}
	if subtle.ConstantTimeCompare([]byte(candidate), []byte(w.token)) == 1 {
		w.Close()
		return ClaimOK
	}
	w.attempts++
	if w.attempts >= MaxAttempts {
		w.Close()
	}
	return ClaimWrongToken
}
