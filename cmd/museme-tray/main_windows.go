//go:build windows

// MuseME tray companion: runs in the user's interactive session,
// shows agent status in the system tray, offers pause/mode/approval
// controls, pairing ("Pair a Muse..." / "Revoke paired Muse"),
// and pops a modern Approve/Deny card (popup_windows.go: dark card,
// accent icon, code block, countdown to auto-deny, 800ms
// anti-click-through Approve guard, Esc=Deny, Enter ignored, focus
// starts on Deny; MessageBox only as fallback) for sensitive
// commands and every consent prompt.
//
// Executes session requests as the user: launch/install (normal or
// elevated via real UAC, always popup-approved), elevated exec
// (popup + runas PowerShell, output captured from a tray-owned temp
// dir), and opt-in screen control (screenshot + SendInput) behind a
// master toggle (default OFF), per-session popup, expiry, warning
// icon, professional overlay (frame, pill + Stop, cursor halo,
// ripples, cursor activity capsule; excluded from capture),
// fast cursor motion by default (natural eased motion is the demo
// option), and physical-input pause via low-level hooks.
//
// Flexible approval (v1.2): agent-gated requests arrive as pending
// approvals and get the split-button consent card (approve once /
// session / always / 1h / 5 uses; deny once / always / +pause /
// later; remembering disabled for never-remember categories). The
// tray Approval rules submenu lists/revokes remembered exact-match
// rules. Balloons are notifications only — once-only, no rule
// creation from the shade. Voice cards stay once-only.
//
// Agent watchdog: if the agent is unreachable >=60s the tray
// restarts its scheduled task (bounded backoff, menu toggle, log);
// setup grants this user run permission on the MuseME task.
//
// Installed by setup into C:\ProgramData\MuseMETray with
// tray.json + tray.key beside the executable. Authenticates to the
// agent with its own Ed25519 key (tray role); the agent process
// (dedicated 'museme' account) cannot read this key (separate
// ACL'd folder).
//
// Also (update_windows.go): opt-in once-a-day GitHub Releases
// update check (never silent install; consent card shows version
// + SHA-256, download verified before Setup launches) and periodic
// tailnet address refresh updating tray.json addr if the Tailscale
// IP changes.
package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"museme/internal/activity"
	"museme/internal/elevated"
	"museme/internal/motion"
	"museme/internal/pairing"
	"museme/internal/proto"
	"museme/internal/screen"
	"museme/internal/version"
	"museme/internal/watchdog"
)

// --- config + API client -----------------------------------------------------

type trayConfig struct {
	Addr        string `json:"addr"`
	Fingerprint string `json:"fingerprint"`
	// AllowScreenControl is the master toggle for screen control.
	// Absent/false (the default) means control_start is always denied.
	AllowScreenControl bool `json:"allow_screen_control"`
	// WatchdogEnabled: nil (absent) means ON (the default).
	WatchdogEnabled *bool `json:"watchdog_enabled,omitempty"`
	// UpdateRepo is the GitHub "owner/repo" checked for releases.
	// Setup writes dochafedh26/museme; empty disables checking.
	UpdateRepo string `json:"update_repo,omitempty"`
	// UpdateCheckEnabled: nil (absent) means ON (the default).
	// Automatic checks only notify; installing always needs the
	// consent card. A manual "Check for updates" works either way.
	UpdateCheckEnabled *bool `json:"update_check_enabled,omitempty"`
	// UpdateLastCheckUnix is the last successful automatic/manual
	// check, for the once-a-day cadence across tray restarts.
	UpdateLastCheckUnix int64 `json:"update_last_check_unix,omitempty"`
	// UpdateLastNotifiedVersion suppresses repeat balloons for a
	// release the user has already been told about.
	UpdateLastNotifiedVersion string `json:"update_last_notified_version,omitempty"`
	// VoiceHotkey: push-to-talk combo, e.g. "ctrl+alt+m" (default).
	VoiceHotkey string `json:"voice_hotkey,omitempty"`
	// VoiceLanguage: whisper language code ("en"/"fr"/"ar"/"auto")
	// or SAPI culture ("en-US"/"fr-FR"). Empty = auto/default.
	VoiceLanguage string `json:"voice_language,omitempty"`
	// VoiceStoreTranscript: explicit opt-in to store raw voice
	// transcripts in voice.log. Default false = length+hash only.
	VoiceStoreTranscript bool `json:"voice_store_transcript,omitempty"`
}

var (
	cfg     trayConfig
	cfgMu   sync.Mutex
	saveMu  sync.Mutex // serializes tray.json writes (toggles, addr refresh)
	trayDir string
	trayKey ed25519.PrivateKey
	httpc   *http.Client
)

func allowScreenControl() bool {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	return cfg.AllowScreenControl
}

// setAllowScreenControl flips the master toggle and persists tray.json
// (addr/fingerprint preserved; tray.key untouched).
func saveTrayConfig() error {
	// Serialize whole writes: addr refresh, toggles and update
	// bookkeeping save concurrently and share one tmp file name.
	saveMu.Lock()
	defer saveMu.Unlock()
	cfgMu.Lock()
	data, err := json.MarshalIndent(cfg, "", "  ")
	cfgMu.Unlock()
	if err != nil {
		return err
	}
	tmp := filepath.Join(trayDir, "tray.json.tmp")
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(trayDir, "tray.json"))
}

func setAllowScreenControl(v bool) error {
	cfgMu.Lock()
	cfg.AllowScreenControl = v
	cfgMu.Unlock()
	return saveTrayConfig()
}

func watchdogEnabled() bool {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	return cfg.WatchdogEnabled == nil || *cfg.WatchdogEnabled
}

func setWatchdogEnabled(v bool) error {
	cfgMu.Lock()
	cfg.WatchdogEnabled = &v
	cfgMu.Unlock()
	if err := saveTrayConfig(); err != nil {
		return err
	}
	st.mu.Lock()
	st.wd.SetEnabled(time.Now(), v)
	st.mu.Unlock()
	return nil
}

func loadTray() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir := filepath.Dir(exe)
	trayDir = dir
	data, err := os.ReadFile(filepath.Join(dir, "tray.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return err
	}
	st.wd.Enabled = cfg.WatchdogEnabled == nil || *cfg.WatchdogEnabled
	keyData, err := os.ReadFile(filepath.Join(dir, "tray.key"))
	if err != nil {
		return err
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(keyData)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return fmt.Errorf("bad tray.key")
	}
	trayKey = ed25519.NewKeyFromSeed(seed)
	httpc = &http.Client{Timeout: 15 * time.Second}
	// Real transport with pinned fingerprint (direct dial, no proxy:
	// the tray runs on the same machine as the agent). Addr and
	// fingerprint are snapshotted per dial so the tailnet address
	// refresh (update_windows.go) takes effect without a restart.
	httpc.Transport = &http.Transport{
		DialTLS: func(network, addr string) (net.Conn, error) {
			snap := cfgSnapshot()
			host, _, _ := net.SplitHostPort(snap.Addr)
			raw, err := net.DialTimeout("tcp", snap.Addr, 5*time.Second)
			if err != nil {
				return nil, err
			}
			tlsConn := tls.Client(raw, &tls.Config{
				ServerName:         host,
				InsecureSkipVerify: true, // pinned fingerprint below
				MinVersion:         tls.VersionTLS12,
				VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
					if len(rawCerts) == 0 {
						return fmt.Errorf("no certificate")
					}
					sum := sha256.Sum256(rawCerts[0])
					if hex.EncodeToString(sum[:]) != strings.ToLower(snap.Fingerprint) {
						return fmt.Errorf("fingerprint mismatch")
					}
					return nil
				},
			})
			if err := tlsConn.Handshake(); err != nil {
				raw.Close()
				return nil, err
			}
			return tlsConn, nil
		},
	}
	return nil
}

func apiCallRaw(method, path string, payload any) ([]byte, int, error) {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return nil, 0, err
		}
	}
	req, err := http.NewRequest(method, "https://"+cfgSnapshot().Addr+path, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	nonceBytes := make([]byte, 16)
	_, _ = rand.Read(nonceBytes)
	nonce := hex.EncodeToString(nonceBytes)
	ts := time.Now().Unix()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(proto.HeaderTimestamp, strconv.FormatInt(ts, 10))
	req.Header.Set(proto.HeaderNonce, nonce)
	req.Header.Set(proto.HeaderSignature, proto.Sign(trayKey, method, req.URL.Path, ts, nonce, body))
	resp, err := httpc.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return data, resp.StatusCode, nil
}

func apiCall(method, path string, payload any) (map[string]any, error) {
	data, status, err := apiCallRaw(method, path, payload)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("bad response HTTP %d", status)
	}
	if status >= 400 {
		return out, fmt.Errorf("HTTP %d: %v", status, out["error"])
	}
	return out, nil
}

func apiCallJSON(method, path string, payload any, out any) error {
	data, status, err := apiCallRaw(method, path, payload)
	if err != nil {
		return err
	}
	if status >= 400 {
		var e map[string]any
		_ = json.Unmarshal(data, &e)
		return fmt.Errorf("HTTP %d: %v", status, e["error"])
	}
	return json.Unmarshal(data, out)
}

// --- shared state --------------------------------------------------------------

type state struct {
	mu              sync.Mutex
	connected       bool
	paused          bool
	mode            string
	approvals       bool
	version         string // agent version from /v1/status
	roots           []string
	auditPath       string
	paired          bool
	clientKeyFP     string
	seen            map[string]bool
	sessionSeen     map[string]bool
	controlUntil    time.Time
	controlWasOn    bool
	localPauseUntil time.Time
	wd              watchdog.Watchdog
	// Approval rules cache for the tray menu/status.
	rules         []trayRule
	rulesCount    int
	rulesLastUsed string
	// Voice inbox indicator: waiting for Muse / Muse working.
	voicePending   int
	voiceWorking   int
	lastVoiceReply string
	sessionClear   bool // clear-session sent for this tray process
	screenSynced   bool // master toggle synced to agent
}

var st = &state{seen: map[string]bool{}, sessionSeen: map[string]bool{}}

func controlActive() (bool, time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.controlUntil.IsZero() || !time.Now().Before(st.controlUntil) {
		return false, time.Time{}
	}
	return true, st.controlUntil
}

func setControl(until time.Time) {
	st.mu.Lock()
	st.controlUntil = until
	st.controlWasOn = true
	st.mu.Unlock()
}

// clearControl ends the local session; returns true if one was active.
func clearControl() bool {
	st.mu.Lock()
	was := st.controlWasOn && !st.controlUntil.IsZero()
	st.controlUntil = time.Time{}
	st.controlWasOn = false
	st.localPauseUntil = time.Time{}
	st.mu.Unlock()
	overlayActivityStop()
	return was
}

func notifyAgentControlStop() {
	go func() {
		_, _ = apiCall("POST", "/v1/control", map[string]any{"control_stop": true})
	}()
}

// expireControlIfNeeded reverts icon/tooltip and tells the agent when a
// control session runs out on its own.
func expireControlIfNeeded() {
	st.mu.Lock()
	expired := st.controlWasOn && !st.controlUntil.IsZero() &&
		!time.Now().Before(st.controlUntil)
	if expired {
		st.controlUntil = time.Time{}
		st.controlWasOn = false
		st.localPauseUntil = time.Time{}
	}
	st.mu.Unlock()
	if expired {
		overlayActivityStop()
		overlayNotify()
		updateTrayIcon()
		balloon("MuseME", "Screen control session ended (expired).")
		notifyAgentControlStop()
	}
}

