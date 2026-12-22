// MuseME Setup — redistributable installer/uninstaller wizard.
//
// Pure helpers (no build tag): everything in this file is platform
// independent and unit-tested on Linux. The Windows engine lives in
// install_windows.go, the wizard UI in ui_windows.go, and the raw
// Win32/COM plumbing in win32_windows.go.
//
// Security model (1.0.0):
//   - Agent runs as the non-admin local user "museme", bound to the
//     Tailscale address only (listen "tailnet:8765"), TLS pinned by
//     SHA-256 certificate fingerprint.
//   - Agent dir  C:\ProgramData\MuseME      (SYSTEM/Admins full,
//     museme modify, installing user read/execute; key.pem tighter).
//   - Tray dir   C:\ProgramData\MuseMETray  (SYSTEM/Admins/installing
//     user full, NO museme access — the tray key and the copy of
//     this setup program live here so the agent cannot tamper with
//     either; setup later runs elevated, so it must never sit in a
//     folder the agent can write).
//   - Shared workspace (default %USERPROFILE%\MuseMEWorkspace):
//     installing user full, museme modify; parents get traverse-only
//     (X, no list) for museme so it can reach the folder without
//     seeing the rest of the profile.
//   - Approvals ON, screen-control master OFF, watchdog ON by default.
//   - Pairing is tray-initiated ("Pair a Muse" in the tray menu gives a
//     10-minute code). Setup installs with client_public_key "" and
//     instructs the user to pair from the tray on the final screen.
package main

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"museme/internal/tailscale"
)

// Version is the release this setup installs. Kept as a const (the core
// agent also uses a const), so the build scripts name artifacts with the
// same string instead of using -ldflags -X.
const Version = "1.2.1"

const (
	AgentUserName   = "museme"
	AgentTaskName   = "MuseME"
	TrayTaskName    = "MuseMETray"
	FirewallRule    = "MuseME"
	AgentPort       = 8765
	TailnetCIDR     = "100.64.0.0/10"
	AgentDirName    = `MuseME`     // under %ProgramData%
	TrayDirName     = `MuseMETray` // under %ProgramData%
	WorkspaceName   = `MuseMEWorkspace`
	TailscaleDLPage = tailscale.DownloadPageURL

	// Well-known SIDs — ACLs and rights are always SID-based, never
	// localized account/group names (the reference machine runs French
	// Windows; "Administrators"/"Users" do not exist there).
	SIDSystem         = "S-1-5-18"
	SIDAdmins         = "S-1-5-32-544"
	SIDUsers          = "S-1-5-32-545"
	SDDLFull          = "FA"
	SDDLModify        = "0x1301bf" // FILE_GENERIC_READ|WRITE|EXECUTE|DELETE
	SDDLReadExec      = "0x1200a9" // FILE_GENERIC_READ|EXECUTE
	TaskGrantRights   = "GRGX"     // generic read+execute: run the task
	PasswordLength    = 48
	PairingHintWindow = "10 minutes"
)

// Options is the parsed command line.
type Options struct {
	Uninstall       bool
	Silent          bool
	KeepData        bool // uninstall: copy audit/setup logs to workspace (default true)
	RemoveUser      bool // uninstall: also delete the museme account
	Workspace       string
	InstallUserSID  string // captured before UAC elevation
	InstallUserHome string // installing user's profile dir (pre-elevation)
	ElevatedAttempt bool   // internal: already relaunched via runas once
	ShowVersion     bool
	NoElevate       bool // diagnostics: fail instead of self-elevating
}

// ParseOptions parses setup flags. Unknown flags are an error (fail
// loudly rather than silently ignoring a typo like -remove-user).
func ParseOptions(args []string) (Options, error) {
	o := Options{KeepData: true}
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, val, hasVal := a, "", false
		if j := strings.Index(a, "="); j >= 0 {
			name, val, hasVal = a[:j], a[j+1:], true
		}
		boolVal := func(def bool) (bool, error) {
			if !hasVal {
				return def, nil
			}
			return strconv.ParseBool(val)
		}
		var err error
		switch strings.ToLower(name) {
		case "-uninstall", "--uninstall", "/uninstall":
			o.Uninstall, err = boolVal(true)
		case "-silent", "--silent", "-quiet", "/silent", "/quiet", "-s":
			o.Silent, err = boolVal(true)
		case "-keep-data", "--keep-data":
			o.KeepData, err = boolVal(true)
		case "-remove-data", "--remove-data":
			var v bool
			v, err = boolVal(true)
			o.KeepData = !v
		case "-remove-user", "--remove-user":
			o.RemoveUser, err = boolVal(true)
		case "-workspace", "--workspace":
			if !hasVal {
				if i+1 >= len(args) {
					return o, fmt.Errorf("%s needs a path", name)
				}
				i++
				val = args[i]
			}
			o.Workspace = val
		case "-install-user-sid":
			if !hasVal && i+1 < len(args) {
				i++
				val = args[i]
			}
			o.InstallUserSID = val
		case "-install-user-home":
			if !hasVal && i+1 < len(args) {
				i++
				val = args[i]
			}
			o.InstallUserHome = val
		case "-elevated-attempt":
			o.ElevatedAttempt = true
		case "-no-elevate":
			o.NoElevate = true
		case "-version", "--version", "-v":
			o.ShowVersion = true
		case "-help", "--help", "-h", "/?":
			return o, ErrHelp
		default:
			return o, fmt.Errorf("unknown option %q (try -help)", a)
		}
		if err != nil {
			return o, fmt.Errorf("bad value for %s: %w", name, err)
		}
	}
	if o.InstallUserSID != "" && !ValidSID(o.InstallUserSID) {
		return o, fmt.Errorf("invalid -install-user-sid %q", o.InstallUserSID)
	}
	return o, nil
}

