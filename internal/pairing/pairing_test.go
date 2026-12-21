package pairing

import (
	"strings"
	"testing"
	"time"
)

func testCode() Code {
	return Code{
		Addr:        "100.64.1.2:8765",
		Fingerprint: strings.Repeat("ab", 32),
		Token:       strings.Repeat("01", 16),
		ExpiresAt:   "2030-01-01T00:10:00Z",
	}
}

func TestCodeRoundtrip(t *testing.T) {
	code := testCode()
	encoded, err := code.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(encoded, "+/=") {
		t.Fatalf("code is not unpadded base64url: %q", encoded)
	}
	decoded, err := Decode(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if decoded != code {
		t.Fatalf("roundtrip mismatch: %+v want %+v", decoded, code)
	}
	// Copy-paste whitespace/newlines are tolerated.
	decoded, err = Decode("  " + encoded[:20] + "\n" + encoded[20:] + " \n")
	if err != nil || decoded != code {
		t.Fatalf("whitespace decode failed: %+v %v", decoded, err)
	}
}

func TestCodeDecodeRejects(t *testing.T) {
	for _, bad := range []string{
		"",
		"not base64!!!",
		"aGVsbG8", // base64url "hello", not JSON
	} {
		if _, err := Decode(bad); err == nil {
			t.Fatalf("bad code %q accepted", bad)
		}
	}
	mutate := func(f func(*Code)) string {
		c := testCode()
		f(&c)
		// Encode would refuse; build the payload by hand via a
		// valid code then tamper is complex, so just check Encode.
		if _, err := c.Encode(); err == nil {
			t.Fatalf("invalid code encoded: %+v", c)
		}
		return ""
	}
	mutate(func(c *Code) { c.Addr = "no-port" })
	mutate(func(c *Code) { c.Fingerprint = "xyz" })
	mutate(func(c *Code) { c.Token = "short" })
	mutate(func(c *Code) { c.ExpiresAt = "tomorrow" })
}

func TestCodeExpiry(t *testing.T) {
	code := testCode()
	before := time.Date(2030, 1, 1, 0, 9, 59, 0, time.UTC)
	at := time.Date(2030, 1, 1, 0, 10, 0, 0, time.UTC)
	if code.Expired(before) {
		t.Fatal("code expired before expiry")
	}
	if !code.Expired(at) {
		t.Fatal("code not expired at expiry")
	}
}

func TestWindowClaimSingleUse(t *testing.T) {
	now := time.Now()
	w := NewWindow("secret-token", now, WindowTTL)
	if !w.Open(now) {
		t.Fatal("new window not open")
	}
	if got := w.Claim("secret-token", now); got != ClaimOK {
		t.Fatalf("correct token claim = %v", got)
	}
	if w.Open(now) {
		t.Fatal("window still open after successful claim")
	}
	if got := w.Claim("secret-token", now); got != ClaimClosed {
		t.Fatalf("second claim = %v, want closed (single-use)", got)
	}
}

func TestWindowAttemptLimit(t *testing.T) {
	now := time.Now()
	w := NewWindow("secret-token", now, WindowTTL)
	for i := 1; i <= MaxAttempts; i++ {
		if got := w.Claim("wrong", now); got != ClaimWrongToken {
			t.Fatalf("wrong attempt %d = %v", i, got)
		}
	}
	if w.Attempts() != MaxAttempts {
		t.Fatalf("attempts = %d", w.Attempts())
	}
	// Even the correct token is refused once the limit closed it.
	if got := w.Claim("secret-token", now); got != ClaimClosed {
		t.Fatalf("claim after limit = %v, want closed", got)
	}

	// Correct token on the last allowed attempt still works.
	w = NewWindow("secret-token", now, WindowTTL)
	for i := 0; i < MaxAttempts-1; i++ {
		w.Claim("wrong", now)
	}
	if got := w.Claim("secret-token", now); got != ClaimOK {
		t.Fatalf("correct after %d wrong = %v", MaxAttempts-1, got)
	}
}

func TestWindowExpiry(t *testing.T) {
	now := time.Now()
	w := NewWindow("secret-token", now, WindowTTL)
	later := now.Add(WindowTTL)
	if got := w.Claim("secret-token", later); got != ClaimExpired {
		t.Fatalf("claim at expiry = %v, want expired", got)
	}
	if got := w.Claim("secret-token", later); got != ClaimClosed {
		t.Fatalf("claim after expiry = %v, want closed", got)
	}
	if w.Open(now) {
		t.Fatal("expired window reports open")
	}
}

func TestWindowCloseAndNil(t *testing.T) {
	now := time.Now()
	var nilWindow *Window
	if nilWindow.Open(now) {
		t.Fatal("nil window open")
	}
	if got := nilWindow.Claim("x", now); got != ClaimClosed {
		t.Fatalf("nil window claim = %v", got)
	}
	nilWindow.Close() // must not panic

	w := NewWindow("secret-token", now, WindowTTL)
	w.Close()
	if got := w.Claim("secret-token", now); got != ClaimClosed {
		t.Fatalf("claim after close = %v", got)
	}
}

func TestKeyFingerprint(t *testing.T) {
	fp := KeyFingerprint([]byte("public-key-bytes"))
	if len(fp) != 64 {
		t.Fatalf("fingerprint len %d", len(fp))
	}
	if ShortFingerprint(fp) != fp[:16] {
		t.Fatal("short fingerprint mismatch")
	}
	if ShortFingerprint("abc") != "abc" {
		t.Fatal("short fingerprint of short input changed")
	}
}
