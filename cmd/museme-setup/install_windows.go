//go:build windows

package main

// Install/uninstall engine. Idempotent steps, each logged to
// %ProgramData%\MuseME\setup.log and reported to the UI/silent
// caller. Failures are loud: the error names the step, what already
// happened, and how to undo it (run setup -uninstall). There is no
// automatic rollback — destroying a preserved pairing/cert on a
// transient failure would be worse than leaving a repairable install;
// re-running setup repairs/upgrades in place.

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"museme/internal/migrate"
)

type Paths struct {
	ProgramData string
	AgentDir    string
	TrayDir     string
	AgentExe    string
	TrayExe     string
	SetupCopy   string
	Workspace   string
	InstallSID  string
	InstallHome string
	Computer    string
}

func resolvePaths(opts Options) Paths {
	pd := os.Getenv("ProgramData")
	if pd == "" {
		pd = `C:\ProgramData`
	}
	home := opts.InstallUserHome
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	ws := opts.Workspace
	if ws == "" && home != "" {
		ws = filepath.Join(home, WorkspaceName)
	}
	sid := opts.InstallUserSID
	if sid == "" {
		sid, _ = currentUserSID()
	}
	p := Paths{
		ProgramData: pd,
		AgentDir:    filepath.Join(pd, AgentDirName),
		TrayDir:     filepath.Join(pd, TrayDirName),
		Workspace:   NormalizeWinPath(ws),
		InstallSID:  sid,
		InstallHome: home,
		Computer:    computerName(),
	}
	p.AgentExe = filepath.Join(p.AgentDir, "museme-agent.exe")
	p.TrayExe = filepath.Join(p.TrayDir, "museme-tray.exe")
	// Setup copy lives in the tray dir (no museme access): it runs
	// elevated later, so the agent must never be able to replace it.
	p.SetupCopy = filepath.Join(p.TrayDir, "MuseMESetup.exe")
	return p
}