var ErrHelp = fmt.Errorf("help requested")

const UsageText = `MuseME Setup ` + Version + `

Usage:
  MuseME-Setup.exe                     install / repair (wizard)
  MuseME-Setup.exe -silent [-workspace <path>]
  MuseME-Setup.exe -uninstall          uninstall (wizard)
  MuseME-Setup.exe -uninstall -silent [-keep-data=false] [-remove-user]
  MuseME-Setup.exe -version

Uninstall keeps the shared workspace always; by default it also copies
the audit and setup logs into <workspace>\MuseME-backup-<time>\.
The museme account is removed only with -remove-user.
Setup self-elevates via UAC when needed.`

// --- passwords ---------------------------------------------------------------

const (
	pwLower  = "abcdefghijkmnpqrstuvwxyz" // no l/o ambiguity not required, kept simple
	pwUpper  = "ABCDEFGHJKLMNPQRSTUVWXYZ"
	pwDigit  = "23456789"
	pwSymbol = "!#%+,-.:;=?@^_~"
)

// GeneratePassword returns a random password of the given length with at
// least one character from each class. The charset deliberately avoids
// quotes, backslash, space, <>& and $ so the value is safe in task XML,
// netsh/secedit files and shell quoting — although it is never logged,
// shown, or put on a command line by the primary install path.
func GeneratePassword(length int) (string, error) {
	if length < 16 {
		length = 16
	}
	all := pwLower + pwUpper + pwDigit + pwSymbol
	pick := func(set string) (byte, error) {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(set))))
		if err != nil {
			return 0, err
		}
		return set[n.Int64()], nil
	}
	out := make([]byte, 0, length)
	for _, set := range []string{pwLower, pwUpper, pwDigit, pwSymbol} {
		c, err := pick(set)
		if err != nil {
			return "", err
		}
		out = append(out, c)
	}
	for len(out) < length {
		c, err := pick(all)
		if err != nil {
			return "", err
		}
		out = append(out, c)
	}
	// Fisher-Yates shuffle so class positions are not predictable.
	for i := len(out) - 1; i > 0; i-- {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			return "", err
		}
		j := int(n.Int64())
		out[i], out[j] = out[j], out[i]
	}
	return string(out), nil
}

// --- config generation ---------------------------------------------------------

// AgentConfig mirrors cmd/museme-agent Config JSON exactly.
type AgentConfig struct {
	Listen           string   `json:"listen"`
	Mode             string   `json:"mode"`
	Roots            []string `json:"roots"`
	Protected        []string `json:"protected"`
	ClientPublicKey  string   `json:"client_public_key"`
	TrayPublicKey    string   `json:"tray_public_key"`
	Paused           bool     `json:"paused"`
	ApprovalsEnabled *bool    `json:"approvals_enabled,omitempty"`
}

// TrayConfig mirrors cmd/museme-tray trayConfig JSON exactly.
type TrayConfig struct {
	Addr               string `json:"addr"`
	Fingerprint        string `json:"fingerprint"`
	AllowScreenControl bool   `json:"allow_screen_control"`
	WatchdogEnabled    *bool  `json:"watchdog_enabled,omitempty"`
	// Update fields mirror the tray's auto-update config; preserved
	// across Setup upgrades so update checking is not silently reset.
	UpdateRepo                string `json:"update_repo,omitempty"`
	UpdateCheckEnabled        *bool  `json:"update_check_enabled,omitempty"`
	UpdateLastCheckUnix       int64  `json:"update_last_check_unix,omitempty"`
	UpdateLastNotifiedVersion string `json:"update_last_notified_version,omitempty"`
}

func boolPtr(b bool) *bool { return &b }