func pollLoop() {
	tick := 0
	for {
		tick++
		active, _ := controlActive()
		// During control, poll session requests every ~75ms for low
		// input latency; status/approvals only ~1x/sec.
		light := active && tick%13 != 0
		var status map[string]any
		var err error
		if !light {
			status, err = apiCall("GET", "/v1/status", nil)
		}
		st.mu.Lock()
		if light {
			// keep last known status
		} else if err != nil {
			st.connected = false
		} else {
			st.connected = true
			st.paused, _ = status["paused"].(bool)
			st.mode, _ = status["mode"].(string)
			st.approvals, _ = status["approvals_enabled"].(bool)
			st.version, _ = status["version"].(string)
			st.auditPath, _ = status["audit_path"].(string)
			st.paired, _ = status["paired"].(bool)
			st.clientKeyFP, _ = status["client_key_fingerprint"].(string)
			if n, ok := status["rules_count"].(float64); ok {
				st.rulesCount = int(n)
			}
			st.rulesLastUsed, _ = status["rules_last_used_at"].(string)
			if n, ok := status["pending_voice"].(float64); ok {
				st.voicePending = int(n)
			}
			if n, ok := status["voice_working"].(float64); ok {
				st.voiceWorking = int(n)
			}
			st.roots = nil
			if roots, ok := status["roots"].([]any); ok {
				for _, r := range roots {
					if root, ok := r.(string); ok && root != "" {
						st.roots = append(st.roots, root)
					}
				}
			}
		}
		st.mu.Unlock()
		if !light {
			watchdogObserve(err == nil)
		}
		if err == nil && !light {
			// Once per tray process: session rules die on tray
			// restart, and the agent learns the screen-control
			// master toggle so it can refuse before carding.
			st.mu.Lock()
			needClear, needSync := !st.sessionClear, !st.screenSynced
			st.mu.Unlock()
			if needClear {
				if _, err := apiCall("POST", "/v1/rules/clear-session", map[string]any{}); err == nil {
					st.mu.Lock()
					st.sessionClear = true
					st.mu.Unlock()
					go refreshRules()
				}
			}
			if needSync {
				if _, err := apiCall("POST", "/v1/control",
					map[string]any{"screen_control_allowed": allowScreenControl()}); err == nil {
					st.mu.Lock()
					st.screenSynced = true
					st.mu.Unlock()
				}
			}
			if tick%10 == 1 {
				go refreshRules()
			}
			// Reply latency (1.2.3): while a voice request is
			// pending/working, poll replies every tick (~500ms)
			// so Muse's reply balloon lands ~1.5s sooner; idle
			// stays at the old ~2s cadence.
			st.mu.Lock()
			voiceBusy := st.voicePending > 0 || st.voiceWorking > 0
			st.mu.Unlock()
			if voiceBusy || tick%4 == 2 {
				go pollVoiceReplies()
			}
		}
		updateTooltip()

		if err == nil {
			if !light {
				var resp struct {
					Pending []*trayApproval `json:"pending"`
				}
				if err := apiCallJSON("GET", "/v1/approvals", nil, &resp); err == nil {
					current := map[string]bool{}
					for _, pa := range resp.Pending {
						if pa == nil || pa.ID == "" {
							continue
						}
						current[pa.ID] = true
						st.mu.Lock()
						already := st.seen[pa.ID]
						st.seen[pa.ID] = true
						st.mu.Unlock()
						if !already {
							go promptApproval(pa)
						}
					}
					st.mu.Lock()
					st.seen = current
					st.mu.Unlock()
				}
			}
			// Session requests (launch / control / screenshot / input).
			var sess struct {
				Pending []*traySessionRequest `json:"pending"`
			}
			if err := apiCallJSON("GET", "/v1/session/pending", nil, &sess); err == nil {
				current := map[string]bool{}
				for _, req := range sess.Pending {
					if req == nil || req.ID == "" {
						continue
					}
					current[req.ID] = true
					st.mu.Lock()
					already := st.sessionSeen[req.ID]
					st.sessionSeen[req.ID] = true
					st.mu.Unlock()
					if !already {
						go handleSessionRequest(req)
					}
				}
				st.mu.Lock()
				st.sessionSeen = current
				st.mu.Unlock()
			}
		}
		expireControlIfNeeded()
		if active, _ := controlActive(); active {
			time.Sleep(75 * time.Millisecond)
		} else {
			time.Sleep(500 * time.Millisecond)
		}
	}
}

// --- Agent watchdog ---------------------------------------------------

