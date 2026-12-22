# MuseME

<img src="docs/screenshots/hero.png" width="900" alt="MuseME — let your Muse work on your machine, over your private tailnet, with your consent">

<img src="docs/screenshots/museme-demo.gif" width="900" alt="MuseME demo: consent card, glowing screen-control frame, Android overlay, security model">

**Give your Muse arms, eyes and ears on your machine — over your private tailnet, with your consent.**

*MuseME = Muse + ME: your Muse, personally connected to your machine.*

**You always talk to Muse, not to MuseME.** Muse is the brain; MuseME is only its arms, eyes and ears on your Windows PC and Android phone. MuseME has no intelligence and makes no decisions: once you pair it, your Muse can read and write files in a shared workspace folder, run builds and tests, launch installers and apps in your desktop session, hear you push-to-talk, and — only if you explicitly enable it — see your screen and drive the mouse and keyboard, with a visible red frame the whole time. The `museme-client` CLI is the internal nerve Muse uses; you are not expected to run it.

Everything runs over your private [Tailscale](https://tailscale.com) network. Nothing is exposed to the public internet, every request is cryptographically signed, and anything sensitive stops and asks you first with a popup on your own screen.

> [!IMPORTANT]
> **MuseME is an independent, community project. It is not affiliated with, endorsed by, or supported by Meta.** "Muse" is Meta's product; MuseME is a third-party companion tool built by a Muse user, for Muse users. Use it at your own risk, and read [SECURITY.md](SECURITY.md) and [docs/THREAT_MODEL.md](docs/THREAT_MODEL.md) before installing.

**Version:** 1.2.3 — voice-latency release (wake-on-speaking prewarm + two-stage listener, below); Windows proven on a clean Windows 11 VM, Android v0.4.4 companion is alpha. **Windows voice is beta** (real-mic capture not yet live-tested; Android realtime voice proven). Unsigned build: SmartScreen warning expected.

## Features

- **Scoped file access** — Muse can list, read, and write only inside the shared folder(s) you pick during setup. Paths outside the roots are refused, and MuseME's own install/config folders are protected even if they fall inside a root.
- **Command execution** — run builds, tests, and scripts on the real Windows machine (Flutter, Gradle, Inno Setup, whatever you use) as a dedicated non-admin Windows user, `museme`. Commands classified as sensitive require your popup approval first.
- **Session launch** — start an `.exe` or `.msi` in *your* logged-in desktop session (installers land in your profile, not a service account's). Every launch shows a consent popup; elevated launches additionally trigger a real Windows UAC prompt.
- **Elevated exec** — run one command as administrator with captured output, gated by both the MuseME consent popup (which shows the reason Muse gave) and Windows UAC.
- **Screen control (opt-in)** — off by default behind a tray master toggle. Each session needs your popup approval, shows a red frame + status pill + Stop button (excluded from screenshots), moves fast by default (natural human-like motion is a demo option: `-speed natural`), and pauses automatically the moment you touch the physical mouse or keyboard. A floating **activity capsule** follows the cursor (spinner, `Thinking (12s)`, task label) so you can see what Muse is doing between actions — see [docs/CONTROL.md](docs/CONTROL.md).
- **Flexible consent (v1.2)** — split-button card: Approve once (default) / this session / always this exact thing / 1 hour / next 5 uses; Deny once (`Esc`) / deny always / deny + pause / ask me later. Remembered rules are exact-match only (path, or SHA-256 of the exact command/clipboard text), stored locally on the agent, expire after 30 days, and are listed/revocable in the tray *Approval rules* menu. Elevation, delete, git push, screen-control start, pairing, credential access, outside-roots and install can **never** be remembered — fresh click every time. 800 ms guard on every approve choice, Enter never approves, countdown denies on timeout. Results tell Muse `approved_once` / `approved_by_rule` / `denied_once` / `denied_always` / `snoozed` so it stops re-asking blocked things. Screenshots are fast by default (1280/q60, `-full` 1920/q85) with region crop + unchanged-frame detection; input batches run in one request with one verify screenshot.
- **Pairing** — one short-lived code from the tray, confirmed by a popup showing the new key's fingerprint. Revoke a paired Muse from the tray menu at any time.
- **Audit log** — hash-chained, tamper-evident record of what was requested and decided. Typed text, launch arguments, and elevated commands are redacted (hash/length only).
- **Watchdog** — the tray notices if the agent dies and restarts it automatically, with backoff.
- **Assisted Tailscale setup** — if Tailscale is missing or signed out, the Setup wizard can download the official installer, verify its Authenticode signature is Tailscale's, run it, open sign-in, and wait for your tailnet address before continuing. Your credentials are never touched.
- **Opt-in update checks** — the tray checks `dochafedh26/museme` daily and notifies; installing always needs your consent card click, and the downloaded Setup is SHA-256-verified against the release `SHA256SUMS` before it runs. Never silent, never a downgrade.
- **Address refresh** — if your PC's tailnet IP changes, the tray notices, updates itself, and pairing codes always carry the current address.
- **Voice — talk to Muse (v1.2, latency-tuned in 1.2.2/1.2.3)** — tray menu or Ctrl+Alt+M, local speech recognition only (whisper.cpp sidecar or Windows SAPI; Android on-device recognizer). Talk like a human (EN/FR/AR/dialect): the transcript goes to Muse via a memory-only voice inbox, Muse interprets it naturally and replies on the device. Only stop/pause/status execute locally; everything else is forwarded, never "unknown command". **Latency flow (1.2.2/1.2.3):** the speaking alert wakes/prewarms Muse while you are still talking, partial transcripts let Muse *prepare* the likely intent, and only the final transcript is executed; the device gives an instant local ack so you are never talking into silence, a simple "open <app>" final fast-paths to the package already known on that device, duplicate session events are deduped to one execution, and each stage carries a latency timestamp so a slow reply can be attributed (device, tailnet, Muse waking, or the action itself). **1.2.3:** the client listener is two-stage — background `voice-wait` wakes on `speaking`, then foreground `voice-wait -until final,cancelled` rides one keep-alive connection through partials (no respawn/re-handshake per stage; `-stream` NDJSON for persistent listeners), Muse holds a 30 s keep-warm window after replying so follow-ups skip brain cold-start, Windows cancels a stale partial whisper pass on stop, partials run every 1.8 s, and reply polling tightens to 500 ms while a request is pending/working. The first cold turn still pays Muse brain wake — no device can eliminate that. Voice is input only: it can never approve a consent prompt, create/use an approval rule, or elevate. No wake word, no always-listening, no cloud fallback. See [docs/VOICE.md](docs/VOICE.md) and [docs/VOICE-REALTIME.md](docs/VOICE-REALTIME.md).
- **Pause & read-only switches** — freeze everything, or allow reads but no writes/exec, from the tray menu.

## How it works

```mermaid
flowchart LR
    User["You<br/>talk to Muse"] --> Muse
    subgraph VM["Muse VM (Linux) — the brain"]
        Muse["Muse<br/>understands, decides, replies"] --> Client["museme-client<br/>internal nerve, Ed25519 key"]
        Listener["voice listener<br/>sleeping long-poll, wakes Muse"] --> Muse
    end
    subgraph PC["Your Windows PC / Android — arms, eyes, ears"]
        Agent["museme-agent.exe<br/>runs as non-admin user 'museme'<br/>TLS, tailnet-only :8765"]
        Tray["museme-tray.exe<br/>your desktop session"]
        Roots[("Shared folder(s)<br/>e.g. %USERPROFILE%\MuseMEWorkspace")]
        Desktop["Your desktop<br/>launch / UAC / screen control"]
        Agent --> Roots
        Agent <-->|"approval & session requests"| Tray
        Tray --> Desktop
        Tray -.->|"watchdog: restart if down"| Agent
    end
    Client -->|"Tailscale (100.64.0.0/10)<br/>TLS pinned by fingerprint<br/>every request Ed25519-signed"| Agent
```

In short:

1. The **agent** runs on Windows as a dedicated non-admin user and listens only on your Tailscale interface.
2. The **tray app** runs in your session. It owns consent popups, screen control, pairing, and the watchdog.
3. The **client** runs on the Muse VM as Muse's internal nerve — not a user CLI. It pins the agent's TLS certificate fingerprint and signs every request with the private key created at pairing time. Unsigned, replayed, or stale requests are rejected.
4. **Voice wake, honestly:** you push-to-talk to Muse; MuseME (ears) sends a speaking alert the moment you press, then partials, then the final transcript. Muse has no direct push-wake endpoint a phone/PC can call, so a tiny sleeping listener on the Muse side holds one long-poll connection and wakes Muse on the **speaking** alert — no busy polling, and Muse is not awake watching. Waking Muse still takes real time (the "brain wake"); starting it at press time overlaps that wake with you speaking, which hides most of it on a normal-length sentence, but a very short utterance can still finish before Muse is ready — the instant on-device acknowledgement covers that gap, and MuseME does not claim an instant reply. If Muse ever exposes a wake/webhook endpoint, the listener can disappear.

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the protocol and [docs/THREAT_MODEL.md](docs/THREAT_MODEL.md) for what this does and does not protect against.

## Requirements

- **Windows 10 or 11** (64-bit) on the PC you want Muse to work on.
- **[Tailscale](https://tailscale.com/download)** on that PC, signed in to your tailnet — or let the Setup wizard install it for you (you still sign in yourself). Your Muse VM must join the same tailnet (Muse's Tailscale connector).
- **Muse**, with shell access on its VM, to run the client.
- Administrator rights on the PC for the one-time setup (creating the `museme` user, firewall rule, and scheduled tasks). Day-to-day operation needs no admin rights.

## First: put both sides on the same tailnet

MuseME only works when this PC and your Muse VM are in the **same private Tailscale network (tailnet)**. Three steps, once:

```text
[Windows PC + Tailscale] ──►  your private tailnet  ◄── [Muse VM + Tailscale connector]
```

| 1. This PC | 2. Your Muse | 3. Check both |
|---|---|---|
| Install Tailscale and sign in — or let MuseME Setup install it for you and open sign-in. You always sign in yourself; Setup never sees your password. | Ask your Muse to connect its **Tailscale connector** to the same tailnet/account as the PC, and approve the connection if Muse asks. | Tailscale on the PC shows **Connected**, and Muse confirms its VM is on the same tailnet. Different accounts/tailnets cannot see each other — that is the most common setup failure. |

Then run Setup below. Setup handles the PC side only; it cannot sign in to Tailscale for you or connect your Muse VM.

## Install

1. Download `MuseME-Setup-1.2.3.exe` from the [latest release](../../releases) and verify it against `SHA256SUMS` from the same release.
2. Run it and approve the UAC prompt. The wizard will:
   - check Tailscale; if it's missing or signed out, offer **"Install Tailscale for me"** (official installer, signature-verified, then sign-in opens and the wizard waits for your tailnet address) or let you install it manually and click recheck;
   - ask which folder to share with Muse (default: `%USERPROFILE%\MuseMEWorkspace`);
   - create the non-admin `museme` Windows user, the agent/tray directories with locked-down ACLs, a firewall rule that only allows your tailnet (`100.64.0.0/10`), and the scheduled tasks that start the agent at boot and the tray at logon.
3. When setup finishes, the MuseME icon appears in your system tray and the final wizard screen shows a **copy-paste prompt for your Muse**. Click **Copy prompt for Muse**, paste it into your Muse chat, and send: Muse installs/updates its skill and client, checks Tailscale, then asks you for the pairing code from the tray. (The prompt is also selectable text if you prefer Ctrl+C.)

> Setup is idempotent: re-running it repairs the install and lets you change the shared folder without losing your pairing.

## Pairing

Pairing links one Muse VM to your PC. It takes about a minute. The easiest route is the prompt on Setup's final screen (above): paste it to Muse and it will ask you for the code at the right moment. Manually:

1. On the PC, right-click the MuseME tray icon → **Pair a Muse**. A dialog shows a single-use pairing code, valid for **10 minutes**. The code contains the agent's tailnet address, its TLS fingerprint, and a one-time token — treat it like a password while it's valid.
2. Give the code to your Muse (paste it in chat) and ask it to pair, or run it yourself on the VM:

   ```sh
   ./museme.sh pair <code>
   ```

   The client generates a fresh Ed25519 keypair, connects using the fingerprint from the code, and presents the token plus its new public key.
3. On the PC, a confirmation popup shows the fingerprint of the key asking to pair. If it matches what the client printed, click **Approve**.
4. Done. The client saves its config to `~/.config/museme/client.json` (key alongside it, mode `0600`). Verify with:

   ```sh
   ./museme.sh status
   ```

To cut access later: tray menu → **Revoke paired Muse**. The old key stops working immediately; pair again to issue a new one.

### Multiple devices

One client can pair with several devices (e.g. a PC and a phone). Name each device when pairing, then select it with `-device` before the command:

```sh
./museme.sh pair <code> -device pc      # or: ./museme.sh -device pc pair <code>
./museme.sh pair <code> -device phone
./museme.sh status                      # uses default_device
./museme.sh -device phone status
```

With no `-device`, pairing saves under the name `default`. The first device paired becomes `default_device` in `client.json` (`{"default_device": "pc", "devices": {"pc": {...}, "phone": {...}}}`); later pairings never change it and never clobber other devices — edit `default_device` by hand to switch. Each device has its own key file next to the config (`client.key` for `default`, `client-<name>.key` otherwise). A legacy single-device config (`{addr, fingerprint, key_path}`) still loads, as device `default`. Note each *device* still accepts one paired Muse at a time; this is about one Muse reaching several devices.

## Usage

The `museme.sh` (Linux/macOS) and `museme.ps1` (PowerShell) wrappers in this repo find the `museme-client` binary (`./museme-client`, `~/.local/bin`, or `PATH`) and pass arguments through. After pairing, no address or key flags are needed.

```sh
# Is the agent up? What version, mode, and roots?
./museme.sh status

# Files — only inside the shared roots
./museme.sh list 'C:\Users\you\MuseMEWorkspace'
./museme.sh read 'C:\Users\you\MuseMEWorkspace\notes.txt'
./museme.sh write 'C:\Users\you\MuseMEWorkspace\build.log' < local-build.log

# Run a command as the non-admin museme user
./museme.sh exec -cwd 'C:\Users\you\MuseMEWorkspace\myapp' -timeout 600 'flutter build windows'

# Run one command elevated (consent popup + UAC; a reason is required)
./museme.sh exec-elevated -reason 'Install the USB driver for the label printer' 'pnputil /add-driver driver.inf /install'

# Launch an installer/app in your desktop session (popup every time)
./museme.sh launch 'C:\Users\you\MuseMEWorkspace\dist\MyApp-Setup.exe'
./museme.sh launch -elevated 'C:\Users\you\MuseMEWorkspace\dist\MyApp-Setup.exe'

# Screen control (master toggle must be ON in the tray; popup per session)
./museme.sh control-start 15
./museme.sh activity -state thinking -label 'Navigate to settings'
./museme.sh screenshot /tmp/screen.jpg   # fast default 1280/q60; -full, -region x,y,w,h, -if-changed <hash>
./museme.sh input -label 'Clicking Install' click 960 540
./museme.sh activity clear
./museme.sh input-seq -verify /tmp/after.jpg '[{"type":"click","x":960,"y":540},{"type":"type","text":"hello"},{"type":"key","combo":"enter"}]'
./museme.sh control-stop
```

If you're building a Muse skill around this, start from the ready-made one in [`skill/SKILL.md`](skill/SKILL.md) — it teaches Muse the consent rules, not just the commands.

## Security summary

> Your Muse reaches your machine only over your private tailnet, with signed requests, pinned TLS, a non-admin scoped agent, and your click required for anything sensitive — nothing is exposed to the internet.

Built for developers who will check: every layer below is verifiable in the source, and the full model (including what MuseME does *not* protect) is in [SECURITY.md](SECURITY.md) and [docs/THREAT_MODEL.md](docs/THREAT_MODEL.md).

- **Tailnet-only**: the agent binds to the Tailscale interface and the firewall rule only allows `100.64.0.0/10`. No public exposure, no port forwarding.
- **Pinned TLS**: the client refuses any certificate whose SHA-256 fingerprint doesn't match the one from pairing.
- **Signed requests**: every request carries an Ed25519 signature over method, path, timestamp, nonce, and body hash. Stale (>120 s) or replayed nonces are rejected.
- **Least privilege**: file/exec work runs as the non-admin `museme` user, scoped to the roots you chose. Elevation is per-action, popup + UAC, never ambient.
- **Consent where it matters**: sensitive commands, launches, clipboard sets, every elevated action, and every control session need your click — unless you remembered that exact thing (revocable, expiring, exact-match only; never-remember categories always ask). Screen control is off until you flip the tray toggle.
- **Audit**: hash-chained log with secrets redacted; verify it from the tray/agent CLI.

Honest limits, so the claim above stays true:

- MuseME secures the **bridge to your machine**, not Muse itself: your conversations with Muse live on Meta's side, under Meta's policies.
- Screenshots and file contents your Muse requests **do go to your Muse** — that is the feature. Consent popups, the screen-control toggle, and the red overlay are how you stay in charge of when that happens; typed text and launch arguments are never written to the audit log.
- If the paired Muse's private key were stolen, the thief would get the same Dev-mode access until you **pause or revoke** from the tray — that is your kill switch, and it works instantly.
- Exec inside your approved roots is powerful by design. The command denylist is a speed bump; the real boundary is the non-admin account, the root scoping, and the approval popups.

## Troubleshooting

- **Tray icon gone / you clicked Exit tray:** Start menu → **MuseME → MuseME Tray**, or run `Start-ScheduledTask -TaskName 'MuseMETray'` in PowerShell. It also restarts automatically at your next logon. While the tray is closed, file/exec work still runs, but consent popups, pairing, launches, elevation, and screen control wait or deny — the tray is the consent surface, so Muse cannot restart it for you.
- **Agent not answering:** tray menu shows agent state; the watchdog restarts it automatically after ~60 s. Manual: `Start-ScheduledTask -TaskName 'MuseME'` (elevated PowerShell).

## Limits — read before you rely on it

- **The PC must be awake.** If it sleeps or is off, Muse can't reach it. Wake-on-LAN is out of scope.
- **Tray features need you logged in.** File/exec work runs without you, but consent popups, launches, pairing, and screen control happen in your desktop session — if you're logged out, those requests wait or time out (deny).
- **UAC's secure desktop is yours alone.** MuseME can trigger a UAC prompt but can never click it. Same for the lock screen and Ctrl+Alt+Del.
- **Screen control covers the primary monitor**, and screenshots show whatever is on it — close anything private before starting a session.
- **One paired Muse at a time** in this release. Pairing a new one replaces the old key.
- **Not a remote-desktop replacement.** Control is for short, supervised tasks (clicking through an installer), not for working on the PC all day.

## Screenshots


Real captures only — we never mock up UI.

<img src="docs/screenshots/android-overlay-consent.png" width="360" alt="Real Android overlay consent card: Approve / Deny with auto-deny countdown">

<img src="docs/screenshots/social-card.png" width="900" alt="MuseME on GitHub">

## Roadmap

- Code-signed release binaries (currently: verify `SHA256SUMS` yourself; plumbing and options in [docs/SIGNING.md](docs/SIGNING.md)).
- Final public name (working title MuseME; see [docs/NAMING.md](docs/NAMING.md)).
- Multiple paired clients with per-client labels and roots.
- Additional shared roots managed from the tray (today: re-run setup).
- Multi-monitor screen control.
- macOS/Linux agent.

## Building from source

Requires Go 1.23+.

```sh
go vet ./... && go test ./...
./scripts/build-release.sh   # builds agent, tray, setup, and clients into dist/
```

## License

[MIT](LICENSE). MuseME is an independent community project, not affiliated with Meta. Tailscale is a trademark of Tailscale Inc.; Muse is a product of Meta.