// NewAgentConfig builds a fresh-install agent config.
func NewAgentConfig(workspace, agentDir, trayDir, trayPublicKeyB64 string) AgentConfig {
	return AgentConfig{
		// Literal "tailnet" (not a pinned IP): the agent resolves the
		// current Tailscale address at start and refuses non-tailnet
		// binds, so an IP change does not break the install.
		Listen:           "tailnet:" + strconv.Itoa(AgentPort),
		Mode:             "dev",
		Roots:            []string{workspace},
		Protected:        []string{agentDir, trayDir},
		ClientPublicKey:  "", // filled by tray-initiated pairing
		TrayPublicKey:    trayPublicKeyB64,
		Paused:           false,
		ApprovalsEnabled: boolPtr(true),
	}
}

// MergeAgentConfig applies an install/upgrade over an existing config:
// pairing (client key), mode, approvals and paused state chosen by the
// user are preserved; listen/roots/protected/tray key are (re)asserted
// by setup. A fresh install (existing == nil) gets the safe defaults.
func MergeAgentConfig(existing *AgentConfig, workspace, agentDir, trayDir, trayPublicKeyB64 string) AgentConfig {
	cfg := NewAgentConfig(workspace, agentDir, trayDir, trayPublicKeyB64)
	if existing == nil {
		return cfg
	}
	cfg.ClientPublicKey = existing.ClientPublicKey
	if existing.Mode == "readonly" || existing.Mode == "dev" {
		cfg.Mode = existing.Mode
	}
	if existing.ApprovalsEnabled != nil {
		cfg.ApprovalsEnabled = boolPtr(*existing.ApprovalsEnabled)
	}
	cfg.Paused = existing.Paused
	return cfg
}

// NewTrayConfig builds a fresh tray config: screen control OFF (master
// toggle), watchdog ON.
func NewTrayConfig(tailnetIP, fingerprint string) TrayConfig {
	return TrayConfig{
		Addr:               net.JoinHostPort(tailnetIP, strconv.Itoa(AgentPort)),
		Fingerprint:        strings.ToLower(fingerprint),
		AllowScreenControl: false,
		WatchdogEnabled:    boolPtr(true),
		UpdateRepo:         MuseMERepo,
	}
}

// MergeTrayConfig preserves the user's screen-control/watchdog toggles
// on upgrade while refreshing address and fingerprint.
func MergeTrayConfig(existing *TrayConfig, tailnetIP, fingerprint string) TrayConfig {
	cfg := NewTrayConfig(tailnetIP, fingerprint)
	if existing == nil {
		return cfg
	}
	cfg.AllowScreenControl = existing.AllowScreenControl
	if existing.WatchdogEnabled != nil {
		cfg.WatchdogEnabled = boolPtr(*existing.WatchdogEnabled)
	}
	if existing.UpdateRepo != "" {
		cfg.UpdateRepo = existing.UpdateRepo
	}
	if existing.UpdateCheckEnabled != nil {
		cfg.UpdateCheckEnabled = boolPtr(*existing.UpdateCheckEnabled)
	}
	cfg.UpdateLastCheckUnix = existing.UpdateLastCheckUnix
	cfg.UpdateLastNotifiedVersion = existing.UpdateLastNotifiedVersion
	return cfg
}

func MarshalConfigJSON(v any) ([]byte, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// --- keys & certificate --------------------------------------------------------

// GenerateTrayKey returns the base64 seed (tray.key file content, the
// format the tray loads) and the base64 public key (agent config).
func GenerateTrayKey() (seedB64, publicB64 string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(priv.Seed()),
		base64.StdEncoding.EncodeToString(pub), nil
}

// TrayPublicFromSeed derives the public key from an existing tray.key
// seed so upgrades can preserve the tray identity.
func TrayPublicFromSeed(seedB64 string) (string, error) {
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(seedB64))
	if err != nil || len(seed) != ed25519.SeedSize {
		return "", fmt.Errorf("bad tray.key seed")
	}
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	return base64.StdEncoding.EncodeToString(pub), nil
}

// GenerateCert creates the agent's self-signed TLS cert/key in exactly
// the format the agent's ensureCert produces (EC P-256, cert.pem
// "CERTIFICATE", key.pem "EC PRIVATE KEY", CN=MuseME, SAN IP +
// localhost). Setup generates it up front because the tray needs the
// fingerprint before the agent's first run; the agent then reuses the
// existing files. Returns PEM bytes and the lowercase hex SHA-256
// fingerprint of the DER certificate.
func GenerateCert(ip net.IP) (certPEM, keyPEM []byte, fingerprint string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, "", err
	}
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
		return nil, nil, "", err
	}
	keyDer, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, "", err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDer})
	sum := sha256.Sum256(der)
	return certPEM, keyPEM, hex.EncodeToString(sum[:]), nil
}

// CertFingerprint computes the fingerprint of an existing cert.pem.
func CertFingerprint(certPEM []byte) (string, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return "", fmt.Errorf("no CERTIFICATE block in cert.pem")
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return "", fmt.Errorf("parse cert.pem: %w", err)
	}
	sum := sha256.Sum256(block.Bytes)
	return hex.EncodeToString(sum[:]), nil
}