func (p Paths) forbiddenWorkspaceDirs() []string {
	out := []string{p.AgentDir, p.TrayDir, p.ProgramData}
	for _, env := range []string{"SystemRoot", "ProgramFiles", "ProgramFiles(x86)"} {
		if v := os.Getenv(env); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// --- logging / progress --------------------------------------------------------

type ProgressFunc func(step int, state, detail string) // state: run|ok|warn|fail

type engine struct {
	opts     Options
	paths    Paths
	progress ProgressFunc
	cancel   *atomic.Bool

	mu      sync.Mutex
	logFile *os.File
	pending []string
	step    int
}

func newEngine(opts Options, progress ProgressFunc, cancel *atomic.Bool) *engine {
	if progress == nil {
		progress = func(int, string, string) {}
	}
	if cancel == nil {
		cancel = &atomic.Bool{}
	}
	return &engine{opts: opts, paths: resolvePaths(opts), progress: progress, cancel: cancel}
}

func (e *engine) logf(format string, args ...any) {
	line := time.Now().Format("2006-01-02 15:04:05") + " " + fmt.Sprintf(format, args...)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.logFile != nil {
		fmt.Fprintln(e.logFile, line)
	} else {
		e.pending = append(e.pending, line)
	}
}

func (e *engine) openLog() {
	if e.logFile != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(e.paths.AgentDir, "setup.log"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	e.mu.Lock()
	e.logFile = f
	for _, l := range e.pending {
		fmt.Fprintln(f, l)
	}
	e.pending = nil
	e.mu.Unlock()
}

func (e *engine) closeLog() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.logFile != nil {
		e.logFile.Close()
		e.logFile = nil
	}
}

var errCancelled = fmt.Errorf("cancelled by user")

func (e *engine) beginStep(idx int, name string) error {
	if e.cancel.Load() {
		return errCancelled
	}
	e.step = idx
	e.logf("STEP %d: %s", idx+1, name)
	e.progress(idx, "run", name)
	return nil
}

func (e *engine) okStep(detail string) {
	e.logf("  ok: %s", detail)
	e.progress(e.step, "ok", detail)
}

func (e *engine) warnStep(detail string) {
	e.logf("  WARNING: %s", detail)
	e.progress(e.step, "warn", detail)
}

func (e *engine) failStep(name string, err error) error {
	e.logf("  FAILED: %v", err)
	e.progress(e.step, "fail", err.Error())
	return fmt.Errorf("step %q failed: %w\n\nWhat to do: fix the cause and re-run Setup (it repairs in place), "+
		"or run Setup with -uninstall to remove the partial install. "+
		"Log: %s", name, err, filepath.Join(e.paths.AgentDir, "setup.log"))
}

// --- checks --------------------------------------------------------------------

type Check struct {
	Name   string
	OK     bool
	Fatal  bool // blocks install
	Detail string
}

func tailscaleExe() string {
	for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
		if v := os.Getenv(env); v != "" {
			p := filepath.Join(v, "Tailscale", "tailscale.exe")
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	if p, err := exec.LookPath("tailscale.exe"); err == nil {
		return p
	}
	return ""
}

func tailscaleIP() (string, error) {
	exe := tailscaleExe()
	if exe == "" {
		return "", fmt.Errorf("tailscale.exe not found")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "ip", "-4")
	cmd.SysProcAttr = hiddenAttr()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("tailscale ip -4: %v (is Tailscale signed in and connected?)", err)
	}
	return ParseTailnetIP(string(out))
}

func runChecks(opts Options) ([]Check, string) {
	paths := resolvePaths(opts)
	var checks []Check

	major, build := windowsVersion()
	checks = append(checks, Check{
		Name: "Windows 10 or 11", Fatal: true,
		OK:     WindowsSupported(major, build),
		Detail: WindowsName(major, build),
	})
	admin := isElevated()
	detail := "running as administrator"
	if !admin {
		detail = "not elevated — Setup will ask for administrator approval (UAC)"
	}
	checks = append(checks, Check{Name: "Administrator rights", Fatal: true, OK: admin, Detail: detail})

	tsExe := tailscaleExe()
	ip := ""
	if tsExe == "" {
		checks = append(checks, Check{Name: "Tailscale installed", Fatal: true, OK: false,
			Detail: "not found — the Setup wizard can install it for you, or get it from " + TailscaleDLPage})
		checks = append(checks, Check{Name: "Tailscale connected", Fatal: true, OK: false,
			Detail: "waiting for Tailscale"})
	} else {
		checks = append(checks, Check{Name: "Tailscale installed", Fatal: true, OK: true, Detail: tsExe})
		var err error
		ip, err = tailscaleIP()
		if err != nil {
			checks = append(checks, Check{Name: "Tailscale connected", Fatal: true, OK: false,
				Detail: err.Error() + " — open Tailscale, sign in, make sure it shows Connected"})
		} else {
			checks = append(checks, Check{Name: "Tailscale connected", Fatal: true, OK: true,
				Detail: "this PC's tailnet address is " + ip})
		}
	}

	agentSize, traySize := PayloadSizes()
	payloadOK := agentSize > 0 && traySize > 0
	payloadDetail := fmt.Sprintf("agent %d KB, tray %d KB embedded", agentSize/1024, traySize/1024)
	if !payloadOK {
		payloadDetail = "this Setup.exe was built without the agent/tray payload (see scripts/build-release)"
	}
	checks = append(checks, Check{Name: "MuseME programs embedded", Fatal: true, OK: payloadOK, Detail: payloadDetail})

	if _, err := os.Stat(filepath.Join(paths.AgentDir, "config.json")); err == nil {
		checks = append(checks, Check{Name: "Existing install", OK: true,
			Detail: "found — Setup will repair/upgrade and keep your pairing"})
	} else {
		checks = append(checks, Check{Name: "Existing install", OK: true, Detail: "none — fresh install"})
	}
	// Clock skew (non-blocking): fresh VMs often have wrong time;
	// signed requests allow only 120s. Reference = HTTPS Date header.
	{
		client := &http.Client{Timeout: 5 * time.Second}
		if resp, err := client.Head("https://pkgs.tailscale.com/"); err == nil {
			resp.Body.Close()
			if ref, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
				if warn := ClockSkewWarning(time.Now(), ref); warn != "" {
					checks = append(checks, Check{Name: "System clock", OK: false, Detail: warn})
				} else {
					checks = append(checks, Check{Name: "System clock", OK: true, Detail: "in sync"})
				}
			}
		}
	}
	return checks, ip
}

func checksBlocking(checks []Check) string {
	var bad []string
	for _, c := range checks {
		if c.Fatal && !c.OK {
			bad = append(bad, c.Name+": "+c.Detail)
		}
	}
	return strings.Join(bad, "; ")
}

// --- install -------------------------------------------------------------------

var installSteps = []string{
	"Check this PC",
	"Stop existing MuseME",
	"Create folders",
	"Create service account 'museme'",
	"Set folder permissions",
	"Install agent and tray programs",
	"Generate keys and configuration",
	"Firewall rule (Tailscale only)",
	"Scheduled tasks (agent at startup, tray at logon)",
	"Start-menu shortcuts",
	"Start MuseME",
	"Verify agent health",
}

type InstallResult struct {
	Workspace   string
	Addr        string
	Fingerprint string
	AgentVer    string
	Paired      bool // a client key already existed (upgrade)
	LogPath     string
	Warnings    []string
}

func (e *engine) install() (*InstallResult, error) {
	runtime.LockOSThread() // COM apartment for task registration
	defer runtime.UnlockOSThread()
	p := e.paths
	res := &InstallResult{Workspace: p.Workspace, LogPath: filepath.Join(p.AgentDir, "setup.log")}
	e.logf("=== MuseME Setup %s install ===", Version)
	e.logf("installing user SID %s home %s workspace %s", p.InstallSID, p.InstallHome, p.Workspace)
	defer e.closeLog()

	// 1. Checks
	if err := e.beginStep(0, installSteps[0]); err != nil {
		return nil, err
	}
	if !isElevated() {
		return nil, e.failStep(installSteps[0], fmt.Errorf("not running as administrator"))
	}
	if _, err := ValidateWorkspace(p.Workspace, p.forbiddenWorkspaceDirs()); err != nil {
		return nil, e.failStep(installSteps[0], err)
	}
	checks, tailnetIP := runChecks(e.opts)
	for _, c := range checks {
		e.logf("  check %s: ok=%v %s", c.Name, c.OK, c.Detail)
	}
	if bad := checksBlocking(checks); bad != "" {
		return nil, e.failStep(installSteps[0], fmt.Errorf("%s", bad))
	}
	res.Addr = net.JoinHostPort(tailnetIP, fmt.Sprint(AgentPort))
	e.okStep("Windows, admin, Tailscale " + tailnetIP + " — all good")

	// 2. Stop existing (upgrade/repair while running would lock exes)
	if err := e.beginStep(1, installSteps[1]); err != nil {
		return nil, err
	}
	e.stopTasksAndProcesses()
	e.okStep("stopped (or was not running)")

	// 3. Folders (preliminary ACLs; full ACLs after account exists)
	if err := e.beginStep(2, installSteps[2]); err != nil {
		return nil, err
	}
	for _, dir := range []string{p.AgentDir, p.TrayDir, p.Workspace} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, e.failStep(installSteps[2], fmt.Errorf("create %s: %w", dir, err))
		}
	}
	e.openLog()
	e.logf("folders ready: %s, %s, %s", p.AgentDir, p.TrayDir, p.Workspace)
	e.okStep(p.AgentDir + "  •  " + p.TrayDir + "  •  " + p.Workspace)

	// 4. Service account
	if err := e.beginStep(3, installSteps[3]); err != nil {
		return nil, err
	}
	password, err := GeneratePassword(PasswordLength)
	if err != nil {
		return nil, e.failStep(installSteps[3], err)
	}
	agentSID, created, err := ensureAgentUser(password)
	if err != nil {
		return nil, e.failStep(installSteps[3], err)
	}
	e.logf("  account %s SID %s created=%v (password generated in memory, never logged)", AgentUserName, agentSID, created)
	if err := e.grantLogonRights(agentSID); err != nil {
		return nil, e.failStep(installSteps[3], err)
	}
	e.okStep("non-admin account ready, batch logon granted, interactive logon denied")

	// 5. Permissions
	if err := e.beginStep(4, installSteps[4]); err != nil {
		return nil, err
	}
	if err := e.applyPermissions(agentSID); err != nil {
		return nil, e.failStep(installSteps[4], err)
	}
	e.okStep("agent/tray/workspace ACLs set (tray key folder closed to the agent)")

	// 6. Programs
	if err := e.beginStep(5, installSteps[5]); err != nil {
		return nil, err
	}
	if err := e.extractPrograms(); err != nil {
		return nil, e.failStep(installSteps[5], err)
	}
	e.okStep("museme-agent.exe, museme-tray.exe, setup copy installed")

	// 7. Keys + config
	if err := e.beginStep(6, installSteps[6]); err != nil {
		return nil, err
	}
	fingerprint, paired, err := e.writeKeysAndConfig(tailnetIP, agentSID)
	if err != nil {
		return nil, e.failStep(installSteps[6], err)
	}
	res.Fingerprint = fingerprint
	res.Paired = paired
	// v1.3.0 removed voice: delete the whisper sidecar/model a
	// pre-1.3.0 tray downloaded into <TrayDir>\voice and strip
	// the voice keys from tray.json (the merge above already
	// rewrites tray.json without them; this also covers the
	// files). Only MuseME's own voice files are removed — see
	// internal/migrate. Tray is stopped at this point, so the
	// sidecar is not locked. Best-effort: a leftover file must
	// not fail the install; the tray retries on startup.
	if removed, stripped, merr := migrate.CleanupTrayDir(p.TrayDir); merr != nil {
		e.logf("  voice migration cleanup: %v", merr)
		res.Warnings = append(res.Warnings,
			"could not remove all legacy voice files: "+merr.Error())
	} else if len(removed) > 0 || stripped {
		e.logf("  voice migration cleanup: removed %d voice file(s), config keys stripped=%v",
			len(removed), stripped)
	}
	detail := "TLS fingerprint " + ShortFingerprint(fingerprint) + "…; approvals ON, screen control OFF, watchdog ON"
	if paired {
		detail += "; existing pairing kept"
	}
	e.okStep(detail)

	// 8. Firewall
	if err := e.beginStep(7, installSteps[7]); err != nil {
		return nil, err
	}
	if err := e.firewallRule(); err != nil {
		return nil, e.failStep(installSteps[7], err)
	}
	e.okStep("inbound TCP 8765 from 100.64.0.0/10 to the agent only")

	// 9. Tasks
	if err := e.beginStep(8, installSteps[8]); err != nil {
		return nil, err
	}
	grantWarn, err := e.registerTasks(password)
	if err != nil {
		return nil, e.failStep(installSteps[8], err)
	}
	password = "" // drop reference promptly
	if grantWarn != "" {
		e.warnStep("tasks registered, but " + grantWarn)
		res.Warnings = append(res.Warnings, grantWarn)
	} else {
		e.okStep("MuseME at startup (as museme), MuseMETray at logon; watchdog can restart the agent")
	}

	// 10. Shortcuts (best effort)
	if err := e.beginStep(9, installSteps[9]); err != nil {
		return nil, err
	}
	if err := e.createShortcuts(); err != nil {
		e.warnStep("shortcuts not created: " + err.Error())
		res.Warnings = append(res.Warnings, "Start-menu shortcuts were not created: "+err.Error())
	} else {
		e.okStep("Start menu → MuseME → Setup / Tray / Uninstall")
	}

	// 11. Start
	if err := e.beginStep(10, installSteps[10]); err != nil {
		return nil, err
	}
	for _, task := range []string{AgentTaskName, TrayTaskName} {
		out, err := runHidden("schtasks.exe", "/run", "/tn", task)
		if err != nil {
			e.logf("  schtasks /run %s: %v (%s)", task, err, out)
		}
	}
	e.okStep("agent and tray started")

	// 12. Health
	if err := e.beginStep(11, installSteps[11]); err != nil {
		return nil, err
	}
	ver, err := e.healthCheck(tailnetIP, fingerprint, 45*time.Second)
	if err != nil {
		return nil, e.failStep(installSteps[11], fmt.Errorf(
			"agent did not answer https://%s/healthz with the expected certificate: %w. "+
				"Check that Tailscale is connected and the MuseME task is running (Task Scheduler)", res.Addr, err))
	}
	res.AgentVer = ver
	if cmp, cerr := CompareVersions(ver, Version); cerr == nil && cmp != 0 {
		e.warnStep(fmt.Sprintf("agent reports version %s, setup is %s — continuing", ver, Version))
		res.Warnings = append(res.Warnings, "agent version "+ver+" differs from setup "+Version)
	} else {
		e.okStep("agent healthy, version " + ver)
	}
	e.logf("=== install complete: addr=%s fingerprint=%s paired=%v ===", res.Addr, fingerprint, paired)
	return res, nil
}

