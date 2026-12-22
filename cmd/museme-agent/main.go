// MuseME — local bridge agent that lets a user's Muse work on
// their Windows PC: scoped file access, policy-gated exec, session
// launch/install, opt-in screen control, and elevated exec (tray
// popup + real UAC) executed by the tray companion in the user's
// interactive session.
//
// Runs headless as the dedicated non-admin 'museme' account,
// binds only to the Tailscale interface, serves a TLS API
// authenticated by Ed25519 request signatures, scopes file access
// to approved roots, gates exec behind a local policy, and keeps a
// hash-chained audit log.
//
// Pairing: a fresh install is unpaired (client_public_key empty)
// and client-role endpoints answer 403 "not paired". The user pairs
// from the tray ("Pair a Muse..."); see internal/pairing for the
// flow and the setup integration contract documented at
// handlePairWindow.
//
// Config, TLS cert/key and audit.log live beside the executable
// (setup installs into C:\ProgramData\MuseME); -config overrides
// the config path (cert/audit then live beside the config file).
//
// Subcommands: serve (default), version, fingerprint, pause, resume,
// set-mode <readonly|dev>, audit-verify.
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"museme/internal/activity"
	"museme/internal/pairing"
	"museme/internal/proto"
	"museme/internal/rules"
	"museme/internal/screen"
	"museme/internal/version"
)

type Config struct {
	Listen          string   `json:"listen"` // "tailnet:8765" or "100.x.y.z:8765"
	Mode            string   `json:"mode"`   // readonly | dev
	Roots           []string `json:"roots"`
	Protected       []string `json:"protected"`
	ClientPublicKey string   `json:"client_public_key"` // base64 Ed25519 (paired Muse); empty = unpaired
	TrayPublicKey   string   `json:"tray_public_key"`   // base64 Ed25519 (tray companion)
	Paused          bool     `json:"paused"`
	// ApprovalsEnabled gates sensitive commands behind a tray popup.
	// Pointer so absent means enabled (the safe default).
	ApprovalsEnabled *bool `json:"approvals_enabled,omitempty"`
}

func (c Config) approvalsEnabled() bool {
	return c.ApprovalsEnabled == nil || *c.ApprovalsEnabled
}

// defaultConfig is what a fresh install runs with before setup
// writes a config: no approved roots (fs/exec/launch are denied
// with a clear error until setup configures roots) and no paired
// client. Status/health still work so setup and the tray can verify
// the agent is up.
func defaultConfig() Config {
	return Config{
		Listen: "tailnet:8765",
		Mode:   "dev",
		Roots:  []string{},
	}
}

// defaultProtectedPaths are always protected, even if a root would
// otherwise cover them; config "protected" entries extend this list
// (they cannot remove defaults). The agent must never let the paired
// client read/write its own config, cert, audit log or the tray's
// key material.
func defaultProtectedPaths(configDir, exeDir string) []string {
	out := []string{
		`C:\ProgramData\MuseME`,
		`C:\ProgramData\MuseMETray`,
	}
	for _, dir := range []string{configDir, exeDir} {
		if dir != "" {
			out = append(out, dir)
		}
	}
	return out
}

func loadConfig(path string) (Config, error) {
	cfg := defaultConfig()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config: %w", err)
	}
	if cfg.Mode != "readonly" && cfg.Mode != "dev" {
		return cfg, fmt.Errorf("invalid mode %q", cfg.Mode)
	}
	if cfg.Roots == nil {
		cfg.Roots = []string{}
	}
	return cfg, nil
}

func saveConfig(path string, cfg Config) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// --- Audit log: append-only JSON lines, hash-chained ---------------------

type AuditEntry struct {
	TS     string `json:"ts"`
	Event  string `json:"event"`
	Detail string `json:"detail"`
	Result string `json:"result"`
	Prev   string `json:"prev"`
	Hash   string `json:"hash"`
}

type Audit struct {
	mu   sync.Mutex
	path string
	prev string
}

func openAudit(path string) (*Audit, error) {
	a := &Audit{path: path, prev: strings.Repeat("0", 64)}
	data, err := os.ReadFile(path)
	if err == nil && len(data) > 0 {
		lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
		var last AuditEntry
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err == nil && last.Hash != "" {
			a.prev = last.Hash
		}
	}
	return a, nil
}

func entryHash(e AuditEntry) string {
	sum := sha256.Sum256([]byte(strings.Join(
		[]string{e.Prev, e.TS, e.Event, e.Detail, e.Result}, "\n")))
	return hex.EncodeToString(sum[:])
}

func (a *Audit) Log(event, detail, result string) {
	if len(detail) > 1000 {
		detail = detail[:1000] + "...[truncated]"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e := AuditEntry{
		TS:     time.Now().UTC().Format(time.RFC3339),
		Event:  event,
		Detail: detail,
		Result: result,
		Prev:   a.prev,
	}
	e.Hash = entryHash(e)
	line, _ := json.Marshal(e)
	f, err := os.OpenFile(a.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "audit open failed: %v\n", err)
		return
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		fmt.Fprintf(os.Stderr, "audit write failed: %v\n", err)
		return
	}
	a.prev = e.Hash
}

func verifyAudit(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	prev := strings.Repeat("0", 64)
	count := 0
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e AuditEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			return count, fmt.Errorf("line %d: %w", count+1, err)
		}
		if e.Prev != prev {
			return count, fmt.Errorf("line %d: prev hash mismatch", count+1)
		}
		if entryHash(e) != e.Hash {
			return count, fmt.Errorf("line %d: hash mismatch", count+1)
		}
		prev = e.Hash
		count++
	}
	return count, nil
}

// --- Path policy -----------------------------------------------------------

// cleanAbs returns an absolute, cleaned path. On Windows comparisons are
// case-insensitive; filepath.Clean normalizes separators.
func cleanAbs(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("empty path")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

func pathWithin(path, root string) bool {
	p := path
	r := root
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
		r = strings.ToLower(r)
	}
	if p == r {
		return true
	}
	return strings.HasPrefix(p, r+string(filepath.Separator))
}

// resolveForPolicy resolves symlinks where possible so a link inside an
// approved root cannot escape it. For not-yet-existing paths the parent
// is resolved and the final element appended.
func resolveForPolicy(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	}
	parent := filepath.Dir(path)
	if resolved, err := filepath.EvalSymlinks(parent); err == nil {
		return filepath.Join(resolved, filepath.Base(path))
	}
	return path
}

func (s *Server) checkPath(raw string) (string, error) {
	abs, err := cleanAbs(raw)
	if err != nil {
		return "", err
	}
	resolved := resolveForPolicy(abs)
	cfg := s.config()
	for _, prot := range s.effectiveProtected(cfg) {
		protAbs, err := cleanAbs(prot)
		if err == nil && pathWithin(resolved, resolveForPolicy(protAbs)) {
			return "", fmt.Errorf("path is protected")
		}
	}
	if len(cfg.Roots) == 0 {
		return "", fmt.Errorf("no approved roots configured (run MuseME setup to choose a workspace folder)")
	}
	for _, root := range cfg.Roots {
		rootAbs, err := cleanAbs(root)
		if err == nil && pathWithin(resolved, resolveForPolicy(rootAbs)) {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("path outside approved roots")
}

// --- Exec policy -----------------------------------------------------------

var deniedPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(format|diskpart|shutdown|restart-computer|stop-computer)\b`),
	regexp.MustCompile(`(?i)\b(net\s+user|add-localuser|remove-localuser|set-localuser)\b`),
	regexp.MustCompile(`(?i)\b(set-executionpolicy|disable-netfirewallrule|new-netfirewallrule|remove-netfirewallrule)\b`),
	regexp.MustCompile(`(?i)\b(stop-service|set-service|sc\.exe\s+(stop|delete|config)|schtasks\s+/create)\b`),
	regexp.MustCompile(`(?i)\b(reg\s+(add|delete)|takeown|icacls\b.*\/grant)`),
	regexp.MustCompile(`(?i)(login\s*data|\\.ssh\\|id_ed25519|id_rsa|authorized_keys|sshd_config)`),
	regexp.MustCompile(`(?i)remove-item\b[^;|]*\b(c:\\|d:\\)\s*($|[;|])`),
	regexp.MustCompile(`(?i)\b(invoke-expression|iex)\b[^;|]*(https?://|downloadstring|downloadfile)`),
}

func checkCommand(cmd string) error {
	for _, re := range deniedPatterns {
		if re.MatchString(cmd) {
			return fmt.Errorf("command denied by local policy: %s", re.String())
		}
	}
	return nil
}

// Elevated exec gets double consent (tray popup showing the
// full command + real UAC), so legitimate admin categories that
// normal exec denies outright are allowed here: execution policy,
// firewall rules, services, scheduled tasks, registry, takeown/icacls.
// Catastrophic and credential rules stay denied even elevated.
var elevatedDeniedPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(format|diskpart|shutdown|restart-computer|stop-computer)\b`),
	regexp.MustCompile(`(?i)\b(net\s+user|add-localuser|remove-localuser|set-localuser)\b`),
	regexp.MustCompile(`(?i)(login\s*data|\\.ssh\\|id_ed25519|id_rsa|authorized_keys|sshd_config)`),
	regexp.MustCompile(`(?i)\b(remove-item|rmdir|del|erase)\b[^;|]*\b[cd]:\\(\s|;|\||$)`),
	regexp.MustCompile(`(?i)\b(invoke-expression|iex)\b[^;|]*(https?://|downloadstring|downloadfile)`),
}

func checkElevatedCommand(cmd string) error {
	for _, re := range elevatedDeniedPatterns {
		if re.MatchString(cmd) {
			return fmt.Errorf("command denied by elevated policy: %s", re.String())
		}
	}
	return nil
}

func normalizeElevatedTimeout(sec int) int {
	if sec <= 0 {
		return 120
	}
	if sec > 600 {
		return 600
	}
	return sec
}

// validateReason bounds the optional human reason shown in the
// elevated popup and written to the audit log.
func validateReason(reason string) error {
	if len([]rune(reason)) > 120 {
		return fmt.Errorf("reason too long (max 120 chars)")
	}
	for _, r := range reason {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("reason contains control characters")
		}
	}
	return nil
}

// Sensitive commands are allowed only after a human approves them in the
// tray popup (when approvals are enabled). Routine build/test commands
// match none of these and run unattended.
// category is the human display label; canonical is the rule-engine
// category. Delete, git push and install canonicalize to the
// hard-coded never-remember list, so they can never be remembered
// even though other sensitive commands can (exact command only).
// Order matters: first match wins, so the never-remember categories
// come first — a mixed command like "iex $x; Remove-Item y" must
// classify as delete, never as a rememberable category.
//
// Encoded/dynamic code: the exec command already runs in PowerShell,
// so a nested -EncodedCommand (or -enc/-ec/-e alias), iex /
// Invoke-Expression (backtick-obfuscated spellings included),
// [scriptblock]::Create or a FromBase64String decode has no routine
// build use and always cards. EncodedCommand requires an actual
// payload (variable or base64-looking token) so merely mentioning
// the flag in a search or commit message does not card; the short
// iex alias likewise must sit in command position. Bare
// "python -c" is a routine dev one-liner and does not card — only
// python -c carrying network/subprocess/delete/eval-style payload
// markers does. These are tripwires, not a sandbox: obfuscation
// beyond this (string concatenation, aliases) can still evade them,
// which is why the consent card shows the exact command.
var sensitivePatterns = []struct {
	category  string
	canonical string
	re        *regexp.Regexp
}{
	{"delete files", rules.CatDelete, regexp.MustCompile(`(?i)\b(remove-item|rmdir|del|erase|clear-content)\b`)},
	{"git push / destructive git", rules.CatGitPush, regexp.MustCompile(`(?i)\bgit\s+(push|reset\s+--hard|clean\s+-[a-z]*f|branch\s+-D)\b`)},
	{"install software/packages", rules.CatInstall, regexp.MustCompile(`(?i)\b(winget|choco|scoop)\s+install\b|\b(npm|pip|pip3|gem|cargo|dotnet)\s+(install|add)\b|\bmsiexec\b`)},
	{"encoded / dynamic code execution", "exec_code", regexp.MustCompile(`(?im)(?:\b(?:powershell|pwsh)(?:\.exe)?\b[^;|]*\s-{1,2}(?:e|ec|en|enc\w*)\b|(?:^|[\s;|&])-{1,2}(?:ec|enc|encodedcommand)\b)\s*[:=]?\s*(?:\$|['"]?[A-Za-z0-9+/]{12,}={0,2}(?:\s|$|['"]))|\bi\x60?nvoke\x60?-\x60?e\x60?xpression\b|(?:^|[;|&({=]\s*|\$\(\s*)i\x60?e\x60?x\b|\[scriptblock\]::create\b|\[convert\]::frombase64string\b|\b(?:python3?|py)(?:\.exe)?\b[^;|]*\s-c\b[^|]*(?:urllib|urlopen|requests\.|socket|subprocess|os\.system|os\.popen|os\.remove|os\.unlink|rmtree|eval\s*\(|exec\s*\(|__import__|b64decode|ctypes|winreg)`)},
	{"download from network", "exec_download", regexp.MustCompile(`(?im)\b(invoke-webrequest|invoke-restmethod|iwr|curl|wget|bitsadmin|start-bitstransfer|downloadstring|downloadfile|downloaddata|downloadstringasync|downloadfileasync|getstringasync|getbytearrayasync|getstreamasync|aria2c)\b|net\.webclient\b|\bcertutil(?:\.exe)?\b[^;|]*\s-(?:urlcache|decode\w*)\b|(?:^|[;|&]\s*)irm\b`)},
	{"move/rename files", "exec_move", regexp.MustCompile(`(?i)\b(move-item|rename-item)\b`)},
	{"start/stop processes", "exec_process", regexp.MustCompile(`(?i)\b(start-process|stop-process|taskkill|kill)\b`)},
	{"system configuration change", "exec_system", regexp.MustCompile(`(?i)\b(new-service|start-service|restart-service|schtasks\s+/(create|delete|change)|set-itemproperty\s+hklm:|new-itemproperty\s+hklm:)\b`)},
}

func sensitiveCategory(cmd string) string {
	display, _ := sensitiveCanonical(cmd)
	return display
}

func sensitiveCanonical(cmd string) (display, canonical string) {
	for _, sp := range sensitivePatterns {
		if sp.re.MatchString(cmd) {
			return sp.category, sp.canonical
		}
	}
	return "", ""
}

// --- Approvals ---------------------------------------------------------------

// pendingApproval is one consent card waiting for the tray. Detail
// is what the card shows (exact command/path/text); Target is the
// redacted display stored on any rule; TargetHash is the exact-match
// key. Rememberable=false renders the once-only card (never-remember
// categories: elevation, delete, git push, screen start, pairing,
// credential, outside roots, install).
type pendingApproval struct {
	ID           string    `json:"id"`
	Kind         string    `json:"kind"`
	Category     string    `json:"category"` // canonical rule category
	Display      string    `json:"display"`  // human category label
	Detail       string    `json:"detail"`   // shown on the card
	Target       string    `json:"target"`   // redacted rule display
	TargetHash   string    `json:"target_hash"`
	Rememberable bool      `json:"rememberable"`
	Created      time.Time `json:"created"`
	Expires      time.Time `json:"expires"`
	decision     chan rules.Choice
}

type approvalManager struct {
	mu      sync.Mutex
	pending map[string]*pendingApproval
}

func newApprovalManager() *approvalManager {
	return &approvalManager{pending: map[string]*pendingApproval{}}
}

// requestChoice blocks until the tray decides or the timeout
// expires (deny once). The tray card is the only surface that can
// return a remembering choice; the balloon/notification fallback
// and old trays send approve/deny booleans, mapped to once-only.
func (m *approvalManager) requestChoice(kind, category, display, detail, target, targetHash string, timeout time.Duration) (rules.Choice, bool) {
	idBytes := make([]byte, 8)
	_, _ = rand.Read(idBytes)
	pa := &pendingApproval{
		ID: hex.EncodeToString(idBytes), Kind: kind,
		Category: rules.CanonicalCategory(category), Display: display,
		Detail: detail, Target: target, TargetHash: targetHash,
		Rememberable: rules.Rememberable(category),
		Created:      time.Now(), Expires: time.Now().Add(timeout),
		decision: make(chan rules.Choice, 1),
	}
	m.mu.Lock()
	m.pending[pa.ID] = pa
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.pending, pa.ID)
		m.mu.Unlock()
	}()
	select {
	case choice := <-pa.decision:
		return choice, false
	case <-time.After(timeout):
		return rules.DenyOnce, true
	}
}