// --- SDDL helpers --------------------------------------------------------------

var sidRe = regexp.MustCompile(`^S-\d+-\d+(-\d+)+$`)

func ValidSID(s string) bool { return sidRe.MatchString(strings.TrimSpace(s)) }

// DirSDDL builds a protected DACL SDDL for a directory: inheritable
// ACEs (OICI) for each (rights, sid) pair, in the order given.
func DirSDDL(aces ...[2]string) string {
	var b strings.Builder
	b.WriteString("D:P")
	for _, a := range aces {
		fmt.Fprintf(&b, "(A;OICI;%s;;;%s)", a[0], a[1])
	}
	return b.String()
}

// FileSDDL builds a protected DACL SDDL for a single file.
func FileSDDL(aces ...[2]string) string {
	var b strings.Builder
	b.WriteString("D:P")
	for _, a := range aces {
		fmt.Fprintf(&b, "(A;;%s;;;%s)", a[0], a[1])
	}
	return b.String()
}

// AppendTaskGrantACE appends an allow ACE granting rights to sid in a
// task security-descriptor SDDL, unless an ACE for that SID already
// exists in the DACL. This is the v0.5.2-proven grant that lets the
// tray (installing user) run the MuseME task for the watchdog.
// Only the D: section is touched; SACL/owner/group sections survive.
func AppendTaskGrantACE(sddl, rights, sid string) (string, bool) {
	ace := fmt.Sprintf("(A;;%s;;;%s)", rights, sid)
	// Split into sections: O:..., G:..., D:..., S:...
	// Find the DACL section bounds.
	dIdx := strings.Index(sddl, "D:")
	if dIdx < 0 {
		// No DACL: append one.
		return sddl + "D:" + ace, true
	}
	rest := sddl[dIdx+2:]
	end := len(rest)
	if sIdx := strings.Index(rest, "S:"); sIdx >= 0 {
		end = sIdx
	}
	dacl := rest[:end]
	if strings.Contains(dacl, ";;;"+sid+")") {
		return sddl, false // already granted (any rights)
	}
	newSDDL := sddl[:dIdx+2] + dacl + ace + rest[end:]
	return newSDDL, true
}

// TaskSDDLHasGrant reports whether sid has an ACE in the DACL section
// (owner/group/SACL mentions do not count). Used to verify the grant
// by reading the descriptor back after setting it.
func TaskSDDLHasGrant(sddl, sid string) bool {
	dIdx := strings.Index(sddl, "D:")
	if dIdx < 0 {
		return false
	}
	rest := sddl[dIdx+2:]
	if sIdx := strings.Index(rest, "S:"); sIdx >= 0 {
		rest = rest[:sIdx]
	}
	return strings.Contains(rest, ";;;"+sid+")")
}

// CleanPowerShellOutput turns raw PowerShell combined output into a
// human-readable error line. When PowerShell's stderr is redirected it
// serializes errors/progress as CLIXML ("#< CLIXML <Objs ...>"), which
// is unreadable in the wizard; extract the Error strings, decode the
// _x000D_/_x000A_ escapes, drop progress records, and cap the length.
func CleanPowerShellOutput(out string) string {
	out = strings.TrimSpace(out)
	if !strings.Contains(out, "CLIXML") {
		return capRunes(out, 500)
	}
	var errs []string
	rest := out
	for {
		i := strings.Index(rest, `<S S="Error">`)
		if i < 0 {
			break
		}
		rest = rest[i+len(`<S S="Error">`):]
		j := strings.Index(rest, "</S>")
		if j < 0 {
			break
		}
		txt := rest[:j]
		rest = rest[j+4:]
		txt = strings.NewReplacer(
			"_x000D__x000A_", " ", "_x000D_", " ", "_x000A_", " ",
			"&lt;", "<", "&gt;", ">", "&amp;", "&", "&quot;", `"`,
		).Replace(txt)
		txt = strings.Join(strings.Fields(txt), " ")
		// Skip the echoed source line ("+ $t.SetSecurity...") and the
		// caret underline; keep the message + category lines.
		if txt == "" || strings.HasPrefix(txt, "+ ~") || strings.HasPrefix(txt, "+ $") {
			continue
		}
		errs = append(errs, txt)
	}
	if len(errs) == 0 {
		return "PowerShell failed (CLIXML error output suppressed; see setup.log)"
	}
	return capRunes(strings.Join(errs, " "), 500)
}

func capRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// --- secedit (logon rights) ----------------------------------------------------

