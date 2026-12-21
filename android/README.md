# MuseME for Android — v0.2 companion + screen control

Let your Muse work on your phone too — over your private tailnet, with
your consent. This is the Tier 1 companion plus Tier 2 screen
control from [`../docs/ANDROID.md`](../docs/ANDROID.md): pairing,
status/device info, a shared folder (SAF), app launch, clipboard
write, and consented screen-control sessions (screenshot, tap /
swipe / type, UI-tree reading), all behind the same Ed25519-signed
protocol as the Windows agent (`internal/proto`, `internal/pairing`).
No notification access and no shell yet (later tiers).

> MuseME is an independent community project, not affiliated with
> Meta. Android is a trademark of Google LLC; Tailscale is a
> trademark of Tailscale Inc.

## What it does

- **Foreground service** (`specialUse`) with a persistent notification
  (Pause/Resume + Stop). The HTTPS listener binds **only** to the
  detected tailnet IPv4 (`100.64.0.0/10`, port 8765). No tailnet
  address → it refuses to listen and says so in the app. It never
  binds LAN/internet.
- **Pairing** identical to Windows: the app shows a single-use code
  (base64url-no-pad JSON `{addr, fingerprint, token, expires_at}`,
  128-bit token, 10-minute window, max 5 attempts, constant-time
  compare, token never touches disk). Paste it to your Muse; the
  client POSTs `{token, public_key}` to `/v1/pair` over TLS pinned to
  the code's fingerprint; the phone shows a full-screen consent card
  with the client key fingerprint (Approve disabled 800 ms, 120 s
  countdown = deny). Approve stores the key; the token is burned
  either way.
- **Signed requests** on every other endpoint:
  `X-MuseME-Timestamp` / `X-MuseME-Nonce` / `X-MuseME-Signature`,
  Ed25519 over `METHOD\npath\nts\nnonce\nhex(sha256(body))`,
  ±120 s skew, nonce replay cache (10 min). Unpaired → `403 not
  paired`; bad signature/replay → `401`; paused → `423` except
  status. Ed25519 verification uses Bouncy Castle's lightweight API
  (platform Ed25519 only exists from API 33; minSdk is 30).
- **TLS identity**: self-signed EC P-256 certificate generated
  on-device (hand-rolled DER, platform `SHA256withECDSA`), persisted
  in app-private storage so the pinned SHA-256 fingerprint is stable
  across restarts. Regeneration (expiry/corruption) changes the
  fingerprint and requires re-pairing.
- **Endpoints**
  - `GET /healthz` → `{ok, version}` (unauthenticated, like Windows)
  - `POST /v1/pair` → unsigned, token + consent (above)
  - `GET /v1/status` and `GET /v1/device` → same merged payload:
    `hostname` (model), `platform: "android"`, `android_version`,
    `version: "0.2.1"`, `mode`, `paused`, `paired`,
    `capabilities` map, `battery_percent`, `roots` (shared-folder
    name or `[]`), plus a `device` object. Works while paused.
  - `POST /v1/fs/list|read|write` → scoped to the SAF folder the user
    picked (`ACTION_OPEN_DOCUMENT_TREE`, persistable grant). Paths
    are **relative** to that folder (`""` = root); `..`, absolute and
    backslash paths are rejected. Read returns `content_base64`
    (default cap 1 MiB, max 5 MiB, `truncated` flag, `sha256`);
    write takes `content_base64` (max 5 MiB) + `create_dirs`,
    create-or-truncate. Response shapes mirror the Go agent.
  - `POST /v1/session` with `{"kind":"launch","package":"…"}` →
    consent every time, then the package's launch intent; unknown /
    non-launchable package → `404`. With
    `{"kind":"clipboard_write","text":"…"}` → consent every time
    (preview shown on the card), then the clipboard is set; the
    audit log records length only.
  - Screen control (Tier 2, same kinds as Windows):
    `{"kind":"control_start","minutes":15}` (default 15, max 60) →
    consent card **and** Android's screen-capture dialog, every
    session; `{"kind":"control_stop"}` → no consent, works while
    paused; `{"kind":"screenshot","quality":60,"max_width":1280}` →
    JPEG `image_base64` + `width/height/screen_width/screen_height/
    scale` (never stored or audited);
    `{"kind":"input","action":{…}}` / `{"kind":"input","actions":[…]}`
    (max 20) with `move|click|drag|scroll|type|key|wait` actions —
    click = tap (right = long-press, count 1–3), drag = swipe,
    type inserts into the focused field (password fields refused,
    audited by length only), key = `back|home|recents|enter|escape`,
    optional `label` ≤ 80 chars shown on the pill;
    `{"kind":"ui_tree"}` → bounded accessibility node tree
    (depth ≤ 14, ≤ 300 nodes, password text redacted).
    Screenshot/input/ui_tree require an active session and an
    unlocked screen. `status` reports `capabilities.control/
    screenshot` honestly (false until all grants below are on,
    with `capability_reasons`), plus `control_active`,
    `control_expires_at` and the display size (coordinate space).
