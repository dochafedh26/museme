package tailscale

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

func TestIsTailnetIP(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"100.64.0.0", true},
		{"100.64.0.1", true},
		{"100.101.2.3", true},
		{"100.127.255.255", true},
		{"100.63.255.255", false},
		{"100.128.0.0", false},
		{"192.168.1.5", false},
		{"10.0.0.1", false},
		{"172.16.0.1", false},
		{"8.8.8.8", false},
		{"fd7a:115c:a1e0::1", false},
		{"::1", false},
		{"", false},
	}
	for _, c := range cases {
		if got := IsTailnetIP(net.ParseIP(c.ip)); got != c.want {
			t.Errorf("IsTailnetIP(%q) = %v, want %v", c.ip, got, c.want)
		}
	}
	if IsTailnetIP(nil) {
		t.Error("IsTailnetIP(nil) must be false")
	}
}

func TestFindTailnetIP(t *testing.T) {
	good := map[string]string{
		"100.101.2.3\n":                    "100.101.2.3",
		"100.101.2.3\nfd7a:115c:a1e0::1\n": "100.101.2.3",
		"fd7a:115c:a1e0::1 100.64.0.9":     "100.64.0.9",
		"192.168.1.5, 100.127.0.1;":        "100.127.0.1",
		"addr=100.90.1.2/32":               "", // glued token must not parse
		"100.90.1.2/32":                    "100.90.1.2",
		"  \n 100.64.5.5 \n":               "100.64.5.5",
	}
	for in, want := range good {
		ip, err := FindTailnetIP(in)
		if want == "" {
			if err == nil {
				t.Errorf("FindTailnetIP(%q) = %q, want error", in, ip)
			}
			continue
		}
		if err != nil || ip != want {
			t.Errorf("FindTailnetIP(%q) = %q, %v; want %q", in, ip, err, want)
		}
	}
	for _, in := range []string{"", "192.168.1.5\n", "100.128.0.1", "no addresses here", "fd7a::1"} {
		if ip, err := FindTailnetIP(in); err == nil {
			t.Errorf("FindTailnetIP(%q) = %q, want error", in, ip)
		}
	}
}

func TestFirstTailnetIP(t *testing.T) {
	ip, ok := FirstTailnetIP([]string{"192.168.1.5/24", "fd7a::1/128", "100.80.0.7/32"})
	if !ok || ip != "100.80.0.7" {
		t.Fatalf("FirstTailnetIP = %q, %v", ip, ok)
	}
	if _, ok := FirstTailnetIP([]string{"10.0.0.1", ""}); ok {
		t.Fatal("FirstTailnetIP must not match LAN addresses")
	}
	if _, ok := FirstTailnetIP(nil); ok {
		t.Fatal("FirstTailnetIP(nil) must not match")
	}
}

const validSigOutput = "STATUS=Valid\r\n" +
	"STATUSMESSAGE=Signature verified.\r\n" +
	"SUBJECT=CN=Tailscale Inc., O=Tailscale Inc., L=Toronto, S=Ontario, C=CA\r\n" +
	"ISSUER=CN=DigiCert Trusted G4 Code Signing RSA4096 SHA384 2021 CA1, O=DigiCert, Inc., C=US\r\n" +
	"THUMBPRINT=0123456789ABCDEF0123456789ABCDEF01234567\r\n"

func TestParseAndValidateSignature(t *testing.T) {
	sig, err := ParseAuthenticodeOutput(validSigOutput)
	if err != nil {
		t.Fatal(err)
	}
	if sig.Status != "Valid" || sig.Publisher() != "Tailscale Inc." || sig.Thumbprint == "" {
		t.Fatalf("parsed signature wrong: %+v publisher %q", sig, sig.Publisher())
	}
	if err := sig.Validate(); err != nil {
		t.Fatalf("valid Tailscale signature rejected: %v", err)
	}

	// BOM, warning noise, lowercase keys, quoted CN with a comma.
	noisy := "\ufeffWARNING: something unrelated\nstatus=valid\n" +
		`subject=CN="Tailscale, Inc.", O=Tailscale Inc.` + "\n"
	sig, err = ParseAuthenticodeOutput(noisy)
	if err != nil {
		t.Fatal(err)
	}
	if sig.Publisher() != "Tailscale, Inc." {
		t.Fatalf("quoted CN publisher = %q", sig.Publisher())
	}
	if err := sig.Validate(); err != nil {
		t.Fatalf("noisy valid signature rejected: %v", err)
	}

	// No CN: fall back to O.
	sig, err = ParseAuthenticodeOutput("STATUS=Valid\nSUBJECT=O=Tailscale Inc., C=CA\n")
	if err != nil || sig.Validate() != nil {
		t.Fatalf("O-only publisher: %+v, %v", sig, err)
	}
}