// EditSeceditRights returns the secedit INF with sid added (as *SID) to
// each named privilege right, creating lines that are absent. Existing
// entries are preserved; the SID is never duplicated.
func EditSeceditRights(inf string, sid string, rights ...string) string {
	lines := strings.Split(strings.ReplaceAll(inf, "\r\n", "\n"), "\n")
	want := map[string]bool{}
	for _, r := range rights {
		want[r] = true
	}
	seen := map[string]bool{}
	inPriv := false
	privEnd := -1 // index where [Privilege Rights] section ends
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") {
			if inPriv && privEnd < 0 {
				privEnd = i
			}
			inPriv = strings.EqualFold(t, "[Privilege Rights]")
			continue
		}
		if !inPriv {
			continue
		}
		name, val, ok := strings.Cut(t, "=")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if !want[name] {
			continue
		}
		seen[name] = true
		entries := []string{}
		for _, e := range strings.Split(val, ",") {
			if e = strings.TrimSpace(e); e != "" {
				entries = append(entries, e)
			}
		}
		found := false
		for _, e := range entries {
			if strings.EqualFold(e, "*"+sid) || strings.EqualFold(e, sid) {
				found = true
			}
		}
		if !found {
			entries = append(entries, "*"+sid)
		}
		lines[i] = name + " = " + strings.Join(entries, ",")
	}
	if privEnd < 0 {
		privEnd = len(lines)
	}
	var missing []string
	for _, r := range rights {
		if !seen[r] {
			missing = append(missing, r+" = *"+sid)
		}
	}
	if len(missing) > 0 {
		hasSection := false
		for _, l := range lines {
			if strings.EqualFold(strings.TrimSpace(l), "[Privilege Rights]") {
				hasSection = true
			}
		}
		if !hasSection {
			lines = append(lines, "[Privilege Rights]")
			privEnd = len(lines)
		}
		lines = append(lines[:privEnd], append(missing, lines[privEnd:]...)...)
	}
	return strings.Join(lines, "\r\n")
}

// --- Windows paths (pure, testable off-Windows) --------------------------------

