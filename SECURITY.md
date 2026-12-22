# Security Policy

MuseME gives an AI agent a real foothold on a real PC. That is the point of the tool, and it is also why security reports are taken seriously here.

## Reporting a vulnerability

Please **do not open a public issue** for a security problem.

- Use GitHub's private vulnerability reporting on this repository (**Security → Report a vulnerability**), or
- email the maintainer at the address listed on the repository owner's GitHub profile, with `MuseME security` in the subject.

Include: affected version, what an attacker gains, and steps to reproduce (a proof of concept against your own machine is ideal). You should get an acknowledgement within a few days. Please give a reasonable window to fix before disclosing publicly; credit will be given in the changelog unless you prefer otherwise.

## Supported versions

| Version | Supported |
|---|---|
| 1.2.2 | ✅ (current stable; Windows voice beta, Android v0.4.4 alpha) |
| 1.0.0 | ✅ |
| 1.0.0-rc1 | ❌ — upgrade |
| pre-1.0 private builds | ❌ — upgrade |

## Security model in brief

MuseME is designed so that **no single network position is enough** to control your PC. An attacker needs all of: a place on your tailnet, the paired client's private key, and — for anything sensitive — your click on a popup.

- **Network**: the agent listens only on the Tailscale interface (port 8765); setup adds a Windows Firewall rule allowing only the CGNAT range Tailscale uses (`100.64.0.0/10`). There is no public-internet listener and no port forwarding.
- **Transport**: TLS with a self-signed certificate, pinned by SHA-256 fingerprint on the client. A mismatch is a hard failure; there is no "continue anyway".
- **Authentication**: every request is signed with the paired Ed25519 private key over `method`, `path`, `timestamp`, `nonce`, and the SHA-256 of the body (`X-MuseME-Timestamp`, `X-MuseME-Nonce`, `X-MuseME-Signature` headers). Timestamps outside ±120 s and replayed nonces are rejected. The tray has its own separate key and role; a client key cannot impersonate the tray, and vice versa.
- **Pairing**: the tray issues a single-use token inside a code that expires after 10 minutes. Pairing completes only after you approve a popup showing the requesting key's fingerprint. Revoking in the tray invalidates the key immediately.
- **Least privilege**: file and exec operations run as a dedicated non-admin local user (`museme`) and are confined to the shared root folder(s) chosen at setup. The agent/tray install and config directories are ACL-protected and refused as file targets even inside a root.
- **Consent (flexible, v1.2)**: sensitive commands, session launches, clipboard sets, every elevated action, and every screen-control session go through the consent card (800 ms anti-misclick guard on every approve choice, `Esc` = deny once, Enter never approves, timeout denies). You may remember an *exact* thing (approve session/always/1 hour/next 5 uses, or deny always): rules are exact-match only (category + path or SHA-256 of the exact command/clipboard text/launch args — no wildcards), stored only on the agent (`rules.json` in the protected install dir, never synced), session rules die on tray/agent restart, always rules expire after 30 days, and every creation/use/expiry/revocation is hash-chained in the audit log. Tray *Approval rules* lists and revokes them (one/all); rule count + last-used show in tray status. **Never remembered, hard-coded:** elevation/UAC, delete, git push/destructive git, screen-control start, pairing, credential access, anything outside approved roots, software install — fresh click every time, allow or deny. Rules are checked only after hard policy (roots, protected paths, denylist, readonly, pause), so a rule can skip a card, never a boundary. Turning sensitive-command popups off in the tray still enforces deny rules/snoozes; launch/clipboard/elevated/control/pairing always card. Notification/balloon and MessageBox fallback are once-only and cannot create rules. Elevation additionally requires a real Windows UAC approval on the secure desktop, which MuseME cannot click.
- **Screen control**: off by default (tray master toggle), per-session approval, visible red frame/pill/Stop overlay plus cursor activity capsule excluded from captures, automatic pause on physical mouse/keyboard input. Activity/input labels are shown on screen, bounded (≤120/≤80 chars, no control characters) and audited as length + SHA-256 only, never in clear; setting activity requires an active control session. See docs/CONTROL.md.
- **Audit**: append-only, hash-chained log of requests and decisions. Typed text, launch arguments, and elevated command lines are recorded as length/hash only, never in clear.
- **Downloads**: Setup's assisted Tailscale install fetches only the official installer over HTTPS and verifies its Authenticode signature publisher contains "Tailscale" before executing it; any verification failure aborts with manual guidance. Auto-update downloads come only from the configured GitHub repo's releases over HTTPS, the Setup exe is SHA-256-verified against that release's `SHA256SUMS`, the hash is shown on the consent card, and nothing installs without your click or ever downgrades.
- **Voice (v1.2 free-form inbox)**: push-to-talk only (no wake word/always-listening), local recognition only with no cloud fallback. The transcript is forwarded to the paired Muse through a memory-only agent inbox (30-min expiry, deleted after reply/cancel/delivery, audit length+hash only) and interpreted naturally; only stop/pause/status execute locally. The 1.2.2 latency flow changes timing, not authority: the speaking alert only prewarms Muse, partial transcripts only prepare an intent (no side effects, no consent card), only the final transcript is executed, duplicate session events are deduped to one execution, and the instant on-device ack is neither consent nor execution. Voice is not authentication and can never approve consent, create/use an approval rule, elevate or bypass gates — a transcript saying "approve" is inert text, and whatever Muse attempts still faces master toggles, consent cards and UAC. Spoofed/replayed/other-person speech can at most ask Muse to try something gated. Mic records only between press and stop/Esc/timeout; temp audio deleted. See docs/VOICE.md.
- **Kill switches**: pause everything or switch to read-only from the tray; revoke pairing to invalidate the client key; stop the scheduled tasks to remove the agent entirely.

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) and [docs/THREAT_MODEL.md](docs/THREAT_MODEL.md) for detail.

## What MuseME does NOT protect against

Be clear-eyed about the boundaries:

- **A compromised paired Muse / stolen client key.** Whoever holds the private key *is* the client as far as the agent is concerned. They get file/exec access inside your roots as the `museme` user without further popups (sensitive actions still prompt). Protect the VM, and revoke from the tray the moment you suspect anything.
- **Prompt injection.** Muse reads files, web pages, and screenshots. Malicious content can try to talk it into running commands or clicking things. MuseME's consent popups and root scoping limit the blast radius, but they do not make an injected instruction impossible — read popups before approving, especially elevated ones.
- **Malware already running as you (or as admin) on the PC.** Local malware in your session can click popups, read the screen, or replace binaries. MuseME assumes your Windows account and OS are trustworthy.
- **Physical access.** Someone at the keyboard can approve popups, pair their own client, or uninstall everything. Lock your PC.
- **A compromised tailnet account.** If an attacker joins your tailnet, they can *reach* the agent port — but they still need the client key to do anything, and pairing still needs your popup approval. Keep Tailscale MFA on and ACLs tight anyway.
- **What Muse does with data it legitimately reads.** Files in your shared roots and screenshots from control sessions go to Muse. Don't put secrets in the shared folder, and close private windows before a control session.
- **Denial of service.** A tailnet peer can flood the port; the agent will stay up (watchdog), but availability against a hostile tailnet member is not a design goal.

## Hardening tips

- Share the narrowest folder that works — a dedicated workspace, not your whole profile or drive.
- Leave screen control **off** except while you actively want it.
- Keep Tailscale ACLs restrictive: only your Muse VM needs to reach the PC's port 8765.
- Review the audit log occasionally (tray → open audit log; verify the chain).
- Keep Windows and Tailscale updated; re-run setup after major upgrades to refresh ACLs/firewall.
