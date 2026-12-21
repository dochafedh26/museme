// Package tailscale holds the pure (no I/O) logic behind the Setup
// wizard's Tailscale onboarding: tailnet address detection, parsing
// and validating the Authenticode signature check of the downloaded
// Tailscale installer, and the poll-for-sign-in state machine.
//
// The Windows side effects (download, PowerShell signature check,
// running the installer, launching the Tailscale GUI) live in
// cmd/museme-setup/tailscale_windows.go and drive the types here.
//
// Setup never handles Tailscale credentials: sign-in happens entirely
// inside Tailscale's own GUI/browser flow, and onboarding only waits
// for a tailnet IPv4 address to appear.
package tailscale

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

const (
	// InstallerURL is Tailscale's official stable Windows installer,
	// the download linked from https://tailscale.com/download/windows
	// (pkgs.tailscale.com is Tailscale's package host). The installer
	// is downloaded at setup time and is NOT bundled with MuseME;
	// its Authenticode signature is verified (see Signature.Validate)
	// before it is ever run.
	InstallerURL = "https://pkgs.tailscale.com/stable/tailscale-setup-latest.exe"

	// DownloadPageURL is the human-facing manual-install page shown
	// when the automatic download is blocked.
	DownloadPageURL = "https://tailscale.com/download/windows"

	// PollTimeout bounds how long onboarding waits for the user to
	// finish signing in to Tailscale.
	PollTimeout = 5 * time.Minute

	// PollInterval is the default spacing between tailnet checks
	// while waiting for sign-in.
	PollInterval = 2 * time.Second
)

// --- tailnet addresses ---------------------------------------------------------

// IsTailnetIP reports whether ip is an IPv4 address in the Tailscale
// CGNAT range 100.64.0.0/10 (100.64.0.0 - 100.127.255.255).
func IsTailnetIP(ip net.IP) bool {
	ip4 := ip.To4()
	return ip4 != nil && ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127
}

// FindTailnetIP extracts the first tailnet IPv4 from text such as
// `tailscale ip -4` output (which may also contain an IPv6 address
// and surrounding noise). Tokens may carry trailing punctuation or a
// CIDR suffix.
func FindTailnetIP(text string) (string, error) {
	for _, f := range strings.Fields(text) {
		if ip, ok := parseTailnetToken(f); ok {
			return ip, nil
		}
	}
	return "", fmt.Errorf("no Tailscale IPv4 (100.64.0.0/10) in output")
}

// FirstTailnetIP returns the first tailnet IPv4 in addrs, where each
// entry is a plain address or CIDR ("100.101.2.3/32").
func FirstTailnetIP(addrs []string) (string, bool) {
	for _, a := range addrs {
		if ip, ok := parseTailnetToken(a); ok {
			return ip, true
		}
	}
	return "", false
}

func parseTailnetToken(tok string) (string, bool) {
	tok = strings.Trim(tok, ",;()[]<>\"'")
	if i := strings.Index(tok, "/"); i >= 0 {
		tok = tok[:i]
	}
	ip := net.ParseIP(tok)
	if ip == nil || !IsTailnetIP(ip) {
		return "", false
	}
	return ip.To4().String(), true
}

// --- Authenticode signature ----------------------------------------------------

// AuthenticodePathEnv is the environment variable the signature-check
// script reads the installer path from. Passing the path via the
// environment (instead of interpolating it into the script) keeps
// quoting/localization from ever breaking or hijacking the check.
const AuthenticodePathEnv = "MUSEME_TS_INSTALLER"

// AuthenticodeScript is the PowerShell script that reports the
// Authenticode signature of the file named by AuthenticodePathEnv as
// KEY=value lines for ParseAuthenticodeOutput. It only reads the
// signature; it never executes the file.
const AuthenticodeScript = `$ErrorActionPreference='Stop';` +
	`$sig=Get-AuthenticodeSignature -LiteralPath $env:` + AuthenticodePathEnv + `;` +
	`"STATUS=$($sig.Status)";` +
	`"STATUSMESSAGE=$($sig.StatusMessage)";` +
	`if($sig.SignerCertificate){` +
	`"SUBJECT=$($sig.SignerCertificate.Subject)";` +
	`"ISSUER=$($sig.SignerCertificate.Issuer)";` +
	`"THUMBPRINT=$($sig.SignerCertificate.Thumbprint)"}`

// Signature is the parsed result of an Authenticode check.
type Signature struct {
	Status        string // e.g. Valid, NotSigned, HashMismatch, NotTrusted
	StatusMessage string
	Subject       string // signer certificate subject DN
	Issuer        string
	Thumbprint    string
}