func TestValidateSignatureRejects(t *testing.T) {
	cases := map[string]string{
		"unsigned":      "STATUS=NotSigned\nSTATUSMESSAGE=The file is not digitally signed.\n",
		"hash mismatch": "STATUS=HashMismatch\nSUBJECT=CN=Tailscale Inc., O=Tailscale Inc.\n",
		"not trusted":   "STATUS=NotTrusted\nSUBJECT=CN=Tailscale Inc., O=Tailscale Inc.\n",
		"wrong signer":  "STATUS=Valid\nSUBJECT=CN=Evil Corp, O=Evil Corp, C=US\n",
		"tailscale in O only, CN other": "STATUS=Valid\n" +
			"SUBJECT=CN=Some Other Publisher, O=Tailscale Inc.\n",
		"no publisher": "STATUS=Valid\nSUBJECT=C=CA\n",
	}
	for name, out := range cases {
		sig, err := ParseAuthenticodeOutput(out)
		if err != nil {
			t.Errorf("%s: parse error %v (want parse ok, validate fail)", name, err)
			continue
		}
		if err := sig.Validate(); err == nil {
			t.Errorf("%s: Validate must fail for %+v", name, sig)
		}
	}
	// Unparseable / unavailable checks are parse errors, never passes.
	for _, out := range []string{"", "garbage\n", "SUBJECT=CN=Tailscale Inc.\n", "STATUS=Valid\n"} {
		if sig, err := ParseAuthenticodeOutput(out); err == nil {
			t.Errorf("ParseAuthenticodeOutput(%q) = %+v, want error", out, sig)
		}
	}
}

func TestAuthenticodeScriptShape(t *testing.T) {
	if !strings.Contains(AuthenticodeScript, "Get-AuthenticodeSignature") {
		t.Fatal("script must use Get-AuthenticodeSignature")
	}
	if !strings.Contains(AuthenticodeScript, "$env:"+AuthenticodePathEnv) {
		t.Fatal("script must read the path from the environment, not interpolation")
	}
	if !strings.HasPrefix(InstallerURL, "https://pkgs.tailscale.com/") {
		t.Fatalf("installer URL must be the official pkgs host: %s", InstallerURL)
	}
}

func TestPollMachineTransitions(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	m := NewPollMachine(start, time.Minute, 10*time.Second)
	if got := m.Progress(start).State; got != PollChecking {
		t.Fatalf("initial state %v", got)
	}
	if s := m.Record(start, "", errors.New("not signed in")); s != PollWaiting {
		t.Fatalf("after failed check: %v", s)
	}
	if d := m.SleepFor(start); d != 10*time.Second {
		t.Fatalf("SleepFor = %v", d)
	}
	// Non-tailnet address is not success.
	if s := m.Record(start.Add(10*time.Second), "192.168.1.5", nil); s != PollWaiting {
		t.Fatalf("LAN address must keep waiting: %v", s)
	}
	// Sleep clamps to the deadline.
	if d := m.SleepFor(start.Add(55 * time.Second)); d != 5*time.Second {
		t.Fatalf("SleepFor clamp = %v", d)
	}
	// Success exactly at the deadline still wins.
	if s := m.Record(start.Add(time.Minute), "100.101.2.3", nil); s != PollSucceeded {
		t.Fatalf("deadline success: %v", s)
	}
	p := m.Progress(start.Add(time.Minute))
	if p.IP != "100.101.2.3" || p.Attempts != 3 || p.Remaining != 0 || p.LastErr != nil {
		t.Fatalf("progress after success: %+v", p)
	}
	// Terminal state is sticky.
	if s := m.Record(start.Add(2*time.Minute), "", errors.New("x")); s != PollSucceeded {
		t.Fatalf("terminal state changed: %v", s)
	}
	if s := m.Cancel(); s != PollSucceeded {
		t.Fatalf("cancel after success: %v", s)
	}
}

