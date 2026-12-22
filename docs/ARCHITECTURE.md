# MuseME Architecture

This document describes how MuseME 1.0.0 is put together: components,
the wire protocol, pairing, configuration, and the Windows process/account/
session model. For the security reasoning behind these choices see
[THREAT_MODEL.md](THREAT_MODEL.md) and [../SECURITY.md](../SECURITY.md).

## Components

| Component | Runs where | Runs as | Job |
|---|---|---|---|
| `museme-agent.exe` (agent) | Windows PC, started at boot by scheduled task | Dedicated non-admin local user `museme` | TLS API server; file access inside roots; non-elevated exec; policy (pause/read-only/approvals); audit log |
| `museme-tray.exe` (tray) | Windows PC, started at logon in the user's session | The interactive user | Consent popups, pairing UI, session launch, elevated exec helper, screen control + overlay, watchdog |
| `museme-client` (client) | Muse VM (Linux; also built for Windows/macOS) | Muse's shell user | CLI used by Muse (or a human): signs requests, pins TLS, prints results |
| `MuseME-Setup.exe` (setup) | Windows PC, run once (elevated) | Administrator (UAC) | Wizard: Tailscale check, shared-folder picker, user/dirs/ACLs/firewall/tasks, pairing instructions |

All components are Go programs from this repository (`cmd/museme-agent`,
`cmd/museme-tray`, `cmd/museme-client`, `cmd/museme-setup`),
sharing the signing scheme in `internal/proto`.

Why split agent and tray? Windows session isolation: a boot-time process
running as a service-style account cannot show UI on the user's desktop or
capture/inject input there, and a process in the user's session shouldn't
hold the file/exec privileges. So the agent (non-admin, always on) owns the
API and the scoped work, while the tray (user session) owns everything that
must touch the desktop. They talk to each other over the same signed API,
with separate keys and roles.

## Network and transport

- The agent listens on **TCP 8765**, bound to the machine's Tailscale
  address only (`100.64.0.0/10`). Setup also adds a Windows Firewall rule
  restricting inbound 8765 to that range, so even a bind mistake doesn't
  expose the port to the LAN or internet.
- Transport is **TLS 1.2+** with a self-signed certificate generated at
  install time. There is no CA chain; instead the client **pins the
  certificate's SHA-256 fingerprint**, learned during pairing. A mismatch
  aborts the connection before any request is sent.
- On the Muse VM, the client reaches the tailnet through Muse's Tailscale
  proxy when `HTTPS_PROXY` is set (CONNECT tunnel), or dials directly when
  the VM itself is on the tailnet.

## Request signing

Every API request except `/healthz` and the pairing handshake must carry:

| Header | Value |
|---|---|
| `X-MuseME-Timestamp` | Unix seconds when the request was signed |
| `X-MuseME-Nonce` | Random hex nonce, unique per request |
| `X-MuseME-Signature` | Base64 Ed25519 signature (see below) |

The signed string is five lines joined by `\n`:

```
<METHOD>
<path>
<timestamp>
<nonce>
<hex sha256 of body>
```

The agent verifies, in order: the signature against the stored public key
for the caller's role, timestamp freshness (**±120 s**), and nonce novelty
(recent nonces are remembered; a repeat is rejected as a replay). Failures
are audited and answered with `401` and no detail beyond a generic error.