// ParseAuthenticodeOutput parses the KEY=value lines emitted by
// AuthenticodeScript. Unrelated lines (PowerShell warnings, blank
// lines) are ignored, but a missing STATUS or SUBJECT is an error:
// a signature check that cannot be read must fail loudly, never
// silently pass.
func ParseAuthenticodeOutput(out string) (Signature, error) {
	var sig Signature
	out = strings.TrimPrefix(out, "\ufeff") // UTF-8 BOM
	for _, line := range strings.Split(out, "\n") {
		key, val, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(key)) {
		case "STATUS":
			sig.Status = strings.TrimSpace(val)
		case "STATUSMESSAGE":
			sig.StatusMessage = strings.TrimSpace(val)
		case "SUBJECT":
			sig.Subject = strings.TrimSpace(val)
		case "ISSUER":
			sig.Issuer = strings.TrimSpace(val)
		case "THUMBPRINT":
			sig.Thumbprint = strings.TrimSpace(val)
		}
	}
	if sig.Status == "" {
		return sig, fmt.Errorf("signature check produced no STATUS (output: %q)", truncate(out, 200))
	}
	if sig.Subject == "" && strings.EqualFold(sig.Status, "Valid") {
		return sig, fmt.Errorf("signature check reports Valid but no signer SUBJECT (output: %q)", truncate(out, 200))
	}
	return sig, nil
}

// Publisher returns the signer name from the subject DN: the CN
// value, or the O value when there is no CN. "" if neither exists.
func (s Signature) Publisher() string {
	if cn := dnValue(s.Subject, "CN"); cn != "" {
		return cn
	}
	return dnValue(s.Subject, "O")
}

// Validate reports whether the signature is acceptable for the
// Tailscale installer: the Authenticode status must be Valid and
// the publisher (signer CN/O) must contain "Tailscale". Anything
// else — unsigned, tampered, untrusted, or signed by someone else —
// is an error and the file must not be run.
func (s Signature) Validate() error {
	if !strings.EqualFold(s.Status, "Valid") {
		msg := s.StatusMessage
		if msg == "" {
			msg = "no status message"
		}
		return fmt.Errorf("Authenticode status is %q, not Valid (%s)", s.Status, msg)
	}
	pub := s.Publisher()
	if !strings.Contains(strings.ToLower(pub), "tailscale") {
		return fmt.Errorf("signer publisher %q does not contain \"Tailscale\" (subject: %s)", pub, s.Subject)
	}
	return nil
}

// dnValue extracts one attribute from an X.500 distinguished name
// such as `CN=Tailscale Inc., O=Tailscale Inc., L=Toronto, C=CA`.
// Quoted values may contain commas and escaped quotes.
func dnValue(dn, attr string) string {
	for _, part := range splitDN(dn) {
		k, v, ok := strings.Cut(part, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), attr) {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
			v = strings.ReplaceAll(v[1:len(v)-1], `\"`, `"`)
		}
		return v
	}
	return ""
}