- **Pause / revoke** in the app and notification. Pause blocks
  everything except status/healthz/pairing. Revoke deletes the paired
  key immediately and closes any open pairing window.
- **Audit log**: append-only JSON lines in app-private storage,
  hash-chained exactly like the Go agent
  (`hash = sha256(prev\nts\nevent\ndetail\nresult)`), viewable and
  verifiable in the app. Tokens, clipboard text and file contents
  are never recorded.

## Tech choices

Kotlin native, minSdk 30, targetSdk/compileSdk 35, package
`com.medev.museme`. Views with fully programmatic UI (dark
`#121212`, red `#FF3B30` accent, rounded cards) — **no Compose, no
Play services, no androidx**. Framework only: raw
`SSLSocket` + manual HTTP/1.1, `org.json`, `DocumentsContract` for
SAF. The single runtime dependency is
`org.bouncycastle:bcprov-jdk18on` for Ed25519 verification.

## Build

Requirements: JDK 17, Android SDK platform 35 + build-tools,
Gradle 8.9 (wrapper properties are committed; generate the wrapper
scripts once), AGP 8.7.3, Kotlin 2.0.21.

```sh
cd android
gradle wrapper --gradle-version 8.9   # once, creates ./gradlew
./gradlew :app:testDebugUnitTest     # pure-logic unit tests
./gradlew :app:assembleDebug         # debug APK
./gradlew :app:assembleRelease       # unsigned release APK (sign before shipping)
```

Or open the `android/` folder in Android Studio and let it sync.
APK output: `app/build/outputs/apk/debug/app-debug.apk`.

Install on the phone (USB debugging or copy the APK over):

```sh
adb install -r app/build/outputs/apk/debug/app-debug.apk
```

Release signing: use your own keystore (`apksigner` / Android Studio
signing config) and publish the APK + SHA-256 with the GitHub
release, like the Windows Setup. Keep the keystore backed up —
updates must be signed with the same key.

## First run

1. Install Tailscale on the phone, sign in to your tailnet, and set
   it to always-on + unrestricted battery.
2. Open MuseME, allow notifications, and in **Approval requests**
   allow full-screen approvals if it says not allowed (Android 14+
   per-app grant) and **display over other apps** (overlay consent
   card over the current app when MuseME is backgrounded). Tap
   **Start agent**. It must
   show a `100.x.y.z:8765` address; if it says no Tailscale address,
   Tailscale is not connected.
3. **Choose shared folder** — pick the one folder your Muse may
   read/write. Nothing outside it is reachable.
4. **Battery optimization settings** — allow unrestricted battery
   for MuseME. On ColorOS/MIUI also enable auto-launch / background
   activity and lock MuseME in Recents, or the OEM killer will
   freeze the agent.
5. Tap **Pair a Muse**, copy the code, paste it to your Muse
   (`museme-client pair <code>`), then approve the consent card on
   the phone after checking the key fingerprint.