// request is the legacy boolean form (pairing tests, once-only).
func (m *approvalManager) request(kind, category, detail string, timeout time.Duration) (approved, timedOut bool) {
	choice, timedOut := m.requestChoice(kind, category, category, detail, "", "", timeout)
	return choice == rules.ApproveOnce, timedOut
}

func (m *approvalManager) list() []*pendingApproval {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []*pendingApproval{}
	for _, pa := range m.pending {
		out = append(out, pa)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out
}

func (m *approvalManager) get(id string) *pendingApproval {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pending[id]
}

func (m *approvalManager) decideChoice(id string, choice rules.Choice) bool {
	m.mu.Lock()
	pa, ok := m.pending[id]
	m.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case pa.decision <- choice:
		return true
	default:
		return false
	}
}

func (m *approvalManager) decide(id string, approve bool) bool {
	choice := rules.DenyOnce
	if approve {
		choice = rules.ApproveOnce
	}
	return m.decideChoice(id, choice)
}

// --- Consent gate (flexible approval, v1.2) ---------------------------------
//
// gateRequest is one exact thing needing consent. Callers run hard
// policy first (roots/protected/denylist/readonly/pause); the gate
// then checks remembered rules, and only asks the tray when no rule
// decides. Voice never reaches this gate (voice is tray-local input
// with its own once-only confirmation card), and the rule store
// itself refuses voice-created/used rules as a second line.
type gateRequest struct {
	Kind     string // exec|launch|control_start|exec_elevated|clipboard_write|pair
	Category string // canonical
	Display  string // human label for the card
	Detail   string // exact content shown on the card
	Target   string // redacted display stored on a rule / audited
	// Canonical is the exact target hashed for rule matching
	// (exact command, exact clipboard text, path+args). Never stored.
	Canonical string
	Timeout   time.Duration
	// PromptWhenApprovalsOff: launch/control/elevated/clipboard/pair
	// always card; sensitive exec honours the tray approvals toggle
	// (but deny rules/snoozes are still enforced when it is off).
	PromptWhenApprovalsOff bool
}

type gateResult struct {
	Decision rules.Decision
	Rule     *rules.Rule
	Choice   rules.Choice
	TimedOut bool
	Paused   bool // human chose deny + pause
}

func (g gateResult) approved() bool {
	return g.Decision == rules.ApprovedOnce || g.Decision == rules.ApprovedByRule
}

// errorText is the client-facing denial reason for a gate result.
func (g gateResult) errorText() string {
	switch {
	case g.TimedOut:
		return "approval timed out (denied)"
	case g.Decision == rules.DeniedAlways:
		return "denied always by local approval rule (revoke it in the tray Approval rules menu to be asked again)"
	case g.Decision == rules.Snoozed:
		return "ask me later: the human snoozed this exact request; retry later, not now"
	case g.Paused:
		return "denied by local approval; agent paused by the human"
	default:
		return "denied by local approval"
	}
}

func (s *Server) auditLog(event, detail, result string) {
	if s.audit != nil {
		s.audit.Log(event, detail, result)
	}
}

// ruleStore lazily opens rules.json beside the config. A corrupt
// file is quarantined (renamed aside, audited) and the store starts
// empty: prompt-every-time, never silently allow.
func (s *Server) ruleStore() *rules.Store {
	s.rulesOnce.Do(func() {
		path := ""
		if s.dir != "" {
			path = filepath.Join(s.dir, "rules.json")
		}
		store := rules.NewStore(path, s.auditLog)
		if err := store.Load(); err != nil {
			quarantine := path + ".corrupt-" + time.Now().UTC().Format("20060102-150405")
			_ = os.Rename(path, quarantine)
			s.auditLog("rule_revoke", "rules file unreadable: "+err.Error(),
				"quarantined to "+filepath.Base(quarantine)+"; starting with no rules (prompt every time)")
			store = rules.NewStore(path, s.auditLog)
		}
		s.rulesStore = store
	})
	return s.rulesStore
}

func (s *Server) approvalMgr() *approvalManager {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.approvals == nil {
		s.approvals = newApprovalManager()
	}
	return s.approvals
}

// gate runs the consent decision for one exact request.
func (s *Server) gate(req gateRequest) gateResult {
	category := rules.CanonicalCategory(req.Category)
	ruleReq := rules.Request{
		Category:   category,
		Target:     req.Target,
		TargetHash: rules.HashTarget(category, req.Canonical),
	}
	store := s.ruleStore()
	if decision, rule := store.Check(ruleReq, "client"); decision != "" {
		// Rule use/expiry already audited by the store.
		return gateResult{Decision: decision, Rule: rule}
	}
	if !req.PromptWhenApprovalsOff && !s.config().approvalsEnabled() {
		s.auditLog("approval_request", req.Display+": "+req.Target,
			"approval popups off in tray; allowed without card")
		return gateResult{Decision: rules.ApprovedOnce}
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	s.auditLog("approval_request", req.Display+": "+req.Target, "waiting for tray decision")
	choice, timedOut := s.approvalMgr().requestChoice(req.Kind, category,
		req.Display, req.Detail, req.Target, ruleReq.TargetHash, timeout)
	if timedOut {
		s.auditLog("approval_decision", req.Display+": "+req.Target,
			"timed out (denied_once)")
		return gateResult{Decision: rules.DeniedOnce, Choice: choice, TimedOut: true}
	}
	decision, rule, err := store.ApplyChoice(ruleReq, choice, "windows-tray")
	if err != nil {
		// A remembering choice for a never-remember category (or a
		// persistence failure) must never become an approval.
		s.auditLog("approval_decision", req.Display+": "+req.Target,
			"choice "+string(choice)+" refused: "+err.Error())
		return gateResult{Decision: rules.DeniedOnce, Choice: choice}
	}
	res := gateResult{Decision: decision, Rule: rule, Choice: choice}
	if choice == rules.DenyPause {
		cfg := s.config()
		cfg.Paused = true
		if err := s.updateConfig(cfg); err != nil {
			s.auditLog("control", "deny+pause", "pause failed: "+err.Error())
		} else {
			res.Paused = true
			s.auditLog("control", "deny+pause from consent card", "agent paused")
		}
	}
	s.auditLog("approval_decision", req.Display+": "+req.Target,
		"choice="+string(choice)+" decision="+string(decision))
	return res
}

// --- Server ----------------------------------------------------------------

type Server struct {
	cfgPath string
	dir     string // config dir: cert.pem, key.pem, audit.log live here
	exeDir  string // agent executable dir (always protected)
	audit   *Audit
	started time.Time
	// addr is the resolved listen address (tailnet IP:port) and
	// fingerprint the TLS cert SHA256 hex; both go into pairing codes.
	addr        string
	fingerprint string

	mu        sync.Mutex
	cfg       Config
	cfgMtime  time.Time
	nonces    map[string]time.Time
	approvals *approvalManager
	sessions  *sessionManager
	control   *controlState

	// Flexible-approval rules (v1.2), opened lazily by ruleStore.
	rulesOnce  sync.Once
	rulesStore *rules.Store
	// Voice inbox (v1.2), memory-only, opened lazily by voiceBox.
	voiceOnce  sync.Once
	voiceStore *voiceInbox
	// Tray-reported screen-control master toggle, so control_start
	// can be refused before showing a card the tray would deny.
	// Unknown (old tray) means: card first, tray re-checks.
	screenMu      sync.Mutex
	screenKnown   bool
	screenAllowed bool

	// Pairing window state (memory only; restart closes it).
	// pairMu makes token claims atomic.
	pairMu   sync.Mutex
	pairWin  *pairing.Window
	pairNow  func() time.Time // injectable clock for tests
	pairWait time.Duration    // tray confirmation timeout (0 = 120s)
}

func (s *Server) config() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	if info, err := os.Stat(s.cfgPath); err == nil && info.ModTime().After(s.cfgMtime) {
		if cfg, err := loadConfig(s.cfgPath); err == nil {
			s.cfg = cfg
			s.cfgMtime = info.ModTime()
		}
	}
	return s.cfg
}