// NormalizeWinPath cleans a Windows path textually: forward slashes to
// backslashes, collapses "." / ".." / duplicate separators, strips a
// trailing separator (except drive root). Returns "" for empty input.
func NormalizeWinPath(p string) string {
	p = strings.TrimSpace(strings.Trim(p, `"`))
	if p == "" {
		return ""
	}
	p = strings.ReplaceAll(p, "/", `\`)
	drive := ""
	rest := p
	if len(p) >= 2 && p[1] == ':' && isDriveLetter(p[0]) {
		drive = strings.ToUpper(p[:1]) + ":"
		rest = p[2:]
	}
	unc := strings.HasPrefix(rest, `\\`)
	var parts []string
	for _, seg := range strings.Split(rest, `\`) {
		switch seg {
		case "", ".":
		case "..":
			if len(parts) > 0 {
				parts = parts[:len(parts)-1]
			}
		default:
			parts = append(parts, seg)
		}
	}
	if unc {
		return `\\` + strings.Join(parts, `\`)
	}
	if drive != "" {
		if len(parts) == 0 {
			return drive + `\`
		}
		return drive + `\` + strings.Join(parts, `\`)
	}
	return strings.Join(parts, `\`)
}

func isDriveLetter(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

// WinPathParents returns parent directories of a normalized absolute
// Windows path, nearest first, excluding the drive root.
func WinPathParents(p string) []string {
	p = NormalizeWinPath(p)
	var out []string
	for {
		i := strings.LastIndex(p, `\`)
		if i < 0 {
			break
		}
		parent := p[:i]
		if len(parent) == 2 && parent[1] == ':' {
			break // drive root: no grant needed
		}
		if parent == "" {
			break
		}
		out = append(out, parent)
		p = parent
	}
	return out
}

func winPathWithin(child, parent string) bool {
	c := strings.ToLower(NormalizeWinPath(child))
	p := strings.ToLower(NormalizeWinPath(parent))
	return c == p || strings.HasPrefix(c, p+`\`)
}

// ValidateWorkspace checks a proposed shared-folder path. forbidden
// lists directories the workspace must not be inside (agent dir, tray
// dir, Windows dir, Program Files, ...). Returns the normalized path.
func ValidateWorkspace(path string, forbidden []string) (string, error) {
	p := NormalizeWinPath(path)
	if p == "" {
		return "", fmt.Errorf("shared folder path is empty")
	}
	if strings.HasPrefix(p, `\\`) {
		return "", fmt.Errorf("shared folder must be a local folder, not a network (UNC) path")
	}
	if len(p) < 3 || p[1] != ':' || p[2] != '\\' {
		return "", fmt.Errorf("shared folder must be an absolute path like C:\\Users\\you\\%s", WorkspaceName)
	}
	if len(p) == 3 {
		return "", fmt.Errorf("shared folder cannot be a drive root")
	}
	for _, bad := range []string{"<", ">", "|", "?", "*", "\x00"} {
		if strings.Contains(p, bad) {
			return "", fmt.Errorf("shared folder path contains invalid character %q", bad)
		}
	}
	for _, f := range forbidden {
		if f != "" && winPathWithin(p, f) {
			return "", fmt.Errorf("shared folder cannot be inside %s", NormalizeWinPath(f))
		}
	}
	return p, nil
}

// --- Tailscale / version / health ----------------------------------------------

// IsTailnetIP reports whether ip is in 100.64.0.0/10. The logic
// lives in internal/tailscale (shared with Tailscale onboarding);
// these wrappers keep the setup package's existing call sites.
func IsTailnetIP(ip net.IP) bool { return tailscale.IsTailnetIP(ip) }

// ParseTailnetIP extracts the first tailnet IPv4 from `tailscale ip -4`
// output (or any text containing addresses).
func ParseTailnetIP(out string) (string, error) { return tailscale.FindTailnetIP(out) }

// WindowsSupported: Windows 10 (build >= 10240) or 11, major version 10.
func WindowsSupported(major, build uint32) bool {
	return major > 10 || (major == 10 && build >= 10240)
}

func WindowsName(major, build uint32) string {
	switch {
	case major == 10 && build >= 22000:
		return fmt.Sprintf("Windows 11 (build %d)", build)
	case major == 10:
		return fmt.Sprintf("Windows 10 (build %d)", build)
	default:
		return fmt.Sprintf("Windows %d (build %d)", major, build)
	}
}

type Health struct {
	OK      bool   `json:"ok"`
	Version string `json:"version"`
}

func ParseHealth(data []byte) (Health, error) {
	var h Health
	if err := json.Unmarshal(data, &h); err != nil {
		return h, fmt.Errorf("parse /healthz: %w", err)
	}
	if !h.OK {
		return h, fmt.Errorf("/healthz reports not ok")
	}
	return h, nil
}

// ParseVersion splits "1.0.0-rc1" into numeric core + prerelease tag.
func ParseVersion(v string) (core [3]int, pre string, err error) {
	v = strings.TrimSpace(strings.TrimPrefix(v, "v"))
	main, pre, _ := strings.Cut(v, "-")
	parts := strings.Split(main, ".")
	if len(parts) > 3 {
		return core, "", fmt.Errorf("bad version %q", v)
	}
	for i, p := range parts {
		n, e := strconv.Atoi(p)
		if e != nil || n < 0 {
			return core, "", fmt.Errorf("bad version %q", v)
		}
		core[i] = n
	}
	return core, pre, nil
}

// CompareVersions returns -1/0/1. A release outranks its prereleases
// (1.0.0 > 1.0.0-rc1); prerelease tags compare lexically with numeric
// suffix awareness kept simple (rc1 < rc2 < rc10 via zero-pad compare).
func CompareVersions(a, b string) (int, error) {
	ca, pa, err := ParseVersion(a)
	if err != nil {
		return 0, err
	}
	cb, pb, err := ParseVersion(b)
	if err != nil {
		return 0, err
	}
	for i := 0; i < 3; i++ {
		if ca[i] != cb[i] {
			if ca[i] < cb[i] {
				return -1, nil
			}
			return 1, nil
		}
	}
	if pa == pb {
		return 0, nil
	}
	if pa == "" {
		return 1, nil
	}
	if pb == "" {
		return -1, nil
	}
	if preLess(pa, pb) {
		return -1, nil
	}
	return 1, nil
}

func preLess(a, b string) bool {
	// Compare digit runs numerically, other runs lexically.
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		da, db := isDigit(a[ia]), isDigit(b[ib])
		if da && db {
			ja, jb := ia, ib
			for ja < len(a) && isDigit(a[ja]) {
				ja++
			}
			for jb < len(b) && isDigit(b[jb]) {
				jb++
			}
			na, _ := strconv.Atoi(a[ia:ja])
			nb, _ := strconv.Atoi(b[ib:jb])
			if na != nb {
				return na < nb
			}
			ia, ib = ja, jb
			continue
		}
		if a[ia] != b[ib] {
			return a[ia] < b[ib]
		}
		ia++
		ib++
	}
	return len(a)-ia < len(b)-ib
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// --- firewall / task definitions (pure descriptions) ---------------------------

// FirewallAddArgs is the netsh argument list for the inbound rule:
// TCP 8765, tailnet sources only, bound to the agent program.
func FirewallAddArgs(agentExe string) []string {
	return []string{
		"advfirewall", "firewall", "add", "rule",
		"name=" + FirewallRule,
		"dir=in", "action=allow", "protocol=TCP",
		"localport=" + strconv.Itoa(AgentPort),
		"remoteip=" + TailnetCIDR,
		"program=" + agentExe,
		"profile=any", "enable=yes",
		"description=MuseME agent (Tailscale only)",
	}
}

func FirewallDeleteArgs() []string {
	return []string{"advfirewall", "firewall", "delete", "rule", "name=" + FirewallRule}
}

// TaskDef describes a scheduled task in scheduler-neutral terms; the
// Windows engine registers it via COM (Schedule.Service) with a
// schtasks-XML fallback generated from the same definition.
type TaskDef struct {
	Name        string
	Description string
	Exe         string
	Args        string
	WorkingDir  string
	UserID      string // COMPUTER\museme or installing-user SID
	Trigger     string // "boot" | "logon"
	TriggerUser string // for logon trigger (SID), "" = any
	Delay       string // ISO8601 duration, e.g. PT15S
	LogonType   int    // TASK_LOGON_*: Password=1, InteractiveToken=3
}

const (
	TaskLogonPassword    = 1
	TaskLogonInteractive = 3
	TaskTriggerBoot      = 8
	TaskTriggerLogon     = 9
	TaskActionExec       = 0
	TaskCreateOrUpdate   = 6
)

func AgentTaskDef(agentExe, agentDir, computer string) TaskDef {
	return TaskDef{
		Name:        AgentTaskName,
		Description: "MuseME agent (non-admin service account, Tailscale only)",
		Exe:         agentExe,
		WorkingDir:  agentDir,
		UserID:      computer + `\` + AgentUserName,
		Trigger:     "boot",
		Delay:       "PT15S", // let Tailscale come up first
		LogonType:   TaskLogonPassword,
	}
}

func TrayTaskDef(trayExe, trayDir, installUserSID string) TaskDef {
	return TaskDef{
		Name:        TrayTaskName,
		Description: "MuseME tray companion (approvals, pairing, watchdog)",
		Exe:         trayExe,
		WorkingDir:  trayDir,
		UserID:      installUserSID,
		Trigger:     "logon",
		TriggerUser: installUserSID,
		Delay:       "PT5S",
		LogonType:   TaskLogonInteractive,
	}
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}

// TaskXML renders a Task Scheduler XML definition (fallback path only;
// the primary path registers via COM so the service password never
// touches disk or a command line).
func TaskXML(d TaskDef) string {
	trigger := ""
	if d.Trigger == "boot" {
		trigger = fmt.Sprintf(`<BootTrigger><Enabled>true</Enabled><Delay>%s</Delay></BootTrigger>`, d.Delay)
	} else {
		user := ""
		if d.TriggerUser != "" {
			user = "<UserId>" + xmlEscape(d.TriggerUser) + "</UserId>"
		}
		trigger = fmt.Sprintf(`<LogonTrigger><Enabled>true</Enabled><Delay>%s</Delay>%s</LogonTrigger>`, d.Delay, user)
	}
	logon := "Password"
	if d.LogonType == TaskLogonInteractive {
		logon = "InteractiveToken"
	}
	return `<?xml version="1.0" encoding="UTF-16"?>` + "\n" +
		`<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">` +
		`<RegistrationInfo><Author>MuseME</Author><Description>` + xmlEscape(d.Description) + `</Description></RegistrationInfo>` +
		`<Triggers>` + trigger + `</Triggers>` +
		`<Principals><Principal id="Author"><UserId>` + xmlEscape(d.UserID) + `</UserId>` +
		`<LogonType>` + logon + `</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals>` +
		`<Settings><MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>` +
		`<DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>` +
		`<StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>` +
		`<AllowHardTerminate>true</AllowHardTerminate><StartWhenAvailable>true</StartWhenAvailable>` +
		`<RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>` +
		`<AllowStartOnDemand>true</AllowStartOnDemand><Enabled>true</Enabled>` +
		`<Hidden>false</Hidden><ExecutionTimeLimit>PT0S</ExecutionTimeLimit>` +
		`<RestartOnFailure><Interval>PT1M</Interval><Count>3</Count></RestartOnFailure></Settings>` +
		`<Actions Context="Author"><Exec><Command>` + xmlEscape(d.Exe) + `</Command>` +
		`<Arguments>` + xmlEscape(d.Args) + `</Arguments>` +
		`<WorkingDirectory>` + xmlEscape(d.WorkingDir) + `</WorkingDirectory></Exec></Actions></Task>`
}

// PowerShellEncoded encodes a script for `powershell -EncodedCommand`
// (UTF-16LE base64) so quoting/localization never bites.
func PowerShellEncoded(script string) string {
	u := utf16.Encode([]rune(script))
	buf := make([]byte, len(u)*2)
	for i, c := range u {
		buf[i*2] = byte(c)
		buf[i*2+1] = byte(c >> 8)
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// ShortFingerprint renders a fingerprint for display: first 16 hex
// chars grouped, enough to eyeball-compare without the full string.
func ShortFingerprint(fp string) string {
	fp = strings.ToLower(fp)
	if len(fp) > 16 {
		fp = fp[:16]
	}
	var groups []string
	for i := 0; i+4 <= len(fp); i += 4 {
		groups = append(groups, fp[i:i+4])
	}
	return strings.Join(groups, " ")
}

// --- final onboarding prompt ---------------------------------------------------

// MuseMERepo is the public release/skill repository the final
// onboarding prompt points Muse at. It is also the tray's default
// update-check repository.
const MuseMERepo = "dochafedh26/museme"

// MuseOnboardingPrompt is the copy-paste prompt shown on the
// wizard's Done screen. The user pastes it into their Muse chat;
// Muse (the brain) then installs/updates its own skill + client,
// checks that its VM is on the same tailnet, and only then asks the
// user for a fresh tray pairing code. Setup deliberately does not
// embed a pairing code here: codes are single-use, expire in
// PairingHintWindow, and are minted by the tray when the user is
// ready, so a code baked into this prompt could expire while Muse
// is still installing the client.
func MuseOnboardingPrompt(workspace string, paired bool) string {
	repo := "https://github.com/" + MuseMERepo
	var b strings.Builder
	b.WriteString("Please finish setting up MuseME with my Windows PC. " +
		"You are the brain; MuseME is only your arms, eyes and ears on that PC, " +
		"and I will keep talking to you, not to MuseME.\n\n")
	fmt.Fprintf(&b, "1. Install or update the MuseME skill from %s/blob/v%s/skill/SKILL.md "+
		"(save it as a custom skill if you can; otherwise read and follow it now). "+
		"It contains the consent rules, not just the commands.\n", repo, Version)
	fmt.Fprintf(&b, "2. Install or update museme-client %s for your OS/architecture from "+
		"%s/releases/tag/v%s. Verify the download against SHA256SUMS from the same release, "+
		"make it executable, and put it where the skill/wrapper expects it "+
		"(for example ~/.local/bin/museme-client). Preserve any existing "+
		"~/.config/museme pairing/config unless I tell you to replace it.\n", Version, repo, Version)
	b.WriteString("3. Check that your VM is connected through Muse's Tailscale connector " +
		"to the same tailnet as my PC. If it is not, guide me through connecting it. " +
		"Never ask me for my Tailscale or Windows password.\n")
	if paired {
		b.WriteString("4. Setup kept my existing pairing, so run `status` first and report " +
			"the agent version, mode and shared folder. Only if status shows the pairing " +
			"is missing/revoked (after checking Tailscale) ask me for a fresh pairing code: " +
			"I will click the MuseME tray icon > Pair a Muse and paste the code " +
			"(single-use, expires in " + PairingHintWindow + "). Pair with it, tell me the " +
			"fingerprint you printed so I can approve the matching confirmation on the PC, " +
			"then run `status` again.\n")
	} else {
		b.WriteString("4. When steps 1-3 are ready, ask me for a fresh pairing code. " +
			"I will click the MuseME tray icon > Pair a Muse and paste the code " +
			"(single-use, expires in " + PairingHintWindow + "). Pair with it, tell me the " +
			"fingerprint you printed so I can approve the matching confirmation on the PC, " +
			"then run `status` and report the agent version, mode and shared folder.\n")
	}
	if ws := strings.TrimSpace(workspace); ws != "" {
		fmt.Fprintf(&b, "\nShared folder on my PC: %s\n", ws)
	}
	b.WriteString("\nReport each step as you go, and do not claim success until `status` succeeds.")
	return b.String()
}

// DoneScreenText is the heading/body above the prompt box on the
// wizard's final screen.
func DoneScreenText(paired bool) (heading, body string) {
	if paired {
		return "Pairing kept — optionally refresh your Muse",
			"Your existing pairing was kept, so your Muse can connect right away. " +
				"Copy this prompt only if you want Muse to update its skill/client and verify status."
	}
	return "Last step: give this prompt to your Muse",
		"Click Copy prompt, paste it into your Muse chat, and send. Muse will install " +
			"its skill/client, check Tailscale, then ask you for the pairing code from the " +
			"tray icon (near the clock; check the ^ overflow if you don't see it)."
}

// CopyPromptButtonLabel labels the Done screen's copy button. state
// is "", "copied" or "failed" (clipboard unavailable; the prompt
// text is selected instead so Ctrl+C works).
func CopyPromptButtonLabel(paired bool, state string) string {
	switch state {
	case "copied":
		return "Copied ✓ — paste it to Muse"
	case "failed":
		return "Copy failed — text selected, Ctrl+C"
	}
	if paired {
		return "Copy update prompt for Muse"
	}
	return "Copy prompt for Muse"
}

// ClockSkewWarning returns a warning when local time differs from a
// reference time by more than 60s. Signed MuseME requests allow
// 120s skew; a wrong PC clock (common in fresh VMs) breaks pairing.
func ClockSkewWarning(local, reference time.Time) string {
	skew := local.Sub(reference)
	if skew < 0 {
		skew = -skew
	}
	if skew <= 60*time.Second {
		return ""
	}
	return fmt.Sprintf("system clock is off by about %s — pairing may fail; Settings > Time & language > Date & time: set timezone, enable automatic time, Sync now", skew.Round(time.Second))
}