func watchdogLog(format string, args ...any) {
	line := time.Now().Format("2006-01-02 15:04:05") + " " +
		fmt.Sprintf(format, args...) + "\n"
	f, err := os.OpenFile(filepath.Join(trayDir, "watchdog.log"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

// watchdogObserve feeds one status-poll result into the state machine
// and acts on it. Called from pollLoop only.
func watchdogObserve(reachable bool) {
	st.mu.Lock()
	action := st.wd.Observe(time.Now(), reachable)
	attempts := st.wd.Attempts()
	st.mu.Unlock()
	switch action {
	case watchdog.Attempt:
		watchdogLog("agent unreachable; restart attempt %d/%d",
			attempts, watchdog.MaxAttempts)
		balloon("MuseME", "MuseME agent was down — restarting it.")
		go restartAgentTask()
	case watchdog.Recovered:
		watchdogLog("agent recovered")
		balloon("MuseME", "MuseME agent recovered.")
	case watchdog.GaveUp:
		watchdogLog("gave up after %d attempts", watchdog.MaxAttempts)
		balloon("MuseME",
			"Could not restart agent; start the MuseME task manually.")
	}
}

// runHidden runs a command without a window and returns its combined
// stdout+stderr (trimmed, capped) so watchdog failures are diagnosable
// from watchdog.log instead of a bare "exit status 1".
func runHidden(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
	out, err := cmd.CombinedOutput()
	text := strings.Join(strings.Fields(string(out)), " ")
	if len(text) > 500 {
		text = text[:500] + "..."
	}
	return text, err
}

// restartAgentTask starts the MuseME scheduled task as the tray's
// user. schtasks first, PowerShell fallback. Setup grants this user
// GRGX on the task security descriptor; without that ACE both
// commands fail with access denied. Deliberately NO direct-exe
// fallback: launching museme-agent.exe from the tray would run the
// agent with the user's rights instead of the least-privilege
// 'museme' account.
func restartAgentTask() {
	if out, err := runHidden("schtasks.exe", "/run", "/tn", "MuseME"); err != nil {
		watchdogLog("schtasks /run failed: %v output=%q; trying PowerShell", err, out)
		if out, err := runHidden("powershell.exe", "-NoProfile",
			"-WindowStyle", "Hidden", "-Command",
			"Start-ScheduledTask -TaskName 'MuseME'"); err != nil {
			watchdogLog("PowerShell Start-ScheduledTask failed: %v output=%q", err, out)
			return
		}
	}
	watchdogLog("restart command issued")
}

// trayApproval mirrors the agent's pendingApproval.
type trayApproval struct {
	ID           string    `json:"id"`
	Kind         string    `json:"kind"`
	Category     string    `json:"category"`
	Display      string    `json:"display"`
	Detail       string    `json:"detail"`
	Target       string    `json:"target"`
	Rememberable bool      `json:"rememberable"`
	Expires      time.Time `json:"expires"`
}

// trayRule mirrors rules.Rule for the Approval rules menu.
type trayRule struct {
	ID         string     `json:"id"`
	Category   string     `json:"category"`
	Target     string     `json:"target"`
	Effect     string     `json:"effect"`
	Scope      string     `json:"scope"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	MaxUses    int        `json:"max_uses,omitempty"`
	Uses       int        `json:"uses"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

func refreshRules() {
	var resp struct {
		Rules    []trayRule `json:"rules"`
		Count    int        `json:"rules_count"`
		LastUsed string     `json:"rules_last_used_at"`
	}
	if err := apiCallJSON("GET", "/v1/rules", nil, &resp); err != nil {
		return // old agent or down: keep last known cache
	}
	st.mu.Lock()
	st.rules = resp.Rules
	st.rulesCount = resp.Count
	st.rulesLastUsed = resp.LastUsed
	st.mu.Unlock()
	updateTooltip()
}

func revokeRule(id, label string) {
	if _, err := apiCall("POST", "/v1/rules/revoke", map[string]any{"id": id}); err != nil {
		balloon("MuseME approval rules", "Revoke failed: "+err.Error())
		return
	}
	balloon("MuseME approval rules", "Rule revoked: "+label)
	refreshRules()
}

func revokeAllRules() {
	st.mu.Lock()
	n := st.rulesCount
	st.mu.Unlock()
	if n == 0 {
		balloon("MuseME approval rules", "No approval rules to revoke.")
		return
	}
	// Once-only confirmation: revoking is the safe direction, but
	// it changes future prompting, so it still gets a card.
	if !showPrompt(promptSpec{
		title:    "Revoke all approval rules?",
		subtitle: fmt.Sprintf("%d remembered exact-match rules", n),
		body: "MuseME will ask again for everything, every time. " +
			"Nothing already done is undone.",
		approveLabel:  "Revoke all",
		denyLabel:     "Keep rules",
		glyph:         "↩",
		accent:        colAmber,
		timeout:       60 * time.Second,
		fallbackText:  fmt.Sprintf("Revoke all %d MuseME approval rules? MuseME will ask again for everything.", n),
		fallbackTitle: "MuseME approval rules",
	}) {
		return
	}
	resp, err := apiCall("POST", "/v1/rules/revoke", map[string]any{"all": true})
	if err != nil {
		balloon("MuseME approval rules", "Revoke all failed: "+err.Error())
		return
	}
	balloon("MuseME approval rules",
		fmt.Sprintf("Revoked %v rules. MuseME will ask every time again.", resp["revoked"]))
	refreshRules()
}

// promptApproval shows the flexible consent card for one agent-gated
// request and posts the human's choice back. The balloon is a
// notification only (once-only, no actions, cannot create rules).
func promptApproval(pa *trayApproval) {
	timeout := time.Until(pa.Expires)
	if timeout < 10*time.Second {
		timeout = 10 * time.Second
	}
	if timeout > 180*time.Second {
		timeout = 180 * time.Second
	}
	display := pa.Display
	if display == "" {
		display = pa.Category
	}
	spec := promptSpec{
		subtitle:     display,
		code:         pa.Detail,
		approveLabel: "Approve once",
		denyLabel:    "Deny once",
		glyph:        "⚠",
		accent:       colAmber,
		timeout:      timeout,
		flexible:     true,
		rememberable: pa.Rememberable,
	}
	if pa.Target != "" {
		spec.meta = []promptMeta{{"Exact target", pa.Target}}
	}
	if !pa.Rememberable {
		spec.warning = "Always asks — this can never be remembered."
	}
	switch pa.Kind {
	case "pair":
		balloon("MuseME pairing", "A Muse wants to pair with this PC")
		spec.title = "Pair a Muse"
		spec.subtitle = "A Muse wants to pair with this PC"
		spec.body = "Only approve if you just clicked Pair a Muse in this " +
			"tray and pasted the code into your Muse. Approving gives " +
			"that Muse access to your approved workspace folder(s)."
		spec.approveLabel = "Pair once"
		spec.glyph = "🔗"
		spec.accent = colBlue
		spec.meta = nil
		spec.fallbackText = fmt.Sprintf("A Muse wants to pair with this PC.\n\n%s\n\nOnly approve if you just started pairing from the tray.\n\nPair?", pa.Detail)
		spec.fallbackTitle = "MuseME pairing"
	case "launch":
		balloon("MuseME launch approval", pa.Target)
		spec.title = display
		spec.body = "Your Muse wants to launch this in your session:"
		spec.approveLabel = "Launch once"
		spec.glyph = "▶"
		spec.accent = colBlue
		if pa.Category == "elevation" {
			spec.glyph = "🛡"
			spec.accent = colRed
			spec.warning = "After approval, Windows UAC will ask you to confirm."
		}
		if pa.Category == "install" {
			spec.glyph = "⬇"
			spec.accent = colRed
		}
		spec.fallbackText = "Your Muse wants to launch:\n\n" + pa.Detail + "\n\nApprove once?"
		spec.fallbackTitle = "MuseME launch"
	case "control_start":
		balloon("MuseME screen control", "Approval needed: "+pa.Target)
		spec.title = "Screen control"
		spec.subtitle = pa.Detail
		spec.body = "Your Muse will see screenshots of your primary screen and can " +
			"move the cursor, click and type. A red frame and banner " +
			"will show while control is active. Your own mouse/keyboard " +
			"pauses control for 10 seconds. Stop anytime with the " +
			"banner Stop button or tray menu."
		spec.code = ""
		spec.meta = []promptMeta{{"Duration", strings.TrimPrefix(pa.Target, "screen control ")}}
		spec.approveLabel = "Allow once"
		spec.glyph = "🖥"
		spec.accent = colRed
		spec.fallbackText = pa.Detail + "\n\nApprove once?"
		spec.fallbackTitle = "MuseME screen control"
	case "exec_elevated":
		balloon("MuseME elevated exec", "Approval needed: elevated command")
		spec.title = "Elevated execution"
		spec.body = "Your Muse requests ELEVATED execution:"
		spec.code = elevated.TruncateDisplay(pa.Detail, 1000)
		spec.approveLabel = "Run once"
		spec.glyph = "🛡"
		spec.accent = colRed
		spec.warning = "This will run as administrator after UAC."
		spec.fallbackText = "Your Muse requests ELEVATED execution:\n\n" +
			elevated.TruncateDisplay(pa.Detail, 1000) + "\n\nApprove once?"
		spec.fallbackTitle = "MuseME ELEVATED exec"
	case "clipboard_write":
		balloon("MuseME clipboard", "Approval needed: set clipboard")
		spec.title = "Set clipboard"
		spec.body = "Your Muse wants to set your clipboard to:"
		spec.code = elevated.TruncateDisplay(pa.Detail, 1000)
		spec.approveLabel = "Set once"
		spec.glyph = "📋"
		spec.accent = colBlue
		spec.fallbackText = "Your Muse wants to set your clipboard to:\n\n" +
			elevated.TruncateDisplay(pa.Detail, 1000) + "\n\nApprove once?"
		spec.fallbackTitle = "MuseME clipboard"
	default: // exec
		balloon("MuseME approval needed", display)
		spec.title = "Sensitive command"
		spec.body = "Your Muse wants to run a sensitive command:"
		spec.fallbackText = fmt.Sprintf("Your Muse wants to run a sensitive command (%s):\n\n%s\n\nApprove once?", display, pa.Detail)
		spec.fallbackTitle = "MuseME approval"
	}
	choice := showPromptChoice(spec)
	if _, err := apiCall("POST", "/v1/approvals/decide",
		map[string]any{"id": pa.ID, "choice": choice}); err != nil {
		balloon("MuseME", "Could not send approval decision: "+err.Error())
		return
	}
	switch choice {
	case "deny_pause":
		balloon("MuseME", "Denied and agent paused. Resume from the tray menu.")
	case "ask_later":
		balloon("MuseME", "Snoozed: Muse was told to ask again later.")
	}
	go refreshRules()
}

// --- Session requests (launch, screen control, elevated exec) ---------------------

type trayInputAction struct {
	Type   string `json:"type"`
	X      int    `json:"x,omitempty"`
	Y      int    `json:"y,omitempty"`
	X2     int    `json:"x2,omitempty"`
	Y2     int    `json:"y2,omitempty"`
	Button string `json:"button,omitempty"`
	Count  int    `json:"count,omitempty"`
	Delta  int    `json:"delta,omitempty"`
	Text   string `json:"text,omitempty"`
	Combo  string `json:"combo,omitempty"`
	Ms     int    `json:"ms,omitempty"`
	Label  string `json:"label,omitempty"`
	Speed  string `json:"speed,omitempty"` // fast (default) | natural (demo)
}

type traySessionRequest struct {
	ID       string             `json:"id"`
	Kind     string             `json:"kind"`
	Path     string             `json:"path,omitempty"`
	Args     []string           `json:"args,omitempty"`
	Elevated bool               `json:"elevated,omitempty"`
	Minutes  int                `json:"minutes,omitempty"`
	Action   *trayInputAction   `json:"action,omitempty"`
	Actions  []*trayInputAction `json:"actions,omitempty"`
	Quality  int                `json:"quality,omitempty"`
	MaxWidth int                `json:"max_width,omitempty"`
	// Fast screenshot options + clipboard + consent gate result.
	Region           *screen.Region `json:"region,omitempty"`
	IfChangedHash    string         `json:"if_changed_hash,omitempty"`
	VerifyScreenshot bool           `json:"verify_screenshot,omitempty"`
	Text             string         `json:"text,omitempty"`
	Preapproved      bool           `json:"preapproved,omitempty"`
	Decision         string         `json:"decision,omitempty"`
	// activity capsule update
	ActivityState string `json:"activity_state,omitempty"`
	ActivityLabel string `json:"activity_label,omitempty"`
	ActivityClear bool   `json:"activity_clear,omitempty"`
	// exec_elevated
	Command    string `json:"command,omitempty"`
	Cwd        string `json:"cwd,omitempty"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

type traySessionResult struct {
	ID               string         `json:"id"`
	OK               bool           `json:"ok"`
	Error            string         `json:"error,omitempty"`
	PID              int            `json:"pid,omitempty"`
	ImageBase64      string         `json:"image_base64,omitempty"`
	Width            int            `json:"width,omitempty"`
	Height           int            `json:"height,omitempty"`
	ScreenWidth      int            `json:"screen_width,omitempty"`
	ScreenHeight     int            `json:"screen_height,omitempty"`
	Scale            float64        `json:"scale,omitempty"`
	ControlExpiresAt int64          `json:"control_expires_at,omitempty"`
	ActionMs         []int64        `json:"action_ms,omitempty"`
	FrameHash        string         `json:"frame_hash,omitempty"`
	Unchanged        bool           `json:"unchanged,omitempty"`
	Region           *screen.Region `json:"region,omitempty"`
	Decision         string         `json:"decision,omitempty"`
	ExitCode         int            `json:"exit_code"`
	Stdout           string         `json:"stdout,omitempty"`
	Stderr           string         `json:"stderr,omitempty"`
	TimedOut         bool           `json:"timed_out,omitempty"`
	DurationMs       int64          `json:"duration_ms,omitempty"`
}

// sessionMu serializes session execution (popups, screenshot, input).
// control_stop bypasses it so the human can always stop immediately;
// activity bypasses it too so the capsule updates even while a
// batch is executing (it only touches overlay state).
var sessionMu sync.Mutex

func handleSessionRequest(req *traySessionRequest) {
	if req.Kind != "control_stop" && req.Kind != "activity" {
		sessionMu.Lock()
		defer sessionMu.Unlock()
	}
	res := traySessionResult{ID: req.ID}
	switch req.Kind {
	case "clipboard_write":
		res = doClipboard(req)
	case "exec_elevated":
		res = doExecElevated(req)
	case "launch":
		res = doLaunch(req)
	case "control_start":
		res = doControlStart(req)
	case "control_stop":
		clearControl()
		overlayNotify()
		updateTrayIcon()
		balloon("MuseME", "Screen control stopped.")
		res.OK = true
	case "activity":
		res = doActivity(req)
	case "screenshot":
		if active, _ := controlActive(); !active {
			res.Error = "no active control session (tray)"
		} else {
			res = doScreenshot(req)
		}
	case "input":
		res = doInputRequest(req)
	default:
		res.Error = "unknown session kind " + req.Kind
	}
	res.ID = req.ID
	_, _ = apiCall("POST", "/v1/session/result", res)
}

func quoteArg(a string) string {
	if a != "" && !strings.ContainsAny(a, " \t\"") {
		return a
	}
	var sb strings.Builder
	sb.WriteByte('"')
	backslashes := 0
	for _, r := range a {
		switch r {
		case '\\':
			backslashes++
		case '"':
			sb.WriteString(strings.Repeat("\\", backslashes*2+1))
			sb.WriteByte('"')
			backslashes = 0
		default:
			sb.WriteString(strings.Repeat("\\", backslashes))
			backslashes = 0
			sb.WriteRune(r)
		}
	}
	sb.WriteString(strings.Repeat("\\", backslashes*2))
	sb.WriteByte('"')
	return sb.String()
}

func joinArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = quoteArg(a)
	}
	return strings.Join(quoted, " ")
}

// doClipboard executes an agent-gated clipboard set. The consent
// card/rule already ran agent-side; tray-local voice clipboard is a
// separate once-only confirmed path and never lands here.
func doClipboard(req *traySessionRequest) traySessionResult {
	res := traySessionResult{ID: req.ID, Decision: req.Decision}
	start := time.Now()
	if !copyToClipboard(req.Text) {
		res.Error = "clipboard busy"
		return res
	}
	res.OK = true
	res.DurationMs = time.Since(start).Milliseconds()
	return res
}

func doLaunch(req *traySessionRequest) traySessionResult {
	res := traySessionResult{ID: req.ID, Decision: req.Decision}
	if req.Preapproved {
		// Consent gate (card or exact-match rule) already ran
		// agent-side; execute without a second card.
		pid, err := shellExecuteLaunch(req.Path, req.Args, req.Elevated)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		res.OK = true
		res.PID = pid
		return res
	}
	balloon("MuseME launch approval", req.Path)
	text := fmt.Sprintf("Your Muse wants to launch this in your session:\n\n%s", req.Path)
	if len(req.Args) > 0 {
		text += "\nArguments: " + joinArgs(req.Args)
	}
	if req.Elevated {
		text += "\n\nELEVATED: after Yes, Windows UAC will ask you to approve administrator rights."
	}
	text += "\n\nApprove?"
	code := req.Path
	if len(req.Args) > 0 {
		code += " " + joinArgs(req.Args)
	}
	spec := promptSpec{
		title:         "Launch in your session",
		subtitle:      "Your Muse wants to launch this program",
		code:          code,
		approveLabel:  "Launch once",
		denyLabel:     "Deny once",
		glyph:         "▶",
		accent:        colBlue,
		timeout:       180 * time.Second,
		fallbackText:  text,
		fallbackTitle: "MuseME launch",
	}
	if req.Elevated {
		spec.title = "Elevated launch"
		spec.subtitle = "Administrator rights requested"
		spec.glyph = "🛡"
		spec.accent = colRed
		spec.approveLabel = "Run once"
		spec.warning = "After approval, Windows UAC will ask you to confirm."
		spec.meta = []promptMeta{{"Elevated", "Yes — UAC will follow"}}
	}
	if !showPrompt(spec) {
		res.Error = "denied by local approval"
		return res
	}
	pid, err := shellExecuteLaunch(req.Path, req.Args, req.Elevated)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.OK = true
	res.PID = pid
	return res
}

func doControlStart(req *traySessionRequest) traySessionResult {
	res := traySessionResult{ID: req.ID}
	if !allowScreenControl() {
		res.Error = "screen control disabled in tray menu"
		balloon("MuseME", "Screen control requested but disabled in tray menu.")
		return res
	}
	minutes := req.Minutes
	if minutes <= 0 {
		minutes = 15
	}
	if minutes > 60 {
		minutes = 60
	}
	if req.Preapproved {
		// Card already ran agent-side (screen start is
		// never-remember, so it was a fresh click); the master
		// toggle above was still re-checked here.
		until := time.Now().Add(time.Duration(minutes) * time.Minute)
		setControl(until)
		overlayActivityReset()
		overlayNotify()
		updateTrayIcon()
		balloon("MuseME", fmt.Sprintf("SCREEN CONTROL ACTIVE for %d minutes.", minutes))
		res.OK = true
		res.Decision = req.Decision
		res.ControlExpiresAt = until.Unix()
		return res
	}
	balloon("MuseME screen control", fmt.Sprintf("Approval needed for %d minutes", minutes))
	text := fmt.Sprintf("Allow your Muse screen control for %d minutes?\n\n"+
		"Your Muse will see screenshots of your primary screen and can move the "+
		"cursor, click and type. A red frame and banner will show while "+
		"control is active. Your own mouse/keyboard pauses control for "+
		"10 seconds. Stop anytime with the banner Stop button or tray menu.\n\nApprove?", minutes)
	if !showPrompt(promptSpec{
		title:    "Screen control",
		subtitle: fmt.Sprintf("Allow your Muse to control your screen for %d minutes?", minutes),
		body: "Your Muse will see screenshots of your primary screen and can " +
			"move the cursor, click and type. A red frame and banner " +
			"will show while control is active. Your own mouse/keyboard " +
			"pauses control for 10 seconds. Stop anytime with the " +
			"banner Stop button or tray menu.",
		meta:          []promptMeta{{"Duration", fmt.Sprintf("%d minutes", minutes)}},
		approveLabel:  "Allow once",
		denyLabel:     "Deny once",
		glyph:         "🖥",
		accent:        colRed,
		timeout:       120 * time.Second,
		fallbackText:  text,
		fallbackTitle: "MuseME screen control",
	}) {
		res.Error = "denied by local approval"
		return res
	}
	until := time.Now().Add(time.Duration(minutes) * time.Minute)
	setControl(until)
	overlayActivityReset()
	overlayNotify()
	updateTrayIcon()
	balloon("MuseME", fmt.Sprintf("SCREEN CONTROL ACTIVE for %d minutes.", minutes))
	res.OK = true
	res.ControlExpiresAt = until.Unix()
	return res
}

// doActivity applies a capsule update. Clear always succeeds;
// setting activity requires the tray's own active control session
// (re-checked here, not just agent-side).
func doActivity(req *traySessionRequest) traySessionResult {
	res := traySessionResult{ID: req.ID}
	if req.ActivityClear {
		overlayActivityClear()
		res.OK = true
		return res
	}
	state, label, err := activity.Validate(req.ActivityState, req.ActivityLabel)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	if active, _ := controlActive(); !active {
		res.Error = "no active control session (tray)"
		return res
	}
	overlayActivitySet(state, label)
	res.OK = true
	return res
}

// doInputRequest executes one action or a whole batch in this one
// request: no screenshot between actions. With VerifyScreenshot it
// captures one fast screenshot at the end (same request) so Muse
// verifies once. Per-action and total ms are reported for audit.
func doInputRequest(req *traySessionRequest) traySessionResult {
	res := traySessionResult{ID: req.ID}
	actions := req.Actions
	if len(actions) == 0 && req.Action != nil {
		actions = []*trayInputAction{req.Action}
	}
	if len(actions) == 0 {
		res.Error = "missing action"
		return res
	}
	start := time.Now()
	for i, a := range actions {
		if active, _ := controlActive(); !active {
			res.Error = "no active control session (tray)"
			res.DurationMs = time.Since(start).Milliseconds()
			return res
		}
		st.mu.Lock()
		paused := time.Now().Before(st.localPauseUntil)
		st.mu.Unlock()
		if paused {
			res.Error = "paused by local input"
			res.DurationMs = time.Since(start).Milliseconds()
			return res
		}
		if a == nil {
			res.Error = fmt.Sprintf("batch action %d missing", i)
			res.DurationMs = time.Since(start).Milliseconds()
			return res
		}
		// Capsule auto-derives from the action + label (batch
		// labels included); typed text/key combo never shown.
		overlayAutoActivity(a.Type, a.Label)
		if a.Type == "click" || a.Type == "drag" {
			overlayRipple(a.X, a.Y)
		}
		actionStart := time.Now()
		err := doInput(a)
		res.ActionMs = append(res.ActionMs, time.Since(actionStart).Milliseconds())
		overlayActivityLinger()
		if err != nil {
			res.Error = err.Error()
			res.DurationMs = time.Since(start).Milliseconds()
			return res
		}
		if i+1 < len(actions) && a.Type != "wait" {
			// Fast work default: a short settle after click/key so
			// the app reacts; natural (demo) keeps the human beat.
			switch {
			case a.Speed == "natural":
				time.Sleep(120 * time.Millisecond)
			case a.Type == "click" || a.Type == "key":
				time.Sleep(25 * time.Millisecond)
			}
		}
	}
	res.OK = true
	if req.VerifyScreenshot {
		shot := doScreenshot(req)
		if shot.Error != "" {
			res.OK = false
			res.Error = "batch done but verify screenshot failed: " + shot.Error
		} else {
			res.ImageBase64 = shot.ImageBase64
			res.Width, res.Height = shot.Width, shot.Height
			res.ScreenWidth, res.ScreenHeight = shot.ScreenWidth, shot.ScreenHeight
			res.Scale = shot.Scale
			res.FrameHash = shot.FrameHash
			res.Unchanged = shot.Unchanged
			res.Region = shot.Region
		}
	}
	res.DurationMs = time.Since(start).Milliseconds()
	return res
}

// --- Win32 ---------------------------------------------------------------------

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")

	procRegisterClassExW      = user32.NewProc("RegisterClassExW")
	procCreateWindowExW       = user32.NewProc("CreateWindowExW")
	procDefWindowProcW        = user32.NewProc("DefWindowProcW")
	procGetMessageW           = user32.NewProc("GetMessageW")
	procTranslateMessage      = user32.NewProc("TranslateMessage")
	procDispatchMessageW      = user32.NewProc("DispatchMessageW")
	procPostQuitMessage       = user32.NewProc("PostQuitMessage")
	procLoadIconW             = user32.NewProc("LoadIconW")
	procLoadCursorW           = user32.NewProc("LoadCursorW")
	procCreatePopupMenu       = user32.NewProc("CreatePopupMenu")
	procAppendMenuW           = user32.NewProc("AppendMenuW")
	procTrackPopupMenu        = user32.NewProc("TrackPopupMenu")
	procDestroyMenu           = user32.NewProc("DestroyMenu")
	procSetForegroundWindow   = user32.NewProc("SetForegroundWindow")
	procMessageBoxW           = user32.NewProc("MessageBoxW")
	procGetCursorPos          = user32.NewProc("GetCursorPos")
	procRegisterWindowMessage = user32.NewProc("RegisterWindowMessageW")
	procShellNotifyIconW      = shell32.NewProc("Shell_NotifyIconW")
	procShellExecuteW         = shell32.NewProc("ShellExecuteW")
	procShellExecuteExW       = shell32.NewProc("ShellExecuteExW")
	procGetModuleHandleW      = kernel32.NewProc("GetModuleHandleW")
	procCreateMutexW          = kernel32.NewProc("CreateMutexW")
	procGetProcessID          = kernel32.NewProc("GetProcessId")
	procCloseHandle           = kernel32.NewProc("CloseHandle")
	procWaitForSingleObject   = kernel32.NewProc("WaitForSingleObject")
	procSetProcessDPIAware    = user32.NewProc("SetProcessDPIAware")
	procGetSystemMetrics      = user32.NewProc("GetSystemMetrics")
	procGetDC                 = user32.NewProc("GetDC")
	procReleaseDC             = user32.NewProc("ReleaseDC")
	procSendInput             = user32.NewProc("SendInput")
	procSetWindowsHookExW     = user32.NewProc("SetWindowsHookExW")
	procCallNextHookEx        = user32.NewProc("CallNextHookEx")
	procUnhookWindowsHookEx   = user32.NewProc("UnhookWindowsHookEx")
	procCreateCompatibleDC    = gdi32.NewProc("CreateCompatibleDC")
	procCreateCompatibleBmp   = gdi32.NewProc("CreateCompatibleBitmap")
	procSelectObject          = gdi32.NewProc("SelectObject")
	procBitBlt                = gdi32.NewProc("BitBlt")
	procGetDIBits             = gdi32.NewProc("GetDIBits")
	procDeleteObject          = gdi32.NewProc("DeleteObject")
	procDeleteDC              = gdi32.NewProc("DeleteDC")
)

const (
	wmDestroy       = 0x0002
	wmCommand       = 0x0111
	wmApp           = 0x8000
	wmTrayIcon      = wmApp + 1
	wmLButtonUp     = 0x0202
	wmRButtonUp     = 0x0205
	nimAdd          = 0x00000000
	nimModify       = 0x00000001
	nimDelete       = 0x00000002
	nifMessage      = 0x00000001
	nifIcon         = 0x00000002
	nifTip          = 0x00000004
	nifInfo         = 0x00000010
	niifInfo        = 0x00000001
	mfString        = 0x00000000
	mfPopup         = 0x00000010
	mfSeparator     = 0x00000800
	mfGrayed        = 0x00000001
	mfChecked       = 0x00000008
	tpmRightButton  = 0x0002
	mbYesNo         = 0x00000004
	mbIconWarning   = 0x00000030
	mbSetForeground = 0x00010000
	mbTopMost       = 0x00040000
	idYes           = 6
	idiInformation  = 32516
	idiWarning      = 32515
	idcArrow        = 32512
	wsOverlapped    = 0x00000000
)

const (
	menuStatus = 100 + iota
	menuPause
	menuMode
	menuApprovals
	menuOpenFolder
	menuOpenAudit
	menuPair
	menuRevokePair
	menuAllowControl
	menuStopControl
	menuWatchdog
	menuExit
	menuCheckUpdates
	menuInstallUpdate
	menuUpdateToggle
	menuVoice
	menuRulesRevokeAll
	menuVoiceCancel
	menuVoiceDownload
	menuVoiceDelete
	menuVoiceLangEN
	menuVoiceLangFR
	menuVoiceLangAR
	menuChangeFolder
)

// menuRuleBase starts the dynamic per-rule revoke item IDs.
const menuRuleBase = 1000

type guid struct{ a, b, c, d uint32 }

type notifyIconData struct {
	cbSize           uint32
	hWnd             uintptr
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            uintptr
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uTimeout         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         guid
	hBalloonIcon     uintptr
}

type wndClassEx struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type msg struct {
	hWnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	ptX     int32
	ptY     int32
}

type point struct{ x, y int32 }

var (
	hwnd             uintptr
	hicon            uintptr
	hiconWarning     uintptr
	taskbarCreatedID uintptr
	mouseHook        uintptr
	keyboardHook     uintptr
)

func utf16(s string) *uint16 {
	p, _ := syscall.UTF16PtrFromString(s)
	return p
}

func copyUTF16(dst []uint16, s string) {
	encoded, _ := syscall.UTF16FromString(s)
	n := len(encoded)
	if n > len(dst) {
		n = len(dst)
	}
	copy(dst, encoded[:n])
}

func notifyIcon(action uint32, nid *notifyIconData) {
	nid.cbSize = uint32(unsafe.Sizeof(*nid))
	nid.hWnd = hwnd
	nid.uID = 1
	procShellNotifyIconW.Call(uintptr(action), uintptr(unsafe.Pointer(nid)))
}

func addTrayIcon() {
	nid := &notifyIconData{
		uFlags:           nifMessage | nifIcon | nifTip,
		uCallbackMessage: wmTrayIcon,
		hIcon:            hicon,
	}
	copyUTF16(nid.szTip[:], "MuseME")
	notifyIcon(nimAdd, nid)
}

func tooltipText() string {
	st.mu.Lock()
	defer st.mu.Unlock()
	tip := "MuseME: connecting..."
	if !st.connected {
		if d := st.wd.DownDuration(time.Now()); d > 0 {
			tip = fmt.Sprintf("MuseME: agent down %s", d.Round(time.Second))
			if st.wd.Enabled {
				tip += " (watchdog on)"
			}
		}
	}
	if st.connected {
		tip = fmt.Sprintf("MuseME %s - %s", version.Version, st.mode)
		if !st.paired {
			tip += " (not paired)"
		}
		if st.paused {
			tip += " (paused)"
		}
		if st.approvals {
			tip += " - approvals on"
		}
		if st.rulesCount > 0 {
			tip += fmt.Sprintf(" - %d approval rules", st.rulesCount)
		}
	}
	if voiceListening() {
		tip = "MuseME 🎙 LISTENING - press hotkey to stop, Esc to cancel"
	} else if st.voiceWorking > 0 {
		tip = "MuseME 🎙 Muse is working on your voice request…"
	} else if st.voicePending > 0 {
		tip = "MuseME 🎙 voice request sent — waiting for Muse…"
	}
	if !st.controlUntil.IsZero() && time.Now().Before(st.controlUntil) {
		tip = "MuseME SCREEN CONTROL ACTIVE until " +
			st.controlUntil.Format("15:04:05")
		if time.Now().Before(st.localPauseUntil) {
			tip += " (paused by local input)"
		}
	}
	return tip
}

func updateTooltip() {
	if hwnd == 0 {
		return
	}
	nid := &notifyIconData{uFlags: nifTip}
	copyUTF16(nid.szTip[:], tooltipText())
	notifyIcon(nimModify, nid)
}

// updateTrayIcon switches to the warning icon while screen control is
// active and back afterwards.
func updateTrayIcon() {
	if hwnd == 0 {
		return
	}
	icon := hicon
	if active, _ := controlActive(); active && hiconWarning != 0 {
		icon = hiconWarning
	}
	nid := &notifyIconData{uFlags: nifIcon | nifTip, hIcon: icon}
	copyUTF16(nid.szTip[:], tooltipText())
	notifyIcon(nimModify, nid)
}

func balloon(title, text string) {
	nid := &notifyIconData{uFlags: nifInfo, dwInfoFlags: niifInfo}
	copyUTF16(nid.szInfoTitle[:], title)
	copyUTF16(nid.szInfo[:], text)
	notifyIcon(nimModify, nid)
}

func messageBox(text, title string, flags uint32) uintptr {
	ret, _, _ := procMessageBoxW.Call(0,
		uintptr(unsafe.Pointer(utf16(text))),
		uintptr(unsafe.Pointer(utf16(title))),
		uintptr(flags))
	return ret
}

func appendMenu(menu uintptr, flags uint32, id uintptr, text string) {
	procAppendMenuW.Call(menu, uintptr(flags), id, uintptr(unsafe.Pointer(utf16(text))))
}

func showMenu() {
	st.mu.Lock()
	connected, paused, mode, approvals := st.connected, st.paused, st.mode, st.approvals
	agentVersion, roots, auditPath := st.version, st.roots, st.auditPath
	paired, clientKeyFP := st.paired, st.clientKeyFP
	rulesCache, rulesCount, rulesLastUsed := st.rules, st.rulesCount, st.rulesLastUsed
	downFor := st.wd.DownDuration(time.Now())
	st.mu.Unlock()

	menu, _, _ := procCreatePopupMenu.Call()
	statusText := fmt.Sprintf("MuseME %s: not connected", version.Version)
	if !connected && downFor > 0 {
		statusText = fmt.Sprintf("MuseME %s: agent down %s", version.Version, downFor.Round(time.Second))
	}
	if connected {
		statusText = fmt.Sprintf("MuseME %s: %s%s", version.Version, mode, map[bool]string{true: " (paused)", false: ""}[paused])
		if agentVersion != "" && agentVersion != version.Version {
			statusText += fmt.Sprintf(" (agent %s)", agentVersion)
		}
	}
	appendMenu(menu, mfString|mfGrayed, menuStatus, statusText)
	if connected {
		pairText := "Not paired yet"
		if paired {
			pairText = "Paired Muse: " + pairing.ShortFingerprint(clientKeyFP)
		}
		appendMenu(menu, mfString|mfGrayed, menuStatus, pairText)
		rulesText := fmt.Sprintf("Approval rules: %d", rulesCount)
		if rulesLastUsed != "" {
			if t, err := time.Parse(time.RFC3339, rulesLastUsed); err == nil {
				rulesText += " (last used " + t.Local().Format("Jan 2 15:04") + ")"
			}
		}
		appendMenu(menu, mfString|mfGrayed, menuStatus, rulesText)
	}
	appendMenu(menu, mfSeparator, 0, "")
	voiceText := "Push to talk to Muse"
	if voiceListening() {
		voiceText = "Muse is listening… press to stop (Esc cancels)"
	}
	appendMenu(menu, mfString, menuVoice, voiceText)
	appendMenu(menu, mfString, menuVoiceDownload, "Download whisper voice (EN/FR/AR)")
	appendMenu(menu, mfString, menuVoiceDelete, "Delete whisper voice model")
	appendMenu(menu, mfString, menuVoiceLangEN, "Voice language: English")
	appendMenu(menu, mfString, menuVoiceLangFR, "Voice language: Français")
	appendMenu(menu, mfString, menuVoiceLangAR, "Voice language: العربية")
	st.mu.Lock()
	voicePending, voiceWorking, lastReply := st.voicePending, st.voiceWorking, st.lastVoiceReply
	st.mu.Unlock()
	if voicePending+voiceWorking > 0 {
		state := "waiting for Muse"
		if voiceWorking > 0 {
			state = "Muse working"
		}
		appendMenu(menu, mfString, menuVoiceCancel,
			fmt.Sprintf("Cancel voice request(s) (%d, %s)", voicePending+voiceWorking, state))
	}
	if lastReply != "" {
		appendMenu(menu, mfString|mfGrayed, menuStatus,
			"Last voice reply: "+truncate(lastReply, 70))
	}
	appendMenu(menu, mfSeparator, 0, "")
	appendMenu(menu, mfString, menuPair, "Pair a Muse...")
	revokeFlags := uint32(mfString)
	if !paired {
		revokeFlags |= mfGrayed
	}
	appendMenu(menu, revokeFlags, menuRevokePair, "Revoke paired Muse")
	appendMenu(menu, mfSeparator, 0, "")
	pauseText := "Pause agent"
	if paused {
		pauseText = "Resume agent"
	}
	appendMenu(menu, mfString, menuPause, pauseText)
	modeText := "Switch to readonly"
	if mode == "readonly" {
		modeText = "Switch to dev mode"
	}
	appendMenu(menu, mfString, menuMode, modeText)
	approvalFlags := uint32(mfString)
	if approvals {
		approvalFlags |= mfChecked
	}
	appendMenu(menu, approvalFlags, menuApprovals, "Approval popups for sensitive commands")
	// Approval rules manager: list + revoke one / revoke all.
	{
		sub, _, _ := procCreatePopupMenu.Call()
		if len(rulesCache) == 0 {
			appendMenu(sub, mfString|mfGrayed, menuStatus,
				"No remembered rules — MuseME asks every time")
		}
		for i, r := range rulesCache {
			if i >= 20 {
				appendMenu(sub, mfString|mfGrayed, menuStatus,
					fmt.Sprintf("… and %d more (revoke all below)", len(rulesCache)-20))
				break
			}
			label := fmt.Sprintf("Revoke: %s %s %s (%s, uses %d",
				r.Effect, r.Category, r.Target, r.Scope, r.Uses)
			if r.MaxUses > 0 {
				label += fmt.Sprintf("/%d", r.MaxUses)
			}
			if r.ExpiresAt != nil {
				label += ", expires " + r.ExpiresAt.Local().Format("Jan 2")
			}
			label += ")"
			if len([]rune(label)) > 110 {
				label = string([]rune(label)[:109]) + "…"
			}
			appendMenu(sub, mfString, uintptr(menuRuleBase+i), label)
		}
		appendMenu(sub, mfSeparator, 0, "")
		revokeAllFlags := uint32(mfString)
		if rulesCount == 0 {
			revokeAllFlags |= mfGrayed
		}
		appendMenu(sub, revokeAllFlags, menuRulesRevokeAll, "Revoke all approval rules")
		appendMenu(menu, mfString|mfPopup, sub,
			fmt.Sprintf("Approval rules (%d)", rulesCount))
	}
	appendMenu(menu, mfSeparator, 0, "")
	allowFlags := uint32(mfString)
	if allowScreenControl() {
		allowFlags |= mfChecked
	}
	appendMenu(menu, allowFlags, menuAllowControl, "Allow screen control")
	if active, until := controlActive(); active {
		appendMenu(menu, mfString, menuStopControl,
			"Stop control session (until "+until.Format("15:04:05")+")")
	}
	wdFlags := uint32(mfString)
	if watchdogEnabled() {
		wdFlags |= mfChecked
	}
	appendMenu(menu, wdFlags, menuWatchdog, "Agent watchdog (auto-restart)")
	appendMenu(menu, mfSeparator, 0, "")
	updateVersion, updateBusy := updateMenuInfo()
	if updateVersion != "" {
		installFlags := uint32(mfString)
		if updateBusy {
			installFlags |= mfGrayed
		}
		appendMenu(menu, installFlags, menuInstallUpdate,
			"Install update "+updateVersion+"...")
	}
	checkFlags := uint32(mfString)
	if updateBusy {
		checkFlags |= mfGrayed
	}
	appendMenu(menu, checkFlags, menuCheckUpdates, "Check for updates")
	updateFlags := uint32(mfString)
	if updateCheckEnabled() {
		updateFlags |= mfChecked
	}
	appendMenu(menu, updateFlags, menuUpdateToggle, "Automatic update checks")
	appendMenu(menu, mfSeparator, 0, "")
	if len(roots) > 0 {
		appendMenu(menu, mfString, menuOpenFolder, "Open "+roots[0])
		appendMenu(menu, mfString, menuChangeFolder, "Change shared folder...")
	} else {
		appendMenu(menu, mfString|mfGrayed, menuOpenFolder, "Open workspace folder (none configured)")
		appendMenu(menu, mfString, menuChangeFolder, "Change shared folder...")
	}
	if auditPath != "" {
		appendMenu(menu, mfString, menuOpenAudit, "Open audit log")
	} else {
		appendMenu(menu, mfString|mfGrayed, menuOpenAudit, "Open audit log")
	}
	appendMenu(menu, mfSeparator, 0, "")
	appendMenu(menu, mfString, menuExit, "Exit tray")

	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForegroundWindow.Call(hwnd)
	procTrackPopupMenu.Call(menu, tpmRightButton, uintptr(pt.x), uintptr(pt.y), 0, hwnd, 0)
	procDestroyMenu.Call(menu)
}

func shellOpen(path string) {
	procShellExecuteW.Call(0, uintptr(unsafe.Pointer(utf16("open"))),
		uintptr(unsafe.Pointer(utf16(path))), 0, 0, 1 /* SW_SHOWNORMAL */)
}

func handleCommand(id uintptr) {
	if id >= menuRuleBase && id < menuRuleBase+20 {
		st.mu.Lock()
		var rule *trayRule
		if idx := int(id - menuRuleBase); idx < len(st.rules) {
			r := st.rules[idx]
			rule = &r
		}
		st.mu.Unlock()
		if rule != nil {
			label := rule.Effect + " " + rule.Category + " " + rule.Target
			go revokeRule(rule.ID, label)
		}
		return
	}
	st.mu.Lock()
	paused, mode, approvals := st.paused, st.mode, st.approvals
	st.mu.Unlock()
	switch id {
	case menuRulesRevokeAll:
		go revokeAllRules()
	case menuVoice:
		voicePress()
	case menuVoiceCancel:
		go cancelVoiceRequests()
	case menuVoiceDownload:
		go ensureWhisperDownload()
	case menuVoiceDelete:
		go deleteWhisper()
	case menuVoiceLangEN:
		cfg.VoiceLanguage = "en"
		_ = saveTrayConfig()
	case menuVoiceLangFR:
		cfg.VoiceLanguage = "fr"
		_ = saveTrayConfig()
	case menuVoiceLangAR:
		cfg.VoiceLanguage = "ar"
		_ = saveTrayConfig()
	case menuPause:
		go func() {
			_, _ = apiCall("POST", "/v1/control", map[string]any{"paused": !paused})
		}()
	case menuMode:
		next := "readonly"
		if mode == "readonly" {
			next = "dev"
		}
		go func() {
			_, _ = apiCall("POST", "/v1/control", map[string]any{"mode": next})
		}()
	case menuApprovals:
		go func() {
			_, _ = apiCall("POST", "/v1/control", map[string]any{"approvals_enabled": !approvals})
		}()
	case menuAllowControl:
		next := !allowScreenControl()
		go func() {
			_, _ = apiCall("POST", "/v1/control",
				map[string]any{"screen_control_allowed": next})
		}()
		if err := setAllowScreenControl(next); err != nil {
			balloon("MuseME", "Could not save tray setting: "+err.Error())
			break
		}
		if !next && clearControl() {
			overlayNotify()
			updateTrayIcon()
			notifyAgentControlStop()
			balloon("MuseME", "Screen control disabled; session stopped.")
		} else if next {
			balloon("MuseME", "Screen control allowed (still needs popup per session).")
		} else {
			balloon("MuseME", "Screen control disabled.")
		}
	case menuStopControl:
		clearControl()
		overlayNotify()
		updateTrayIcon()
		notifyAgentControlStop()
		balloon("MuseME", "Screen control stopped.")
	case menuWatchdog:
		next := !watchdogEnabled()
		if err := setWatchdogEnabled(next); err != nil {
			balloon("MuseME", "Could not save tray setting: "+err.Error())
		} else if next {
			balloon("MuseME", "Agent watchdog on: tray restarts a down agent.")
		} else {
			balloon("MuseME", "Agent watchdog off.")
		}
	case menuCheckUpdates:
		go runUpdateCheck(true)
	case menuInstallUpdate:
		go installUpdateFlow()
	case menuUpdateToggle:
		go toggleUpdateChecks()
	case menuPair:
		go startPairing()
	case menuRevokePair:
		go confirmRevokePairing()
	case menuOpenFolder:
		st.mu.Lock()
		roots := st.roots
		st.mu.Unlock()
		if len(roots) > 0 {
			shellOpen(roots[0])
		}
	case menuChangeFolder:
		go changeSharedFolder()
	case menuOpenAudit:
		st.mu.Lock()
		auditPath := st.auditPath
		st.mu.Unlock()
		if auditPath != "" {
			shellOpen(auditPath)
		}
	case menuExit:
		clearControl()
		overlayHideNow()
		nid := &notifyIconData{}
		notifyIcon(nimDelete, nid)
		procPostQuitMessage.Call(0)
	}
}

func wndProc(h uintptr, message uint32, wParam, lParam uintptr) uintptr {
	switch {
	case message == wmTrayIcon:
		if lParam == wmRButtonUp || lParam == wmLButtonUp {
			showMenu()
		}
		return 0
	case message == wmHotkey:
		if wParam == voiceHotkeyID {
			voicePress()
		} else if wParam == voiceEscID {
			voiceCancel("Esc")
		}
		return 0
	case message == wmCommand:
		handleCommand(wParam & 0xffff)
		return 0
	case message == wmOverlay:
		overlaySync()
		return 0
	case message == wmTimer && wParam == overlayTimerID:
		overlayTick()
		return 0
	case message == wmDisplayChange:
		if ovWin.created {
			layoutOverlay()
		}
		overlayNotify()
		return 0
	case uintptr(message) == taskbarCreatedID && taskbarCreatedID != 0:
		addTrayIcon()
		return 0
	case message == wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(h, uintptr(message), wParam, lParam)
	return ret
}

// --- Session executors: launch, screenshot, input, hooks ---------------------

// shellExecuteInfo mirrors SHELLEXECUTEINFOW (amd64 layout, 112 bytes).
type shellExecuteInfo struct {
	cbSize       uint32
	fMask        uint32
	hwnd         uintptr
	lpVerb       *uint16
	lpFile       *uint16
	lpParameters *uint16
	lpDirectory  *uint16
	nShow        int32
	_            int32
	hInstApp     uintptr
	lpIDList     uintptr
	lpClass      *uint16
	hkeyClass    uintptr
	dwHotKey     uint32
	_            uint32
	hIcon        uintptr
	hProcess     uintptr
}

// shellExecute starts file with verb in the user's session and
// returns pid + process handle (caller closes). "runas" raises the
// real UAC prompt; cancel surfaces as "UAC cancelled by user".
func shellExecute(verb, file, params, dir string, show int32) (int, uintptr, error) {
	info := shellExecuteInfo{
		cbSize:       uint32(unsafe.Sizeof(shellExecuteInfo{})),
		fMask:        0x00000040, // SEE_MASK_NOCLOSEPROCESS
		lpVerb:       utf16(verb),
		lpFile:       utf16(file),
		lpParameters: utf16(params),
		lpDirectory:  utf16(dir),
		nShow:        show,
	}
	ret, _, callErr := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&info)))
	if ret == 0 {
		if errno, ok := callErr.(syscall.Errno); ok && errno == 1223 {
			return 0, 0, fmt.Errorf("UAC cancelled by user")
		}
		return 0, 0, fmt.Errorf("launch failed: %v", callErr)
	}
	pid := 0
	if info.hProcess != 0 {
		p, _, _ := procGetProcessID.Call(info.hProcess)
		pid = int(p)
	}
	return pid, info.hProcess, nil
}

// shellExecuteLaunch starts path in the user's session. Elevated uses
// the "runas" verb, which raises the real UAC prompt for the user to
// approve (the secure desktop cannot be clicked programmatically).
// .msi goes through msiexec /i. Returns the started pid when available;
// it does not wait for an installer to finish.
func shellExecuteLaunch(path string, args []string, elevated bool) (int, error) {
	verb := "open"
	if elevated {
		verb = "runas"
	}
	file := path
	params := joinArgs(args)
	if strings.EqualFold(filepath.Ext(path), ".msi") {
		file = "msiexec.exe"
		params = "/i " + quoteArg(path)
		if len(args) > 0 {
			params += " " + joinArgs(args)
		}
	}
	pid, handle, err := shellExecute(verb, file, params, filepath.Dir(path), 1) // SW_SHOWNORMAL
	if handle != 0 {
		procCloseHandle.Call(handle)
	}
	return pid, err
}

// readCappedOutput reads a result file (UTF-16LE with BOM or plain
// bytes) and caps it at 256 KiB like normal exec.
func readCappedOutput(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(data) >= 2 && data[0] == 0xFF && data[1] == 0xFE {
		u16 := make([]uint16, 0, len(data)/2)
		for i := 2; i+1 < len(data); i += 2 {
			u16 = append(u16, binary.LittleEndian.Uint16(data[i:]))
		}
		data = []byte(syscall.UTF16ToString(u16))
	}
	if len(data) > 256<<10 {
		data = data[:256<<10]
	}
	return string(data)
}

// doExecElevated: popup with the full command every time,
// then powershell.exe wrapper via runas (real UAC). The command is
// written verbatim to command.ps1 in a tray-owned temp dir under
// trayDir (ACL SYSTEM/Admins/the user only; the 'museme'
// account cannot read it), the elevated wrapper captures
// stdout/stderr/exit code to files there, and the tray returns
// them and deletes the dir.
func doExecElevated(req *traySessionRequest) traySessionResult {
	res := traySessionResult{ID: req.ID, ExitCode: -1, Decision: req.Decision}
	timeoutSec := req.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 120
	}
	if timeoutSec > 600 {
		timeoutSec = 600
	}
	if !req.Preapproved {
		// Legacy/agentless path only: agent-gated requests arrive
		// preapproved after the flexible card. Elevation is
		// never-remember either way; UAC still follows.
		balloon("MuseME elevated exec", "Approval needed: elevated command")
	}
	text := "Your Muse requests ELEVATED execution\n"
	if req.Reason != "" {
		text += "\nReason: " + req.Reason + "\n"
	}
	text += fmt.Sprintf("\nCommand:\n%s\n\nWorking directory: %s\nTimeout: %ds\n\n"+
		"WARNING: This will run as administrator after UAC.\n\nApprove?",
		elevated.TruncateDisplay(req.Command, 1000), req.Cwd, timeoutSec)
	if !req.Preapproved && !showPrompt(promptSpec{
		title:    "Elevated execution",
		subtitle: req.Reason,
		body:     "Your Muse requests ELEVATED execution:",
		code:     elevated.TruncateDisplay(req.Command, 1000),
		meta: []promptMeta{
			{"Working directory", req.Cwd},
			{"Timeout", fmt.Sprintf("%ds", timeoutSec)},
		},
		warning:       "This will run as administrator after UAC.",
		approveLabel:  "Run once",
		denyLabel:     "Deny once",
		glyph:         "🛡",
		accent:        colRed,
		timeout:       180 * time.Second,
		fallbackText:  text,
		fallbackTitle: "MuseME ELEVATED exec",
	}) {
		res.Error = "denied by local approval"
		return res
	}
	randBytes := make([]byte, 8)
	_, _ = rand.Read(randBytes)
	dir := filepath.Join(trayDir, "elevated", hex.EncodeToString(randBytes))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		res.Error = "create elevated temp dir: " + err.Error()
		return res
	}
	defer os.RemoveAll(dir)
	commandPath := filepath.Join(dir, "command.ps1")
	stdoutPath := filepath.Join(dir, "stdout.txt")
	stderrPath := filepath.Join(dir, "stderr.txt")
	exitPath := filepath.Join(dir, "exit.txt")
	timedOutPath := filepath.Join(dir, "timedout.txt")
	wrapperPath := filepath.Join(dir, "wrapper.ps1")
	// UTF-8 BOM so Windows PowerShell 5.1 reads unicode correctly.
	// Command written as-is: no interpolation, no escaping.
	if err := os.WriteFile(commandPath,
		append([]byte{0xEF, 0xBB, 0xBF}, req.Command...), 0o600); err != nil {
		res.Error = "write command file: " + err.Error()
		return res
	}
	wrapper := elevated.BuildWrapper(commandPath, req.Cwd,
		stdoutPath, stderrPath, exitPath, timedOutPath, timeoutSec)
	if err := os.WriteFile(wrapperPath,
		append([]byte{0xEF, 0xBB, 0xBF}, wrapper...), 0o600); err != nil {
		res.Error = "write wrapper file: " + err.Error()
		return res
	}
	params := "-NoProfile -NonInteractive -ExecutionPolicy Bypass " +
		"-WindowStyle Hidden -File " + quoteArg(wrapperPath)
	start := time.Now()
	_, handle, err := shellExecute("runas", "powershell.exe", params, req.Cwd, 0) // SW_HIDE
	if err != nil {
		res.Error = err.Error() // includes "UAC cancelled by user"
		return res
	}
	// Wrapper enforces the execution timeout itself; tray waits a
	// grace period beyond it. If the process somehow outlives that,
	// report timed_out — the non-elevated tray cannot kill it.
	waitMs := uint32((timeoutSec + 120) * 1000)
	waitRet, _, _ := procWaitForSingleObject.Call(handle, uintptr(waitMs))
	procCloseHandle.Call(handle)
	res.DurationMs = time.Since(start).Milliseconds()
	if waitRet == 0x00000102 { // WAIT_TIMEOUT
		res.OK = true
		res.TimedOut = true
		res.ExitCode = 124
		res.Stdout = readCappedOutput(stdoutPath)
		res.Stderr = readCappedOutput(stderrPath)
		return res
	}
	res.Stdout = readCappedOutput(stdoutPath)
	res.Stderr = readCappedOutput(stderrPath)
	if _, err := os.Stat(timedOutPath); err == nil {
		res.TimedOut = true
	}
	if data, err := os.ReadFile(exitPath); err == nil {
		if code, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
			res.ExitCode = code
		}
	}
	res.OK = true
	return res
}

func screenSize() (int, int) {
	w, _, _ := procGetSystemMetrics.Call(0) // SM_CXSCREEN
	h, _, _ := procGetSystemMetrics.Call(1) // SM_CYSCREEN
	return int(w), int(h)
}

type bitmapInfoHeader struct {
	size          uint32
	width         int32
	height        int32
	planes        uint16
	bitCount      uint16
	compression   uint32
	sizeImage     uint32
	xPelsPerMeter int32
	yPelsPerMeter int32
	clrUsed       uint32
	clrImportant  uint32
}

type bitmapInfo struct {
	header bitmapInfoHeader
	colors [1]uint32
}

// doScreenshot captures the primary screen via GDI. Fast default:
// max width 1280, JPEG q60 (routine control loop); -full asks for
// 1920/q85. Optional region crop (screen px) and unchanged-frame
// detection: when IfChangedHash matches the exact cropped pixels,
// no image is re-sent. Input coordinates are in original screen
// pixels; scale maps image px to screen px (screen = region origin
// + image / scale). A locked screen or the UAC secure desktop
// yields a black/failed capture - by Windows design.
func doScreenshot(req *traySessionRequest) traySessionResult {
	res := traySessionResult{ID: req.ID}
	start := time.Now()
	defer func() { res.DurationMs = time.Since(start).Milliseconds() }()
	overlayAutoActivity("screenshot", "")
	defer overlayActivityLinger()
	if !overlayAffinityOK() {
		// Display affinity unavailable: hide overlay around capture.
		overlaySetVisibleForCapture(false)
		time.Sleep(60 * time.Millisecond)
		defer overlaySetVisibleForCapture(true)
	}
	width, height := screenSize()
	if width <= 0 || height <= 0 {
		res.Error = "cannot determine screen size"
		return res
	}
	screenDC, _, _ := procGetDC.Call(0)
	if screenDC == 0 {
		res.Error = "GetDC failed (screen locked?)"
		return res
	}
	defer procReleaseDC.Call(0, screenDC)
	memDC, _, _ := procCreateCompatibleDC.Call(screenDC)
	if memDC == 0 {
		res.Error = "CreateCompatibleDC failed"
		return res
	}
	defer procDeleteDC.Call(memDC)
	bmp, _, _ := procCreateCompatibleBmp.Call(screenDC, uintptr(width), uintptr(height))
	if bmp == 0 {
		res.Error = "CreateCompatibleBitmap failed"
		return res
	}
	defer procDeleteObject.Call(bmp)
	oldObj, _, _ := procSelectObject.Call(memDC, bmp)
	defer procSelectObject.Call(memDC, oldObj)
	const srcCopy = 0x00CC0020
	const captureBlt = 0x40000000
	ok, _, _ := procBitBlt.Call(memDC, 0, 0, uintptr(width), uintptr(height),
		screenDC, 0, 0, srcCopy|captureBlt)
	if ok == 0 {
		res.Error = "BitBlt failed (screen locked or secure desktop?)"
		return res
	}
	bmi := bitmapInfo{header: bitmapInfoHeader{
		size:  uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		width: int32(width), height: -int32(height), // top-down
		planes: 1, bitCount: 32, compression: 0, // BI_RGB
	}}
	bits := make([]byte, width*height*4)
	lines, _, _ := procGetDIBits.Call(memDC, bmp, 0, uintptr(height),
		uintptr(unsafe.Pointer(&bits[0])), uintptr(unsafe.Pointer(&bmi)), 0)
	if lines == 0 {
		res.Error = "GetDIBits failed"
		return res
	}
	maxWidth := req.MaxWidth
	if maxWidth <= 0 {
		maxWidth = screen.DefaultMaxWidth
	}
	quality := req.Quality
	if quality <= 0 {
		quality = screen.DefaultQuality
	}
	region := screen.Region{}
	if req.Region != nil {
		region = *req.Region
	}
	clamped, okRegion := screen.ClampRegion(region, width, height)
	if !okRegion {
		res.Error = "screenshot region outside the screen"
		return res
	}
	res.Region = &clamped
	res.FrameHash = screen.FrameHash(bits, width, height, clamped)
	res.ScreenWidth, res.ScreenHeight = width, height
	if req.IfChangedHash != "" && req.IfChangedHash == res.FrameHash {
		// Identical frame: do not re-send or re-read it.
		res.OK = true
		res.Unchanged = true
		_, _, res.Scale = screen.OutputSize(clamped.W, clamped.H, maxWidth)
		return res
	}
	img, scale := screen.RenderBGRA(bits, width, height, clamped, maxWidth)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		res.Error = "jpeg encode failed: " + err.Error()
		return res
	}
	res.OK = true
	res.ImageBase64 = base64.StdEncoding.EncodeToString(buf.Bytes())
	res.Width, res.Height = img.Bounds().Dx(), img.Bounds().Dy()
	res.Scale = scale
	return res
}

// --- SendInput (amd64 INPUT layout, 40 bytes per event) ----------------------

const (
	inputMouse    = 0
	inputKeyboard = 1

	mouseMove     = 0x0001
	mouseLeftDown = 0x0002
	mouseLeftUp   = 0x0004
	mouseRightD   = 0x0008
	mouseRightU   = 0x0010
	mouseMidDown  = 0x0020
	mouseMidUp    = 0x0040
	mouseWheel    = 0x0800
	mouseAbsolute = 0x8000

	keyExtended = 0x0001
	keyUp       = 0x0002
	keyUnicode  = 0x0004
)

func mouseEventBytes(flags uint32, x, y int32, data uint32) []byte {
	b := make([]byte, 40)
	binary.LittleEndian.PutUint32(b[0:], inputMouse)
	binary.LittleEndian.PutUint32(b[8:], uint32(x))
	binary.LittleEndian.PutUint32(b[12:], uint32(y))
	binary.LittleEndian.PutUint32(b[16:], data)
	binary.LittleEndian.PutUint32(b[20:], flags)
	return b
}

func keyEventBytes(vk, scan uint16, flags uint32) []byte {
	b := make([]byte, 40)
	binary.LittleEndian.PutUint32(b[0:], inputKeyboard)
	binary.LittleEndian.PutUint16(b[8:], vk)
	binary.LittleEndian.PutUint16(b[10:], scan)
	binary.LittleEndian.PutUint32(b[12:], flags)
	return b
}

func sendInputs(events []byte) error {
	if runtime.GOARCH != "amd64" {
		return fmt.Errorf("input injection requires amd64 build")
	}
	if len(events) == 0 || len(events)%40 != 0 {
		return fmt.Errorf("bad input event buffer")
	}
	count := uintptr(len(events) / 40)
	sent, _, callErr := procSendInput.Call(count,
		uintptr(unsafe.Pointer(&events[0])), 40)
	if sent != count {
		return fmt.Errorf("SendInput sent %d/%d events: %v", sent, count, callErr)
	}
	return nil
}

func absCoord(v, size int) int32 {
	if size <= 1 {
		return 0
	}
	if v < 0 {
		v = 0
	}
	if v > size-1 {
		v = size - 1
	}
	return int32(v * 65535 / (size - 1))
}

func moveTo(x, y int) error {
	w, h := screenSize()
	return sendInputs(mouseEventBytes(mouseMove|mouseAbsolute,
		absCoord(x, w), absCoord(y, h), 0))
}

// humanMoveTo moves the cursor. Fast is the default for work:
// teleport with a short settle so hover/click targets register.
// speed "natural" is the demo option: eased Bezier trajectory at
// ~100 steps/sec, duration scaled by distance, subtle
// overshoot+settle on long moves.
func humanMoveTo(x, y int, speed string) error {
	if speed != "natural" {
		var pt point
		procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
		if err := moveTo(x, y); err != nil {
			return err
		}
		if pt.x != int32(x) || pt.y != int32(y) {
			time.Sleep(15 * time.Millisecond)
		}
		return nil
	}
	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	dx, dy := float64(x-int(pt.x)), float64(y-int(pt.y))
	dist := dx*dx + dy*dy
	if dist < 4 {
		return moveTo(x, y)
	}
	dist = math.Sqrt(dist)
	travel := func(tx, ty, durMs int) error {
		var cur point
		procGetCursorPos.Call(uintptr(unsafe.Pointer(&cur)))
		pts := motion.Trajectory(int(cur.x), int(cur.y), tx, ty, durMs, 100)
		for _, p := range pts[1:] {
			if err := moveTo(p.X, p.Y); err != nil {
				return err
			}
			time.Sleep(10 * time.Millisecond)
		}
		return nil
	}
	if dist > 700 {
		// Slight overshoot past the target, then settle back.
		ox := x + int(dx/dist*8)
		oy := y + int(dy/dist*8)
		if err := travel(ox, oy, motion.DurationMs(dist)); err != nil {
			return err
		}
		return travel(x, y, 90)
	}
	return travel(x, y, motion.DurationMs(dist))
}

func buttonFlags(button string) (down, up uint32) {
	switch button {
	case "right":
		return mouseRightD, mouseRightU
	case "middle":
		return mouseMidDown, mouseMidUp
	default:
		return mouseLeftDown, mouseLeftUp
	}
}

func vkFor(token string) (vk uint16, extended bool, ok bool) {
	if len(token) == 1 {
		c := token[0]
		if c >= 'a' && c <= 'z' {
			return uint16(c - 'a' + 'A'), false, true
		}
		if c >= '0' && c <= '9' {
			return uint16(c), false, true
		}
		switch c {
		case '-':
			return 0xBD, false, true
		case '=':
			return 0xBB, false, true
		case '[':
			return 0xDB, false, true
		case ']':
			return 0xDD, false, true
		case '\\':
			return 0xDC, false, true
		case ';':
			return 0xBA, false, true
		case '\'':
			return 0xDE, false, true
		case ',':
			return 0xBC, false, true
		case '.':
			return 0xBE, false, true
		case '/':
			return 0xBF, false, true
		case '`':
			return 0xC0, false, true
		}
		return 0, false, false
	}
	if len(token) >= 2 && token[0] == 'f' {
		if n, err := strconv.Atoi(token[1:]); err == nil && n >= 1 && n <= 12 {
			return uint16(0x70 + n - 1), false, true
		}
	}
	switch token {
	case "ctrl", "control":
		return 0x11, false, true
	case "alt":
		return 0x12, false, true
	case "shift":
		return 0x10, false, true
	case "win", "meta":
		return 0x5B, true, true
	case "enter":
		return 0x0D, false, true
	case "esc", "escape":
		return 0x1B, false, true
	case "tab":
		return 0x09, false, true
	case "space":
		return 0x20, false, true
	case "backspace":
		return 0x08, false, true
	case "delete", "del":
		return 0x2E, true, true
	case "insert":
		return 0x2D, true, true
	case "home":
		return 0x24, true, true
	case "end":
		return 0x23, true, true
	case "pageup":
		return 0x21, true, true
	case "pagedown":
		return 0x22, true, true
	case "up":
		return 0x26, true, true
	case "down":
		return 0x28, true, true
	case "left":
		return 0x25, true, true
	case "right":
		return 0x27, true, true
	case "capslock":
		return 0x14, false, true
	case "numlock":
		return 0x90, true, true
	case "printscreen":
		return 0x2C, true, true
	case "pause":
		return 0x13, false, true
	case "menu":
		return 0x5D, true, true
	}
	return 0, false, false
}

func doKeyCombo(combo string) error {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(combo)), "+")
	type key struct {
		vk       uint16
		extended bool
	}
	keys := []key{}
	for _, p := range parts {
		vk, ext, ok := vkFor(strings.TrimSpace(p))
		if !ok {
			return fmt.Errorf("unknown key %q", p)
		}
		keys = append(keys, key{vk, ext})
	}
	var events []byte
	for _, k := range keys {
		flags := uint32(0)
		if k.extended {
			flags |= keyExtended
		}
		events = append(events, keyEventBytes(k.vk, 0, flags)...)
	}
	for i := len(keys) - 1; i >= 0; i-- {
		flags := uint32(keyUp)
		if keys[i].extended {
			flags |= keyExtended
		}
		events = append(events, keyEventBytes(keys[i].vk, 0, flags)...)
	}
	return sendInputs(events)
}