// effectiveProtected merges the always-protected defaults with the
// config's extra protected paths.
func (s *Server) effectiveProtected(cfg Config) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, p := range append(defaultProtectedPaths(s.dir, s.exeDir), cfg.Protected...) {
		key := strings.ToLower(p)
		if p == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, p)
	}
	return out
}

// paired reports whether a client public key is configured.
func (s *Server) paired() bool {
	_, err := parseKey(s.config().ClientPublicKey)
	return err == nil
}

// clientKeyFingerprint is the paired key's SHA256 hex fingerprint,
// or "" when unpaired.
func (s *Server) clientKeyFingerprint() string {
	pub, err := parseKey(s.config().ClientPublicKey)
	if err != nil {
		return ""
	}
	return pairing.KeyFingerprint(pub)
}

func (s *Server) now() time.Time {
	if s.pairNow != nil {
		return s.pairNow()
	}
	return time.Now()
}

// updateConfig persists cfg and makes it the live config.
func (s *Server) updateConfig(cfg Config) error {
	if cfg.Roots == nil {
		cfg.Roots = []string{}
	}
	if err := saveConfig(s.cfgPath, cfg); err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg = cfg
	if info, err := os.Stat(s.cfgPath); err == nil {
		s.cfgMtime = info.ModTime()
	}
	s.mu.Unlock()
	return nil
}

func parseKey(encoded string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("key not configured")
	}
	return ed25519.PublicKey(raw), nil
}

// roleFor verifies the signature against the client and tray keys and
// returns which role signed ("client" = paired Muse, "tray" =
// local tray companion), or "" if neither.
func (s *Server) roleFor(r *http.Request, body []byte) string {
	cfg := s.config()
	for role, encoded := range map[string]string{
		"client": cfg.ClientPublicKey, "tray": cfg.TrayPublicKey,
	} {
		pub, err := parseKey(encoded)
		if err != nil {
			continue
		}
		if proto.Verify(pub, r.Method, r.URL.Path,
			r.Header.Get(proto.HeaderTimestamp), r.Header.Get(proto.HeaderNonce),
			r.Header.Get(proto.HeaderSignature), body, time.Now()) == nil {
			return role
		}
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": msg})
}

// writeGateErr answers a consent denial with the machine-readable
// decision (approved_once|approved_by_rule|denied_once|
// denied_always|snoozed) so the client stops re-asking blocked
// things and knows a snooze means retry later.
func writeGateErr(w http.ResponseWriter, status int, g gateResult) {
	out := map[string]any{
		"ok": false, "error": g.errorText(), "decision": string(g.Decision),
	}
	if g.TimedOut {
		out["timed_out"] = true
	}
	if g.Paused {
		out["paused"] = true
	}
	if g.Rule != nil {
		out["rule_id"] = g.Rule.ID
	}
	writeJSON(w, status, out)
}

// addDecision stamps a success response with its consent decision.
func addDecision(out map[string]any, g gateResult) {
	out["decision"] = string(g.Decision)
	if g.Rule != nil {
		out["rule_id"] = g.Rule.ID
		out["rule_scope"] = string(g.Rule.Scope)
		out["rule_effect"] = string(g.Rule.Effect)
	}
}

// auth wraps a handler with signature verification, replay protection,
// role restriction and the pause switch. Status stays available while
// paused; tray control/approval endpoints also work while paused so the
// human can always unpause. Roles: "client" (paired Muse) and "tray"
// (local UI). While unpaired, client-only endpoints answer 403
// "not paired" (before signature checks: there is no client key to
// verify against, and the clear error tells the Muse to pair first);
// tray endpoints keep working so the user can pair from the tray.
func (s *Server) auth(allowPaused bool, roles string, next func(http.ResponseWriter, *http.Request, []byte)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 16 MiB: screenshot results arrive base64-encoded via the tray.
		body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "read body failed")
			return
		}
		if roles == "client" && !s.paired() {
			s.audit.Log("denied", r.Method+" "+r.URL.Path+" from "+r.RemoteAddr, "not paired")
			writeErr(w, http.StatusForbidden, "not paired")
			return
		}
		nonce := r.Header.Get(proto.HeaderNonce)
		role := s.roleFor(r, body)
		if role == "" || !strings.Contains(roles, role) {
			s.audit.Log("auth_fail", r.Method+" "+r.URL.Path+" from "+r.RemoteAddr, "bad signature or role")
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		s.mu.Lock()
		now := time.Now()
		for n, exp := range s.nonces {
			if now.After(exp) {
				delete(s.nonces, n)
			}
		}
		if _, seen := s.nonces[nonce]; seen {
			s.mu.Unlock()
			s.audit.Log("auth_fail", r.Method+" "+r.URL.Path, "nonce replay")
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		s.nonces[nonce] = now.Add(10 * time.Minute)
		s.mu.Unlock()

		if s.config().Paused && !allowPaused {
			s.audit.Log("denied", r.Method+" "+r.URL.Path, "paused")
			writeErr(w, http.StatusLocked, "agent is paused")
			return
		}
		next(w, r, body)
	}
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request, _ []byte) {
	cfg := s.config()
	host, _ := os.Hostname()
	roots := cfg.Roots
	if roots == nil {
		roots = []string{}
	}
	auditPath := ""
	if s.dir != "" {
		auditPath = filepath.Join(s.dir, "audit.log")
	}
	s.pairMu.Lock()
	pairingOpen := s.pairWin.Open(s.now())
	pairingExpires := ""
	if pairingOpen {
		pairingExpires = s.pairWin.ExpiresAt().UTC().Format(time.RFC3339)
	}
	s.pairMu.Unlock()
	out := map[string]any{
		"ok": true, "version": version.Version, "hostname": host,
		"mode": cfg.Mode, "paused": cfg.Paused, "roots": roots,
		"audit_path":         auditPath,
		"paired":             s.paired(),
		"pairing_open":       pairingOpen,
		"pairing_expires_at": pairingExpires,
		"approvals_enabled":  cfg.approvalsEnabled(),
		"pending_approvals":  len(s.approvalMgr().list()),
		"pending_session":    s.sessions.count(),
		"uptime_sec":         int(time.Since(s.started).Seconds()),
	}
	ruleCount, ruleLastUsed := s.ruleStore().Stats()
	out["rules_count"] = ruleCount
	if ruleLastUsed != nil {
		out["rules_last_used_at"] = ruleLastUsed.UTC().Format(time.RFC3339)
	} else {
		out["rules_last_used_at"] = ""
	}
	pendingVoice, voiceWorking, voiceReplies := s.voiceBox().counts()
	out["pending_voice"] = pendingVoice
	out["voice_working"] = voiceWorking
	out["voice_replies"] = voiceReplies
	out["voice_speaking"] = voiceRT().Speaking()
	addVoiceLatencyStatus(out, s)
	s.screenMu.Lock()
	if s.screenKnown {
		out["screen_control_allowed"] = s.screenAllowed
	}
	s.screenMu.Unlock()
	if fp := s.clientKeyFingerprint(); fp != "" {
		out["client_key_fingerprint"] = fp
	}
	if s.control != nil {
		if active, until := s.control.active(time.Now()); active {
			out["control_active"] = true
			out["control_expires_at"] = until.UTC().Format(time.RFC3339)
		} else {
			out["control_active"] = false
			out["control_expires_at"] = ""
		}
	}
	writeJSON(w, http.StatusOK, out)
}

type fsListReq struct {
	Path string `json:"path"`
}

func (s *Server) handleFsList(w http.ResponseWriter, r *http.Request, body []byte) {
	var req fsListReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	path, err := s.checkPath(req.Path)
	if err != nil {
		s.audit.Log("fs_list", req.Path, "denied: "+err.Error())
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		s.audit.Log("fs_list", path, "error: "+err.Error())
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	out := []map[string]any{}
	for i, e := range entries {
		if i >= 500 {
			break
		}
		info, _ := e.Info()
		item := map[string]any{"name": e.Name(), "dir": e.IsDir()}
		if info != nil {
			item["size"] = info.Size()
			item["mtime"] = info.ModTime().UTC().Format(time.RFC3339)
		}
		out = append(out, item)
	}
	s.audit.Log("fs_list", path, fmt.Sprintf("ok %d entries", len(out)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": path, "entries": out, "truncated": len(entries) > 500})
}

type fsReadReq struct {
	Path     string `json:"path"`
	MaxBytes int    `json:"max_bytes"`
}

func (s *Server) handleFsRead(w http.ResponseWriter, r *http.Request, body []byte) {
	var req fsReadReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	path, err := s.checkPath(req.Path)
	if err != nil {
		s.audit.Log("fs_read", req.Path, "denied: "+err.Error())
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	max := req.MaxBytes
	if max <= 0 || max > 5<<20 {
		max = 1 << 20
	}
	f, err := os.Open(path)
	if err != nil {
		s.audit.Log("fs_read", path, "error: "+err.Error())
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(max)+1))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	truncated := len(data) > max
	if truncated {
		data = data[:max]
	}
	sum := sha256.Sum256(data)
	s.audit.Log("fs_read", path, fmt.Sprintf("ok %d bytes", len(data)))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "path": path, "size": len(data), "truncated": truncated,
		"sha256":         hex.EncodeToString(sum[:]),
		"content_base64": base64.StdEncoding.EncodeToString(data),
	})
}

type fsWriteReq struct {
	Path          string `json:"path"`
	ContentBase64 string `json:"content_base64"`
	CreateDirs    bool   `json:"create_dirs"`
}

func (s *Server) handleFsWrite(w http.ResponseWriter, r *http.Request, body []byte) {
	if s.config().Mode != "dev" {
		s.audit.Log("fs_write", "", "denied: readonly mode")
		writeErr(w, http.StatusForbidden, "readonly mode")
		return
	}
	var req fsWriteReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	path, err := s.checkPath(req.Path)
	if err != nil {
		s.audit.Log("fs_write", req.Path, "denied: "+err.Error())
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	data, err := base64.StdEncoding.DecodeString(req.ContentBase64)
	if err != nil || len(data) > 5<<20 {
		writeErr(w, http.StatusBadRequest, "bad or oversized content")
		return
	}
	if req.CreateDirs {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		// Re-check after creating dirs (symlink race guard).
		if _, err := s.checkPath(path); err != nil {
			s.audit.Log("fs_write", path, "denied after mkdir: "+err.Error())
			writeErr(w, http.StatusForbidden, err.Error())
			return
		}
	}
	tmp := path + ".museme-tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		s.audit.Log("fs_write", path, "error: "+err.Error())
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		s.audit.Log("fs_write", path, "rename error: "+err.Error())
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	sum := sha256.Sum256(data)
	s.audit.Log("fs_write", path, fmt.Sprintf("ok %d bytes sha256=%s", len(data), hex.EncodeToString(sum[:])))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "path": path, "size": len(data),
		"sha256": hex.EncodeToString(sum[:]),
	})
}