func TestPollMachineTimeoutAndCancel(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	m := NewPollMachine(start, 30*time.Second, 10*time.Second)
	m.Record(start, "", errors.New("nope"))
	if s := m.Record(start.Add(30*time.Second), "", errors.New("still nope")); s != PollTimedOut {
		t.Fatalf("timeout state: %v", s)
	}
	if p := m.Progress(start.Add(30 * time.Second)); p.LastErr == nil || p.Elapsed != 30*time.Second {
		t.Fatalf("timeout progress: %+v", p)
	}

	m2 := NewPollMachine(start, time.Minute, time.Second)
	m2.Record(start, "", errors.New("nope"))
	if s := m2.Cancel(); s != PollCancelled {
		t.Fatalf("cancel state: %v", s)
	}
	if d := m2.SleepFor(start); d != 0 {
		t.Fatalf("SleepFor after cancel = %v", d)
	}
}

// fakeClock advances only when Sleep is called.
type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }
func (c *fakeClock) Sleep(_ context.Context, d time.Duration) error {
	c.now = c.now.Add(d)
	return nil
}

func TestPollerSucceedsAfterRetries(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	results := []struct {
		ip  string
		err error
	}{
		{"", errors.New("tailscale not running")},
		{"", errors.New("not signed in")},
		{"100.101.2.3", nil},
	}
	calls := 0
	var progress []PollProgress
	p := Poller{
		Check: func() (string, error) {
			r := results[calls]
			calls++
			return r.ip, r.err
		},
		Now: clock.Now, Sleep: clock.Sleep,
		Interval: 2 * time.Second, Timeout: time.Minute,
		OnProgress: func(pr PollProgress) { progress = append(progress, pr) },
	}
	ip, err := p.Wait(context.Background())
	if err != nil || ip != "100.101.2.3" {
		t.Fatalf("Wait = %q, %v", ip, err)
	}
	if calls != 3 || len(progress) != 3 {
		t.Fatalf("calls=%d progress=%d", calls, len(progress))
	}
	if progress[0].State != PollWaiting || progress[2].State != PollSucceeded {
		t.Fatalf("progress states: %+v", progress)
	}
	if progress[2].Elapsed != 4*time.Second {
		t.Fatalf("elapsed = %v, want 4s", progress[2].Elapsed)
	}
}

func TestPollerTimesOut(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	calls := 0
	p := Poller{
		Check: func() (string, error) {
			calls++
			return "", errors.New("not signed in")
		},
		Now: clock.Now, Sleep: clock.Sleep,
		Interval: 10 * time.Second, Timeout: 30 * time.Second,
	}
	_, err := p.Wait(context.Background())
	if !errors.Is(err, ErrPollTimeout) {
		t.Fatalf("Wait err = %v, want ErrPollTimeout", err)
	}
	if !strings.Contains(err.Error(), "not signed in") {
		t.Fatalf("timeout error must carry last check error: %v", err)
	}
	// Checks at t=0,10,20,30 (final check lands on the deadline).
	if calls != 4 {
		t.Fatalf("calls = %d, want 4", calls)
	}
}

func TestPollerCancelled(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	ctx, cancel := context.WithCancel(context.Background())
	p := Poller{
		Check: func() (string, error) { return "", errors.New("not signed in") },
		Now:   clock.Now,
		Sleep: func(ctx context.Context, d time.Duration) error {
			cancel() // user clicks Cancel while waiting
			return ctx.Err()
		},
		Interval: time.Second, Timeout: time.Minute,
	}
	if _, err := p.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait err = %v, want context.Canceled", err)
	}

	// Pre-cancelled context: checker never runs.
	calls := 0
	p.Check = func() (string, error) { calls++; return "100.64.0.1", nil }
	p.Sleep = clock.Sleep
	if _, err := p.Wait(ctx); !errors.Is(err, context.Canceled) || calls != 0 {
		t.Fatalf("pre-cancelled Wait err/calls = %v/%d", err, calls)
	}
}

func TestFormatDuration(t *testing.T) {
	cases := map[time.Duration]string{
		0:                       "0:00",
		5 * time.Second:         "0:05",
		65 * time.Second:        "1:05",
		5 * time.Minute:         "5:00",
		-3 * time.Second:        "0:00",
		1500 * time.Millisecond: "0:02",
	}
	for d, want := range cases {
		if got := FormatDuration(d); got != want {
			t.Errorf("FormatDuration(%v) = %q, want %q", d, got, want)
		}
	}
}
