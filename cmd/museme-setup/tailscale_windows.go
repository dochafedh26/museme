//go:build windows

package main

// Tailscale onboarding for the Setup wizard's Checks page: when
// Tailscale is missing or not signed in, "Install Tailscale for me"
// downloads the official installer, verifies its Authenticode
// signature, runs it, opens Tailscale sign-in, and polls for a
// tailnet IPv4 (up to tailscale.PollTimeout) so the wizard can
// continue automatically.
//
// Safety rules:
//   - The installer is downloaded at setup time from Tailscale's
//     official pkgs host (tailscale.InstallerURL); it is never
//     bundled with MuseME.
//   - The Authenticode signature must verify as Valid with a
//     publisher containing "Tailscale" before the file is run. If
//     the check fails or cannot run, the installer is NOT run and
//     the failure is shown loudly with manual-install guidance.
//   - Setup never handles Tailscale credentials: sign-in happens in
//     Tailscale's own GUI/browser flow; onboarding only waits for a
//     100.64.0.0/10 address to appear.
//   - Cancelling while the Tailscale installer window is open stops
//     onboarding but leaves the installer running (killing an
//     installer mid-install could leave Tailscale half-installed).
//   - Every step is logged to setup.log in the agent dir.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"museme/internal/tailscale"
)

// manualGuidance is appended to failure statuses. The URL is shown
// without the scheme so it stays short and typeable; the full URL is
// in setup.log and behind the "Get Tailscale" button.
const manualGuidance = "install it manually from tailscale.com/download/windows, " +
	"sign in until Tailscale shows Connected, then click 'I already installed it - recheck'."

const maxInstallerBytes = 512 << 20 // sanity cap; the real installer is tens of MB

// tsStatusFunc reports onboarding progress to the wizard. kind is
// info|ok|warn|error; progress is 0..1, or -1 for indeterminate.
type tsStatusFunc func(text, kind string, progress float64)

// tsLogger appends onboarding steps to setup.log in the agent dir,
// creating the dir first if onboarding runs before install. A dir
// created here gets a preliminary protected ACL (SYSTEM/Admins full,
// installing user read/execute); the install step later re-asserts
// the full ACL including the museme account. An existing dir's
// ACL is never touched.
type tsLogger struct {
	paths      Paths
	mu         sync.Mutex
	dirReady   bool
	aclPending bool
	err        error // result of the most recent write attempt
}

func (l *tsLogger) logPath() string { return filepath.Join(l.paths.AgentDir, "setup.log") }

func (l *tsLogger) logf(format string, args ...any) {
	line := time.Now().Format("2006-01-02 15:04:05") + " " + fmt.Sprintf(format, args...)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.err = l.writeLocked(line)
}