type execReq struct {
	Command    string `json:"command"`
	Cwd        string `json:"cwd"`
	TimeoutSec int    `json:"timeout_sec"`
}

type cappedBuffer struct {
	buf bytes.Buffer
	max int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.buf.Len() < c.max {
		room := c.max - c.buf.Len()
		if len(p) > room {
			c.buf.Write(p[:room])
		} else {
			c.buf.Write(p)
		}
	}
	return len(p), nil
}

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request, body []byte) {
	if s.config().Mode != "dev" {
		s.audit.Log("exec", "", "denied: readonly mode")
		writeErr(w, http.StatusForbidden, "readonly mode")
		return
	}
	var req execReq
	if err := json.Unmarshal(body, &req); err != nil || strings.TrimSpace(req.Command) == "" {
		writeErr(w, http.StatusBadRequest, "bad json or empty command")
		return
	}
	if err := checkCommand(req.Command); err != nil {
		s.audit.Log("exec", req.Command, "denied: "+err.Error())
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	cwd := req.Cwd
	if cwd == "" && len(s.config().Roots) > 0 {
		cwd = s.config().Roots[0]
	}
	if cwd == "" {
		s.audit.Log("exec", req.Command, "denied: no approved roots configured")
		writeErr(w, http.StatusForbidden, "no approved roots configured (run MuseME setup to choose a workspace folder)")
		return
	}
	checkedCwd, err := s.checkPath(cwd)
	if err != nil {
		s.audit.Log("exec", req.Command, "denied cwd: "+err.Error())
		writeErr(w, http.StatusForbidden, "cwd "+err.Error())
		return
	}
	// Sensitive commands go through the consent gate: exact-match
	// rules first (deny rules bite even with popups off), then the
	// tray card. Delete/git-push/install are never-remember and
	// always card (unless the human turned sensitive popups off).
	var gateRes *gateResult
	if display, canonical := sensitiveCanonical(req.Command); display != "" {
		sum := sha256.Sum256([]byte(req.Command))
		g := s.gate(gateRequest{
			Kind: "exec", Category: canonical, Display: display,
			Detail: req.Command, Canonical: req.Command + "\x00cwd=" + checkedCwd,
			Target: fmt.Sprintf("command sha256=%s len=%d",
				hex.EncodeToString(sum[:])[:12], len(req.Command)),
			Timeout: 120 * time.Second,
		})
		gateRes = &g
		if !g.approved() {
			s.audit.Log("exec", req.Command, g.errorText()+" decision="+string(g.Decision))
			writeGateErr(w, http.StatusForbidden, g)
			return
		}
	}
	timeout := req.TimeoutSec
	if timeout <= 0 {
		timeout = 60
	}
	if timeout > 600 {
		timeout = 600
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(timeout)*time.Second)
	defer cancel()

	shell := "powershell.exe"
	args := []string{"-NoProfile", "-NonInteractive", "-Command", req.Command}
	if runtime.GOOS != "windows" {
		shell = "sh"
		args = []string{"-c", req.Command}
	}
	cmd := exec.CommandContext(ctx, shell, args...)
	cmd.Dir = checkedCwd
	stdout := &cappedBuffer{max: 256 << 10}
	stderr := &cappedBuffer{max: 256 << 10}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	start := time.Now()
	err = cmd.Run()
	duration := time.Since(start)
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	timedOut := ctx.Err() == context.DeadlineExceeded
	if timedOut && cmd.Process != nil && runtime.GOOS == "windows" {
		// Kill the whole tree; CommandContext only kills PowerShell itself.
		_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
	}
	s.audit.Log("exec", req.Command+" [cwd="+checkedCwd+"]",
		fmt.Sprintf("exit=%d timeout=%v duration=%s", exitCode, timedOut, duration.Round(time.Millisecond)))
	out := map[string]any{
		"ok": true, "exit_code": exitCode, "timed_out": timedOut,
		"duration_ms": duration.Milliseconds(),
		"stdout":      stdout.buf.String(), "stderr": stderr.buf.String(),
	}
	if gateRes != nil {
		addDecision(out, *gateRes)
	}
	writeJSON(w, http.StatusOK, out)
}

// --- Tray endpoints (tray role only) -----------------------------------------

func (s *Server) handleApprovalsList(w http.ResponseWriter, r *http.Request, _ []byte) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pending": s.approvalMgr().list()})
}

type decideReq struct {
	ID string `json:"id"`
	// Choice is the flexible-approval pick from the consent card.
	// Approve (legacy boolean) is the once-only path: notification/
	// balloon actions and old trays can never create rules.
	Choice  string `json:"choice"`
	Approve *bool  `json:"approve"`
}

func (s *Server) handleApprovalsDecide(w http.ResponseWriter, r *http.Request, body []byte) {
	var req decideReq
	if err := json.Unmarshal(body, &req); err != nil || req.ID == "" {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	choice := rules.Choice(req.Choice)
	if choice == "" {
		if req.Approve == nil {
			writeErr(w, http.StatusBadRequest, "choice or approve required")
			return
		}
		choice = rules.DenyOnce
		if *req.Approve {
			choice = rules.ApproveOnce
		}
	}
	pa := s.approvalMgr().get(req.ID)
	if pa == nil {
		writeErr(w, http.StatusNotFound, "no such pending approval")
		return
	}
	if !rules.ValidChoice(pa.Category, choice) {
		// Never-remember categories cannot be remembered, even by a
		// buggy/malicious tray build. The card stays pending so the
		// human can still pick a valid once-only choice.
		s.audit.Log("approval_decision", pa.Display+": "+pa.Target,
			"refused invalid choice "+string(choice)+" for category "+pa.Category)
		writeErr(w, http.StatusBadRequest,
			"choice "+string(choice)+" is not allowed for "+pa.Category+" (never remembered)")
		return
	}
	if !s.approvalMgr().decideChoice(req.ID, choice) {
		writeErr(w, http.StatusNotFound, "no such pending approval")
		return
	}
	s.audit.Log("approval_decision", req.ID, "choice="+string(choice))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "choice": string(choice)})
}

// --- Approval rules manager (tray role only) ----------------------------------
//
// The paired client can neither list nor revoke rules: remembering
// is the human's local state. Revoke one / revoke all restores
// prompt-every-time; clear-session is the tray-restart signal that
// kills session rules and snoozes.

func (s *Server) handleRulesList(w http.ResponseWriter, r *http.Request, _ []byte) {
	store := s.ruleStore()
	count, lastUsed := store.Stats()
	out := map[string]any{
		"ok": true, "rules": store.List(), "rules_count": count,
		"rules_last_used_at": "",
	}
	if lastUsed != nil {
		out["rules_last_used_at"] = lastUsed.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, out)
}

type rulesRevokeReq struct {
	ID  string `json:"id"`
	All bool   `json:"all"`
}

func (s *Server) handleRulesRevoke(w http.ResponseWriter, r *http.Request, body []byte) {
	var req rulesRevokeReq
	if err := json.Unmarshal(body, &req); err != nil || (!req.All && req.ID == "") {
		writeErr(w, http.StatusBadRequest, "bad json: id or all required")
		return
	}
	store := s.ruleStore()
	if req.All {
		n := store.RevokeAll("windows-tray")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revoked": n})
		return
	}
	if !store.Revoke(req.ID, "windows-tray") {
		writeErr(w, http.StatusNotFound, "no such rule")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revoked": 1})
}

func (s *Server) handleRulesClearSession(w http.ResponseWriter, r *http.Request, _ []byte) {
	n := s.ruleStore().ClearSession("tray restart")
	s.audit.Log("rule_revoke", "clear-session", fmt.Sprintf("cleared %d session rules (tray restart)", n))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": n})
}

type controlReq struct {
	Paused           *bool   `json:"paused"`
	Mode             *string `json:"mode"`
	ApprovalsEnabled *bool   `json:"approvals_enabled"`
	// ControlStop lets the tray (menu stop, toggle off, local expiry)
	// clear the agent-side screen-control session.
	ControlStop *bool `json:"control_stop"`
	// ScreenControlAllowed mirrors the tray master toggle so
	// control_start can fail before a card is shown.
	ScreenControlAllowed *bool `json:"screen_control_allowed"`
}

func (s *Server) handleControl(w http.ResponseWriter, r *http.Request, body []byte) {
	var req controlReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if req.ScreenControlAllowed != nil {
		s.screenMu.Lock()
		s.screenKnown = true
		s.screenAllowed = *req.ScreenControlAllowed
		s.screenMu.Unlock()
		if req.Paused == nil && req.Mode == nil &&
			req.ApprovalsEnabled == nil && req.ControlStop == nil {
			// Toggle sync only: no config write, no audit spam.
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "screen_control_allowed": *req.ScreenControlAllowed,
			})
			return
		}
	}
	cfg := s.config()
	if req.Paused != nil {
		cfg.Paused = *req.Paused
	}
	if req.Mode != nil {
		if *req.Mode != "readonly" && *req.Mode != "dev" {
			writeErr(w, http.StatusBadRequest, "invalid mode")
			return
		}
		cfg.Mode = *req.Mode
	}
	if req.ApprovalsEnabled != nil {
		cfg.ApprovalsEnabled = req.ApprovalsEnabled
	}
	if req.ControlStop != nil && *req.ControlStop && s.control != nil {
		s.control.stop()
		s.audit.Log("session", "control_stop", "stopped from tray")
	}
	if err := s.updateConfig(cfg); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit.Log("control", fmt.Sprintf("paused=%v mode=%s approvals=%v", cfg.Paused, cfg.Mode, cfg.approvalsEnabled()), "set from tray")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "paused": cfg.Paused, "mode": cfg.Mode,
		"approvals_enabled": cfg.approvalsEnabled(),
	})
}

// --- Pairing -----------------------------------------------------------------
//
// Setup integration contract (what the installer/setup must do):
//
//   - Install the agent into C:\ProgramData\MuseME (museme-agent.exe
//     with config.json, cert.pem, key.pem, audit.log beside it) and
//     the tray into C:\ProgramData\MuseMETray (tray exe with
//     tray.json + tray.key beside it). Both dirs are always in the
//     agent's protected set, whatever the roots are.
//   - Write config.json with: listen ("tailnet:8765"), mode, roots
//     (the workspace folder(s) the user chose), tray_public_key
//     (base64 Ed25519 public key matching the tray's tray.key), and
//     client_public_key EMPTY. Setup never writes a client key and
//     never sees a pairing token.
//   - tray.json holds {addr, fingerprint} for the agent (addr is the
//     tailnet IP:8765 the agent binds; fingerprint is the agent cert
//     SHA256 hex, also printed by `museme fingerprint`).
//   - Final setup screen: tell the user to click the tray icon ->
//     "Pair a Muse...", copy the pairing code, and paste it into
//     their Muse, which runs `museme-client pair <code>`.
//     Pairing is tray-initiated only: there is no token file, no
//     pair CLI on the agent, and no setup-side pairing endpoint.
//     Re-pairing and revoking are tray menu actions too.
//
// Endpoints: POST /v1/pair/window (tray role) opens a 10-minute
// window and returns {addr, fingerprint, token, expires_at, code};
// POST /v1/pair (unauthenticated, token is the credential; the
// client pins TLS by the code's fingerprint) exchanges
// {token, public_key} after tray confirmation; POST
// /v1/pair/revoke (tray role) clears the paired key.

