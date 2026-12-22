# MuseME Threat Model

MuseME deliberately gives an AI agent hands on a Windows PC. This
document is explicit about what is being protected, from whom, how, and —
just as importantly — what residual risk the user accepts by installing it.
Read it before pairing. Summary version: [../SECURITY.md](../SECURITY.md).

## Assets

| Asset | Why it matters |
|---|---|
| Files inside the shared root(s) | Source code, documents, build artifacts Muse works on; read/write by design |
| Files **outside** the roots | Everything else on the PC — must stay unreachable via the API |
| Command execution as `museme` | Builds/tests by design; a foothold if abused |
| The user's desktop session | Launch, screenshots, synthetic input — the most sensitive capability |
| Administrator rights | Only via per-action popup + UAC; never ambient |
| Client private key (Muse VM) | Bearer of client identity; theft = impersonation until revoked |
| Tray private key (PC) | Decides approvals; theft = consent forgery |
| Pairing token (10 min) | Bootstraps trust; must be single-use and short-lived |
| Audit log integrity | The user's record of what happened |
| Screen contents | Whatever is visible during a control session goes to Muse |

## Adversaries

1. **Tailnet peer** — another device (or a compromised one) on the same
   tailnet that can reach the PC's port 8765 but holds no keys.
2. **Stolen client key** — attacker exfiltrates `~/.config/museme/client.key`
   from the Muse VM (or compromises the VM/Muse account) and can sign
   requests as the paired client.
3. **Prompt injection** — malicious content Muse reads (file, web page,
   screenshot, issue text) tries to make Muse itself issue harmful commands,
   launches, or clicks. The requests are legitimately signed; the intent is
   the attack.
4. **Local malware as the user** — code already running in the user's
   Windows session (or worse, as admin).
5. **Physical attacker** — someone at the keyboard of an unlocked PC.
6. **Network attacker off-tailnet** — LAN/internet host trying to reach the
   agent directly.

## Mitigations

### Against the off-tailnet and tailnet-peer attackers

- Agent binds only to the Tailscale address; firewall allows inbound 8765
  only from `100.64.0.0/10`. Off-tailnet hosts cannot reach the port at all.
- TLS with client-side fingerprint pinning: a peer cannot impersonate the
  agent to the client, and cannot MITM a paired connection.
- Every request needs a valid Ed25519 signature from the paired client key
  (or tray key for tray endpoints). A peer without a key gets `401` for
  everything except `/healthz` (liveness only, no state) and the pairing
  endpoint (which additionally needs the token + user popup).
- Anti-replay: ±120 s timestamp window plus remembered nonces, so a captured
  request cannot be re-sent later.
- Role separation: client and tray keys are distinct; neither can call the
  other's endpoints, so a client cannot approve its own sensitive actions.

### Against a stolen client key

This is the sharpest edge, and the design limits rather than eliminates it:

- The key only grants what the client role grants: file access **inside the
  roots**, exec as the **non-admin** `museme` user with cwd inside a
  root. It does not grant the user's files, the desktop, or admin rights.
- Sensitive commands, launches, elevated exec, and control sessions still
  require a human click on the PC (plus UAC for elevation). A key thief
  operating while the user is away gets denials by timeout.
- Agent/tray install and config directories are ACL-protected and refused as
  file targets, so the key cannot be used to rewrite config, swap binaries,
  or read the tray key — i.e. cannot escalate itself into the tray role.
- **Revoke** in the tray invalidates the key instantly; the audit log shows
  what was done with it. Pause/read-only switches cut access without
  unpairing.
- Key file is `0600` on the VM and never transmitted; only signatures cross
  the wire.

Residual: until revoked, a stolen key can read/write/exec inside the roots
without popups. Treat the shared folder accordingly — no secrets in roots.

### Against prompt injection

MuseME cannot distinguish "Muse decided" from "Muse was tricked"; it
can only bound the consequences and keep a human in the loop for the
dangerous parts:

- Root scoping + non-admin exec bound silent damage to the workspace.
- Sensitive-command policy forces a popup showing the **exact command** for
  the categories most useful to an attacker (services, registry, network,
  credentials, outside-root paths).
- Launch/elevated/control always popup; elevated also needs UAC on the
  secure desktop, which injected content cannot click.
- Screen control is off by default, time-boxed, visibly framed, labelled
  per action, and pauses on physical input — a human watching can stop it.
- The consent card's 800 ms approve guard, `Esc`-deny, and deny-on-timeout
  reduce click-through mistakes; the card shows reasons/labels Muse
  supplied so mismatches are visible.
- Hash-chained audit log (with typed text/args/elevated commands redacted)
  gives after-the-fact forensics.

Residual: injection that stays inside "normal dev work" (e.g. editing a
source file in the root to add a backdoor) is indistinguishable from
legitimate work. Review diffs; use version control; don't approve popups you
didn't expect.

