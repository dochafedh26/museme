# MuseME for Android — Plan

**Let your Muse work on your phone too — over your private tailnet, with your consent.**

Status: **plan only, no code yet.** Windows MuseME 1.0.0-rc2 is the reference
product; this document designs the Android companion reusing the same
protocol, pairing, and consent model. Written 2026-12-21. Platform facts
were checked against current Android/Play documentation; sources are in the
appendix. Re-verify Play policy before any store submission — it changed as
recently as January 2026 in exactly the area that matters here.

> MuseME is an independent community project, not affiliated with Meta.
> Android is a trademark of Google LLC; Tailscale is a trademark of
> Tailscale Inc.

---

## 1. Vision and use cases

Windows MuseME gave Muse hands on the PC: files in a shared folder,
builds, installs, supervised screen control. The phone is the other half
of a developer's life, and it is where Hafedh already talks to Muse.
Android MuseME makes the phone a second paired device:

- **"Check the clinic app on my phone"** — Muse launches the app, looks at
  the screen (with consent), taps through a flow, reports what it sees.
  Real-device acceptance testing without Hafedh narrating screenshots.
- **Files both ways** — drop an APK, a PDF, a log into the phone's shared
  folder from the Muse VM; pull a screenshot, a recording, an exported
  file back. No cables, no Drive round-trip.
- **Notifications triage** — "anything urgent?" Muse reads active
  notifications (only if Hafedh granted notification access), summarizes,
  and can reply through a notification's own reply action when asked.
- **Clipboard bridge** — copy on PC, ask Muse to put it on the phone
  clipboard (write works from background; read is foreground-only, §5).
- **Device state** — battery, storage, network, installed app versions:
  "is the new build actually installed on my phone?" answered directly.
- **Guided phone tasks** — open Settings to the exact screen, fill a form
  Hafedh dictates, drive an installer/first-run wizard, supervised with
  the same red frame as Windows.

Non-goals, stated plainly: no silent/ambient surveillance, no reading other
apps' private data, no bypassing banking/secure screens, no root required,
no Play-Store-first strategy (§8), not a remote-desktop replacement.

## 2. Architecture — same protocol, second device

Reuse is the whole point. The phone runs an **agent** speaking the exact
MuseME protocol the Windows agent speaks; the existing `museme-client`
on the Muse VM talks to it unchanged except for device selection.

```mermaid
flowchart LR
    subgraph VM["Muse VM (Linux)"]
        Muse["Muse"] --> Client["museme-client<br/>one keypair per device"]
    end
    subgraph PC["Windows PC"]
        WAgent["museme-agent.exe :8765"]
    end
    subgraph Phone["Android phone"]
        AAgent["MuseME app<br/>foreground service, TLS :8765"]
        Consent["Consent activity +<br/>persistent notification"]
        A11y["AccessibilityService<br/>(Tier 2, user-enabled)"]
        AAgent <--> Consent
        AAgent <--> A11y
    end
    Client -->|"Tailscale, pinned TLS,<br/>Ed25519-signed requests"| WAgent
    Client -->|"Tailscale, pinned TLS,<br/>Ed25519-signed requests"| AAgent
```

What carries over unchanged:

- **Transport**: tailnet-only. The agent binds its HTTPS listener so it is
  reachable on the phone's Tailscale address (`100.64.0.0/10`); nothing is
  exposed to LAN/internet. Android has no per-app firewall, so the bind +
  signature check are the boundary (see §6 for the LAN caveat).
- **Pairing**: identical flow. App shows a single-use code (address, TLS
  fingerprint, 128-bit token, 10-minute expiry); user pastes it to Muse;
  client generates an Ed25519 keypair, connects pinned to the fingerprint,
  presents token + public key; phone shows a confirmation screen with the
  key fingerprint; approve = paired, token burned either way.