func (s *Server) handlePairWindow(w http.ResponseWriter, r *http.Request, _ []byte) {
	addr := s.addr
	if addr == "" {
		resolved, _, err := resolveListen(s.config().Listen)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "agent address unknown: "+err.Error())
			return
		}
		addr = resolved
	}
	fingerprint := s.fingerprint
	if fingerprint == "" {
		_, _, fp, err := ensureCert(s.dir, nil)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "agent certificate unavailable: "+err.Error())
			return
		}
		fingerprint = fp
	}
	tokenBytes := make([]byte, 16) // 128-bit token
	if _, err := rand.Read(tokenBytes); err != nil {
		writeErr(w, http.StatusInternalServerError, "token generation failed")
		return
	}
	token := hex.EncodeToString(tokenBytes)
	now := s.now()
	win := pairing.NewWindow(token, now, pairing.WindowTTL)
	s.pairMu.Lock()
	if s.pairWin != nil {
		s.pairWin.Close() // a new window replaces any previous one
	}
	s.pairWin = win
	s.pairMu.Unlock()
	expiresAt := win.ExpiresAt().UTC().Format(time.RFC3339)
	code, err := pairing.Code{
		Addr: addr, Fingerprint: fingerprint, Token: token, ExpiresAt: expiresAt,
	}.Encode()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Never audit the token or the code (it embeds the token).
	s.audit.Log("pair_window", "expires="+expiresAt, "opened from tray")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "addr": addr, "fingerprint": fingerprint,
		"token": token, "expires_at": expiresAt, "code": code,
	})
}

type pairReq struct {
	Token     string `json:"token"`
	PublicKey string `json:"public_key"` // base64 Ed25519
}

// handlePair is the one unauthenticated endpoint: the pairing token
// (128-bit, 10-minute, 5 attempts, single-use) plus the tray
// confirmation popup are the authorization. A correct token is
// consumed even if the user then denies in the popup, so a denied
// or timed-out pairing needs a fresh code from the tray.
func (s *Server) handlePair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body failed")
		return
	}
	var req pairReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	// Validate the key shape before claiming the token, so a buggy
	// client does not burn a good code; this reveals nothing about
	// the token.
	pub, err := parseKey(req.PublicKey)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "public_key must be base64 Ed25519")
		return
	}
	keyFP := pairing.KeyFingerprint(pub)

	s.pairMu.Lock()
	result := s.pairWin.Claim(req.Token, s.now())
	s.pairMu.Unlock()
	switch result {
	case pairing.ClaimOK:
		// proceed to tray confirmation below
	case pairing.ClaimWrongToken:
		s.audit.Log("pair", "key_fp="+keyFP+" from "+r.RemoteAddr, "denied: wrong token")
		writeErr(w, http.StatusForbidden, "invalid pairing token")
		return
	case pairing.ClaimExpired:
		s.audit.Log("pair", "key_fp="+keyFP+" from "+r.RemoteAddr, "denied: pairing window expired")
		writeErr(w, http.StatusForbidden, "pairing window expired; open a new one from the tray")
		return
	default:
		s.audit.Log("pair", "key_fp="+keyFP+" from "+r.RemoteAddr, "denied: no pairing window open")
		writeErr(w, http.StatusForbidden, "no pairing window open; click Pair a Muse in the tray first")
		return
	}

	wait := s.pairWait
	if wait <= 0 {
		wait = 120 * time.Second
	}
	replacing := s.paired()
	detail := "Client key fingerprint (SHA256):\n" + keyFP
	if replacing {
		detail += "\n\nThis replaces the currently paired Muse."
	}
	s.audit.Log("pair_request", "key_fp="+keyFP, "waiting for tray confirmation")
	// Pairing is never-remember: fresh card every time, no rule can
	// skip it. Deny+pause / ask-later are still offered.
	g := s.gate(gateRequest{
		Kind: "pair", Category: rules.CatPairing, Display: "Pair a Muse",
		Detail: detail, Target: "key_fp=" + keyFP, Canonical: keyFP,
		Timeout: wait, PromptWhenApprovalsOff: true,
	})
	if !g.approved() {
		reason := "denied in tray"
		msg := "pairing denied on the PC"
		if g.TimedOut {
			reason = "confirmation timed out (denied)"
			msg = "pairing confirmation timed out on the PC"
		} else if g.Decision == rules.Snoozed {
			reason = "snoozed in tray"
			msg = "pairing snoozed on the PC; ask again later"
		}
		s.audit.Log("pair", "key_fp="+keyFP, reason)
		writeJSON(w, http.StatusForbidden, map[string]any{
			"ok": false, "error": msg, "decision": string(g.Decision),
		})
		return
	}
	cfg := s.config()
	cfg.ClientPublicKey = base64.StdEncoding.EncodeToString(pub)
	if err := s.updateConfig(cfg); err != nil {
		s.audit.Log("pair", "key_fp="+keyFP, "error persisting key: "+err.Error())
		writeErr(w, http.StatusInternalServerError, "could not persist paired key: "+err.Error())
		return
	}
	s.audit.Log("pair", "key_fp="+keyFP, "paired")
	host, _ := os.Hostname()
	roots := cfg.Roots
	if roots == nil {
		roots = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "paired": true, "hostname": host, "roots": roots,
		"version": version.Version, "client_key_fingerprint": keyFP,
		"decision": string(rules.ApprovedOnce),
	})
}

func (s *Server) handlePairRevoke(w http.ResponseWriter, r *http.Request, _ []byte) {
	wasPaired := s.paired()
	fp := s.clientKeyFingerprint()
	// Also close any open pairing window: a code copied before the
	// revoke must not re-pair afterwards.
	s.pairMu.Lock()
	if s.pairWin != nil {
		s.pairWin.Close()
	}
	s.pairMu.Unlock()
	cfg := s.config()
	cfg.ClientPublicKey = ""
	if err := s.updateConfig(cfg); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit.Log("pair_revoke", "key_fp="+fp, fmt.Sprintf("revoked from tray (was_paired=%v)", wasPaired))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "paired": false, "was_paired": wasPaired})
}

// --- Session requests (launch, screen control, elevated exec) ---------------
//
// Session requests are executed by the tray companion in the user's
// interactive session (launch/install as the user, screenshot, input).
// The client POSTs /v1/session and blocks; the tray polls
// /v1/session/pending and POSTs /v1/session/result. Launch and
// control_start always require a tray popup approval, even when
// approvals_enabled is false. Screenshot content is never audited or
// stored by the agent; type-text is audited by length only. Activity
// updates (kind "activity", docs/CONTROL.md) drive the cursor
// capsule during a control session; labels audit as length+hash.

type inputAction struct {
	Type   string `json:"type"` // move|click|drag|scroll|type|key|wait
	X      int    `json:"x,omitempty"`
	Y      int    `json:"y,omitempty"`
	X2     int    `json:"x2,omitempty"`
	Y2     int    `json:"y2,omitempty"`
	Button string `json:"button,omitempty"` // left|right|middle
	Count  int    `json:"count,omitempty"`
	Delta  int    `json:"delta,omitempty"` // wheel units, 120 = one notch
	Text   string `json:"text,omitempty"`
	Combo  string `json:"combo,omitempty"` // e.g. "ctrl+s", "enter", "alt+tab"
	Ms     int    `json:"ms,omitempty"`
	Label  string `json:"label,omitempty"` // optional overlay caption, <=80 chars
	Speed  string `json:"speed,omitempty"` // fast (default, work) | natural (demo)
}

type sessionRequest struct {
	ID       string         `json:"id"`
	Kind     string         `json:"kind"` // launch|control_start|control_stop|screenshot|input|activity
	Path     string         `json:"path,omitempty"`
	Args     []string       `json:"args,omitempty"`
	Elevated bool           `json:"elevated,omitempty"`
	Minutes  int            `json:"minutes,omitempty"`
	Action   *inputAction   `json:"action,omitempty"`
	Actions  []*inputAction `json:"actions,omitempty"`   // batch input, executed in order
	Quality  int            `json:"quality,omitempty"`   // screenshot JPEG quality (default 60)
	MaxWidth int            `json:"max_width,omitempty"` // screenshot max width px (default 1280)
	// Region crops the screenshot (screen px); IfChangedHash skips
	// re-sending an unchanged frame; VerifyScreenshot captures one
	// fast screenshot after a batch, in the same request.
	Region           *screen.Region `json:"region,omitempty"`
	IfChangedHash    string         `json:"if_changed_hash,omitempty"`
	VerifyScreenshot bool           `json:"verify_screenshot,omitempty"`
	// Text is the clipboard_write payload (never audited in clear).
	Text string `json:"text,omitempty"`
	// Preapproved: the agent already ran the consent gate (card or
	// rule) for launch/control_start/exec_elevated/clipboard_write;
	// the tray executes without a second card. Tray-local paths
	// (voice) never set it, so their cards stay.
	Preapproved bool   `json:"preapproved,omitempty"`
	Decision    string `json:"decision,omitempty"`
	// activity: capsule update for the control overlay.
	ActivityState string `json:"activity_state,omitempty"`
	ActivityLabel string `json:"activity_label,omitempty"`
	ActivityClear bool   `json:"activity_clear,omitempty"`
	// exec_elevated: command runs elevated via tray popup + UAC.
	Command    string    `json:"command,omitempty"`
	Cwd        string    `json:"cwd,omitempty"`
	TimeoutSec int       `json:"timeout_sec,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	Created    time.Time `json:"created"`
	Expires    time.Time `json:"expires"`
	result     chan sessionResult
}

type sessionResult struct {
	ID               string  `json:"id,omitempty"`
	OK               bool    `json:"ok"`
	Error            string  `json:"error,omitempty"`
	PID              int     `json:"pid,omitempty"`
	ImageBase64      string  `json:"image_base64,omitempty"`
	Width            int     `json:"width,omitempty"`  // returned image width
	Height           int     `json:"height,omitempty"` // returned image height
	ScreenWidth      int     `json:"screen_width,omitempty"`
	ScreenHeight     int     `json:"screen_height,omitempty"`
	Scale            float64 `json:"scale,omitempty"` // image px per screen px
	ControlExpiresAt int64   `json:"control_expires_at,omitempty"`
	// Speed/frame metadata: ms per action, screenshot timing,
	// unchanged-frame hash, crop geometry.
	ActionMs  []int64        `json:"action_ms,omitempty"`
	FrameHash string         `json:"frame_hash,omitempty"`
	Unchanged bool           `json:"unchanged,omitempty"`
	Region    *screen.Region `json:"region,omitempty"`
	Decision  string         `json:"decision,omitempty"`
	// exec_elevated result (exit code is meaningful even when 0).
	ExitCode   int    `json:"exit_code"`
	Stdout     string `json:"stdout,omitempty"`
	Stderr     string `json:"stderr,omitempty"`
	TimedOut   bool   `json:"timed_out,omitempty"`
	DurationMs int64  `json:"duration_ms,omitempty"`
}

type sessionManager struct {
	mu      sync.Mutex
	pending map[string]*sessionRequest
}

func newSessionManager() *sessionManager {
	return &sessionManager{pending: map[string]*sessionRequest{}}
}

// submit blocks until the tray posts a result or the timeout expires.
func (m *sessionManager) submit(req *sessionRequest, timeout time.Duration) (sessionResult, bool) {
	idBytes := make([]byte, 8)
	_, _ = rand.Read(idBytes)
	req.ID = hex.EncodeToString(idBytes)
	req.Created = time.Now()
	req.Expires = req.Created.Add(timeout)
	req.result = make(chan sessionResult, 1)
	m.mu.Lock()
	m.pending[req.ID] = req
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.pending, req.ID)
		m.mu.Unlock()
	}()
	select {
	case res := <-req.result:
		return res, false
	case <-time.After(timeout):
		return sessionResult{}, true
	}
}

func (m *sessionManager) list() []*sessionRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []*sessionRequest{}
	for _, req := range m.pending {
		out = append(out, req)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out
}

func (m *sessionManager) complete(id string, res sessionResult) bool {
	m.mu.Lock()
	req, ok := m.pending[id]
	m.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case req.result <- res:
		return true
	default:
		return false
	}
}

func (m *sessionManager) count() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.pending)
}

// controlState tracks the screen-control session expiry agent-side.
// The tray tracks its own copy and re-checks every screenshot/input.
type controlState struct {
	mu      sync.Mutex
	expires time.Time
}

func (c *controlState) start(until time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expires = until
}

func (c *controlState) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expires = time.Time{}
}

func (c *controlState) active(now time.Time) (bool, time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.expires.IsZero() || !now.Before(c.expires) {
		return false, time.Time{}
	}
	return true, c.expires
}

func normalizeControlMinutes(m int) int {
	if m <= 0 {
		return 15
	}
	if m > 60 {
		return 60
	}
	return m
}

// validateLaunch checks extension + approved-root/protected scope.
func (s *Server) validateLaunch(raw string) (string, error) {
	ext := strings.ToLower(filepath.Ext(raw))
	if ext != ".exe" && ext != ".msi" {
		return "", fmt.Errorf("launch path must be .exe or .msi")
	}
	return s.checkPath(raw)
}

var namedKeys = map[string]bool{
	"enter": true, "esc": true, "escape": true, "tab": true, "space": true,
	"backspace": true, "delete": true, "del": true, "insert": true,
	"home": true, "end": true, "pageup": true, "pagedown": true,
	"up": true, "down": true, "left": true, "right": true,
	"ctrl": true, "control": true, "alt": true, "shift": true,
	"win": true, "meta": true, "capslock": true, "numlock": true,
	"printscreen": true, "pause": true, "menu": true,
	"-": true, "=": true, "[": true, "]": true, "\\": true,
	";": true, "'": true, ",": true, ".": true, "/": true, "`": true,
}

