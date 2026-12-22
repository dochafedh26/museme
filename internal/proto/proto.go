// Package proto defines the MuseME request-signing scheme shared by
// the agent (Windows) and the client (Muse VM).
package proto

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	HeaderTimestamp = "X-MuseME-Timestamp"
	HeaderNonce     = "X-MuseME-Nonce"
	HeaderSignature = "X-MuseME-Signature"
	// MaxClockSkew bounds accepted timestamp drift for signed requests.
	MaxClockSkew = 120 * time.Second
)

// CanonicalPath strips query/fragment: servers verify r.URL.Path only,
// so signing "?after=0&timeout=55" (voice-wait) broke auth live in rc2.
func CanonicalPath(path string) string {
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		return path[:i]
	}
	return path
}

// SigningString is the canonical string covered by the Ed25519 signature.
func SigningString(method, path string, timestamp int64, nonce string, body []byte) string {
	sum := sha256.Sum256(body)
	return strings.Join([]string{
		strings.ToUpper(method),
		CanonicalPath(path),
		strconv.FormatInt(timestamp, 10),
		nonce,
		hex.EncodeToString(sum[:]),
	}, "\n")
}

// Sign returns the base64 signature for a request.
func Sign(key ed25519.PrivateKey, method, path string, timestamp int64, nonce string, body []byte) string {
	sig := ed25519.Sign(key, []byte(SigningString(method, path, timestamp, nonce, body)))
	return base64.StdEncoding.EncodeToString(sig)
}

// Verify checks signature, timestamp freshness and nonce shape. Replay
// tracking is the caller's job.
func Verify(pub ed25519.PublicKey, method, path, tsHeader, nonce, sigHeader string, body []byte, now time.Time) error {
	ts, err := strconv.ParseInt(tsHeader, 10, 64)
	if err != nil {
		return fmt.Errorf("bad timestamp")
	}
	drift := now.Sub(time.Unix(ts, 0))
	if drift < -MaxClockSkew || drift > MaxClockSkew {
		return fmt.Errorf("timestamp outside allowed skew")
	}
	if len(nonce) < 16 || len(nonce) > 128 {
		return fmt.Errorf("bad nonce")
	}
	sig, err := base64.StdEncoding.DecodeString(sigHeader)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return fmt.Errorf("bad signature encoding")
	}
	if !ed25519.Verify(pub, []byte(SigningString(method, path, ts, nonce, body)), sig) {
		return fmt.Errorf("signature mismatch")
	}
	return nil
}