### Against local malware as the user / physical attacker

Out of scope, honestly: malware in the user's session can click consent
popups, screenshot the screen itself, read the tray key, or replace
binaries; a person at an unlocked keyboard can pair their own client or
uninstall. MuseME assumes the Windows account, OS, and physical
environment are trusted. Standard hygiene applies: lock the PC, keep
Windows updated, don't run untrusted software.

### Pairing threat analysis

Pairing is the moment trust is created, so it requires **two independent
factors**: possession of the code and a human approval.

- The code contains address + TLS fingerprint + single-use token, expires
  in **10 minutes**, and is burned on first use (success or failure of the
  approval).
- The fingerprint in the code means the client pins the real agent before
  sending anything; a tailnet peer racing to impersonate the agent fails
  the pin check.
- The token alone doesn't pair: the tray popup shows the requesting key's
  fingerprint and a human must approve. An attacker who sees the code
  (shoulder-surfed, leaked in a screenshot) still needs the user to approve
  a popup they didn't initiate — and the fingerprint won't match the one
  their real client printed.
- Conversely, a popup alone doesn't pair: without a valid unexpired token
  the request never reaches the popup, so a tailnet peer can't spam pairing
  prompts.
- Pairing replaces any previous client key, so re-pairing is also the
  recovery path after a suspected key theft (revoke first if you can).

Residual: if the user pastes the code somewhere public *and* approves an
unexpected popup within 10 minutes, an attacker pairs. The UI mitigates by
showing the fingerprint and warning that the code is a password; user
attention is the final control.

### Download & update threats

Two flows fetch executables from the network; both are consent-gated and
verified, and neither is silent:

- **Assisted Tailscale install (Setup)**: downloads only
  `https://pkgs.tailscale.com/stable/tailscale-setup-latest.exe` (HTTPS,
  redirect hosts constrained), then verifies the Authenticode signature is
  valid and the signer contains "Tailscale" before executing. A compromised
  download path or MITM that cannot produce a valid Tailscale signature
  fails closed with manual-install guidance. Residual: trust in Tailscale's
  signing key and Microsoft's root program, same as installing Tailscale
  manually.
- **Auto-update (tray)**: disabled until `update_repo` is configured.
  Checks read release metadata from the GitHub API over HTTPS; the consent
  card shows the new version and the exact SHA-256 from the release
  `SHA256SUMS`; the downloaded Setup is hashed and compared before launch,
  and versions <= current are refused (anti-rollback). Residual: the trust
  anchor is the GitHub repo/release itself — a compromised repo could ship
  a matching exe+sums pair, which is why install still needs the user's
  click, the hash is shown for out-of-band comparison, and code signing
  (docs/SIGNING.md) remains on the roadmap.

## Residual risks accepted by installing

1. **Workspace exposure**: anything in the shared roots is readable/writable
   by the paired Muse — and by anyone who steals its key, until revoked.
2. **Exec as `museme`**: non-admin, but still code execution on the PC;
   a kernel/driver exploit chain from there is Windows' problem, not
   prevented here.
3. **Consent fatigue**: popups only work if read. Flexible approval
   (exact-match remembered rules, deny-always, snooze) reduces card
   volume so the remaining cards matter; never-remember categories
   still card every time. Residual: a remembered exact command is
   only as safe as its exactness — same command, different context
   (exec rules bind command+cwd; launch rules bind path+args).
4. **Screenshot privacy**: control sessions send screen images to Muse;
   notifications and private windows included.
5. **Availability**: a hostile tailnet peer can flood the port; the watchdog
   keeps the agent alive but this is not a DoS-hardened service.
6. **Voice spoofing / false triggers** (v1.2 free-form inbox):
   push-to-talk only, visible listening state, "Sent to Muse"
   shows the transcript, cancel in tray menu. Voice never approves,
   creates/uses rules, or elevates; a spoofed utterance can only
   ask Muse to attempt something that still faces consent
   cards/UAC/master toggles. Residual: someone in earshot during
   your push-to-talk window can dictate an instruction Muse may
   act on within already-approved scope (roots, remembered rules,
   active control session) — review Muse's voice replies. Mic
   privacy: local STT only, no cloud fallback, temp audio deleted,
   transcript memory-only in the inbox (30-min expiry) and
   hash-only in audit.
7. **Unsigned binaries** (rc1): releases ship `SHA256SUMS`; verify them.
   Code signing is on the roadmap.

## Assumptions

- Tailscale itself is trustworthy and the tailnet is not shared with
  untrusted parties; MFA is on for the Tailscale account.
- The Muse VM and account are reasonably secured; the client key's safety
  is bounded by theirs.
- Windows, UAC, and ACLs behave as documented; the `museme` account has
  no privileges beyond the roots.
- The user reads consent popups and treats the pairing code as a password.
