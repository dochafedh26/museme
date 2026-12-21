# Changelog

All notable changes to MuseME are documented here.
Format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/);
versioning follows [Semantic Versioning](https://semver.org/).

## [1.0.0] — 2026-12-21

First public release. Windows install proven end-to-end on a clean
Windows 11 VM: assisted Tailscale onboarding, pairing, scoped files,
exec as non-admin `museme`, consent approve/deny, elevated exec with
UAC, screen control with glowing frame, watchdog recovery, revoke,
uninstall and reinstall. Brand icon embedded across Windows and
Android. Setup now warns on system-clock skew (signed requests allow
120 s) and update checks default to `dochafedh26/museme` (consent
required, SHA-256 verified, never silent). Android companion v0.2.4
ships as an alpha asset. Binaries are unsigned — verify SHA256SUMS;
SmartScreen may warn.

## [1.0.0-rc4] — unreleased

- **Brand icon**: original linked-node M mark (blue→cyan gradient on
  dark navy, `assets/icon/`) embedded in agent/tray/Setup exes —
  Explorer, Start search, taskbar and shortcuts now show the MuseME
  icon instead of the generic Windows one. Tray uses it at runtime
  (amber variant while screen control is active, replacing the stock
  warning icon); Setup wizard header and window icon too.
- Android v0.2.4 carries the same mark: adaptive icon
  (foreground/background/monochrome themed layer), legacy mipmaps for
  all densities, round icon, updated notification silhouette.

## [1.0.0-rc3] — unreleased

- Fix Setup failing on clean Windows 11 at the scheduled-tasks step:
  the watchdog GRGX grant used DACL-only security-descriptor flags
  (Get(4)/Set(...,4)), which Task Scheduler rejects with
  ArgumentException. Now uses the proven full-descriptor route
  (Get(0xF)/Set(full,0)) with read-back verification, in both the COM
  and PowerShell paths.
- A grant failure no longer aborts the install: Setup completes with
  a warning (only tray watchdog auto-restart is degraded; re-running
  Setup retries the grant).
- PowerShell error output in the wizard is human-readable (CLIXML
  progress/error serialization stripped).

## [1.0.0-rc2] — unreleased

### Fixed

- **Stuck consent popup**: popups now run on one dedicated UI thread
  with a strict FIFO queue (never stacked), heartbeat watchdog that
  force-denies + balloons + logs (`popup.log`) if the message loop
  stalls >5s, no `PostQuitMessage` queue poisoning, foreground-focus
  attach so Esc always works, and throttled rendering so input and
  the countdown cannot starve.

### Changed

- **Renamed MuseAgent → MuseME** (ME capitalized; Muse + ME, your
  Muse personally connected to your machine) before first public
  release — version stays 1.0.0-rc2. Binaries, Windows account
  (`museme`), `C:\ProgramData\MuseME{,Tray}` dirs, scheduled tasks,
  firewall rule, Start-menu shortcuts, client config paths, and
  `X-MuseME-*` headers all carry the new name. Entries below this one
  in rc1/rc2 history were written under the pre-rename working title.
  See `docs/NAMING.md` for the decision record.

### Added

- **Assisted Tailscale onboarding in Setup**: when Tailscale is missing or
  signed out, the Checks page offers "Install Tailscale for me" — downloads
  the official installer from pkgs.tailscale.com, verifies its Authenticode
  signature publisher is Tailscale before running it (fails loudly
  otherwise), opens sign-in, and polls up to 5 minutes for a tailnet
  address, then continues the wizard automatically. "I already installed
  it - recheck" covers the manual path. Credentials are never handled.
- **Opt-in auto-update checks** in the tray: daily check against GitHub
  Releases once `update_repo` is configured in `tray.json` (empty by
  default = disabled, zero network), balloon + menu notification, install
  only after a consent card showing version and SHA-256, download verified
  against the release `SHA256SUMS`, anti-rollback (never installs a version
  <= current), prerelease channel rules. Never silent.
- **Tray address refresh**: tailnet IP changes are detected within 30 s,
  `tray.json` is updated, a balloon announces old -> new, and pairing codes
  always carry the current address.
- **Signing readiness**: `scripts/sign-release.ps1`, `docs/SIGNING.md`
  (Azure Trusted Signing / OV / EV options), CI signing step gated on
  secrets. Binaries remain unsigned until a certificate exists.
- **Docs**: `docs/NAMING.md` (final-name criteria), screenshot shot list in
  `docs/screenshots/README.md` (real captures pending clean-VM test).

### Fixed

- Setup upgrade now preserves the tray's update-check settings instead of
  silently resetting them.

## [1.0.0-rc1] — unreleased

First public release candidate. MuseME grew out of a private tool used
daily to let Muse build, install, and test software on a real Windows
laptop; this release packages it for anyone with Muse + Tailscale.

### Added

- **Setup wizard** (`MuseME-Setup.exe`): checks Tailscale, folder picker
  for the shared workspace (default `%USERPROFILE%\MuseMEWorkspace`),
  creates the non-admin `museme` user, locked-down agent/tray
  directories, tailnet-only firewall rule, and scheduled tasks; finishes
  with pairing instructions. Idempotent — re-running repairs the install.
- **Pairing**: tray "Pair a Muse" issues a 10-minute single-use code
  (address + TLS fingerprint + token); `museme-client pair <code>`
  generates an Ed25519 keypair and completes pairing after the user approves
  a popup showing the key fingerprint. Revoke from the tray menu.
- **Client config**: pairing result saved to `~/.config/museme/client.json`
  (private key alongside, `0600`); `museme.sh` / `museme.ps1` wrappers locate
  the client binary and pass arguments through.
- **Scoped file access**: list/read/write confined to the shared root(s);
  agent/tray directories protected even inside a root; read-only mode and
  global pause from the tray.
- **Exec**: commands run as the non-admin `museme` user with cwd/timeout
  and captured output; sensitive commands require consent-popup approval.
- **Session launch**: `.exe`/`.msi` started in the user's desktop session,
  popup on every launch, optional elevation via real UAC.
- **Elevated exec**: single administrator command with captured output,
  gated by consent popup (with a required reason) plus UAC.
- **Screen control**: master tray toggle (off by default), per-session
  approval, red frame + pill + Stop overlay excluded from screenshots,
  human-like cursor motion, automatic pause on physical input,
  screenshot/input/input-seq client commands with action labels.
- **Consent card**: dark modern popup, 800 ms approve guard, `Esc` to deny,
  countdown with deny-on-timeout.
- **Security core**: tailnet-only TLS listener with client-side fingerprint
  pinning; every request Ed25519-signed (method/path/timestamp/nonce/body
  hash) with ±120 s freshness and nonce anti-replay; separate tray role/key.
- **Audit log**: hash-chained and tamper-evident; typed text, launch
  arguments, and elevated commands redacted to length/hash.
- **Watchdog**: tray detects a dead agent and restarts it with backoff.
- **Docs & Muse kit**: README, SECURITY, architecture and threat-model
  docs, and a ready-made Muse skill (`skill/SKILL.md`) covering pairing,
  command reference, and consent rules.
- **CI/release**: GitHub Actions for vet/test (Linux + Windows cross-build)
  and tag-driven releases with `SHA256SUMS`.

### Known limitations

- One paired Muse at a time; pairing replaces the previous key.
- Screen control covers the primary monitor; UAC secure desktop and the
  lock screen are never clickable.
- Release binaries are not yet code-signed — verify `SHA256SUMS`.