func validCombo(combo string) bool {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(combo)), "+")
	if len(parts) == 0 || len(parts) > 5 {
		return false
	}
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			return false
		}
		if len(p) == 1 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= '0' && p[0] <= '9')) {
			continue
		}
		if namedKeys[p] {
			continue
		}
		if len(p) >= 2 && p[0] == 'f' {
			if n, err := strconv.Atoi(p[1:]); err == nil && n >= 1 && n <= 12 {
				continue
			}
		}
		return false
	}
	return true
}

// validateLabel bounds the optional overlay caption: short, single
// line, no control characters. It is shown on the user's screen and
// audited (length + hash only), so it must never carry secrets or
// typed content. Input-action labels stay <=80 chars; explicit
// activity labels allow activity.MaxLabelRunes.
func validateLabel(label string) error {
	return activity.ValidateLabel(label, 80)
}

func validateInputAction(a *inputAction) error {
	if a == nil {
		return fmt.Errorf("missing action")
	}
	if err := validateLabel(a.Label); err != nil {
		return err
	}
	speed, err := screen.NormalizeSpeed(a.Speed)
	if err != nil {
		return err
	}
	a.Speed = speed // fast is the default for work; natural = demo
	coord := func(v int) bool { return v >= 0 && v <= 16384 }
	switch a.Type {
	case "move":
		if !coord(a.X) || !coord(a.Y) {
			return fmt.Errorf("move coords out of bounds")
		}
	case "click":
		if !coord(a.X) || !coord(a.Y) {
			return fmt.Errorf("click coords out of bounds")
		}
		switch a.Button {
		case "", "left", "right", "middle":
		default:
			return fmt.Errorf("invalid button %q", a.Button)
		}
		if a.Count < 0 || a.Count > 3 {
			return fmt.Errorf("click count must be 1-3")
		}
	case "drag":
		if !coord(a.X) || !coord(a.Y) || !coord(a.X2) || !coord(a.Y2) {
			return fmt.Errorf("drag coords out of bounds")
		}
	case "scroll":
		if !coord(a.X) || !coord(a.Y) {
			return fmt.Errorf("scroll coords out of bounds")
		}
		if a.Delta == 0 || a.Delta < -10000 || a.Delta > 10000 {
			return fmt.Errorf("scroll delta out of bounds")
		}
	case "type":
		if a.Text == "" || len(a.Text) > 10000 {
			return fmt.Errorf("type text must be 1-10000 bytes")
		}
	case "key":
		if !validCombo(a.Combo) {
			return fmt.Errorf("invalid key combo %q", a.Combo)
		}
	case "wait":
		if a.Ms < 0 || a.Ms > 10000 {
			return fmt.Errorf("wait ms must be 0-10000")
		}
	default:
		return fmt.Errorf("unknown input action %q", a.Type)
	}
	return nil
}

// validateInputBatch validates a whole batch up front (one
// request, no screenshot between actions; verify once at the end
// via verify_screenshot). Speed defaults to fast per action.
func validateInputBatch(actions []*inputAction) error {
	if len(actions) == 0 {
		return fmt.Errorf("empty batch")
	}
	if len(actions) > 20 {
		return fmt.Errorf("batch too large (max 20 actions)")
	}
	for i, a := range actions {
		if a == nil {
			return fmt.Errorf("batch action %d missing", i)
		}
		if err := validateInputAction(a); err != nil {
			return fmt.Errorf("batch action %d: %w", i, err)
		}
	}
	return nil
}

// auditDetail describes a session request without leaking content:
// launch args and type-text are never audited.
func sessionAuditDetail(req *sessionRequest) string {
	switch req.Kind {
	case "exec_elevated":
		// Command may contain secrets: audit hash + length only.
		// The full command is shown to the user in the tray popup.
		sum := sha256.Sum256([]byte(req.Command))
		return fmt.Sprintf("exec_elevated reason=%s cwd=%s cmd_sha256=%s cmd_len=%d timeout=%ds",
			strconv.Quote(req.Reason), req.Cwd, hex.EncodeToString(sum[:]),
			len(req.Command), req.TimeoutSec)
	case "launch":
		return fmt.Sprintf("launch %s elevated=%v", req.Path, req.Elevated)
	case "clipboard_write":
		sum := sha256.Sum256([]byte(req.Text))
		return fmt.Sprintf("clipboard_write len=%d sha256=%s",
			len(req.Text), hex.EncodeToString(sum[:])[:12])
	case "screenshot":
		region := "full"
		if req.Region != nil {
			region = fmt.Sprintf("%d,%d %dx%d", req.Region.X, req.Region.Y, req.Region.W, req.Region.H)
		}
		return fmt.Sprintf("screenshot region=%s max_width=%d quality=%d if_changed=%v",
			region, req.MaxWidth, req.Quality, req.IfChangedHash != "")
	case "control_start":
		return fmt.Sprintf("control_start minutes=%d", req.Minutes)
	case "activity":
		return activity.AuditDetail(activity.State(req.ActivityState),
			req.ActivityLabel, req.ActivityClear)
	case "input":
		if len(req.Actions) > 0 {
			parts := make([]string, len(req.Actions))
			for i, a := range req.Actions {
				parts[i] = sessionAuditDetail(&sessionRequest{Kind: "input", Action: a})
			}
			return "input batch [" + strings.Join(parts, "; ") + "]"
		}
		a := req.Action
		detail := ""
		switch a.Type {
		case "type":
			detail = fmt.Sprintf("input type len=%d", len(a.Text))
		case "key":
			detail = "input key " + a.Combo
		case "drag":
			detail = fmt.Sprintf("input drag %d,%d->%d,%d", a.X, a.Y, a.X2, a.Y2)
		case "scroll":
			detail = fmt.Sprintf("input scroll %d,%d delta=%d", a.X, a.Y, a.Delta)
		case "click":
			detail = fmt.Sprintf("input click %d,%d button=%s count=%d", a.X, a.Y, a.Button, a.Count)
		case "wait":
			detail = fmt.Sprintf("input wait ms=%d", a.Ms)
		default:
			detail = fmt.Sprintf("input %s %d,%d", a.Type, a.X, a.Y)
		}
		if a.Label != "" {
			detail += " " + activity.LabelAudit(a.Label)
		}
		return detail
	default:
		return req.Kind
	}
}

