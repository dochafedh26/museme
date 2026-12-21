//go:build windows

// Tray auto-update + tailnet address refresh.
//
// Auto-update is opt-in and never silent: automatic checks run at
// most once a day (update_check_enabled in tray.json, default ON;
// update_repo "owner/repo", default empty = disabled until a repo
// exists), a newer release only earns a balloon + an "Install
// update..." menu item, and installing requires the modern consent
// card showing the new version and the Setup SHA-256 taken from
// the release's SHA256SUMS. On Install the Setup exe is downloaded
// into trayDir\updates (the agent account cannot read trayDir),
// verified against exactly the hash shown, and only then launched;
// a mismatch deletes the download and launches nothing. Versions
// <= the running one are refused (anti-rollback, internal/update).
// All network work runs on goroutines; the tray UI thread only
// reads the small updState snapshot when building the menu.
//
// Address refresh re-detects the tailnet IPv4 every 30s (and
// before pairing). On change it updates tray.json addr, drops
// pooled agent connections, and balloons. The agent keeps
// listening on tailnet:8765 and rebinds when it next starts (the
// watchdog restarts an unreachable agent); pairing codes are
// rewritten to the tray's proven-reachable current addr in
// pair_windows.go, so a code never carries a stale IP.
package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"museme/internal/netdetect"
	"museme/internal/update"
	"museme/internal/version"
)