6. Ask your Muse for `status`, list/read/write the shared folder,
   launch an app, or set the clipboard — launch and clipboard ask
   for consent on the phone every time.

After a reboot, open MuseME once and start the agent again
(background foreground-service starts are restricted on modern
Android; auto-start is best-effort per OEM and never promised).

## Screen control grants (Tier 2, v0.2)

Three locks, all yours, plus two approvals per session:

1. **Display over other apps** — already granted for the consent
   card (step 2 above); the red frame + Stop pill need it. No
   frame, no control.
2. **Accessibility service** — because MuseME is sideloaded,
   Android greys out the switch until you allow restricted
   settings: **App info → ⋮ → “Allow restricted settings”**
   (confirm with your screen lock; the app's Screen control card
   has an App info button). Then **Settings → Accessibility →
   Installed apps → “MuseME screen control” → On** and accept
   Android's warning. This is what lets Muse tap/swipe/type and
   read the current window's layout during a session. Password
   fields are never read and typing into them is refused.
3. **Master switch** — in MuseME's **Screen control** card, turn
   on “Allow screen control”. It is off by default and persisted;
   turning it off kills any live session immediately.

Then `museme-client control-start [minutes]` shows the MuseME
consent card, then Android's own screen-capture dialog (you may
share a single app instead of the whole screen — Muse then sees
only that app). During the session a glowing red frame (bright core, soft inward
fade, subtle pulse — Windows parity, dp-scaled to any screen size,
density, cutout and orientation; amber while paused) and a pill
(“MuseME is controlling your screen”, countdown, **Stop**) stay on
screen; the frame is hidden for the instant of each screenshot so
it never appears in the image (brief flicker). Touching the
screen pauses Muse's input for 10 s (amber pill). The session
ends on Stop, `control-stop`, expiry, pausing the agent, revoking
the pairing, turning the master switch off, locking the phone, or
stopping the agent — capture and overlay are torn down every time.
`FLAG_SECURE` windows (banking, DRM) capture black by design and
are never worked around. No control while the screen is locked.

## Known limits (v0.2)

- One paired Muse per phone; pairing again replaces the key.
- No clipboard **read** (foreground-only on Android 10+), no
  notification access, no shell — later tiers in the plan.
- Physical-input pause is best-effort: Android has no “this event
  was physical” bit, so detection combines the control overlay's
  outside-touch watcher (any touch outside the pill, in any app)
  with accessibility click/scroll/text/window events, both
  outside the suppression window around Muse's own gestures. A
  slow app reaction to Muse's tap can false-trigger a 10 s pause.
  The Stop pill and expiry are the hard stops.
- Typing needs a focused text field (tap it first); `enter` needs
  a focused field too. Middle-click and desktop key combos
  (`ctrl+s`, …) are rejected with an explicit error.
- If the tailnet IP changes while the agent runs, stop/start the
  agent to rebind (the app shows the current tailnet address).
- Consent surfacing (v0.1.3): requests queue FIFO, one card at a
  time. The notification is always posted (shade Approve/Deny +
  full-screen intent on lock screen when the Android 14+ per-app
  grant allows). Primary card: activity when MuseME is
  foreground; overlay card over the current app when backgrounded
  and "display over other apps" is allowed (needed on ColorOS,
  where unlocked background requests otherwise land silently in
  the shade); otherwise shade/FSI only. Launch/clipboard Approve
  from overlay or shade opens the consent activity so the action
  runs foreground. The app's "Approval requests" card shows all
  three grant states with buttons to fix them. If notifications
  are denied entirely and no overlay is granted, requests time
  out as denied.
- Sideloaded-app restricted settings: the accessibility switch is
  greyed out until App info → ⋮ → “Allow restricted settings”
  (see Screen control grants above). Tier 1 needs no such grant.
- SAF quirks: some providers append a MIME-derived extension when
  creating files; MuseME renames back to the requested name when
  that happens. Very large folders list at most 500 entries
  (`truncated: true`).