type sessionClientReq struct {
	Kind          string         `json:"kind"`
	Path          string         `json:"path"`
	Args          []string       `json:"args"`
	Elevated      bool           `json:"elevated"`
	Minutes       int            `json:"minutes"`
	Action        *inputAction   `json:"action"`
	Actions       []*inputAction `json:"actions"`
	Quality       int            `json:"quality"`
	MaxWidth      int            `json:"max_width"`
	Region        *screen.Region `json:"region"`
	IfChangedHash string         `json:"if_changed_hash"`
	Verify        bool           `json:"verify_screenshot"`
	Text          string         `json:"text"`
	ActivityState string         `json:"activity_state"`
	ActivityLabel string         `json:"activity_label"`
	ActivityClear bool           `json:"activity_clear"`
	Command       string         `json:"command"`
	Cwd           string         `json:"cwd"`
	TimeoutSec    int            `json:"timeout_sec"`
	Reason        string         `json:"reason"`
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request, body []byte) {
	var in sessionClientReq
	if err := json.Unmarshal(body, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	// Pause blocks session requests too, except control_stop and
	// activity clear (hiding the capsule must always work).
	activityClear := in.Kind == "activity" &&
		(in.ActivityClear || strings.EqualFold(strings.TrimSpace(in.ActivityState), "clear"))
	if s.config().Paused && in.Kind != "control_stop" && !activityClear {
		s.audit.Log("session", in.Kind, "denied: paused")
		writeErr(w, http.StatusLocked, "agent is paused")
		return
	}
	req := &sessionRequest{Kind: in.Kind}
	timeout := 30 * time.Second
	// Consent gate result for kinds that card (launch, elevated,
	// control_start, clipboard_write). The gate runs agent-side so
	// exact-match rules apply; the tray then executes preapproved
	// without a second card. Hard policy above/below still runs
	// first: a rule never overrides roots/readonly/pause/denylist.
	var gateRes *gateResult
	runGate := func(gr gateRequest) bool {
		g := s.gate(gr)
		gateRes = &g
		if !g.approved() {
			s.audit.Log("session", gr.Display+": "+gr.Target,
				g.errorText()+" decision="+string(g.Decision))
			writeGateErr(w, http.StatusForbidden, g)
			return false
		}
		req.Preapproved = true
		req.Decision = string(g.Decision)
		return true
	}
	switch in.Kind {
	case "launch":
		if s.config().Mode != "dev" {
			s.audit.Log("session", "launch", "denied: readonly mode")
			writeErr(w, http.StatusForbidden, "readonly mode")
			return
		}
		path, err := s.validateLaunch(in.Path)
		if err != nil {
			s.audit.Log("session", "launch "+in.Path, "denied: "+err.Error())
			writeErr(w, http.StatusForbidden, err.Error())
			return
		}
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			s.audit.Log("session", "launch "+path, "denied: not an existing file")
			writeErr(w, http.StatusBadRequest, "launch path is not an existing file")
			return
		}
		if len(in.Args) > 32 {
			writeErr(w, http.StatusBadRequest, "too many args (max 32)")
			return
		}
		for _, a := range in.Args {
			if len(a) > 1024 {
				writeErr(w, http.StatusBadRequest, "arg too long (max 1024)")
				return
			}
		}
		req.Path, req.Args, req.Elevated = path, in.Args, in.Elevated
		// Elevated launch and .msi install are never-remember;
		// a plain .exe launch may be remembered exactly
		// (path + exact arguments).
		category, display := rules.CatLaunch, "Launch in your session"
		if in.Elevated {
			category, display = rules.CatElevation, "Elevated launch"
		} else if strings.EqualFold(filepath.Ext(path), ".msi") {
			category, display = rules.CatInstall, "Install software (.msi)"
		}
		detail := path
		target := path
		if len(in.Args) > 0 {
			detail += " " + strings.Join(in.Args, " ")
			target = fmt.Sprintf("%s (+%d args)", path, len(in.Args))
		}
		if !runGate(gateRequest{
			Kind: "launch", Category: category, Display: display,
			Detail: detail, Target: target,
			Canonical: path + "\x00" + strings.Join(in.Args, "\x00"),
			Timeout:   180 * time.Second, PromptWhenApprovalsOff: true,
		}) {
			return
		}
		timeout = 30 * time.Second
		if in.Elevated {
			timeout = 180 * time.Second // UAC after the card
		}
	case "exec_elevated":
		if s.config().Mode != "dev" {
			s.audit.Log("exec_elevated", "", "denied: readonly mode")
			writeErr(w, http.StatusForbidden, "readonly mode")
			return
		}
		if strings.TrimSpace(in.Command) == "" || len(in.Command) > 10000 {
			writeErr(w, http.StatusBadRequest, "command must be 1-10000 bytes")
			return
		}
		if err := validateReason(in.Reason); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := checkElevatedCommand(in.Command); err != nil {
			sum := sha256.Sum256([]byte(in.Command))
			s.audit.Log("exec_elevated", fmt.Sprintf("reason=%s cmd_sha256=%s cmd_len=%d",
				strconv.Quote(in.Reason), hex.EncodeToString(sum[:]), len(in.Command)),
				"denied: "+err.Error())
			writeErr(w, http.StatusForbidden, err.Error())
			return
		}
		cwd := in.Cwd
		if cwd == "" && len(s.config().Roots) > 0 {
			cwd = s.config().Roots[0]
		}
		if cwd == "" {
			s.audit.Log("exec_elevated", "", "denied: no approved roots configured")
			writeErr(w, http.StatusForbidden, "no approved roots configured (run MuseME setup to choose a workspace folder)")
			return
		}
		checkedCwd, err := s.checkPath(cwd)
		if err != nil {
			s.audit.Log("exec_elevated", "cwd="+cwd, "denied cwd: "+err.Error())
			writeErr(w, http.StatusForbidden, "cwd "+err.Error())
			return
		}
		req.Command, req.Cwd, req.Reason = in.Command, checkedCwd, in.Reason
		req.TimeoutSec = normalizeElevatedTimeout(in.TimeoutSec)
		sum := sha256.Sum256([]byte(in.Command))
		if !runGate(gateRequest{
			Kind: "exec_elevated", Category: rules.CatElevation,
			Display: "Elevated execution", Detail: in.Command,
			Target: fmt.Sprintf("command sha256=%s len=%d cwd=%s",
				hex.EncodeToString(sum[:])[:12], len(in.Command), checkedCwd),
			Canonical: in.Command, Timeout: 180 * time.Second,
			PromptWhenApprovalsOff: true,
		}) {
			return
		}
		// UAC budget plus execution timeout + grace (card already done).
		timeout = time.Duration(150+req.TimeoutSec+30) * time.Second
	case "control_start":
		if s.config().Mode != "dev" {
			s.audit.Log("session", "control_start", "denied: readonly mode")
			writeErr(w, http.StatusForbidden, "readonly mode")
			return
		}
		req.Minutes = normalizeControlMinutes(in.Minutes)
		s.screenMu.Lock()
		known, allowed := s.screenKnown, s.screenAllowed
		s.screenMu.Unlock()
		if known && !allowed {
			s.audit.Log("session", "control_start", "denied: screen control disabled in tray menu")
			writeJSON(w, http.StatusForbidden, map[string]any{
				"ok": false, "error": "screen control disabled in tray menu",
				"decision": string(rules.DeniedOnce), "screen_control_allowed": false,
			})
			return
		}
		if !runGate(gateRequest{
			Kind: "control_start", Category: rules.CatScreenStart,
			Display:   "Screen control",
			Detail:    fmt.Sprintf("Allow screen control for %d minutes?", req.Minutes),
			Target:    fmt.Sprintf("screen control %d minutes", req.Minutes),
			Canonical: fmt.Sprintf("minutes=%d", req.Minutes),
			Timeout:   120 * time.Second, PromptWhenApprovalsOff: true,
		}) {
			return
		}
		timeout = 30 * time.Second
	case "clipboard_write":
		if s.config().Mode != "dev" {
			s.audit.Log("session", "clipboard_write", "denied: readonly mode")
			writeErr(w, http.StatusForbidden, "readonly mode")
			return
		}
		if in.Text == "" || len(in.Text) > 10000 {
			writeErr(w, http.StatusBadRequest, "clipboard text must be 1-10000 bytes")
			return
		}
		req.Text = in.Text
		sum := sha256.Sum256([]byte(in.Text))
		if !runGate(gateRequest{
			Kind: "clipboard_write", Category: rules.CatClipboardSet,
			Display: "Set clipboard", Detail: in.Text,
			Target: fmt.Sprintf("clipboard text len=%d sha256=%s",
				len(in.Text), hex.EncodeToString(sum[:])[:12]),
			Canonical: in.Text, Timeout: 120 * time.Second,
			PromptWhenApprovalsOff: true,
		}) {
			return
		}
		timeout = 30 * time.Second
	case "control_stop":
		// No popup; clear agent-side immediately, tray ack is best-effort.
		s.control.stop()
	case "screenshot", "input":
		if active, _ := s.control.active(time.Now()); !active {
			s.audit.Log("session", in.Kind, "denied: no active control session")
			writeErr(w, http.StatusForbidden, "no active control session")
			return
		}
		// Fast screenshot defaults (1280/q60); region crop and
		// unchanged-frame hash are opt-in per request. The same
		// options apply to a batch's verify screenshot.
		applyShotOpts := func() bool {
			if in.Quality != 0 && (in.Quality < 30 || in.Quality > 95) {
				writeErr(w, http.StatusBadRequest, "quality must be 30-95")
				return false
			}
			if in.MaxWidth != 0 && (in.MaxWidth < 320 || in.MaxWidth > 3840) {
				writeErr(w, http.StatusBadRequest, "max_width must be 320-3840")
				return false
			}
			if in.Region != nil {
				if err := screen.ValidateRegion(*in.Region); err != nil {
					writeErr(w, http.StatusBadRequest, err.Error())
					return false
				}
			}
			if in.IfChangedHash != "" {
				if raw, err := hex.DecodeString(in.IfChangedHash); err != nil || len(raw) != 32 {
					writeErr(w, http.StatusBadRequest, "if_changed_hash must be a SHA-256 hex string")
					return false
				}
			}
			req.Quality, req.MaxWidth = in.Quality, in.MaxWidth
			if req.Quality == 0 {
				req.Quality = screen.DefaultQuality
			}
			if req.MaxWidth == 0 {
				req.MaxWidth = screen.DefaultMaxWidth
			}
			req.Region, req.IfChangedHash = in.Region, in.IfChangedHash
			return true
		}
		if in.Kind == "screenshot" {
			if !applyShotOpts() {
				return
			}
		}
		if in.Kind == "input" {
			if len(in.Actions) > 0 {
				if err := validateInputBatch(in.Actions); err != nil {
					s.audit.Log("session", "input batch", "denied: "+err.Error())
					writeErr(w, http.StatusBadRequest, err.Error())
					return
				}
				req.Actions = in.Actions
				timeout = 90 * time.Second // natural motion + waits, worst case
			} else {
				if err := validateInputAction(in.Action); err != nil {
					s.audit.Log("session", "input", "denied: "+err.Error())
					writeErr(w, http.StatusBadRequest, err.Error())
					return
				}
				req.Action = in.Action
			}
			if in.Verify {
				// One request: batch, then one fast verify
				// screenshot. No screenshot between actions.
				if !applyShotOpts() {
					return
				}
				req.VerifyScreenshot = true
				timeout += 30 * time.Second
			}
		}
	case "activity":
		// Capsule update (docs/CONTROL.md). Setting activity needs
		// an active control session — the capsule only exists
		// inside one; clearing is always allowed. Short timeout:
		// the tray polls every ~75ms during control, and a stale
		// "Thinking" must never block Muse for long.
		timeout = 5 * time.Second
		if activityClear {
			if in.ActivityLabel != "" {
				writeErr(w, http.StatusBadRequest, "activity clear takes no label")
				return
			}
			req.ActivityClear = true
			break
		}
		state, label, err := activity.Validate(in.ActivityState, in.ActivityLabel)
		if err != nil {
			s.audit.Log("session", "activity", "denied: "+err.Error())
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if active, _ := s.control.active(time.Now()); !active {
			s.audit.Log("session", activity.AuditDetail(state, label, false),
				"denied: no active control session")
			writeErr(w, http.StatusForbidden, "no active control session")
			return
		}
		req.ActivityState, req.ActivityLabel = string(state), label
	default:
		writeErr(w, http.StatusBadRequest, "unknown session kind "+in.Kind)
		return
	}

	detail := sessionAuditDetail(req)
	s.audit.Log("session_request", detail, "waiting for tray")
	res, timedOut := s.sessions.submit(req, timeout)
	if timedOut {
		if in.Kind == "activity" && req.ActivityClear {
			// Hiding the capsule is best-effort; the overlay also
			// dies with the control session itself.
			s.audit.Log("session", detail, "tray did not ack clear")
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "kind": "activity", "activity_clear": true, "tray_ack": false,
			})
			return
		}
		if in.Kind == "control_stop" {
			s.audit.Log("session", detail, "stopped agent-side, tray did not ack")
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "control_active": false, "tray_ack": false,
			})
			return
		}
		s.audit.Log("session", detail, "timed out waiting for tray (denied)")
		out := map[string]any{"ok": false,
			"error": "session request timed out (tray not responding or not approved)"}
		if gateRes != nil {
			addDecision(out, *gateRes)
		}
		writeJSON(w, http.StatusGatewayTimeout, out)
		return
	}
	if !res.OK {
		msg := res.Error
		if msg == "" {
			msg = "tray refused session request"
		}
		event := "session"
		result := "denied/error: " + msg
		if in.Kind == "exec_elevated" {
			event = "exec_elevated"
			switch {
			case strings.Contains(msg, "UAC cancelled"):
				result = "uac_cancelled"
			case strings.Contains(msg, "denied"):
				result = "denied"
			default:
				result = "error: " + msg
			}
		}
		s.audit.Log(event, detail, result)
		status := http.StatusForbidden
		if in.Kind == "screenshot" || in.Kind == "input" {
			status = http.StatusBadGateway
		}
		out := map[string]any{"ok": false, "error": msg}
		if gateRes != nil {
			addDecision(out, *gateRes)
		}
		writeJSON(w, status, out)
		return
	}
	out := map[string]any{"ok": true, "kind": in.Kind}
	if gateRes != nil {
		addDecision(out, *gateRes)
	}
	switch in.Kind {
	case "exec_elevated":
		out["elevated"] = true
		out["exit_code"] = res.ExitCode
		out["stdout"] = res.Stdout
		out["stderr"] = res.Stderr
		out["timed_out"] = res.TimedOut
		out["duration_ms"] = res.DurationMs
		s.audit.Log("exec_elevated", detail, fmt.Sprintf("exit=%d timeout=%v duration_ms=%d",
			res.ExitCode, res.TimedOut, res.DurationMs))
	case "launch":
		out["path"] = req.Path
		out["elevated"] = req.Elevated
		out["pid"] = res.PID
		s.audit.Log("session", detail, fmt.Sprintf("launched pid=%d decision=%s", res.PID, req.Decision))
	case "control_start":
		until := time.Unix(res.ControlExpiresAt, 0)
		if res.ControlExpiresAt <= time.Now().Unix() {
			until = time.Now().Add(time.Duration(req.Minutes) * time.Minute)
		}
		s.control.start(until)
		out["control_active"] = true
		out["control_expires_at"] = until.UTC().Format(time.RFC3339)
		out["minutes"] = req.Minutes
		s.audit.Log("session", detail, "control active until "+until.UTC().Format(time.RFC3339))
	case "control_stop":
		out["control_active"] = false
		out["tray_ack"] = true
		s.audit.Log("session", detail, "control stopped")
	case "clipboard_write":
		out["duration_ms"] = res.DurationMs
		s.audit.Log("session", detail, fmt.Sprintf("ok duration_ms=%d decision=%s",
			res.DurationMs, req.Decision))
	case "screenshot":
		out["image_base64"] = res.ImageBase64
		out["width"], out["height"] = res.Width, res.Height
		out["screen_width"], out["screen_height"] = res.ScreenWidth, res.ScreenHeight
		out["scale"] = res.Scale
		out["frame_hash"] = res.FrameHash
		out["unchanged"] = res.Unchanged
		out["duration_ms"] = res.DurationMs
		if res.Region != nil {
			out["region"] = res.Region
		}
		s.audit.Log("session", detail, fmt.Sprintf(
			"ok %dx%d screen=%dx%d scale=%.3f unchanged=%v duration_ms=%d",
			res.Width, res.Height, res.ScreenWidth, res.ScreenHeight,
			res.Scale, res.Unchanged, res.DurationMs))
	case "input":
		out["duration_ms"] = res.DurationMs
		out["action_ms"] = res.ActionMs
		if req.VerifyScreenshot {
			out["verify"] = true
			out["image_base64"] = res.ImageBase64
			out["width"], out["height"] = res.Width, res.Height
			out["screen_width"], out["screen_height"] = res.ScreenWidth, res.ScreenHeight
			out["scale"] = res.Scale
			out["frame_hash"] = res.FrameHash
			out["unchanged"] = res.Unchanged
			if res.Region != nil {
				out["region"] = res.Region
			}
		}
		s.audit.Log("session", detail, fmt.Sprintf(
			"ok duration_ms=%d action_ms=%v verify=%v unchanged=%v",
			res.DurationMs, res.ActionMs, req.VerifyScreenshot, res.Unchanged))
	case "activity":
		out["activity_clear"] = req.ActivityClear
		if !req.ActivityClear {
			out["activity_state"] = req.ActivityState
		}
		s.audit.Log("session", detail, "ok")
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSessionPending(w http.ResponseWriter, r *http.Request, _ []byte) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pending": s.sessions.list()})
}