func splitDN(dn string) []string {
	var parts []string
	var b strings.Builder
	inQuotes := false
	for i := 0; i < len(dn); i++ {
		c := dn[i]
		switch {
		case c == '\\' && i+1 < len(dn):
			b.WriteByte(c)
			i++
			b.WriteByte(dn[i])
		case c == '"':
			inQuotes = !inQuotes
			b.WriteByte(c)
		case c == ',' && !inQuotes:
			parts = append(parts, b.String())
			b.Reset()
		default:
			b.WriteByte(c)
		}
	}
	if b.Len() > 0 {
		parts = append(parts, b.String())
	}
	return parts
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// --- poll-for-sign-in state machine --------------------------------------------

// PollState is the state of waiting for a tailnet address to appear.
type PollState int

const (
	PollChecking  PollState = iota // no check recorded yet
	PollWaiting                    // checked, not signed in yet, time remains
	PollSucceeded                  // tailnet IPv4 found
	PollTimedOut                   // deadline reached without an address
	PollCancelled                  // caller cancelled
)

func (s PollState) String() string {
	switch s {
	case PollChecking:
		return "checking"
	case PollWaiting:
		return "waiting"
	case PollSucceeded:
		return "succeeded"
	case PollTimedOut:
		return "timed-out"
	case PollCancelled:
		return "cancelled"
	}
	return "unknown"
}

// PollProgress is a snapshot handed to progress callbacks.
type PollProgress struct {
	State     PollState
	Attempts  int
	Elapsed   time.Duration
	Remaining time.Duration
	IP        string // set when State == PollSucceeded
	LastErr   error  // most recent check failure, if any
}

// PollMachine is the pure state machine behind Poller: feed it check
// results with their timestamps and it decides whether to keep
// waiting, succeed, or time out. It performs no I/O and reads no
// clock itself, so it is fully unit-testable.
type PollMachine struct {
	start    time.Time
	deadline time.Time
	interval time.Duration
	state    PollState
	attempts int
	ip       string
	lastErr  error
}

// NewPollMachine starts a machine at start, timing out after
// timeout (default PollTimeout) with checks spaced interval apart
// (default PollInterval).
func NewPollMachine(start time.Time, timeout, interval time.Duration) *PollMachine {
	if timeout <= 0 {
		timeout = PollTimeout
	}
	if interval <= 0 {
		interval = PollInterval
	}
	return &PollMachine{
		start:    start,
		deadline: start.Add(timeout),
		interval: interval,
		state:    PollChecking,
	}
}

// Record feeds one check result observed at now and returns the new
// state. A valid tailnet IPv4 succeeds even at/past the deadline
// (the check itself raced the clock and won); a non-tailnet or
// unparseable address counts as "not signed in yet", never success.
func (m *PollMachine) Record(now time.Time, ip string, err error) PollState {
	if m.terminal() {
		return m.state
	}
	m.attempts++
	if err == nil {
		if parsed := net.ParseIP(strings.TrimSpace(ip)); parsed != nil && IsTailnetIP(parsed) {
			m.ip = parsed.To4().String()
			m.lastErr = nil
			m.state = PollSucceeded
			return m.state
		}
		err = fmt.Errorf("address %q is not a tailnet IPv4 (100.64.0.0/10)", ip)
	}
	m.lastErr = err
	if !now.Before(m.deadline) {
		m.state = PollTimedOut
	} else {
		m.state = PollWaiting
	}
	return m.state
}

// Cancel moves a non-terminal machine to PollCancelled.
func (m *PollMachine) Cancel() PollState {
	if !m.terminal() {
		m.state = PollCancelled
	}
	return m.state
}

func (m *PollMachine) terminal() bool {
	return m.state == PollSucceeded || m.state == PollTimedOut || m.state == PollCancelled
}

// SleepFor is how long to wait before the next check: the interval,
// clamped so the final check lands on the deadline. Zero when the
// machine is terminal.
func (m *PollMachine) SleepFor(now time.Time) time.Duration {
	if m.terminal() {
		return 0
	}
	if remain := m.deadline.Sub(now); remain < m.interval {
		if remain < 0 {
			return 0
		}
		return remain
	}
	return m.interval
}

// Progress snapshots the machine as of now.
func (m *PollMachine) Progress(now time.Time) PollProgress {
	elapsed := now.Sub(m.start)
	if elapsed < 0 {
		elapsed = 0
	}
	remaining := m.deadline.Sub(now)
	if remaining < 0 {
		remaining = 0
	}
	return PollProgress{
		State:     m.state,
		Attempts:  m.attempts,
		Elapsed:   elapsed,
		Remaining: remaining,
		IP:        m.ip,
		LastErr:   m.lastErr,
	}
}

// ErrPollTimeout is returned by Poller.Wait when no tailnet address
// appeared before the deadline.
var ErrPollTimeout = errors.New("timed out waiting for a Tailscale address")

// Poller drives a PollMachine with an injected checker and clock.
// Check returns the current tailnet IPv4 or an error while Tailscale
// is not signed in/connected yet. Now and Sleep are injectable for
// tests; nil means the real clock. OnProgress, if set, is called
// after every check and on cancellation.
type Poller struct {
	Check      func() (string, error)
	Now        func() time.Time
	Sleep      func(ctx context.Context, d time.Duration) error
	Interval   time.Duration
	Timeout    time.Duration
	OnProgress func(PollProgress)
}

// Wait polls Check until a tailnet IPv4 appears (returns it), the
// timeout expires (ErrPollTimeout, wrapping the last check error),
// or ctx is cancelled (ctx.Err()).
func (p Poller) Wait(ctx context.Context) (string, error) {
	if p.Check == nil {
		return "", fmt.Errorf("tailscale poller: no checker configured")
	}
	now := p.Now
	if now == nil {
		now = time.Now
	}
	sleep := p.Sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	m := NewPollMachine(now(), p.Timeout, p.Interval)
	report := func() {
		if p.OnProgress != nil {
			p.OnProgress(m.Progress(now()))
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			m.Cancel()
			report()
			return "", err
		}
		ip, err := p.Check()
		state := m.Record(now(), ip, err)
		report()
		switch state {
		case PollSucceeded:
			return m.ip, nil
		case PollTimedOut:
			if m.lastErr != nil {
				return "", fmt.Errorf("%w after %s (last check: %v)",
					ErrPollTimeout, FormatDuration(m.deadline.Sub(m.start)), m.lastErr)
			}
			return "", ErrPollTimeout
		}
		if err := sleep(ctx, m.SleepFor(now())); err != nil {
			m.Cancel()
			report()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return "", ctxErr
			}
			return "", err
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// FormatDuration renders d as m:ss for progress text (e.g. "1:23",
// "5:00"). Negative values clamp to "0:00".
func FormatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	total := int(d.Round(time.Second) / time.Second)
	return fmt.Sprintf("%d:%02d", total/60, total%60)
}