// trayLogf appends one line to tray.log beside the tray executable
// (update checks, address changes). Best-effort, like watchdogLog.
func trayLogf(format string, args ...any) {
	line := time.Now().Format("2006-01-02 15:04:05") + " " +
		fmt.Sprintf(format, args...) + "\n"
	f, err := os.OpenFile(filepath.Join(trayDir, "tray.log"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

// --- config helpers -----------------------------------------------------------

// cfgSnapshot returns a copy of the tray config under cfgMu. All
// readers (API client, transport, update/addr logic) go through
// this so an address refresh cannot race a poll.
func cfgSnapshot() trayConfig {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	return cfg
}

func updateCheckEnabled() bool {
	snap := cfgSnapshot()
	return snap.UpdateCheckEnabled == nil || *snap.UpdateCheckEnabled
}

func toggleUpdateChecks() {
	next := !updateCheckEnabled()
	cfgMu.Lock()
	cfg.UpdateCheckEnabled = &next
	cfgMu.Unlock()
	if err := saveTrayConfig(); err != nil {
		balloon("MuseME", "Could not save tray setting: "+err.Error())
		return
	}
	switch {
	case !next:
		balloon("MuseME", "Automatic update checks off (manual check still works).")
	case strings.TrimSpace(cfgSnapshot().UpdateRepo) == "":
		balloon("MuseME", "Automatic update checks on, but update_repo is not set in tray.json yet.")
	default:
		balloon("MuseME", "Automatic update checks on (once a day, never installs without asking).")
	}
}

// recordUpdateCheck persists the last successful check time and,
// when notifiedVersion is non-empty, the version last ballooned so
// the daily check does not re-nag about the same release.
func recordUpdateCheck(now time.Time, notifiedVersion string) {
	cfgMu.Lock()
	cfg.UpdateLastCheckUnix = now.Unix()
	if notifiedVersion != "" {
		cfg.UpdateLastNotifiedVersion = notifiedVersion
	}
	cfgMu.Unlock()
	if err := saveTrayConfig(); err != nil {
		trayLogf("update: could not save last-check time: %v", err)
	}
}

func lastUpdateCheck() time.Time {
	if unix := cfgSnapshot().UpdateLastCheckUnix; unix > 0 {
		return time.Unix(unix, 0)
	}
	return time.Time{}
}

// --- tailnet address refresh --------------------------------------------------

var addrRefreshMu sync.Mutex

// refreshAddrOnce re-detects the tailnet IPv4 and, if it changed,
// updates cfg + tray.json, closes pooled connections to the old
// address, and balloons; it reports whether the address changed.
// No detection (Tailscale down/reconnecting) keeps the current
// address silently. Safe to call from any goroutine; calls
// serialize.
func refreshAddrOnce() bool {
	addrRefreshMu.Lock()
	defer addrRefreshMu.Unlock()
	ifaces, err := netdetect.SystemInterfaces()
	if err != nil {
		trayLogf("addr refresh: list interfaces: %v", err)
		return false
	}
	ip, ok := netdetect.DetectTailnetIPv4(ifaces)
	if !ok {
		return false
	}
	current := cfgSnapshot().Addr
	newAddr, changed := netdetect.Changed(current, ip)
	if !changed {
		return false
	}
	cfgMu.Lock()
	cfg.Addr = newAddr
	cfgMu.Unlock()
	if httpc != nil {
		httpc.CloseIdleConnections()
	}
	saveErr := saveTrayConfig()
	trayLogf("addr refresh: tailnet address changed %s -> %s (save err=%v)",
		current, newAddr, saveErr)
	text := fmt.Sprintf("Tailnet address changed to %s (was %s). "+
		"The agent rebinds on restart; watchdog will restart it if unreachable.",
		newAddr, current)
	if saveErr != nil {
		text += " Warning: could not save tray.json: " + saveErr.Error()
	}
	balloon("MuseME", text)
	return true
}

func addrRefreshLoop() {
	refreshAddrOnce()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		refreshAddrOnce()
	}
}

// --- update checking ------------------------------------------------------------

type updateUIState struct {
	mu         sync.Mutex
	decision   *update.Decision // last check outcome; nil = never checked
	checking   bool
	installing bool
}

var updState updateUIState

// updateMenuInfo is what showMenu needs: the available version
// ("" if none) and whether a check/install is in flight.
func updateMenuInfo() (availableVersion string, busy bool) {
	updState.mu.Lock()
	defer updState.mu.Unlock()
	if updState.decision != nil && updState.decision.Available {
		availableVersion = updState.decision.Version
	}
	return availableVersion, updState.checking || updState.installing
}

func updateFetcher() *update.GitHubFetcher {
	return &update.GitHubFetcher{
		// Generous ceiling for the Setup download on a slow link;
		// per-operation context deadlines bound checks tightly.
		Client:    &http.Client{Timeout: 10 * time.Minute},
		UserAgent: "MuseME/" + version.Version,
	}
}

// runUpdateCheck performs one check (manual or automatic) and
// updates menu state + balloons. Automatic failures stay silent
// (log only) and do not stamp the last-check time, so the hourly
// loop retries later instead of waiting a full day after a
// transient network failure; a successful check stamps it, giving
// the once-a-day cadence. Returns the decision, if one was made.
func runUpdateCheck(manual bool) (update.Decision, bool) {
	repo := strings.TrimSpace(cfgSnapshot().UpdateRepo)
	if repo == "" {
		if manual {
			balloon("MuseME update",
				"Update checks are not configured yet: set update_repo (\"owner/repo\") in tray.json.")
		}
		return update.Decision{}, false
	}
	if !manual && !updateCheckEnabled() {
		return update.Decision{}, false
	}
	updState.mu.Lock()
	if updState.checking || updState.installing {
		updState.mu.Unlock()
		if manual {
			balloon("MuseME update", "An update check or install is already running.")
		}
		return update.Decision{}, false
	}
	updState.checking = true
	updState.mu.Unlock()
	defer func() {
		updState.mu.Lock()
		updState.checking = false
		updState.mu.Unlock()
	}()

	// Enabled is forced true here: the automatic path already
	// honoured the toggle above, and a manual click is explicit
	// consent to check even when automatic checks are off.
	checker := update.Checker{
		Current: version.Version,
		Repo:    repo,
		Enabled: true,
		Fetcher: updateFetcher(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	decision, err := checker.Check(ctx)
	cancel()
	if err != nil {
		trayLogf("update check (manual=%v) failed: %v", manual, err)
		if manual {
			balloon("MuseME update", "Update check failed: "+err.Error())
		}
		return update.Decision{}, false
	}

	updState.mu.Lock()
	stored := decision
	updState.decision = &stored
	updState.mu.Unlock()

	notified := ""
	if decision.Available {
		alreadyNotified := cfgSnapshot().UpdateLastNotifiedVersion == decision.Version
		if manual || !alreadyNotified {
			notified = decision.Version
			if decision.Installable {
				balloon("MuseME update available",
					fmt.Sprintf("Version %s is available (you have %s). "+
						"Use the tray menu \"Install update %s...\" to review and install.",
						decision.Version, version.Version, decision.Version))
			} else {
				balloon("MuseME update available",
					fmt.Sprintf("Version %s is available but cannot be installed from the tray: %s",
						decision.Version, decision.Reason))
			}
		}
		trayLogf("update check: %s available (current %s, installable=%v)",
			decision.Version, version.Version, decision.Installable)
	} else {
		trayLogf("update check: up to date at %s (%s)", version.Version, decision.Reason)
		if manual {
			balloon("MuseME update",
				fmt.Sprintf("MuseME %s is up to date.", version.Version))
		}
	}
	recordUpdateCheck(time.Now(), notified)
	return decision, true
}

// updateCheckLoop is the once-a-day automatic check: first attempt
// shortly after tray start (if due), then hourly re-evaluation of
// the due time. No-ops while update_repo is empty or checks are
// disabled, without stamping the last-check time, so configuring
// either takes effect at the next tick.
func updateCheckLoop() {
	time.Sleep(45 * time.Second)
	for {
		if updateCheckEnabled() &&
			strings.TrimSpace(cfgSnapshot().UpdateRepo) != "" &&
			update.ShouldCheck(time.Now(), lastUpdateCheck()) {
			runUpdateCheck(false)
		}
		time.Sleep(time.Hour)
	}
}

// --- install flow ---------------------------------------------------------------

// installUpdateFlow is the "Install update..." menu action:
// fetch SHA256SUMS -> consent card (version + SHA-256) -> download
// -> verify against the shown hash -> launch Setup. Any failure
// before launch installs nothing.
func installUpdateFlow() {
	updState.mu.Lock()
	if updState.installing || updState.checking {
		updState.mu.Unlock()
		balloon("MuseME update", "An update check or install is already running.")
		return
	}
	var decision update.Decision
	if updState.decision != nil {
		decision = *updState.decision
	}
	if decision.Available {
		updState.installing = true
	}
	updState.mu.Unlock()
	if !decision.Available {
		// Menu item only exists when an update is known, but stay
		// correct if state was cleared: check, then stop — the
		// balloon + fresh menu item are the next step.
		runUpdateCheck(true)
		return
	}
	defer func() {
		updState.mu.Lock()
		updState.installing = false
		updState.mu.Unlock()
	}()
	// Anti-rollback re-check at install time, not just check time:
	// a stale decision must never downgrade the running version.
	if newer, err := update.IsNewer(version.Version, decision.Version); err != nil || !newer {
		trayLogf("update install refused: %s is not newer than %s (err=%v)",
			decision.Version, version.Version, err)
		balloon("MuseME update",
			fmt.Sprintf("Refusing to install %s: not newer than current %s.",
				decision.Version, version.Version))
		return
	}
	if !decision.Installable {
		balloon("MuseME update",
			"Cannot install from the tray: "+decision.Reason)
		return
	}

	fetcher := updateFetcher()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	expected, err := update.FetchExpectedChecksum(ctx, fetcher, decision)
	cancel()
	if err != nil {
		trayLogf("update install: fetch SHA256SUMS: %v", err)
		balloon("MuseME update", "Could not get the release checksum: "+err.Error())
		return
	}

	repo := strings.TrimSpace(cfgSnapshot().UpdateRepo)
	code := fmt.Sprintf("Current version: %s\nNew version:     %s\nFile: %s\nSHA-256: %s",
		version.Version, decision.Version, decision.SetupAsset.Name, expected)
	if !showPrompt(promptSpec{
		title:    "Update available",
		subtitle: fmt.Sprintf("MuseME %s from github.com/%s", decision.Version, repo),
		body: "Download and install this update? The Setup file is " +
			"downloaded from the GitHub release, verified against the " +
			"SHA-256 below, and only then launched. Setup will ask for " +
			"administrator approval. Nothing is installed if you choose Not now.",
		code: code,
		meta: []promptMeta{
			{"Current", version.Version},
			{"New", decision.Version},
		},
		approveLabel:  "Install",
		denyLabel:     "Not now",
		glyph:         "⬆",
		accent:        colBlue,
		timeout:       300 * time.Second,
		fallbackText:  "Install MuseME " + decision.Version + "?\n\n" + code + "\n\nThe download is verified against this SHA-256 before Setup launches.",
		fallbackTitle: "MuseME update",
	}) {
		trayLogf("update install: user declined %s", decision.Version)
		return
	}

	balloon("MuseME update", "Downloading MuseME "+decision.Version+"...")
	dir := filepath.Join(trayDir, "updates")
	dlCtx, dlCancel := context.WithTimeout(context.Background(), 10*time.Minute)
	path, err := update.DownloadSetupVerified(dlCtx, fetcher, decision, expected, dir)
	dlCancel()
	if err != nil {
		trayLogf("update install: download/verify failed: %v", err)
		balloon("MuseME update", "Update not installed: "+err.Error())
		return
	}
	trayLogf("update install: %s verified (sha256 %s), launching Setup",
		decision.Version, expected)
	if _, err := shellExecuteLaunch(path, nil, false); err != nil {
		trayLogf("update install: launch Setup: %v", err)
		balloon("MuseME update",
			"Verified Setup downloaded but could not launch: "+err.Error())
		return
	}
	balloon("MuseME update",
		"Setup for MuseME "+decision.Version+" launched — follow its prompts to finish upgrading.")
}