- **Signed requests**: every request Ed25519-signed over method, path,
  timestamp, nonce, body hash; ±120 s window, nonce anti-replay, role
  separation (client key vs local consent surface — on Android both live
  in one app, so role separation becomes "network requests can never
  approve themselves", enforced in code and audited).
- **Audit**: hash-chained log on-device, same redaction rules (typed text
  and reply text by length/hash only, screenshots never stored).
- **Pause / read-only / revoke**: same switches, in the app and in the
  persistent notification.

What is new:

- **Multi-device client config.** Today the client holds one pairing.
  Android forces the issue Windows roadmap already lists: config becomes a
  list of devices `{name, addr, fingerprint, key, platform}`; commands
  take `-device <name>` (default: the only/first device, so existing
  Windows usage doesn't break). Pairing code gains a `platform` field so
  the client and skill know which capability set to expect.
- **Device naming.** At pairing, the phone proposes its model name
  (e.g. "K13 Pro Turbo"); user can rename in app ("Hafedh phone").
  `status` reports name + platform + tier capabilities, so Muse always
  knows which device it is touching and what it may ask for.
- **Capability negotiation.** `status` returns a capability map
  (`files`, `launch`, `notifications`, `control`, `screenshot`,
  `clipboard_read`, `shell`…) reflecting which Android grants are
  currently on. Muse must check capabilities, not assume — grants can be
  revoked in Settings at any time, and the agent reports that honestly
  instead of failing mysteriously.
- **Foreground service as the agent host.** Android kills background
  processes; a listening agent must be a foreground service with a
  persistent notification. That notification is a feature, not a tax: it
  is the always-visible "MuseME is listening" indicator with Pause /
  Revoke actions — the tray icon's Android equivalent. Service type:
  `specialUse` (with declared subtype) for the listener, plus
  `mediaProjection` type during capture sessions; Android 14+ requires a
  declared type per foreground service, and `dataSync` is wrong here
  (6 h/24 h cap on Android 15+, cannot start from boot). Starting the
  service from background/boot is restricted on Android 12+/15+, so the
  honest model is: user opens app once after reboot (or taps the
  notification / a Quick Settings tile) and it stays up; auto-start is
  best-effort per OEM, never promised.

## 3. Capability matrix by tier

Tiers are about **what the user must grant**, mirroring how Android itself
escalates. Tier 1 works on install; Tier 2 needs deliberate Settings
grants; Tier 3 is optional power-user territory. Every tier is off until
paired, and pause/revoke cut all of them.

### Tier 1 — no special permission (install + pair + Tailscale)

| Capability | How | Limits |
|---|---|---|
| Pairing, status, pause/revoke | App UI + protocol | One paired Muse per device (v1) |
| Shared folder list/read/write | Storage Access Framework: user picks a folder once (`ACTION_OPEN_DOCUMENT_TREE`), app keeps a persistable URI grant | Only that tree; no other app's files; SAF is slower than raw paths, fine for documents/APKs/logs |
| App launch | PackageManager launch intents | Background-activity-launch restrictions: launching another app while MuseME is backgrounded may be blocked unless overlay permission or a visible window; design assumes consent activity/notification tap brings MuseME forward first |
| Device info | Build/BatteryManager/StorageStats APIs | No identifiers beyond model/Android version; no IMEI/serial |
| Clipboard **write** | ClipboardManager | Writing is not focus-restricted the way reading is |
| Clipboard **read** | ClipboardManager | **Foreground only**: since Android 10, only the focused app or default IME can read; background reads return null. So "read my clipboard" = Muse asks, app comes to foreground (notification tap), reads, reports. No silent clipboard monitoring, ever |
| Open URL / share intent | Intents | User-visible by construction |
| File receive (push to phone) | Write into SAF folder + notification | Same folder scope |

### Tier 2 — user-granted in Settings (each separate, each revocable)

| Capability | Grant | Limits |
|---|---|---|
| Notifications read + reply | Notification access (`NotificationListenerService`), enabled in Settings | Device-wide grant (Android has no per-app subset — filtering is MuseME's own choice and must be auditable); can read active notifications and fire their actions incl. RemoteInput quick-reply; sensitive content (e.g. OTPs) may be hidden by the system on newer Android — never depend on reading codes, never forward them |
| Tap / swipe / type / gestures | AccessibilityService, enabled in Settings | `dispatchGesture` + node actions (`ACTION_CLICK`, `ACTION_SET_TEXT`); typing into fields via accessibility, not a fake keyboard; some apps block accessibility interaction; password fields are not readable |
| Screen reading (node tree) | Same AccessibilityService | Structured UI tree (text, bounds, clickable) — often better than screenshots for Muse: cheaper, exact coordinates. Screenshot still needed for canvas/games/images |
| Screenshot | MediaProjection, **per-session system consent dialog** | Android 14+: consent intent is single-use, one `createVirtualDisplay` per token, must re-ask every session; user may share a single app instead of whole screen (respect that choice, report scope in status); `FLAG_SECURE` windows (banking, DRM, some clinic apps) capture as black — by design, never worked around |
| Red frame overlay | Display over other apps (`SYSTEM_ALERT_WINDOW`) | Frame + pill + Stop drawn as overlay; must exclude itself from capture where possible, else hide-around-capture like Windows fallback; overlay also grants background-launch exemption, which is why it stays Tier 2 |
| Physical-input pause | Accessibility events / gesture interruption | User touching the screen during control pauses Muse's input (Windows parity: amber state, ~10 s) |

### Tier 3 — optional Shizuku shell (power users, off by default)

Shizuku gives approved apps an ADB-shell identity (UID 2000) without root,
started via Wireless debugging on Android 11+ (pair once, restart after
each reboot; no computer needed). With it, MuseME could offer a
**shell exec** endpoint (`exec` parity with Windows, shell-user scope):
package management (`pm list/install` of user APKs), `dumpsys` diagnostics,
settings reads, input injection fallback, logcat tail for debugging own
apps. Limits stated honestly: shell is not root — cannot read other apps'
private data, cannot modify system, permissions vary by Android version;
Shizuku must be re-started after reboot; it is a third-party dependency
the user installs and authorizes separately. Tier 3 commands that mutate
state get the same consent treatment as Windows sensitive exec. Root is
explicitly **not** a tier: MuseME will not require or use root.

## 4. Consent and security model — Windows concepts mapped

| Windows MuseME | Android MuseME |
|---|---|
| Tray icon + menu | Persistent foreground-service notification + app home screen (Pause / Read-only / Revoke / Pair) |
| Consent popup card | Full-screen consent **activity** (dark card design reused) brought forward by high-priority notification; Approve disabled 800 ms, deny default, countdown = deny. Background activity launch rules mean the notification tap is the reliable path — design for "tap to review", not magic popups |
| Sensitive-exec popup | Same card for Tier 3 mutating shell commands, notification reply, clipboard read, app launch while locked |
| UAC (real OS elevation) | **No equivalent — honest gap.** Android has no per-action admin prompt for normal apps. The substitutes are the OS grants themselves (accessibility, notification access, MediaProjection dialog, Shizuku authorization), each granted by the user in Settings and revocable there. MuseME must never claim "elevated" on Android |
| Screen-control master toggle | In-app toggle (default OFF) **plus** AccessibilityService enabled **plus** per-session MediaProjection consent. Three locks, all user's |
| Red frame + pill + Stop | Overlay frame + pill (overlay permission) or, without it, persistent notification with Stop action + in-app banner. Stop always reachable |
| Physical-input pause | Touch during control session pauses input, amber pill |
| Non-admin `museme` user + roots | App sandbox + SAF folder scope; no other app's data reachable at Tier 1–2 |
| Firewall tailnet-only | Bind + signature auth; caveat below |
| Watchdog restarts agent | Foreground service + OEM battery exemptions; Android may still kill it — client reports "device unreachable", never fakes status |
| Revoke in tray | Revoke in app/notification; key invalid immediately; also Settings grants remain user's to withdraw |

Android-specific threats and answers:

- **LAN peer reaching the port.** No per-app firewall: if the listener
  binds all interfaces, a LAN host could knock. Mitigations: bind
  specifically to the Tailscale interface address when detectable
  (re-bind on address change, like tray IP refresh), Ed25519 signature on
  every request (knocking without the key gets 401), pairing endpoint
  needs token + on-device approval, rate-limit + audit auth failures.
  Residual: port visible on LAN if bind-to-tailnet fails — fail closed:
  if no tailnet address, don't listen, show "Tailscale not connected".
- **Stolen client key / prompt injection.** Same as Windows threat model:
  bounded by tier grants, consent for sensitive actions, pause/revoke kill
  switch, audit forensics. Sharper on phone: notifications and screen
  contents are more personal than a dev folder — Tier 2 defaults and
  per-capability toggles in app (e.g. notifications on, control off) let
  the user scope precisely. Notification **reply** and clipboard read
  always consent-card in v1; relax only by explicit user setting.
- **OTP / sensitive notifications.** MuseME must not read, forward, or
  type one-time codes, passwords, or payment confirmations, even if a
  notification exposes them; system redaction on newer Android helps but
  policy is ours: filter-and-refuse categories in code + skill rules.
  This mirrors the Windows rule of never handling credentials.
- **Secure apps.** `FLAG_SECURE` black capture is respected, reported as
  "secure window — cannot see", never circumvented (no accessibility
  text-scraping of secure windows as a workaround).
- **Lock screen.** No control, no screenshot, no launch while locked;
  requests queue as notifications or deny on timeout. Biometric/PIN is
  the user's alone, like UAC secure desktop.
- **Local malware / physical access.** Out of scope, same as Windows:
  malware with accessibility can click consent; unlocked phone in hand
  can pair/revoke. Assume device + account trusted, screen lock on.

## 5. Platform constraints that shape the design

- **MediaProjection consent is per session** (Android 14+ single-use
  token). A control session therefore always starts with the system
  dialog on the phone — Muse cannot start seeing the screen silently,
  which is exactly the consent story we want. Single-app sharing is
  offered by the system; if user picks one app, Muse sees only that app.
- **Accessibility is powerful and Play-sensitive** (§8). Technically:
  gestures + node actions cover tap/swipe/type/scroll/back/home/recents;
  node tree gives text+bounds; performance is fine for supervised tasks,
  not for 60 fps remote control. Coordinate space = display pixels,
  reported with density in status; screenshots downscaled like Windows
  (`-fast` q60/1280) for token economy.
- **Clipboard read is foreground-only** (Android 10+). Tier 1 design
  accepts the tap-to-foreground flow; no IME trick, no logcat trick.
- **Background limits.** Foreground service with persistent notification
  is the only honest always-listening model. Doze, app standby, and OEM
  battery managers (ColorOS on Hafedh's K13 Pro Turbo is aggressive:
  background activity + auto-launch switches, recents lock) can freeze or
  kill it; onboarding must walk the user through battery exemption +
  OEM switches, and the app must detect "I was killed" gaps in audit.
  Tailscale itself is a VPN service: one VPN slot on Android, always-on
  VPN + unrestricted battery recommended, some battery cost is real.
- **Sideload restricted settings.** On Android 13+, sideloaded apps have
  accessibility/notification-access switches greyed out until the user
  taps App info → ⋮ → "Allow restricted settings" and confirms with
  screen lock. Onboarding must teach this step explicitly, or Tier 2
  looks broken. This is a deliberate Android anti-malware gate; we
  document it, never circumvent it.

## 6. Distribution — GitHub APK first, Play only if policy allows

Current Play policy (checked 2026-12-21) is the decisive constraint:
AccessibilityService use is permitted broadly **but** automation must be
narrow and clearly understood, and Play **prohibits** using the
Accessibility API for "an app that autonomously initiates, plans, and
executes actions or decisions" — which is a fair description of an AI
agent driving the phone, even supervised. Non-disability apps also need
prominent in-app disclosure, affirmative consent, a Play Console
declaration with video, and listing disclosure; `isAccessibilityTool`
must not be claimed. Notification access and foreground-service types
need their own declarations. A Play submission of full MuseME would
likely be rejected or removed, and account risk is not worth it.

Therefore:

- **Primary: GitHub Releases APK** (signed with our key, SHA-256 in
  `SHA256SUMS` like Windows Setup), sideloaded by developers — our actual
  audience. In-app update check with consent + checksum verification,
  same as Windows tray; never silent install (Android requires user
  confirmation for sideloaded updates anyway).
- **Possible later: Play "companion-lite"** without AccessibilityService
  (Tier 1 only: pairing, files, launch, device info) if demand appears,
  with declarations done properly. Decision deferred; do not let Play
  shape the full product.
- F-Droid is a maybe (reproducible build + no proprietary deps if Kotlin
  native); note as open decision.

## 7. Tech choice — Kotlin native (recommended)

**Recommendation: Kotlin + Jetpack Compose, single-module native app.**

Why: everything hard here is Android-platform surface —
AccessibilityService, MediaProjection, NotificationListenerService,
foreground-service types, SAF, overlay windows, Shizuku API (Kotlin/Java
library). Native gives direct API access, smallest APK, no bridge
fragility, and Compose reuses the consent-card design language. Crypto
(Ed25519, TLS pinning) via platform/Conscrypt + a vetted Ed25519
implementation; HTTP server minimal embedded (e.g. NanoHTTPD-class or
Ktor server) bound to tailnet address; JSON protocol shared by spec with
Windows, contract-tested against the Go client.

Flutter alternative: Hafedh's stack, faster UI iteration, one codebase if
iOS ever matters (it mostly doesn't — iOS forbids this entire category).
But every Tier 2/3 feature becomes platform-channel Kotlin anyway, the
accessibility/media-projection lifecycle in a Flutter engine adds failure
modes (engine death = agent death), and background/foreground-service
behavior is harder to reason about. If Hafedh prefers Flutter for speed,
the fallback is Flutter UI + Kotlin services — acceptable, but native is
the cleaner engineering call and the skill/docs stay identical either way.

Min Android version: **Android 11 (API 30)** recommended (wireless
debugging/Shizuku, scoped storage maturity, MediaProjection behavior);
target latest stable. Test device: Hafedh's K13 Pro Turbo (ColorOS) —
if it survives ColorOS battery management, most OEMs will behave.

## 8. Phased roadmap

Effort = focused dev days for one developer (Medev building, Hafedh
accepting on device), excluding Play/store work.

### v0.1 — Companion (Tier 1) · ~5–8 days
Pairing (same code flow), multi-device client config + `-device`,
foreground-service agent with persistent notification, status/capabilities,
SAF shared folder list/read/write, app launch, device info, clipboard
write + foreground read, pause/read-only/revoke, audit log, onboarding
(Tailscale check, battery exemption guidance), GitHub APK release +
checksum update check.
*Acceptance on K13 Pro Turbo:* fresh install → pair with Medev in <2 min;
`status -device phone` correct; push APK + PDF to shared folder, pull log
back; launch clinic app; clipboard write then paste in another app;
pause blocks requests, revoke kills key; agent survives screen-off 1 h
with ColorOS switches set, and reports honestly when killed without them.

### v0.2 — Control (Tier 2) · ~7–10 days
Notification access (read + consent-gated reply), AccessibilityService
(node tree, tap/swipe/type/scroll/back/home), MediaProjection screenshot
per session, control session lifecycle (master toggle, consent card,
countdown, red overlay frame + Stop, physical-input pause), restricted-
settings onboarding, capability reporting per grant.
*Acceptance:* enable grants via guided flow incl. "Allow restricted
settings"; control-start → system capture dialog → red frame visible,
screenshot excludes overlay, tap/type in a test app, user touch pauses,
Stop ends; notification summary + approved reply delivered; secure app
captures black and is reported as such; lock phone → requests deny/queue,
no control; revoke accessibility in Settings → capability drops in status.

### v0.3 — Shizuku shell (Tier 3) · ~3–5 days
Shizuku detection/authorization flow, `exec` endpoint shell-scope with
sensitive-command consent card + denylist (no credential paths, no
`pm clear`/uninstall without explicit consent category), `dumpsys`/logcat
helpers, audit parity with Windows exec.
*Acceptance:* Shizuku started via wireless debugging, authorized once;
`exec 'pm list packages'` returns; mutating command shows consent card,
deny blocks; reboot phone → Tier 3 reports unavailable until Shizuku
restarted, Tiers 1–2 unaffected.

Later candidates (not committed): multiple paired Muses, per-app
notification allowlist UI, Quick Settings tile, Wear OS, Play lite build,
F-Droid.

## 9. Risks and open decisions for Hafedh

Risks:
1. **Play policy** kills store distribution for Tier 2 — accepted,
   sideload-first (§6). Re-check policy before any submission.
2. **OEM battery killers** (ColorOS first) may make "always reachable"
   flaky; onboarding + honest status mitigate, cannot eliminate.
3. **Consent fatigue on phone** is worse than PC (smaller screen, more
   personal). Defaults must stay conservative; reply/clipboard/control
   consent every time until Hafedh says otherwise.
4. **Tailscale VPN slot**: phone can run one VPN; users with another VPN
   must choose. Document, don't work around.
5. **Accessibility grant is all-or-nothing** device-wide; a compromised
   client key + Tier 2 on = serious. Pause/revoke + master toggles are
   the controls; consider per-session accessibility arming in v0.2 design.

Decisions needed from Hafedh:
1. Kotlin native vs Flutter UI + Kotlin services (§7 recommends native).
2. Min Android 11 acceptable? (Older = more compat work, weaker Shizuku.)
3. Tier order: companion-first as phased, or control-first for the demo?
4. Notification reply + clipboard read: consent every time (recommended)
   or remember-per-app?
5. Distribution: GitHub APK only, or also plan Play-lite Tier 1 later?
6. App name/icon on phone: "MuseME" with same branding, package id
   (e.g. `com.medev.museme` — needs his domain/namespace call).
7. Signing key custody for APK releases (same question as Windows code
   signing; one keystore, backed up by Hafedh).

## Appendix — sources checked 2026-12-21

- Play AccessibilityService policy (automation limits, autonomous-action
  prohibition, disclosure/declaration, isAccessibilityTool eligibility):
  https://support.google.com/googleplay/android-developer/answer/10964491?hl=en-GB
- MediaProjection per-session consent, single-use token, single-app
  sharing, mediaProjection FGS type:
  https://developer.android.com/media/grow/media-projection and
  https://developer.android.com/about/versions/14/behavior-changes-14
- Foreground service types required (Android 14+), specialUse,
  connectedDevice prerequisites, dataSync limits:
  https://developer.android.com/about/versions/14/changes/fgs-types-required
  and https://developer.android.com/develop/background-work/services/fgs/service-types.md
- Background FGS start restrictions, SYSTEM_ALERT_WINDOW exemption
  narrowing on Android 15, background activity launch:
  https://developer.android.com/develop/background-work/services/fgs/restrictions-bg-start
  and https://developer.android.com/about/versions/15/behavior-changes-15
  and https://developer.android.com/guide/components/activities/secure-bal
- Clipboard foreground-only read (Android 10+):
  https://developer.android.com/about/versions/10/privacy/changes
- Storage Access Framework, ACTION_OPEN_DOCUMENT_TREE, persistable grants:
  https://developer.android.com/training/data-storage/shared/documents-files
- NotificationListenerService capabilities (read, actions, RemoteInput
  reply, device-wide grant): platform behavior summarized in
  https://github.com/stixez/droid-mcp/blob/HEAD/docs/TOOLS.md
- Shizuku shell identity, wireless-debugging start, reboot restart:
  https://androidexperto.com/15-shizuku-tricks-for-android-hidden-setup-fixes-and-power-user-uses/
  and https://magiskguide.com/compare/magisk-vs-shizuku/
- Sideload restricted settings (Android 13+, accessibility/notification
  access greyed out until allowed):
  http://dev.to/yogin_parmar/notificationlistenerservice-in-kotlin-reading-payment-alerts-and-the-restricted-setting-trap-1m0f
- FLAG_SECURE black capture in MediaProjection/screenshots:
  https://blog.ostorlab.co/understanding-android-flag-secure-screen-security.html
- ColorOS background killing + user switches (allow background activity,
  auto-launch, recents lock):
  https://llcloud.app/guides/stop-oppo-realme-killing-apps/
- Tailscale Android VPN slot / battery / always-on behavior: user-report
  summaries https://www.tryorbye.com/products/tailscale/problems
  (treat as anecdotal; verify on K13 Pro Turbo during v0.1 acceptance)
