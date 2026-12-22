# MuseME Setup

Redistributable installer/uninstaller for MuseME 1.0.0.
Stdlib-only Go, pure Win32 UI (dark wizard matching the tray consent
card). Built by `scripts/build-release.sh` / `.ps1`, which embed the
agent and tray into `MuseME-Setup-<version>.exe`.

## What install does

1. Checks: Windows 10/11, administrator, Tailscale installed +
   connected (`tailscale ip -4` in 100.64.0.0/10), embedded payload.
2. Stops any existing agent/tray (repair/upgrade in place).
3. Creates `C:\ProgramData\MuseME`, `C:\ProgramData\MuseMETray`,
   and the shared workspace (default `%USERPROFILE%\MuseMEWorkspace`).
4. Creates/repairs the non-admin local account `museme`
   (`NetUserAdd`, random 48-char password generated in memory, never
   shown/logged/on a command line in the primary path, never expires,
   cannot change password). Grants `SeBatchLogonRight`, denies
   interactive/remote-interactive logon (secedit, by SID). Ensures
   BUILTIN\Users membership and non-membership in BUILTIN\Administrators
   (resolved by SID — localized Windows safe).
5. ACLs (SID-based SDDL, protected DACLs):
   - Agent dir: SYSTEM/Admins full, `museme` modify, installing
     user read/execute. `key.pem` tighter (no installing-user read).
   - Tray dir: SYSTEM/Admins/installing user full, **no `museme`**
     (tray key and the copy of Setup live here; Setup runs elevated
     later, so the agent must not be able to replace it).
   - Workspace: installing user full, `museme` modify (merged via
     icacls, never strips existing ACEs); parent folders get
     traverse-only (`X`, no listing) for `museme` so it can reach a
     workspace inside the user profile.
6. Extracts agent/tray/setup-copy; generates or preserves TLS cert
   (EC P-256 `cert.pem`/`key.pem`, same format the agent produces),
   tray Ed25519 key (`tray.key` base64 seed), `config.json`
   (`listen: "tailnet:8765"`, mode dev, roots=[workspace],
   protected=[agent dir, tray dir], approvals ON, client key empty
   until pairing) and `tray.json` (addr = tailnet IP:8765, fingerprint,
   screen control OFF, watchdog ON). Upgrades preserve pairing, cert,
   tray key, mode, approvals/screen/watchdog choices.
7. Firewall: inbound TCP 8765, remote 100.64.0.0/10, program = agent
   exe, rule name `MuseME` (delete + add, idempotent).
8. Scheduled tasks via COM `Schedule.Service` (password in memory
   only; schtasks-XML fallback): `MuseME` at startup (+15 s) as
   `COMPUTER\museme`, password logon, least privilege;
   `MuseMETray` at logon of the installing user, interactive,
   least privilege. Grants the installing user `GRGX` on the agent
   task DACL (watchdog restart), COM with PowerShell fallback.
9. Start-menu shortcuts (Setup / Tray / Uninstall) via WScript.Shell.
10. Starts both tasks; health-checks `https://<tailnet>:8765/healthz`
    with certificate-fingerprint pinning (version mismatch = warning).

Final screen: a copy-paste onboarding prompt for Muse (selectable
read-only text + **Copy prompt for Muse** button via the Win32
clipboard; if the clipboard is busy the text is selected for Ctrl+C).
The prompt tells Muse to install/update the skill and `museme-client`
(matching version, SHA256SUMS-verified), check its VM is on the same
tailnet, then ask for a fresh pairing code. Pairing itself stays
tray-initiated — tray icon → **Pair a Muse** → paste the 10-minute
code to your Muse; no code is baked into the prompt. On upgrade with
an existing pairing the prompt instead asks Muse to update and run
`status` first.

Every step is logged to `C:\ProgramData\MuseME\setup.log`. A failed
step stops the install with the cause, the log path, and the undo path
(re-run Setup to repair, or `Setup -uninstall`). No automatic rollback:
destroying a preserved pairing/cert on a transient failure is worse
than a repairable partial install.

## Uninstall

`MuseME-Setup.exe -uninstall` (wizard with checkboxes, or
`-silent [-keep-data=false] [-remove-user]`): stops/deletes tasks,
firewall rule, agent+tray folders, shortcuts, and the `museme`
folder grants. The shared workspace is **never deleted**; by default
`audit.log` + `setup.log` are copied to
`<workspace>\MuseME-backup-<timestamp>\`. The `museme` account
is removed only with the checkbox/`-remove-user` (its profile folder
is left in place). Locked files (the running setup copy) are scheduled
for deletion on reboot and reported.

## Elevation / manifest

A stdlib-only Go build cannot embed an application manifest (needs an
external resource compiler: rsrc/goversioninfo), so there is no
`requestedExecutionLevel` manifest. Setup checks its token and
relaunches via ShellExecute `runas` (UAC), carrying the installing
user's SID/profile in arguments — the elevated process may be a
different admin account, but tray/workspace/shortcuts belong to the
user who launched Setup. Silent mode waits and propagates the exit
code. Adding a `requireAdministrator` manifest in a future release
pipeline makes self-elevation a no-op.

## Assumptions about the core contract

- Agent `config.json` beside the exe with the fields above;
  `listen: "tailnet:8765"` resolved by the agent; agent reuses
  existing `cert.pem`/`key.pem` and computes the same SHA-256 DER
  fingerprint; `/healthz` unauthenticated `{ok, version}`.
- Tray `tray.json` + `tray.key` (base64 seed) beside the tray exe;
  watchdog restarts the `MuseME` task; pairing is tray-initiated
  ("Pair a Muse", 10-minute code) and writes `client_public_key`.
  If core instead ships a `pairing.json` contract, only the final
  screen text needs to change — setup already installs unpaired.
- `tray.json` addr is the concrete tailnet IP at install time. If the
  PC's tailnet IP later changes, re-run Setup (repair) to refresh it;
  the agent itself binds dynamically via `tailnet:8765`.

## Layout

- `helpers.go` — pure, unit-tested logic (passwords, configs, SDDL,
  secedit editing, workspace validation, versions, task/firewall defs,
  final-screen onboarding prompt/done-screen text).
- `assets.go` + `assets/` — `go:embed all:assets` payload; compiles
  without exes (placeholder build refuses to install, clearly).
- `win32_windows.go` — elevation, SIDs, ACLs, NetUser*, COM IDispatch.
- `install_windows.go` — install/uninstall engine, checks, health.
- `ui_windows.go` — wizard. `main_windows.go` — flags/elevation/silent.
- `main_other.go` — non-Windows stub.