func (l *tsLogger) writeLocked(line string) error {
	if !l.dirReady {
		if _, err := os.Stat(l.paths.AgentDir); err != nil {
			l.aclPending = true
			if err := os.MkdirAll(l.paths.AgentDir, 0o755); err != nil {
				return fmt.Errorf("create %s: %w", l.paths.AgentDir, err)
			}
		}
		l.dirReady = true
	}
	if l.aclPending {
		aces := [][2]string{{SDDLFull, SIDSystem}, {SDDLFull, SIDAdmins}}
		if ValidSID(l.paths.InstallSID) {
			aces = append(aces, [2]string{SDDLReadExec, l.paths.InstallSID})
		}
		if err := applySDDL(l.paths.AgentDir, DirSDDL(aces...)); err != nil {
			return fmt.Errorf("preliminary ACL on %s: %w", l.paths.AgentDir, err)
		}
		l.aclPending = false
	}
	f, err := os.OpenFile(l.logPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintln(f, line)
	return err
}

func (l *tsLogger) lastErr() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

// tsOnboarding carries one onboarding run's state.
type tsOnboarding struct {
	paths  Paths
	log    *tsLogger
	status tsStatusFunc

	mu         sync.Mutex
	lastText   string
	lastKind   string
	lastProg   float64
	guiTried   bool
	guiFailed  bool
	guiExePath string
	rebootHint bool // installer asked for a reboot (exit 3010/1641)
}

func (o *tsOnboarding) setStatus(text, kind string, progress float64) {
	o.mu.Lock()
	o.lastText, o.lastKind, o.lastProg = text, kind, progress
	o.mu.Unlock()
	if o.status != nil {
		o.status(text, kind, progress)
	}
}

// runTailscaleOnboarding executes the full flow and returns the
// tailnet IPv4 on success. Terminal statuses (success and every
// failure mode) are reported through status; the returned error is
// for the caller's bookkeeping and mirrors the shown status.
// forceInstall re-downloads/reinstalls even when Tailscale is
// already present (used when a previous attempt timed out waiting
// for sign-in, which can mean a broken existing install).
func runTailscaleOnboarding(ctx context.Context, paths Paths, log *tsLogger, status tsStatusFunc, forceInstall bool) (string, error) {
	o := &tsOnboarding{paths: paths, log: log, status: status, lastProg: -1}
	defer func() {
		// Logging must never silently fail: if setup.log could not
		// be written, say so on the final status.
		if err := log.lastErr(); err != nil {
			o.mu.Lock()
			text, kind, prog := o.lastText, o.lastKind, o.lastProg
			o.mu.Unlock()
			if text != "" {
				o.setStatus(text+" (Note: setup.log could not be written: "+shortErr(err, 80)+")", kind, prog)
			}
		}
	}()

	log.logf("=== Tailscale onboarding started (MuseME Setup %s, forceInstall=%v) ===", Version, forceInstall)
	if exe := tailscaleExe(); exe != "" && !forceInstall {
		// Installed but not signed in/running: reinstalling would
		// not help, so go straight to sign-in + poll.
		log.logf("Tailscale already installed at %s; skipping download/install, opening sign-in", exe)
		o.setStatus("Tailscale is already installed — opening sign-in instead of reinstalling…", "info", -1)
	} else {
		if err := o.downloadVerifyInstall(ctx); err != nil {
			return "", err
		}
	}
	return o.waitForSignIn(ctx)
}

// downloadVerifyInstall downloads the official installer, verifies
// its signature, and runs it. Every failure sets a loud status with
// manual guidance and returns an error; an unverified file is never
// executed.
func (o *tsOnboarding) downloadVerifyInstall(ctx context.Context) error {
	dir, err := os.MkdirTemp("", "museme-tailscale-*")
	if err != nil {
		o.log.logf("Tailscale onboarding: create temp dir failed: %v", err)
		o.setStatus("Could not create a temporary folder ("+shortErr(err, 80)+"). Please "+manualGuidance, "error", -1)
		return err
	}
	// Best effort: if the installer is still running after a cancel,
	// Windows keeps the exe locked and the temp dir simply remains.
	defer os.RemoveAll(dir)
	dest := filepath.Join(dir, "tailscale-setup.exe")

	o.log.logf("downloading official Tailscale installer from %s (downloaded at setup time, not bundled)", tailscale.InstallerURL)
	o.setStatus("Downloading the Tailscale installer from pkgs.tailscale.com…", "info", -1)
	lastReport := time.Time{}
	written, finalURL, err := downloadInstaller(ctx, dest, func(written, total int64) {
		if time.Since(lastReport) < 300*time.Millisecond && (total <= 0 || written < total) {
			return
		}
		lastReport = time.Now()
		if total > 0 {
			o.setStatus(fmt.Sprintf("Downloading the Tailscale installer… %s of %s (%d%%)",
				formatMB(written), formatMB(total), written*100/total),
				"info", float64(written)/float64(total))
		} else {
			o.setStatus("Downloading the Tailscale installer… "+formatMB(written), "info", -1)
		}
	})
	if err != nil {
		if ctx.Err() != nil {
			o.log.logf("Tailscale onboarding cancelled during download")
			o.setStatus("Tailscale setup cancelled. Retry when ready, or "+manualGuidance, "warn", -1)
			return ctx.Err()
		}
		o.log.logf("Tailscale installer download failed: %v (manual page: %s)", err, tailscale.DownloadPageURL)
		o.setStatus("Download blocked or failed ("+shortErr(err, 80)+"). Please "+manualGuidance, "error", -1)
		return err
	}
	o.log.logf("downloaded %d bytes from %s to %s", written, finalURL, dest)

	o.setStatus("Verifying the installer's signature (publisher must be Tailscale)…", "info", -1)
	sig, err := verifyInstallerSignature(ctx, dest)
	if sig.Status != "" {
		o.log.logf("Authenticode check: status=%q publisher=%q subject=%q issuer=%q thumbprint=%s",
			sig.Status, sig.Publisher(), sig.Subject, sig.Issuer, sig.Thumbprint)
	}
	if err != nil {
		if ctx.Err() != nil {
			o.log.logf("Tailscale onboarding cancelled during signature check")
			o.setStatus("Tailscale setup cancelled. Retry when ready, or "+manualGuidance, "warn", -1)
			return ctx.Err()
		}
		o.log.logf("SIGNATURE CHECK FAILED, installer NOT run: %v", err)
		o.setStatus("⚠ Signature check failed — the downloaded installer was NOT run ("+
			shortErr(err, 90)+"). Please "+manualGuidance, "error", -1)
		return err
	}
	o.log.logf("signature verified: publisher %q", sig.Publisher())

	o.setStatus(fmt.Sprintf("Signature verified (publisher: %s). The Tailscale installer is running — "+
		"follow its prompts; Setup continues automatically afterwards.", sig.Publisher()), "info", -1)
	o.log.logf("running verified Tailscale installer %s", dest)
	exitCode, err := runInstaller(ctx, dest)
	if err == nil && (exitCode == 3010 || exitCode == 1641) {
		// ERROR_SUCCESS_REBOOT_REQUIRED / _INITIATED: install
		// succeeded; Tailscale may still come up without rebooting,
		// so poll as usual and hint at reboot only on timeout.
		o.rebootHint = true
		o.log.logf("Tailscale installer exited %d (success, reboot requested)", exitCode)
	}
	if err != nil {
		if errors.Is(err, errInstallerLeftRunning) {
			o.log.logf("onboarding cancelled while Tailscale installer running; installer left open")
			o.setStatus("Cancelled — the Tailscale installer was left open. Finish or close it, "+
				"sign in, then click 'I already installed it - recheck'.", "warn", -1)
			return ctx.Err()
		}
		o.log.logf("Tailscale installer failed: %v", err)
		o.setStatus("The Tailscale installer did not finish ("+shortErr(err, 80)+
			"; it may have been cancelled). Retry, or "+manualGuidance, "error", -1)
		return err
	}
	o.log.logf("Tailscale installer exited successfully")
	return nil
}

// waitForSignIn opens the Tailscale GUI (retrying from the poll
// checker in case the installer is still laying down files) and
// polls for a tailnet IPv4 for up to tailscale.PollTimeout.
func (o *tsOnboarding) waitForSignIn(ctx context.Context) (string, error) {
	o.maybeLaunchGUI()
	o.log.logf("polling for tailnet IPv4 (100.64.0.0/10) for up to %s", tailscale.PollTimeout)
	poller := tailscale.Poller{
		Check: func() (string, error) {
			o.maybeLaunchGUI()
			return tailscaleIP()
		},
		Interval: tailscale.PollInterval,
		Timeout:  tailscale.PollTimeout,
		OnProgress: func(pr tailscale.PollProgress) {
			if pr.State != tailscale.PollWaiting && pr.State != tailscale.PollChecking {
				return
			}
			action := "Sign in in the Tailscale window"
			o.mu.Lock()
			if o.guiFailed {
				action = "Open Tailscale from the Start menu and sign in"
			}
			o.mu.Unlock()
			o.setStatus(fmt.Sprintf("Waiting for Tailscale sign-in… %s elapsed (up to %s). %s — Setup never sees your password.",
				tailscale.FormatDuration(pr.Elapsed), tailscale.FormatDuration(tailscale.PollTimeout), action),
				"info", float64(pr.Elapsed)/float64(tailscale.PollTimeout))
		},
	}
	ip, err := poller.Wait(ctx)
	if err != nil {
		if ctx.Err() != nil {
			o.log.logf("Tailscale onboarding cancelled while waiting for sign-in")
			o.setStatus("Tailscale setup cancelled. Sign in to Tailscale, then click "+
				"'I already installed it - recheck' — or retry 'Install Tailscale for me'.", "warn", -1)
			return "", ctx.Err()
		}
		o.log.logf("Tailscale sign-in poll failed: %v", err)
		msg := "Still no tailnet address after " + tailscale.FormatDuration(tailscale.PollTimeout) +
			". Make sure Tailscale shows Connected, then click 'I already installed it - recheck' — " +
			"or retry 'Install Tailscale for me' (it will reinstall Tailscale)."
		if o.rebootHint {
			msg += " A reboot may be needed to finish the Tailscale install."
		}
		o.setStatus(msg, "warn", -1)
		return "", err
	}
	o.log.logf("Tailscale connected: tailnet IPv4 %s", ip)
	o.setStatus("✓ Tailscale connected — this PC's tailnet address is "+ip+". Continuing…", "ok", 1)
	return ip, nil
}

// tailscaleGUIExe locates tailscale-ipn.exe (the GUI/tray app whose
// launch surfaces the sign-in prompt).
func tailscaleGUIExe() string {
	var dirs []string
	for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
		if v := os.Getenv(env); v != "" {
			dirs = append(dirs, filepath.Join(v, "Tailscale"))
		}
	}
	if exe := tailscaleExe(); exe != "" {
		dirs = append(dirs, filepath.Dir(exe))
	}
	for _, d := range dirs {
		p := filepath.Join(d, "tailscale-ipn.exe")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// maybeLaunchGUI launches the Tailscale GUI once it exists. It is
// called before polling and from the poll checker, because right
// after the installer exits the GUI binary may not be on disk yet.
func (o *tsOnboarding) maybeLaunchGUI() {
	o.mu.Lock()
	if o.guiTried {
		o.mu.Unlock()
		return
	}
	gui := tailscaleGUIExe()
	if gui == "" {
		o.mu.Unlock()
		return // not installed yet; the poll checker retries
	}
	o.guiTried = true
	o.guiExePath = gui
	o.mu.Unlock()

	cmd := exec.Command(gui)
	if err := cmd.Start(); err != nil {
		o.mu.Lock()
		o.guiFailed = true
		o.mu.Unlock()
		o.log.logf("could not launch Tailscale GUI %s: %v (user can open Tailscale from the Start menu)", gui, err)
		return
	}
	_ = cmd.Process.Release()
	o.log.logf("launched Tailscale GUI for sign-in: %s", gui)
}

// downloadInstaller fetches tailscale.InstallerURL to dest (https
// only, including redirects), reporting progress. It returns the
// byte count and the final URL after redirects.
func downloadInstaller(ctx context.Context, dest string, progress func(written, total int64)) (int64, string, error) {
	client := &http.Client{
		// Generous overall bound so a stalled connection cannot hang
		// onboarding forever; the Cancel button aborts sooner.
		Timeout: 15 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			if req.URL.Scheme != "https" {
				return fmt.Errorf("refusing non-https redirect to %s", req.URL)
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tailscale.InstallerURL, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("User-Agent", "MuseME-Setup/"+Version)
	req.Header.Set("Accept", "application/octet-stream")
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("HTTP %s from %s", resp.Status, tailscale.InstallerURL)
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, "", err
	}
	w := &progressWriter{w: f, total: resp.ContentLength, report: progress}
	written, copyErr := io.Copy(w, io.LimitReader(resp.Body, maxInstallerBytes+1))
	closeErr := f.Close()
	if copyErr != nil {
		return written, "", copyErr
	}
	if closeErr != nil {
		return written, "", closeErr
	}
	if written > maxInstallerBytes {
		return written, "", fmt.Errorf("download exceeded %d MB sanity cap", maxInstallerBytes>>20)
	}
	if written < 1<<20 {
		return written, "", fmt.Errorf("download suspiciously small (%d bytes); not an installer", written)
	}
	if progress != nil {
		progress(written, resp.ContentLength)
	}
	return written, resp.Request.URL.String(), nil
}

type progressWriter struct {
	w       io.Writer
	total   int64
	written int64
	report  func(written, total int64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.written += int64(n)
	if p.report != nil {
		p.report(p.written, p.total)
	}
	return n, err
}

// verifyInstallerSignature runs PowerShell Get-AuthenticodeSignature
// on path and validates the result. The path is passed via the
// environment, never interpolated into the script. Any failure —
// PowerShell missing, script error, unparseable output, invalid
// status, wrong publisher — is an error: the file must not run.
func verifyInstallerSignature(ctx context.Context, path string) (tailscale.Signature, error) {
	var sig tailscale.Signature
	ps := powershellExe()
	if ps == "" {
		return sig, fmt.Errorf("PowerShell is unavailable, so the Authenticode signature cannot be checked")
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ps,
		"-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden",
		"-EncodedCommand", PowerShellEncoded(tailscale.AuthenticodeScript))
	cmd.Env = append(os.Environ(), tailscale.AuthenticodePathEnv+"="+path)
	cmd.SysProcAttr = hiddenAttr()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return sig, fmt.Errorf("signature check could not run: %v (%s)", err, shortErr(errors.New(string(out)), 160))
	}
	sig, err = tailscale.ParseAuthenticodeOutput(string(out))
	if err != nil {
		return sig, err
	}
	if err := sig.Validate(); err != nil {
		return sig, err
	}
	return sig, nil
}

func powershellExe() string {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	p := filepath.Join(root, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	if p, err := exec.LookPath("powershell.exe"); err == nil {
		return p
	}
	return ""
}

var errInstallerLeftRunning = errors.New("cancelled while the Tailscale installer was running; installer left open")

// runInstaller runs the verified installer GUI and waits for it,
// returning its exit code. Codes 0, 3010 (reboot required) and 1641
// (reboot initiated) are success. The child inherits Setup's
// elevated token, so Tailscale installs machine-wide as usual. On
// context cancel the installer is left running (see
// errInstallerLeftRunning) rather than killed.
func runInstaller(ctx context.Context, path string) (int, error) {
	cmd := exec.Command(path)
	if err := cmd.Start(); err != nil {
		return -1, fmt.Errorf("start installer: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				code := exitErr.ExitCode()
				if code == 3010 || code == 1641 {
					return code, nil
				}
				return code, fmt.Errorf("installer exited with code %d", code)
			}
			return -1, err
		}
		return 0, nil
	case <-ctx.Done():
		return -1, errInstallerLeftRunning
	}
}

func formatMB(n int64) string {
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

// shortErr truncates an error message for the status panel (the
// full text goes to setup.log).
func shortErr(err error, maxRunes int) string {
	s := strings.TrimSpace(err.Error())
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}
