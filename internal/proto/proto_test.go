package proto

import (
	"crypto/ed25519"
	"crypto/rand"
	"strconv"
	"testing"
	"time"
)

// Regression: voice-wait client signed "/v1/voice/wait?after=0&timeout=55"
// while server verified r.URL.Path "/v1/voice/wait" -> auth fail rc2.
func TestSignQueryPathVerifiesAgainstBarePath(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Unix()
	nonce := "0123456789abcdef"
	sig := Sign(priv, "GET", "/v1/voice/wait?after=0&timeout=55", ts, nonce, nil)
	if err := Verify(pub, "GET", "/v1/voice/wait", strconv.FormatInt(ts, 10), nonce, sig, nil, time.Now()); err != nil {
		t.Fatalf("query-signed request must verify against bare path: %v", err)
	}
	if CanonicalPath("/v1/voice/wait?after=1#x") != "/v1/voice/wait" {
		t.Fatal("canonical strip")
	}
}