func (s *Server) handleSessionResult(w http.ResponseWriter, r *http.Request, body []byte) {
	var res sessionResult
	if err := json.Unmarshal(body, &res); err != nil || res.ID == "" {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if !s.sessions.complete(res.ID, res) {
		writeErr(w, http.StatusNotFound, "no such pending session request")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- TLS + bind --------------------------------------------------------------

func ensureCert(dir string, ip net.IP) (certFile, keyFile, fingerprint string, err error) {
	certFile = filepath.Join(dir, "cert.pem")
	keyFile = filepath.Join(dir, "key.pem")
	if data, err := os.ReadFile(certFile); err == nil {
		block, _ := pem.Decode(data)
		if block != nil {
			sum := sha256.Sum256(block.Bytes)
			return certFile, keyFile, hex.EncodeToString(sum[:]), nil
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", "", err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	tmpl := x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "MuseME"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
	}
	if ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		return "", "", "", err
	}
	keyDer, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", "", "", err
	}
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return "", "", "", err
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDer}), 0o600); err != nil {
		return "", "", "", err
	}
	sum := sha256.Sum256(der)
	return certFile, keyFile, hex.EncodeToString(sum[:]), nil
}

// tailnetIP finds this machine's Tailscale IPv4 (100.64.0.0/10).
func tailnetIP() (net.IP, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			ip4 := ip.To4()
			if ip4 != nil && ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
				return ip4, nil
			}
		}
	}
	return nil, fmt.Errorf("no Tailscale interface address found (is Tailscale running?)")
}

func resolveListen(listen string) (string, net.IP, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", nil, err
	}
	if host == "tailnet" {
		ip, err := tailnetIP()
		if err != nil {
			return "", nil, err
		}
		return net.JoinHostPort(ip.String(), port), ip, nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return "", nil, fmt.Errorf("listen host must be 'tailnet' or an IP, got %q", host)
	}
	// Refuse non-tailnet binds: this API must never face LAN/internet.
	ip4 := ip.To4()
	if ip4 == nil || ip4[0] != 100 || ip4[1] < 64 || ip4[1] > 127 {
		return "", nil, fmt.Errorf("refusing to bind non-Tailscale address %s", host)
	}
	return listen, ip, nil
}

func serve(cfgPath string) error {
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		return err
	}
	dir := filepath.Dir(cfgPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
		if err := saveConfig(cfgPath, cfg); err != nil {
			return err
		}
	}
	audit, err := openAudit(filepath.Join(dir, "audit.log"))
	if err != nil {
		return err
	}
	addr, ip, err := resolveListen(cfg.Listen)
	if err != nil {
		return err
	}
	certFile, keyFile, fingerprint, err := ensureCert(dir, ip)
	if err != nil {
		return err
	}
	info, _ := os.Stat(cfgPath)
	exeDir := ""
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	}
	s := &Server{
		cfgPath: cfgPath, dir: dir, exeDir: exeDir, audit: audit, started: time.Now(),
		addr: addr, fingerprint: fingerprint,
		cfg: cfg, nonces: map[string]time.Time{}, approvals: newApprovalManager(),
		sessions: newSessionManager(), control: &controlState{},
	}
	if info != nil {
		s.cfgMtime = info.ModTime()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": version.Version})
	})
	mux.HandleFunc("/v1/status", s.auth(true, "client tray", s.handleStatus))
	mux.HandleFunc("/v1/fs/list", s.auth(false, "client", s.handleFsList))
	mux.HandleFunc("/v1/fs/read", s.auth(false, "client", s.handleFsRead))
	mux.HandleFunc("/v1/fs/write", s.auth(false, "client", s.handleFsWrite))
	mux.HandleFunc("/v1/exec", s.auth(false, "client", s.handleExec))
	mux.HandleFunc("/v1/approvals", s.auth(true, "tray", s.handleApprovalsList))
	mux.HandleFunc("/v1/approvals/decide", s.auth(true, "tray", s.handleApprovalsDecide))
	mux.HandleFunc("/v1/rules", s.auth(true, "tray", s.handleRulesList))
	mux.HandleFunc("/v1/rules/revoke", s.auth(true, "tray", s.handleRulesRevoke))
	mux.HandleFunc("/v1/rules/clear-session", s.auth(true, "tray", s.handleRulesClearSession))
	mux.HandleFunc("/v1/control", s.auth(true, "tray", s.handleControl))
	mux.HandleFunc("/v1/roots/change", s.auth(true, "tray", s.handleRootsChange))
	// Session: client submits (pause checked in handler so control_stop
	// still works while paused); tray polls and posts results.
	// Pairing: tray opens/revokes; /v1/pair itself is token-gated
	// (see handlePair) and works while paused/unpaired by design.
	mux.HandleFunc("/v1/pair/window", s.auth(true, "tray", s.handlePairWindow))
	mux.HandleFunc("/v1/pair/revoke", s.auth(true, "tray", s.handlePairRevoke))
	mux.HandleFunc("/v1/pair", s.handlePair)
	mux.HandleFunc("/v1/session", s.auth(true, "client", s.handleSession))
	mux.HandleFunc("/v1/session/pending", s.auth(true, "tray", s.handleSessionPending))
	mux.HandleFunc("/v1/session/result", s.auth(true, "tray", s.handleSessionResult))
	// Voice inbox: device (tray role) posts transcripts and picks
	// up replies; paired Muse (client role) polls/acks/replies.
	// All work while paused so Muse can answer "I'm paused" — the
	// actions a transcript asks for still hit pause/consent gates.
	mux.HandleFunc("/v1/voice/inbox", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			s.auth(true, "tray", s.handleVoiceInboxPost)(w, r)
		} else {
			s.auth(true, "client", s.handleVoiceInboxList)(w, r)
		}
	})
	mux.HandleFunc("/v1/voice/ack", s.auth(true, "client", s.handleVoiceAck))
	mux.HandleFunc("/v1/voice/reply", s.auth(true, "client", s.handleVoiceReply))
	mux.HandleFunc("/v1/voice/replies", s.auth(true, "tray", s.handleVoiceReplies))
	mux.HandleFunc("/v1/voice/delivered", s.auth(true, "tray", s.handleVoiceDelivered))
	mux.HandleFunc("/v1/voice/cancel", s.auth(true, "tray", s.handleVoiceCancel))
	mux.HandleFunc("/v1/voice/session/start", s.auth(true, "tray", s.handleVoiceSession("speaking")))
	mux.HandleFunc("/v1/voice/session/partial", s.auth(true, "tray", s.handleVoiceSession("partial")))
	mux.HandleFunc("/v1/voice/session/final", s.auth(true, "tray", s.handleVoiceSession("final")))
	mux.HandleFunc("/v1/voice/session/cancel", s.auth(true, "tray", s.handleVoiceSession("cancelled")))
	mux.HandleFunc("/v1/voice/wait", s.auth(true, "client", s.handleVoiceWait))

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}
	audit.Log("start", "listen="+addr+" mode="+cfg.Mode, "ok")
	fmt.Printf("MuseME %s listening on https://%s (mode=%s paused=%v)\n", version.Version, addr, cfg.Mode, cfg.Paused)
	fmt.Printf("TLS cert SHA256 fingerprint: %s\n", fingerprint)
	fmt.Printf("Config: %s\nAudit:  %s\n", cfgPath, filepath.Join(dir, "audit.log"))
	if !s.paired() {
		fmt.Println("Not paired yet: click the tray icon -> Pair a Muse...")
	}
	if len(cfg.Roots) == 0 {
		fmt.Println("No approved roots configured: file/exec access is denied until setup chooses a workspace folder.")
	}
	return srv.ListenAndServeTLS(certFile, keyFile)
}

func main() {
	args := os.Args[1:]
	cfgPath := ""
	// -config may appear anywhere.
	filtered := []string{}
	for i := 0; i < len(args); i++ {
		if args[i] == "-config" && i+1 < len(args) {
			cfgPath = args[i+1]
			i++
		} else {
			filtered = append(filtered, args[i])
		}
	}
	args = filtered
	if cfgPath == "" {
		exe, err := os.Executable()
		if err == nil {
			cfgPath = filepath.Join(filepath.Dir(exe), "config.json")
		} else {
			cfgPath = "config.json"
		}
	}
	cmd := "serve"
	if len(args) > 0 {
		cmd = args[0]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(cfgPath)
	case "version":
		fmt.Println("MuseME", version.Version)
	case "fingerprint":
		_, _, fp, ferr := ensureCert(filepath.Dir(cfgPath), nil)
		if ferr == nil {
			fmt.Println(fp)
		}
		err = ferr
	case "pause", "resume":
		var cfg Config
		cfg, err = loadConfig(cfgPath)
		if err == nil {
			cfg.Paused = cmd == "pause"
			err = saveConfig(cfgPath, cfg)
			if err == nil {
				fmt.Println("paused =", cfg.Paused)
			}
		}
	case "set-mode":
		if len(args) < 2 || (args[1] != "readonly" && args[1] != "dev") {
			err = fmt.Errorf("usage: set-mode <readonly|dev>")
			break
		}
		var cfg Config
		cfg, err = loadConfig(cfgPath)
		if err == nil {
			cfg.Mode = args[1]
			err = saveConfig(cfgPath, cfg)
			if err == nil {
				fmt.Println("mode =", cfg.Mode)
			}
		}
	case "audit-verify":
		var n int
		n, err = verifyAudit(filepath.Join(filepath.Dir(cfgPath), "audit.log"))
		if err == nil {
			fmt.Printf("audit chain OK (%d entries)\n", n)
		}
	default:
		err = fmt.Errorf("unknown command %q (serve|version|fingerprint|pause|resume|set-mode|audit-verify)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