**Roles.** Two keypairs exist: the *client* key (created at pairing, private
half on the Muse VM) and the *tray* key (created at setup, private half in
the tray's protected directory). Endpoints declare which roles may call them;
a client key cannot call tray endpoints (deciding its own approvals) and a
tray key cannot call client endpoints.

## Endpoints

| Method & path | Role | Purpose |
|---|---|---|
| `GET /healthz` | — (unsigned) | Liveness only; returns no state. Used by the watchdog. |
| `POST /v1/pair` | pairing token | Complete pairing: present the one-time token + new client public key; blocks until the user approves the tray popup. |
| `GET /v1/status` | client, tray | Version, mode (dev/read-only), paused, roots, uptime. |
| `POST /v1/fs/list` | client | List a directory inside a root. |
| `POST /v1/fs/read` | client | Read a file inside a root (base64 in JSON). |
| `POST /v1/fs/write` | client | Write a file inside a root (base64 in JSON; creates parent dirs). |
| `POST /v1/exec` | client | Run a command as `museme` (cwd must be inside a root; timeout; captured stdout/stderr/exit code). Sensitive commands wait for tray approval. |
| `POST /v1/session` | client | Session actions, discriminated by `kind`: `launch`, `exec_elevated`, `control_start`, `control_stop`, `screenshot`, `input`. Each is forwarded to the tray under the consent rules for that kind. |
| `GET /v1/session/pending` | tray | Tray polls for session requests awaiting consent/execution. |
| `POST /v1/session/result` | tray | Tray returns the outcome of a session request. |
| `GET /v1/approvals` | tray | Pending consent cards (exec/launch/clipboard/elevated/control/pair). |
| `POST /v1/approvals/decide` | tray | Post a card choice (`approve_once`…`ask_later`); legacy boolean = once-only. |
| `GET /v1/rules` | tray | Approval rules list + count/last-used (client cannot list/revoke). |
| `POST /v1/rules/revoke` | tray | Revoke one rule (`{id}`) or all (`{all:true}`). |
| `POST /v1/rules/clear-session` | tray | Tray-restart signal: drop session rules + snoozes. |
| `POST /v1/voice/inbox` | tray | Post a free-form voice transcript for Muse (memory-only, 30-min expiry). |
| `GET /v1/voice/inbox` | client | Muse polls pending/working voice requests. |
| `POST /v1/voice/ack` / `reply` | client | Muse marks working / answers (transcript deleted on reply). |
| `GET /v1/voice/replies` | tray | Undelivered replies + waiting/working counts. |
| `POST /v1/voice/delivered` / `cancel` | tray | Confirm reply shown (deletes item) / cancel pending. |
| `POST /v1/control` | tray | Set paused / mode / approvals-enabled / screen-control master toggle. |

Request/response bodies are JSON. Errors are `{"error": "..."}` with an
appropriate HTTP status; the client surfaces them verbatim and exits non-zero.

### Consent gate + flexible approval (v1.2)

Sensitive `exec`, `launch`, `clipboard_write`, `exec_elevated`,
`control_start` and pairing go through one agent-side gate. Hard
policy runs first (roots/protected/denylist/readonly/pause); then
exact-match remembered rules (`internal/rules`: category + path or
SHA-256 of the exact target, no wildcards, local `rules.json`,
session rules memory-only, always rules 30-day expiry, lifecycle
hash-chained in audit); only then does the tray show the
split-button card (approve once/session/always/1h/5 uses; deny
once/always/+pause/later; 800 ms guard; Esc = deny once).
Never-remember categories (elevation, delete, git push, screen
start, pairing, credential, outside roots, install) always card.
Responses carry `decision` (approved_once / approved_by_rule /
denied_once / denied_always / snoozed). Approved session requests
reach the tray `preapproved` and execute without a second card;
tray-local paths (voice fast-path) never set that flag.

### Session requests

Anything that must happen on the desktop goes through `POST /v1/session`:

1. Agent validates policy (not paused; not read-only for mutating kinds;
   launch path inside a root and an existing `.exe`/`.msi`; control master
   toggle on for `control_start`).
2. Consent-gated kinds card agent-side first (above); the approved
   request is queued preapproved and the tray picks it up via
   `/v1/session/pending`. Screenshot/input only inside an approved
   control session; fast defaults (1280/q60, fast motion), region
   crop, unchanged-frame hash, batch + verify in one request.
3. On approval the tray performs the action in the user's session —
   launching the process (elevated via `runas` → real UAC), running the
   elevated helper with output capture, or starting the control overlay —
   and posts the result back; the agent returns it to the client.

If the tray is not running (user logged out) or the user denies/ignores the
popup, the request fails closed: timeout = deny.

## Pairing flow

```mermaid
sequenceDiagram
    actor User
    participant Tray
    participant Agent
    participant Client as museme-client (VM)
    User->>Tray: "Pair a Muse"
    Tray->>Agent: request pairing token (tray role)
    Agent-->>Tray: token (single-use, 10 min)
    Tray-->>User: show code = addr + TLS fingerprint + token
    User->>Client: pair <code> (pasted via Muse chat)
    Client->>Client: generate Ed25519 keypair
    Client->>Agent: TLS (pin fingerprint from code), POST /v1/pair {token, public key}
    Agent->>Tray: pairing request pending
    Tray-->>User: popup: "Pair this Muse?" + key fingerprint
    User->>Tray: Approve (fingerprints match)
    Tray->>Agent: approve
    Agent->>Agent: store client public key, burn token
    Agent-->>Client: paired
    Client->>Client: save ~/.config/museme/client.json + key (0600)
```

Properties: the token alone is not enough (popup approval required), the
popup alone is not enough (a valid unexpired token is required), the code
expires in 10 minutes and works once, and the fingerprint in the code stops
a tailnet peer from impersonating the agent during pairing. Pairing a new
client replaces the previous client key. **Revoke** in the tray menu deletes
the stored client key; subsequent signed requests fail with `401`.

## Configuration and file locations

### Windows PC

| Path | Contents | Who can read |
|---|---|---|
| `%ProgramData%\MuseME\` | `museme-agent.exe`, `config.json`, TLS cert/key, `audit.log` | `museme` user + administrators |
| `%ProgramData%\MuseMETray\` | `museme-tray.exe`, tray private key | The interactive user + administrators |
| Shared root(s), default `%USERPROFILE%\MuseMEWorkspace` | Files Muse works on | User + `museme` (modify) |

Agent `config.json` fields: `listen` (`tailnet:8765`), `mode`
(`dev`/`readonly`), `roots` (shared folders), `protected` (extra refused
paths), `client_public_key`, `tray_public_key`, `paused`,
`approvals_enabled` (absent = enabled). The agent/tray directories are
always treated as protected regardless of `roots`.

### Muse VM

| Path | Contents |
|---|---|
| `~/.config/museme/client.json` | Agent address, pinned TLS fingerprint, key path |
| `~/.config/museme/client.key` | Ed25519 private key (base64 seed, mode `0600`) |

The client also accepts `-addr`, `-key`, `-fingerprint` flags to override the
config (used by tests and advanced setups). The `museme.sh`/`museme.ps1`
wrappers locate the binary and pass arguments through unchanged; they contain
no addresses or keys.

## Process, account, and session model

- **Agent**: scheduled task at boot, runs as local user `museme`
  (non-admin, no interactive logon needed). Owns the API, roots, exec, audit.
- **Tray**: scheduled task / startup entry at logon, runs in the user's
  interactive session. Owns popups, pairing UI, launch/elevated/control.
- **Exec** children run as `museme` in a non-interactive session with cwd
  inside a root. They cannot see or click the desktop.
- **Launch** children run in the user's session as the user (or elevated
  after UAC), so installers and GUI apps behave exactly as if double-clicked.
- **Elevated exec** runs through a short-lived helper started with `runas`;
  output is captured via files in a protected temp location and returned to
  the client. The command line is shown on the consent card and audited by
  hash only.

Localized Windows is supported: setup and scripts use well-known SIDs rather
than English account/group names.

## Screen control and overlay

- Master toggle in the tray menu, **off by default**, persisted across
  restarts. `control_start` is refused while it's off.
- Each session: consent popup, then a time-boxed session (client requests
  minutes; the tray enforces a cap and shows remaining time).
- Overlay: red border frame around the primary monitor, a status pill
  showing the current action label, and a **Stop** button. The overlay
  window is excluded from screen capture (`WDA_EXCLUDEFROMCAPTURE`), so
  screenshots show the desktop, not the frame.
- Cursor motion is human-like (eased path, slight overshoot/settle) rather
  than teleporting, which keeps hover menus and tooltips behaving.
- **Physical-input pause**: real mouse/keyboard activity pauses synthetic
  input immediately and shows "paused — you have control" in the pill;
  control resumes only after a quiet period or explicit user action.
- `screenshot` returns a JPEG (full quality, or `-fast`: quality 60,
  max width 1280). Screenshot bytes are never written to the audit log.
- `input` actions: `move`, `click` (button/count), `drag`, `scroll`,
  `type`, `key`, `wait`; `input-seq` runs a JSON array as one batch. Typed
  text is audited by length only. Every action can carry a `-label` shown
  in the pill so the user sees intent, not just motion.

## Audit log

Append-only file in the agent directory. Each record contains a timestamp,
event, detail, result, and the SHA-256 of the previous record (hash chain),
so edits or deletions are detectable with the agent's `audit-verify`
command. Redaction rules: typed text → length only; launch arguments →
omitted; elevated command → SHA-256 + length; screenshot content → never
logged. Authentication failures, denials, approvals, pairing, and revocation
are all recorded.

## Watchdog

The tray polls `GET /healthz`. If the agent is unreachable for ~60 s, the
tray restarts the agent's scheduled task, shows a balloon notification, and
logs to `watchdog.log`. Restarts back off and stop after a bounded number of
attempts so a genuinely broken install doesn't loop forever; the tray menu
can disable the watchdog. Setup grants the interactive user the minimal
task-control permission needed for this restart — not general admin rights.

## Setup steps (what the wizard does)

1. Verify Windows 10/11 x64 and that Tailscale is installed and connected;
   stop with instructions if not.
2. Ask for the shared folder (default `%USERPROFILE%\MuseMEWorkspace`);
   create it if needed.
3. Create local user `museme` (random password, non-admin, hidden from
   the logon screen).
4. Install agent/tray binaries into `%ProgramData%\MuseME\…` with ACLs:
   agent dir writable only by `museme`/admins, tray dir only by the
   user/admins. Generate TLS certificate and tray keypair; write config with
   the chosen root.
5. Grant `museme` modify access to the shared root(s) only.
6. Add the firewall rule: inbound TCP 8765 from `100.64.0.0/10` to the agent.
7. Register scheduled tasks: agent at boot (as `museme`), tray at logon
   (as the user), with restart-on-failure settings.
8. Start the tray and show pairing instructions.

Re-running setup is safe: it refreshes binaries/ACLs/firewall/tasks, keeps
the existing pairing and audit log, and lets the shared folder be changed.