func (e *engine) stopTasksAndProcesses() {
	for _, task := range []string{AgentTaskName, TrayTaskName} {
		out, err := runHidden("schtasks.exe", "/end", "/tn", task)
		e.logf("  schtasks /end %s: err=%v %s", task, err, out)
	}
	n := killProcessesByPath(e.paths.AgentExe, e.paths.TrayExe)
	if n > 0 {
		e.logf("  terminated %d running agent/tray process(es)", n)
		time.Sleep(500 * time.Millisecond)
	}
}

func (e *engine) grantLogonRights(agentSID string) error {
	exportPath := filepath.Join(e.paths.AgentDir, ".secedit-export.inf")
	importPath := filepath.Join(e.paths.AgentDir, ".secedit-import.inf")
	dbPath := filepath.Join(e.paths.AgentDir, ".secedit.sdb")
	defer os.Remove(exportPath)
	defer os.Remove(importPath)
	defer os.Remove(dbPath)
	out, err := runHidden("secedit.exe", "/export", "/cfg", exportPath, "/areas", "USER_RIGHTS", "/quiet")
	if err != nil {
		return fmt.Errorf("secedit export: %v (%s)", err, out)
	}
	data, err := os.ReadFile(exportPath)
	if err != nil {
		return err
	}
	// secedit exports UTF-16LE on some Windows versions; normalize.
	text := decodeMaybeUTF16(data)
	edited := EditSeceditRights(text, agentSID,
		"SeBatchLogonRight", "SeDenyInteractiveLogonRight", "SeDenyRemoteInteractiveLogonRight")
	// secedit expects the INF in UTF-16LE (as exported); write it back
	// in that encoding with BOM.
	u := utf16.Encode([]rune(edited))
	buf := make([]byte, 2+len(u)*2)
	buf[0], buf[1] = 0xFF, 0xFE
	for i, c := range u {
		buf[2+i*2] = byte(c)
		buf[3+i*2] = byte(c >> 8)
	}
	if err := os.WriteFile(importPath, buf, 0o600); err != nil {
		return err
	}
	out, err = runHidden("secedit.exe", "/configure", "/db", dbPath, "/cfg", importPath,
		"/areas", "USER_RIGHTS", "/quiet")
	if err != nil {
		return fmt.Errorf("secedit configure (logon rights): %v (%s)", err, out)
	}
	e.logf("  logon rights set for %s (batch allow, interactive/remote deny)", agentSID)
	return nil
}

