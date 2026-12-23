# Changelog

All notable changes to MuseME are documented here.
Format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/);
versioning follows [Semantic Versioning](https://semver.org/).

## [1.3.2 / Android v0.5.2 alpha] — 2026-12-23

Theme A navy/cyan glass across Android home/consent and Windows
consent, Setup and tray overlay; blue-to-cyan primary actions,
red reserved for danger/control. Includes the Android version-label
fix (single source of truth from Gradle versionName).

## [1.3.1 / Android v0.5.1 alpha] — 2026-12-23

Consent popup redesign: compact professional card on Windows and
Android, no reserved dropdown space, equal split Approve/Deny
buttons with upward menus, readable exact-target/warning/countdown,
800 ms guard, Esc/Back deny and never-remember rules unchanged.

## [1.3.0 / Android v0.5.0 alpha] — 2026-12-23

Voice removed entirely, by decision: keep MuseME simple.

- Removed push-to-talk, microphone capture, whisper download/model/native code, voice inbox/realtime endpoints, client voice commands and voice docs (Windows tray + Android).
- Migration deletes only MuseME voice artifacts/settings; pairing, shared folder, approval rules, consent and screen control are preserved. Android no longer requests RECORD_AUDIO.
- Talk to Muse in chat as usual; MuseME remains its arms and eyes on the device.

## [1.2.4 / Android v0.4.5 alpha] — 2026-12-22
Local fast voice hybrid: exact safe commands execute on-device
in <2s without waiting for Muse brain wake; free-form speech
still goes to Muse.

- Exact whole-utterance only (EN/FR/AR, confidence-gated):
  open one known app, status, pause, resume, stop control,
  screenshot with on-device consent. Compound/forbidden/
  ambiguous/low-confidence speech is forwarded, never executed
  locally and never rejected as unknown.
- Brain notified via voice inbox item status `handled`
  (`handled_locally`, intent, result); pending counts exclude
  handled, ack/reply on handled is rejected — Muse must not
  re-execute it. Final event carries handled fields.
- Voice never approves, elevates or deletes; screenshot consent
  is a physical tap/click, never the utterance itself.

## [1.2.3] — 2026-12-22
Realtime voice latency, round 2 (Antigravity plan): remove every
reconnect/polling delay MuseME controls; the first cold brain
wake remains Muse-side and is stated, not hidden.

- **Client `voice-wait -until final,cancelled`:** one client
  process / keep-alive connection loops through speaking/partial
  batches internally (stderr log, seq cursor advanced) and
  returns only the matching terminal batch — no respawn, proxy
  re-dial, TLS or signing handshake per stage.
- **Client `voice-wait -stream`:** each event batch as one NDJSON
  line on stdout, flushed immediately, for persistent listeners;
  with `-until` it exits on the matching batch, else at deadline
  (final line = timeout batch).
- **Two-stage listener + 30 s keep-warm (skill/docs):** sleeping
  background `voice-wait 600` wakes on `speaking`; pre-warmed
  foreground `voice-wait 60 -until final,cancelled` catches the
  final; after `voice-reply` Muse holds foreground
  `voice-wait 30` so follow-ups skip brain cold-start (~1–3 s),
  then re-arms the sleeping listener. First turn after sleep
  still pays Muse wake, overlapped with speech.
- **Windows tray:** releasing push-to-talk (and cancel/fail)
  cancels any in-flight partial `whisper-cli.exe` so it never
  competes with the final transcription; partial snapshots
  every 1.8 s (was 3 s, Android ~1.6 s); voice-reply polling
  every 500 ms while a request is pending/working (was ~2 s),
  idle cadence unchanged.
- Android unchanged (v0.4.4 alpha); `whisper-server` not adopted
  yet — measure before adding a resident model process.

## [1.2.2 / Android v0.4.4 alpha] — 2026-12-22
Voice-latency release: same free-form voice, same consent gates,
less dead air between speaking and Muse acting.

- **Wake on speaking (prewarm):** the speaking alert — sent at
  push-to-talk press, before any transcript exists — is what
  wakes Muse via the sleeping `voice-wait` long-poll listener,
  not the final transcript. Muse prewarms (context/skill,
  device status, re-armed listener) while the user is still
  talking, so brain-wake time overlaps speech instead of
  starting after it.
- **Partial intent prepare, final execute:** partial transcripts
  may be used to prepare the likely intent (resolve the target
  device/app, check status, stage arguments) but cause **no
  side effects** — no launch, no consent card, no reply claiming
  anything is done. Partials can revise or be cancelled; only
  the final transcript is authoritative and executed.
- **Instant local ack:** the device acknowledges immediately and
  locally (listening/sent state) without waiting for Muse to
  wake. This ack is not Muse working, not consent, and not
  execution; Muse still acks the final (`voice-ack`) before
  acting and replies when done.
- **Session dedupe:** one push-to-talk session executes once.
  Duplicate speaking/partial/final events, retries, listener
  re-arms and the inbox fallback for the same session are
  deduped by session/inbox identity — a replayed final never
  re-runs the action.
- **Latency timestamps:** each stage (speaking, first partial,
  final, Muse ack, action/reply) is timestamped so a slow
  round trip can be attributed to device capture/transcription,
  tailnet delivery, brain wake, or execution instead of guessed.
- **Simple-launch fast-path guidance (skill/docs):** for a plain
  "open <app>" final, Muse acks, launches directly using a
  package already known/confirmed on that device, and replies —
  no screenshot, screen-control session, search or discovery
  detour first. Consent gates are unchanged; unknown or
  ambiguous apps still get resolved/asked, not guessed.
- **Hook prompt example** (skill + docs/VOICE-REALTIME.md): a
  copy-paste listener/hook prompt that wakes on the **speaking**
  event, prepares on partials, and executes only on final.
- **Honest brain-wake latency:** Muse has no direct push-wake
  endpoint a device can call; prewarm overlaps the wake with
  speech but does not eliminate it. A very short utterance can
  still land before Muse is ready — the local ack covers the
  gap, and no instant-reply claim is made.

## [1.2.1] — 2026-12-22
- Tray **Change shared folder...**: picker, confirm, ACL grant museme Modify + parent traverse (SID, UAC if needed), agent config roots update preserving pairing, backup/rollback, status verify.
- Windows client tests fixed path/perm; sensitive encoded/dynamic/download-cradle exec patterns.
- Setup final onboarding: Done screen now shows a copy-paste prompt
  for Muse (selectable text + Copy button via Win32 clipboard,
  Ctrl+C fallback) telling Muse to install/update the skill and
  `museme-client` (SHA256SUMS-verified), check the same tailnet,
  then ask for a fresh tray pairing code. README gains a 3-step
  Tailscale visual/text block above Install.

## [1.2.0 / Android v0.4.3 alpha] — 2026-12-22
- Windows voice is **beta**: speaking alert + clear no-mic error proven in VM; real Windows mic capture/transcription not yet live-tested. Android realtime voice proven on K13.
- Unsigned Windows build: SmartScreen warning expected.
- Positioning (Hafedh): Muse is the brain, MuseME is only its
  arms/eyes/ears; user always talks to Muse, not MuseME. README
  tagline/intro + brain/arms/nerve diagram, skill, VOICE docs,
  Windows/Android UI copy (Push to talk to Muse, Muse is
  listening/working/controlling, Sent to Muse, Muse requests).
  CLI documented as internal nerve, not user-facing. Voice wake
  limit stated honestly: sleeping long-poll listener wakes Muse;
  no direct Muse push-wake endpoint exists for devices.

### Android v0.4.2 (included)
- Fix Android voice-wait parity: agent now serves GET
  /v1/voice/wait?after=<seq>&timeout=<sec> long-poll (Windows
  voicert shape: events/seq/timeout/speaking/voice_speaking/
  heartbeat), global event cursor, speaking alert published on
  push-to-talk start, partials ~1.6 s, final + inbox fallback,
  cancelled on cancel/error/stale expiry, status voice_speaking.
  Retained event transcripts scrubbed on cancel/reply. Client
  fallback to inbox only on 404 (rc3), auth errors surface.

### 1.2.0-rc5 (included)
- Fix voice-wait cursor (live: every re-arm replayed seq 1..N and
  exited on the old final, listener could not stay armed): client
  `voice-wait [seconds] [-after <seq>|latest]` (positional cursor
  and `-after=` also accepted). Default arms at latest seq — no
  replay; `-after 0` replays the retained log; a persisted seq
  resumes with no gap loss. Output `seq` is the cursor to persist.
  Agent `timeout=0` is an immediate seq snapshot probe (Android
  parity). Skill/docs: listener loop persists seq across ack/reply.

### 1.2.0-rc4 (included)
- Fix Windows voice mic capture (live VM MCI error 282, speaking stuck):
  replace winmm MCI with waveIn — enumerate devices, probe formats
  (WAVE_FORMAT_QUERY), capture device-native 16/22.05/32/44.1/48/8 kHz
  mono/stereo, downmix+resample to 16 kHz mono for whisper. Clear
  "no microphone device" error for VMs without passthrough. Capture/
  transcription failure, empty capture and fast-path now always publish
  cancel/final terminal event; agent speaking state expires after 30 s
  so it can never stick. Partials snapshot the in-memory buffer.

### 1.2.0-rc3 (included)
- Fix voice-wait auth: sign canonical URL path only (query stripped), regression test; fallback to inbox only on 404, auth errors surface.

### 1.2.0-rc2 (included)
- Approval card: exactly two buttons Approve/Deny with dropdown menus.
- Windows voice: in-app whisper sidecar+model download SHA-256 verified EN/FR/AR, no language pack.
- Realtime voice: speaking alert, partial transcript stream, final, voice-wait long-poll instant wake, docs/VOICE-REALTIME.md.
- Android v0.4.1 same dropdown + realtime session.

### 1.2.0 (included)

- **Flexible approval (Windows/core)**: split-button consent card —
  Approve once (default) / this session / always this exact thing /
  1 hour / next 5 uses; Deny once (Esc) / deny always / deny +
  pause / ask me later. Exact-match rule engine in the agent
  (category + path or SHA-256 of exact command/clipboard/launch
  args, no wildcards), stored locally (`rules.json`, protected
  dir), session rules die on tray/agent restart, always rules
  expire in 30 days, creation/use/expiry/revoke hash-chained in
  audit. Hard-coded never-remember: elevation, delete, git push,
  screen-control start, pairing, credential access, outside
  roots, install. Tray *Approval rules* menu lists/revokes one/all;
  count + last-used in tray status. Client results carry
  `decision`: approved_once / approved_by_rule / denied_once /
  denied_always / snoozed. Windows clipboard set is now gated the
  same way. Balloon/MessageBox fallback stay once-only; voice can
  never create or use a rule.
- **Voice — talk to Muse**: free-form push-to-talk. Local
  transcription (whisper/SAPI) forwards the transcript to a
  memory-only agent voice inbox (30-min expiry, deleted after
  reply/cancel/delivery, audit length+hash); the paired Muse
  polls (`voice-wait`/`voice-list`), acks, interprets naturally
  (EN/FR/AR/dialect), acts through the normal consent gates, and
  replies on-device (`voice-reply`). Only stop/pause/status
  execute locally; nothing is rejected as "unknown command" and
  voice never approves anything. Protocol in docs/VOICE.md
  (Android parity shapes).
- **Screen-control speed**: fast motion default (natural = demo
  option), fast screenshots default 1280/q60 (`-full` 1920/q85),
  region crop, unchanged-frame hash detection, batch actions in
  one request with optional verify screenshot, ms-per-action +
  screenshot timing in audit and client responses.

## [1.1.0-rc2] — unreleased

- **Activity capsule** (Windows tray + protocol/client): a dark
  floating capsule follows the cursor during screen control with
  a smooth lag — spinner, state + elapsed (`Thinking (12s)`),
  short task label; flips near screen edges, avoids the top pill,
  click-through, never takes focus, excluded from capture, amber
  while paused by physical input, fades in/out. Replaces the
  bottom action-label toast; the top pill keeps countdown + red
  Stop. Muse sets it with `museme-client activity -state
  thinking|working|looking|typing|clicking|waiting|paused -label
  '...'` / `activity clear` (session kind `activity`, active
  control session required to set, clear always allowed, label
  ≤120 chars, no control characters). Screenshot/ui-tree, typing,
  clicks and batch labels auto-derive transient activity that
  reverts to the explicit state. Audit records state + label
  length/SHA-256 only (input `-label`s too) — never label text,
  typed text or key combos. Primary monitor, physical pixels.
  See docs/CONTROL.md. (Android companion is versioned separately.)

## [1.1.0-rc1] — unreleased

- **Voice push-to-talk** (Windows tray + Android v0.3.0 alpha):
  tray menu / Ctrl+Alt+M hotkey (configurable, conflict reported),
  Android mic button; visible listening state, Esc/cancel, 10 s
  timeout; NO wake word, NO always-listening. Local STT only —
  Windows whisper.cpp sidecar if placed in the tray `voice\`
  folder (EN/FR/AR, model not bundled, hash-verify your download)
  else Windows SAPI dictation fallback (EN/FR, needs speech
  language pack); Android on-device recognizer only, never cloud
  fallback. Closed command set (status, pause/resume, stop/start
  control, screenshot in-session, open allowlisted apps, dictated
  type/clipboard) with confirmation card showing heard text;
  voice can never approve, elevate, delete or run shell. Audit:
  intent/result/transcript length+hash only. See docs/VOICE.md.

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