func doType(text string) error {
	var events []byte
	flush := func() error {
		if len(events) == 0 {
			return nil
		}
		err := sendInputs(events)
		events = nil
		return err
	}
	runes := 0
	for _, r := range text {
		units := []uint16{uint16(r)}
		if r > 0xFFFF {
			r -= 0x10000
			units = []uint16{uint16(0xD800 + (r >> 10)), uint16(0xDC00 + (r & 0x3FF))}
		}
		for _, u := range units {
			events = append(events, keyEventBytes(0, u, keyUnicode)...)
			events = append(events, keyEventBytes(0, u, keyUnicode|keyUp)...)
		}
		runes++
		if runes%64 == 0 {
			if err := flush(); err != nil {
				return err
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return flush()
}

// doInput executes one validated input action on the primary screen.
// Coordinates are original screen pixels.
func doInput(a *trayInputAction) error {
	switch a.Type {
	case "move":
		return humanMoveTo(a.X, a.Y, a.Speed)
	case "click":
		if err := humanMoveTo(a.X, a.Y, a.Speed); err != nil {
			return err
		}
		down, up := buttonFlags(a.Button)
		count := a.Count
		if count <= 0 {
			count = 1
		}
		for i := 0; i < count; i++ {
			var events []byte
			events = append(events, mouseEventBytes(down, 0, 0, 0)...)
			events = append(events, mouseEventBytes(up, 0, 0, 0)...)
			if err := sendInputs(events); err != nil {
				return err
			}
			if i+1 < count {
				time.Sleep(80 * time.Millisecond)
			}
		}
		return nil
	case "drag":
		if err := humanMoveTo(a.X, a.Y, a.Speed); err != nil {
			return err
		}
		down, up := buttonFlags(a.Button)
		if err := sendInputs(mouseEventBytes(down, 0, 0, 0)); err != nil {
			return err
		}
		time.Sleep(80 * time.Millisecond)
		if a.Speed != "natural" {
			// Fast drag: a few intermediate steps so apps that
			// track drag movement still see a path.
			for i := 1; i <= 4; i++ {
				mx := a.X + (a.X2-a.X)*i/4
				my := a.Y + (a.Y2-a.Y)*i/4
				if err := moveTo(mx, my); err != nil {
					_ = sendInputs(mouseEventBytes(up, 0, 0, 0))
					return err
				}
				time.Sleep(15 * time.Millisecond)
			}
		} else {
			dx, dy := float64(a.X2-a.X), float64(a.Y2-a.Y)
			pts := motion.Trajectory(a.X, a.Y, a.X2, a.Y2,
				motion.DurationMs(math.Hypot(dx, dy))+150, 100)
			for _, p := range pts[1:] {
				if err := moveTo(p.X, p.Y); err != nil {
					_ = sendInputs(mouseEventBytes(up, 0, 0, 0))
					return err
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		time.Sleep(60 * time.Millisecond)
		return sendInputs(mouseEventBytes(up, 0, 0, 0))
	case "scroll":
		if err := humanMoveTo(a.X, a.Y, a.Speed); err != nil {
			return err
		}
		return sendInputs(mouseEventBytes(mouseWheel, 0, 0, uint32(int32(a.Delta))))
	case "type":
		return doType(a.Text)
	case "key":
		return doKeyCombo(a.Combo)
	case "wait":
		time.Sleep(time.Duration(a.Ms) * time.Millisecond)
		return nil
	}
	return fmt.Errorf("unknown input action %q", a.Type)
}

// --- Physical-input pause hooks ----------------------------------------------
//
// Low-level hooks see every mouse/keyboard event; injected events (ours,
// via SendInput) carry LLMHF_INJECTED / LLKHF_INJECTED and are ignored.
// Physical input during a control session pauses input for 10s so the
// human always wins. Hooks run on the tray message-loop thread.

type msllHookStruct struct {
	pt          point
	mouseData   uint32
	flags       uint32
	time        uint32
	dwExtraInfo uintptr
}

type kbdllHookStruct struct {
	vkCode      uint32
	scanCode    uint32
	flags       uint32
	time        uint32
	dwExtraInfo uintptr
}

func notePhysicalInput() {
	st.mu.Lock()
	if !st.controlUntil.IsZero() && time.Now().Before(st.controlUntil) {
		st.localPauseUntil = time.Now().Add(10 * time.Second)
	}
	st.mu.Unlock()
}

func mouseHookProc(nCode int32, wParam uintptr, lParam unsafe.Pointer) uintptr {
	if nCode >= 0 && lParam != nil {
		info := (*msllHookStruct)(lParam)
		if info.flags&0x00000001 == 0 { // not LLMHF_INJECTED
			notePhysicalInput()
		}
	}
	ret, _, _ := procCallNextHookEx.Call(mouseHook, uintptr(nCode), wParam, uintptr(lParam))
	return ret
}

func keyboardHookProc(nCode int32, wParam uintptr, lParam unsafe.Pointer) uintptr {
	if nCode >= 0 && lParam != nil {
		info := (*kbdllHookStruct)(lParam)
		if info.flags&0x00000010 == 0 { // not LLKHF_INJECTED
			notePhysicalInput()
		}
	}
	ret, _, _ := procCallNextHookEx.Call(keyboardHook, uintptr(nCode), wParam, uintptr(lParam))
	return ret
}

func installInputHooks(hInstance uintptr) bool {
	const whMouseLL = 14
	const whKeyboardLL = 13
	mouseHook, _, _ = procSetWindowsHookExW.Call(whMouseLL,
		syscall.NewCallback(mouseHookProc), hInstance, 0)
	keyboardHook, _, _ = procSetWindowsHookExW.Call(whKeyboardLL,
		syscall.NewCallback(keyboardHookProc), hInstance, 0)
	return mouseHook != 0 && keyboardHook != 0
}

func main() {
	runtime.LockOSThread()
	// Physical pixels for screenshot/input coordinates.
	procSetProcessDPIAware.Call()
	if err := loadTray(); err != nil {
		messageBox("MuseME tray config error: "+err.Error(), "MuseME", mbIconWarning)
		os.Exit(1)
	}
	// Single instance.
	procCreateMutexW.Call(0, 1, uintptr(unsafe.Pointer(utf16("MuseMETrayMutex"))))
	if syscall.GetLastError() == syscall.Errno(183) { // ERROR_ALREADY_EXISTS
		return
	}
	hInstance, _, _ := procGetModuleHandleW.Call(0)
	// Brand icon embedded as PE resource 1 (amber control variant = 2);
	// fall back to stock icons if the resource is missing.
	hicon, _, _ = procLoadIconW.Call(hInstance, 1)
	if hicon == 0 {
		hicon, _, _ = procLoadIconW.Call(0, idiInformation)
	}
	hiconWarning, _, _ = procLoadIconW.Call(hInstance, 2)
	if hiconWarning == 0 {
		hiconWarning, _, _ = procLoadIconW.Call(0, idiWarning)
	}
	cursor, _, _ := procLoadCursorW.Call(0, idcArrow)
	className := utf16("MuseMETrayWindow")
	wc := wndClassEx{
		cbSize:        uint32(unsafe.Sizeof(wndClassEx{})),
		lpfnWndProc:   syscall.NewCallback(wndProc),
		hInstance:     hInstance,
		hIcon:         hicon,
		hIconSm:       hicon,
		hCursor:       cursor,
		lpszClassName: className,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	hwnd, _, _ = procCreateWindowExW.Call(0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(utf16("MuseME"))),
		wsOverlapped, 0, 0, 0, 0, 0, 0, hInstance, 0)
	if hwnd == 0 {
		os.Exit(1)
	}
	taskbarCreatedID, _, _ = procRegisterWindowMessage.Call(
		uintptr(unsafe.Pointer(utf16("TaskbarCreated"))))
	if !installInputHooks(hInstance) {
		balloon("MuseME", "Warning: physical-input pause hooks unavailable.")
	}
	addTrayIcon()
	registerVoiceHotkey()
	go pollLoop()
	go addrRefreshLoop()
	go updateCheckLoop()
	balloon("MuseME", "Tray running - sensitive commands will ask here.")

	var m msg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}