func decodeMaybeUTF16(data []byte) string {
	if len(data) >= 2 && data[0] == 0xFF && data[1] == 0xFE {
		u := make([]uint16, 0, len(data)/2)
		for i := 2; i+1 < len(data); i += 2 {
			u = append(u, uint16(data[i])|uint16(data[i+1])<<8)
		}
		return string(utf16.Decode(u))
	}
	return string(data)
}

func (e *engine) applyPermissions(agentSID string) error {
	p := e.paths
	// Agent dir: SYSTEM/Admins full, museme modify (config/audit),
	// installing user read/execute (can read setup.log/audit, cannot
	// tamper with the agent binary or config).
	if err := applySDDL(p.AgentDir, DirSDDL(
		[2]string{SDDLFull, SIDSystem},
		[2]string{SDDLFull, SIDAdmins},
		[2]string{SDDLModify, agentSID},
		[2]string{SDDLReadExec, p.InstallSID},
	)); err != nil {
		return fmt.Errorf("agent dir ACL: %w", err)
	}
	// Tray dir: NO museme access at all (tray key + setup copy).
	if err := applySDDL(p.TrayDir, DirSDDL(
		[2]string{SDDLFull, SIDSystem},
		[2]string{SDDLFull, SIDAdmins},
		[2]string{SDDLFull, p.InstallSID},
	)); err != nil {
		return fmt.Errorf("tray dir ACL: %w", err)
	}
	// Workspace: merge grants (never strip the user's own ACEs).
	if err := icaclsGrant(p.Workspace, p.InstallSID, "(OI)(CI)F"); err != nil {
		return err
	}
	if err := icaclsGrant(p.Workspace, agentSID, "(OI)(CI)M"); err != nil {
		return err
	}
	// Traverse-only (X, no list/read) on parents so museme can
	// reach a workspace inside the installing user's profile, whose
	// default ACL otherwise blocks other accounts entirely.
	for _, parent := range WinPathParents(p.Workspace) {
		if err := icaclsGrant(parent, agentSID, "(X)"); err != nil {
			e.logf("  traverse grant on %s failed: %v", parent, err)
			return fmt.Errorf("traverse permission on %s (needed for the agent to reach the shared folder): %w", parent, err)
		}
		e.logf("  traverse-only grant for museme on %s", parent)
	}
	return nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		// Rename over a locked/existing file can fail on Windows when
		// the target exists in some cases; fall back to direct write.
		return os.WriteFile(path, data, perm)
	}
	return nil
}

func (e *engine) extractPrograms() error {
	agent, tray, err := Payload()
	if err != nil {
		return err
	}
	if err := writeFileAtomic(e.paths.AgentExe, agent, 0o755); err != nil {
		return fmt.Errorf("install agent: %w", err)
	}
	if err := writeFileAtomic(e.paths.TrayExe, tray, 0o755); err != nil {
		return fmt.Errorf("install tray: %w", err)
	}
	// Copy of setup for repair/uninstall shortcuts.
	self, err := os.Executable()
	if err == nil && !strings.EqualFold(filepath.Clean(self), filepath.Clean(e.paths.SetupCopy)) {
		if data, err := os.ReadFile(self); err == nil {
			if err := writeFileAtomic(e.paths.SetupCopy, data, 0o755); err != nil {
				e.logf("  setup copy failed (non-fatal): %v", err)
			}
		}
	}
	e.logf("  agent %d bytes, tray %d bytes", len(agent), len(tray))
	return nil
}

// writeKeysAndConfig preserves cert + tray key + pairing on upgrade.
func (e *engine) writeKeysAndConfig(tailnetIP, agentSID string) (fingerprint string, paired bool, err error) {
	p := e.paths
	certPath := filepath.Join(p.AgentDir, "cert.pem")
	keyPath := filepath.Join(p.AgentDir, "key.pem")

	if certData, cerr := os.ReadFile(certPath); cerr == nil {
		if _, kerr := os.Stat(keyPath); kerr == nil {
			if fp, ferr := CertFingerprint(certData); ferr == nil {
				fingerprint = fp
				e.logf("  existing TLS certificate kept (fingerprint %s)", fp)
			}
		}
	}
	if fingerprint == "" {
		certPEM, keyPEM, fp, gerr := GenerateCert(net.ParseIP(tailnetIP))
		if gerr != nil {
			return "", false, fmt.Errorf("generate TLS certificate: %w", gerr)
		}
		if err := writeFileAtomic(certPath, certPEM, 0o644); err != nil {
			return "", false, err
		}
		if err := writeFileAtomic(keyPath, keyPEM, 0o600); err != nil {
			return "", false, err
		}
		fingerprint = fp
		e.logf("  new TLS certificate generated (fingerprint %s)", fp)
	}
	// key.pem tighter than the folder: installing user's read/execute
	// on the agent dir must not expose the TLS private key.
	if err := applySDDL(keyPath, FileSDDL(
		[2]string{SDDLFull, SIDSystem},
		[2]string{SDDLFull, SIDAdmins},
		[2]string{SDDLReadExec, agentSID},
	)); err != nil {
		return "", false, fmt.Errorf("key.pem ACL: %w", err)
	}

	// Tray key: preserve identity on upgrade.
	trayKeyPath := filepath.Join(p.TrayDir, "tray.key")
	var trayPublic string
	if seedData, rerr := os.ReadFile(trayKeyPath); rerr == nil {
		if pub, perr := TrayPublicFromSeed(string(seedData)); perr == nil {
			trayPublic = pub
			e.logf("  existing tray key kept")
		}
	}
	if trayPublic == "" {
		seed, pub, gerr := GenerateTrayKey()
		if gerr != nil {
			return "", false, gerr
		}
		if err := writeFileAtomic(trayKeyPath, []byte(seed+"\n"), 0o600); err != nil {
			return "", false, err
		}
		trayPublic = pub
		e.logf("  new tray key generated")
	}
	if err := applySDDL(trayKeyPath, FileSDDL(
		[2]string{SDDLFull, SIDSystem},
		[2]string{SDDLFull, SIDAdmins},
		[2]string{SDDLFull, p.InstallSID},
	)); err != nil {
		return "", false, fmt.Errorf("tray.key ACL: %w", err)
	}

	// Agent config (merge with existing to keep pairing/choices).
	var existingAgent *AgentConfig
	if data, rerr := os.ReadFile(filepath.Join(p.AgentDir, "config.json")); rerr == nil {
		var cfg AgentConfig
		if json.Unmarshal(data, &cfg) == nil {
			existingAgent = &cfg
			paired = cfg.ClientPublicKey != ""
		}
	}
	agentCfg := MergeAgentConfig(existingAgent, p.Workspace, p.AgentDir, p.TrayDir, trayPublic)
	data, err := MarshalConfigJSON(agentCfg)
	if err != nil {
		return "", false, err
	}
	if err := writeFileAtomic(filepath.Join(p.AgentDir, "config.json"), data, 0o600); err != nil {
		return "", false, err
	}

	// Tray config (merge toggles).
	var existingTray *TrayConfig
	if data, rerr := os.ReadFile(filepath.Join(p.TrayDir, "tray.json")); rerr == nil {
		var cfg TrayConfig
		if json.Unmarshal(data, &cfg) == nil {
			existingTray = &cfg
		}
	}
	trayCfg := MergeTrayConfig(existingTray, tailnetIP, fingerprint)
	data, err = MarshalConfigJSON(trayCfg)
	if err != nil {
		return "", false, err
	}
	if err := writeFileAtomic(filepath.Join(p.TrayDir, "tray.json"), data, 0o600); err != nil {
		return "", false, err
	}
	e.logf("  config.json + tray.json written (addr %s, paired=%v)", trayCfg.Addr, paired)
	return fingerprint, paired, nil
}

func (e *engine) firewallRule() error {
	out, err := runHidden("netsh.exe", FirewallDeleteArgs()...)
	e.logf("  netsh delete rule: err=%v %s", err, out)
	out, err = runHidden("netsh.exe", FirewallAddArgs(e.paths.AgentExe)...)
	if err != nil {
		return fmt.Errorf("netsh add firewall rule: %v (%s)", err, out)
	}
	e.logf("  firewall rule %q added: %s", FirewallRule, out)
	return nil
}

// registerTasks: COM Schedule.Service primary (password in memory
// only), schtasks XML fallback. Then the GRGX grant that lets the
// tray restart the agent task (watchdog).
// registerTasks returns a fatal error, plus a non-fatal warning when
// only the watchdog GRGX grant failed. Grant failure must not abort
// the install (v0.5.2 precedent: warn + continue): agent, tray,
// pairing and approvals all work without it; only tray watchdog
// auto-restart of the agent task is degraded, and re-running Setup
// (repair) retries the grant.
func (e *engine) registerTasks(password string) (string, error) {
	p := e.paths
	agentDef := AgentTaskDef(p.AgentExe, p.AgentDir, p.Computer)
	trayDef := TrayTaskDef(p.TrayExe, p.TrayDir, p.InstallSID)

	comErr := e.registerTasksCOM(agentDef, trayDef, password)
	if comErr != nil {
		e.logf("  COM task registration failed (%v); falling back to schtasks XML", comErr)
		if err := e.registerTaskSchtasks(agentDef, password); err != nil {
			return "", fmt.Errorf("register %s task: COM: %v; schtasks: %w", AgentTaskName, comErr, err)
		}
		if err := e.registerTaskSchtasks(trayDef, ""); err != nil {
			return "", fmt.Errorf("register %s task: %w", TrayTaskName, err)
		}
	} else {
		e.logf("  tasks registered via Schedule.Service COM")
	}

	// GRGX grant for installing user on the agent task.
	if err := e.grantTaskRun(p.InstallSID); err != nil {
		e.logf("  WARNING: GRGX grant failed: %v", err)
		return fmt.Sprintf("watchdog restart permission could not be granted on the %s task (%v). "+
			"Everything else works; if the agent ever stops, start the %s task manually or re-run Setup to repair.",
			AgentTaskName, err, AgentTaskName), nil
	}
	e.logf("  GRGX granted to installing user on %s task", AgentTaskName)
	return "", nil
}

func (e *engine) registerTasksCOM(agentDef, trayDef TaskDef, password string) error {
	if err := comInit(); err != nil {
		return err
	}
	defer comUninit()
	svc, err := createTaskService()
	if err != nil {
		return err
	}
	defer svc.release()
	v, err := svc.call("Connect", varEmpty(), varEmpty(), varEmpty(), varEmpty())
	if err != nil {
		return err
	}
	v.clear()
	folder, err := svc.call("GetFolder", varBSTR(`\`))
	if err != nil {
		return err
	}
	if folder.vt != vtDispatch {
		folder.clear()
		return fmt.Errorf("GetFolder returned no object")
	}
	root := &dispatch{ptr: ptrFromUintptr(folder.data)}
	defer root.release()

	for _, item := range []struct {
		def      TaskDef
		password string
	}{
		{agentDef, password},
		{trayDef, ""},
	} {
		if err := registerOneTaskCOM(svc, root, item.def, item.password); err != nil {
			return err
		}
	}
	return nil
}

func registerOneTaskCOM(svc, root *dispatch, def TaskDef, password string) error {
	tv, err := svc.call("NewTask", varI4(0))
	if err != nil {
		return err
	}
	if tv.vt != vtDispatch {
		tv.clear()
		return fmt.Errorf("NewTask returned no object")
	}
	task := &dispatch{ptr: ptrFromUintptr(tv.data)}
	defer task.release()

	reg, err := task.getDispatch("RegistrationInfo")
	if err != nil {
		return err
	}
	_ = reg.put("Description", varBSTR(def.Description))
	_ = reg.put("Author", varBSTR("MuseME"))
	reg.release()

	settings, err := task.getDispatch("Settings")
	if err != nil {
		return err
	}
	_ = settings.put("Enabled", varBool(true))
	_ = settings.put("AllowDemandStart", varBool(true))
	_ = settings.put("StartWhenAvailable", varBool(true))
	_ = settings.put("DisallowStartIfOnBatteries", varBool(false))
	_ = settings.put("StopIfGoingOnBatteries", varBool(false))
	_ = settings.put("MultipleInstances", varI4(2)) // IgnoreNew
	_ = settings.put("ExecutionTimeLimit", varBSTR("PT0S"))
	_ = settings.put("RestartCount", varI4(3))
	_ = settings.put("RestartInterval", varBSTR("PT1M"))
	settings.release()

	principal, err := task.getDispatch("Principal")
	if err != nil {
		return err
	}
	if err := principal.put("UserId", varBSTR(def.UserID)); err != nil {
		principal.release()
		return err
	}
	_ = principal.put("LogonType", varI4(int32(def.LogonType)))
	_ = principal.put("RunLevel", varI4(0)) // LeastPrivilege
	principal.release()

	triggers, err := task.getDispatch("Triggers")
	if err != nil {
		return err
	}
	triggerType := int32(TaskTriggerBoot)
	if def.Trigger == "logon" {
		triggerType = TaskTriggerLogon
	}
	trigV, err := triggers.call("Create", varI4(triggerType))
	triggers.release()
	if err != nil {
		return err
	}
	if trigV.vt != vtDispatch {
		trigV.clear()
		return fmt.Errorf("Triggers.Create returned no object")
	}
	trigger := &dispatch{ptr: ptrFromUintptr(trigV.data)}
	_ = trigger.put("Enabled", varBool(true))
	_ = trigger.put("Delay", varBSTR(def.Delay))
	if def.TriggerUser != "" {
		_ = trigger.put("UserId", varBSTR(def.TriggerUser))
	}
	trigger.release()

	actions, err := task.getDispatch("Actions")
	if err != nil {
		return err
	}
	actV, err := actions.call("Create", varI4(TaskActionExec))
	actions.release()
	if err != nil {
		return err
	}
	if actV.vt != vtDispatch {
		actV.clear()
		return fmt.Errorf("Actions.Create returned no object")
	}
	action := &dispatch{ptr: ptrFromUintptr(actV.data)}
	if err := action.put("Path", varBSTR(def.Exe)); err != nil {
		action.release()
		return err
	}
	_ = action.put("Arguments", varBSTR(def.Args))
	_ = action.put("WorkingDirectory", varBSTR(def.WorkingDir))
	action.release()

	pw := varEmpty()
	if password != "" {
		pw = varBSTR(password)
	}
	rv, err := root.call("RegisterTaskDefinition",
		varBSTR(def.Name), varDispatch(task), varI4(TaskCreateOrUpdate),
		varBSTR(def.UserID), pw, varI4(int32(def.LogonType)), varBSTR(""))
	if err != nil {
		return fmt.Errorf("RegisterTaskDefinition(%s): %w", def.Name, err)
	}
	rv.clear()
	return nil
}

// registerTaskSchtasks is the fallback: XML in the tray dir (closed to
// museme), deleted + overwritten afterwards. The agent password is
// passed with /rp (briefly visible in the schtasks command line to
// administrators) — one reason COM is primary.
func (e *engine) registerTaskSchtasks(def TaskDef, password string) error {
	xmlPath := filepath.Join(e.paths.TrayDir, ".task-"+def.Name+".xml")
	xmlText := TaskXML(def)
	u := utf16.Encode([]rune(xmlText))
	buf := make([]byte, 2+len(u)*2)
	buf[0], buf[1] = 0xFF, 0xFE
	for i, c := range u {
		buf[2+i*2] = byte(c)
		buf[3+i*2] = byte(c >> 8)
	}
	if err := os.WriteFile(xmlPath, buf, 0o600); err != nil {
		return err
	}
	defer func() {
		_ = os.WriteFile(xmlPath, make([]byte, len(buf)), 0o600)
		os.Remove(xmlPath)
	}()
	args := []string{"/create", "/tn", def.Name, "/xml", xmlPath, "/f"}
	if password != "" {
		args = append(args, "/ru", def.UserID, "/rp", password)
	}
	out, err := runHidden("schtasks.exe", args...)
	if err != nil {
		return fmt.Errorf("schtasks create %s: %v (%s)", def.Name, err, out)
	}
	e.logf("  task %s registered via schtasks XML", def.Name)
	return nil
}

// grantTaskRun adds (A;;GRGX;;;<installSID>) to the MuseME task
// DACL. COM primary, PowerShell COM fallback (the v0.5.2-proven route).
func (e *engine) grantTaskRun(installSID string) error {
	if err := e.grantTaskRunCOM(installSID); err != nil {
		e.logf("  COM task grant failed (%v); trying PowerShell", err)
		return e.grantTaskRunPowerShell(installSID)
	}
	return nil
}

func (e *engine) grantTaskRunCOM(installSID string) error {
	if err := comInit(); err != nil {
		return err
	}
	defer comUninit()
	svc, err := createTaskService()
	if err != nil {
		return err
	}
	defer svc.release()
	v, err := svc.call("Connect", varEmpty(), varEmpty(), varEmpty(), varEmpty())
	if err != nil {
		return err
	}
	v.clear()
	folderV, err := svc.call("GetFolder", varBSTR(`\`))
	if err != nil {
		return err
	}
	if folderV.vt != vtDispatch {
		folderV.clear()
		return fmt.Errorf("GetFolder returned no object")
	}
	root := &dispatch{ptr: ptrFromUintptr(folderV.data)}
	defer root.release()
	taskV, err := root.call("GetTask", varBSTR(AgentTaskName))
	if err != nil {
		return err
	}
	if taskV.vt != vtDispatch {
		taskV.clear()
		return fmt.Errorf("GetTask returned no object")
	}
	task := &dispatch{ptr: ptrFromUintptr(taskV.data)}
	defer task.release()
	sddlV, err := task.call("GetSecurityDescriptor", varI4(allSecurityInfoFlag))
	if err != nil {
		return err
	}
	sddl := sddlV.asString()
	sddlV.clear()
	newSDDL, added := AppendTaskGrantACE(sddl, TaskGrantRights, installSID)
	if !added {
		e.logf("  task grant already present")
		return nil
	}
	rv, err := task.call("SetSecurityDescriptor", varBSTR(newSDDL), varI4(setSecurityInfoFlag))
	if err != nil {
		return err
	}
	rv.clear()
	// Read back and verify the ACE really landed (never trust Set).
	backV, err := task.call("GetSecurityDescriptor", varI4(allSecurityInfoFlag))
	if err != nil {
		return fmt.Errorf("read back task security descriptor: %w", err)
	}
	back := backV.asString()
	backV.clear()
	if !TaskSDDLHasGrant(back, installSID) {
		return fmt.Errorf("task SDDL read-back does not contain the grant ACE for the installing user")
	}
	e.logf("  task SDDL after grant: %s", back)
	return nil
}

func (e *engine) grantTaskRunPowerShell(installSID string) error {
	// Same proven flags as COM: Get(0xF) full descriptor,
	// Set(fullSDDL, 0), then read back and verify. Progress/errors
	// are silenced/terminating so no CLIXML noise reaches the wizard.
	prelude := `$ProgressPreference='SilentlyContinue';$ErrorActionPreference='Stop';` +
		`$svc=New-Object -ComObject Schedule.Service;$svc.Connect();` +
		`$t=$svc.GetFolder('\').GetTask('` + AgentTaskName + `');`
	getScript := prelude + `$t.GetSecurityDescriptor(15)`
	out, err := runHidden("powershell.exe", "-NoProfile", "-NonInteractive",
		"-WindowStyle", "Hidden", "-EncodedCommand", PowerShellEncoded(getScript))
	if err != nil {
		e.logf("  PowerShell GetSecurityDescriptor raw output: %s", out)
		return fmt.Errorf("PowerShell GetSecurityDescriptor: %v (%s)", err, CleanPowerShellOutput(out))
	}
	sddl := strings.TrimSpace(out)
	newSDDL, added := AppendTaskGrantACE(sddl, TaskGrantRights, installSID)
	if !added {
		return nil
	}
	setScript := prelude +
		`$t.SetSecurityDescriptor('` + strings.ReplaceAll(newSDDL, "'", "''") + `',0);` +
		`$t.GetSecurityDescriptor(15)`
	out, err = runHidden("powershell.exe", "-NoProfile", "-NonInteractive",
		"-WindowStyle", "Hidden", "-EncodedCommand", PowerShellEncoded(setScript))
	if err != nil {
		e.logf("  PowerShell SetSecurityDescriptor raw output: %s", out)
		return fmt.Errorf("PowerShell SetSecurityDescriptor: %v (%s)", err, CleanPowerShellOutput(out))
	}
	if !TaskSDDLHasGrant(strings.TrimSpace(out), installSID) {
		return fmt.Errorf("task SDDL read-back does not contain the grant ACE for the installing user")
	}
	e.logf("  task SDDL after grant (PowerShell): %s", strings.TrimSpace(out))
	return nil
}

func (e *engine) shortcutDir() string {
	return filepath.Join(e.paths.InstallHome, "AppData", "Roaming", "Microsoft",
		"Windows", "Start Menu", "Programs", "MuseME")
}

func (e *engine) createShortcuts() error {
	if e.paths.InstallHome == "" {
		return fmt.Errorf("installing user's profile unknown")
	}
	dir := e.shortcutDir()
	q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	script := `$ws=New-Object -ComObject WScript.Shell;` +
		`New-Item -ItemType Directory -Force -Path ` + q(dir) + ` | Out-Null;` +
		`$s=$ws.CreateShortcut(` + q(filepath.Join(dir, "MuseME Setup.lnk")) + `);` +
		`$s.TargetPath=` + q(e.paths.SetupCopy) + `;$s.WorkingDirectory=` + q(e.paths.TrayDir) + `;` +
		`$s.Description='MuseME setup / repair';$s.IconLocation=` + q(e.paths.SetupCopy) + `+',0';$s.Save();` +
		`$u=$ws.CreateShortcut(` + q(filepath.Join(dir, "Uninstall MuseME.lnk")) + `);` +
		`$u.TargetPath=` + q(e.paths.SetupCopy) + `;$u.Arguments='-uninstall';` +
		`$u.WorkingDirectory=` + q(e.paths.TrayDir) + `;` +
		`$u.Description='Uninstall MuseME';$u.IconLocation=` + q(e.paths.SetupCopy) + `+',0';$u.Save();` +
		`$t=$ws.CreateShortcut(` + q(filepath.Join(dir, "MuseME Tray.lnk")) + `);` +
		`$t.TargetPath=` + q(e.paths.TrayExe) + `;$t.WorkingDirectory=` + q(e.paths.TrayDir) + `;` +
		`$t.Description='Start the MuseME tray icon';$t.IconLocation=` + q(e.paths.TrayExe) + `+',0';$t.Save()`
	out, err := runHidden("powershell.exe", "-NoProfile", "-NonInteractive",
		"-WindowStyle", "Hidden", "-EncodedCommand", PowerShellEncoded(script))
	if err != nil {
		return fmt.Errorf("%v (%s)", err, out)
	}
	return nil
}

// healthCheck polls /healthz with fingerprint pinning until timeout.
func (e *engine) healthCheck(tailnetIP, fingerprint string, timeout time.Duration) (string, error) {
	addr := net.JoinHostPort(tailnetIP, fmt.Sprint(AgentPort))
	transport := &http.Transport{
		Proxy: nil, // direct: same machine, tailnet address
		DialTLS: func(network, _ string) (net.Conn, error) {
			raw, err := net.DialTimeout("tcp", addr, 4*time.Second)
			if err != nil {
				return nil, err
			}
			tlsConn := tls.Client(raw, &tls.Config{
				ServerName:         tailnetIP,
				InsecureSkipVerify: true, // pinned fingerprint below
				MinVersion:         tls.VersionTLS12,
				VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
					if len(rawCerts) == 0 {
						return fmt.Errorf("no certificate")
					}
					sum := sha256.Sum256(rawCerts[0])
					if hex.EncodeToString(sum[:]) != strings.ToLower(fingerprint) {
						return fmt.Errorf("certificate fingerprint mismatch")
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
	client := &http.Client{Timeout: 6 * time.Second, Transport: transport}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		if e.cancel.Load() {
			return "", errCancelled
		}
		resp, err := client.Get("https://" + addr + "/healthz")
		if err == nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				if h, herr := ParseHealth(body); herr == nil {
					return h.Version, nil
				} else {
					lastErr = herr
				}
			} else {
				lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			}
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			return "", lastErr
		}
		time.Sleep(2 * time.Second)
	}
}

// --- uninstall -----------------------------------------------------------------

var uninstallSteps = []string{
	"Stop MuseME",
	"Remove scheduled tasks",
	"Remove firewall rule",
	"Back up logs to the shared folder",
	"Remove program folders",
	"Remove shortcuts and folder grants",
	"Remove service account",
}

type UninstallResult struct {
	Workspace    string
	BackupDir    string
	RebootNeeded bool
	UserRemoved  bool
	Warnings     []string
}

func (e *engine) uninstall() (*UninstallResult, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	p := e.paths
	res := &UninstallResult{}
	// Workspace from existing config if present (setup may be run by a
	// different admin than the installer).
	if data, err := os.ReadFile(filepath.Join(p.AgentDir, "config.json")); err == nil {
		var cfg AgentConfig
		if json.Unmarshal(data, &cfg) == nil && len(cfg.Roots) > 0 {
			p.Workspace = NormalizeWinPath(cfg.Roots[0])
			e.paths.Workspace = p.Workspace
		}
	}
	res.Workspace = p.Workspace
	e.openLog()
	e.logf("=== MuseME Setup %s uninstall (keepData=%v removeUser=%v) ===",
		Version, e.opts.KeepData, e.opts.RemoveUser)
	defer e.closeLog()

	if !isElevated() {
		return nil, fmt.Errorf("not running as administrator")
	}

	agentSID, _ := lookupSID(AgentUserName) // may be "" if already gone

	if err := e.beginStep(0, uninstallSteps[0]); err != nil {
		return nil, err
	}
	e.stopTasksAndProcesses()
	e.okStep("stopped")

	if err := e.beginStep(1, uninstallSteps[1]); err != nil {
		return nil, err
	}
	for _, task := range []string{AgentTaskName, TrayTaskName} {
		out, err := runHidden("schtasks.exe", "/delete", "/tn", task, "/f")
		e.logf("  schtasks /delete %s: err=%v %s", task, err, out)
	}
	e.okStep("MuseME and MuseMETray tasks removed")

	if err := e.beginStep(2, uninstallSteps[2]); err != nil {
		return nil, err
	}
	out, err := runHidden("netsh.exe", FirewallDeleteArgs()...)
	e.logf("  netsh delete rule: err=%v %s", err, out)
	e.okStep("firewall rule removed")

	if err := e.beginStep(3, uninstallSteps[3]); err != nil {
		return nil, err
	}
	if e.opts.KeepData && p.Workspace != "" {
		backup := filepath.Join(p.Workspace, "MuseME-backup-"+time.Now().Format("20060102-150405"))
		if err := os.MkdirAll(backup, 0o755); err != nil {
			e.warnStep("could not create backup folder: " + err.Error())
			res.Warnings = append(res.Warnings, "log backup failed: "+err.Error())
		} else {
			res.BackupDir = backup
			for _, name := range []string{"audit.log", "setup.log"} {
				if data, err := os.ReadFile(filepath.Join(p.AgentDir, name)); err == nil {
					_ = os.WriteFile(filepath.Join(backup, name), data, 0o644)
				}
			}
			e.logf("  audit/setup logs copied to %s", backup)
			e.okStep("logs copied to " + backup)
		}
	} else {
		e.okStep("skipped (data removal chosen) — shared folder itself is never deleted")
	}

	if err := e.beginStep(4, uninstallSteps[4]); err != nil {
		return nil, err
	}
	e.closeLog() // release setup.log before deleting its folder
	for _, dir := range []string{p.AgentDir, p.TrayDir} {
		if reboot := removeDirBestEffort(dir); reboot {
			res.RebootNeeded = true
		}
	}
	if res.RebootNeeded {
		e.warnStep("some files were locked (running setup copy) and will be removed on reboot")
		res.Warnings = append(res.Warnings, "a reboot is needed to finish removing locked files")
	} else {
		e.okStep("agent and tray folders removed")
	}

	if err := e.beginStep(5, uninstallSteps[5]); err != nil {
		return nil, err
	}
	os.RemoveAll(e.shortcutDir())
	if agentSID != "" && p.Workspace != "" {
		icaclsRemove(p.Workspace, agentSID)
		for _, parent := range WinPathParents(p.Workspace) {
			icaclsRemove(parent, agentSID)
		}
	}
	e.okStep("shortcuts and museme folder grants removed; shared folder kept")

	if err := e.beginStep(6, uninstallSteps[6]); err != nil {
		return nil, err
	}
	if e.opts.RemoveUser {
		if err := deleteAgentUser(); err != nil {
			return nil, e.failStep(uninstallSteps[6], err)
		}
		res.UserRemoved = true
		e.okStep("museme account removed (its profile folder, if any, was left in place)")
	} else {
		e.okStep("museme account kept (choose 'remove account' to delete it)")
	}
	return res, nil
}

// removeDirBestEffort deletes a directory; locked files (the running
// setup copy) are scheduled for deletion on reboot. Returns true if a
// reboot is needed to finish.
func removeDirBestEffort(dir string) bool {
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return false
	}
	if err := os.RemoveAll(dir); err == nil {
		return false
	}
	reboot := false
	filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			if os.Remove(path) != nil {
				scheduleDeleteOnReboot(path)
				reboot = true
			}
		}
		return nil
	})
	if os.RemoveAll(dir) != nil {
		scheduleDeleteOnReboot(dir)
		reboot = true
	}
	return reboot
}
