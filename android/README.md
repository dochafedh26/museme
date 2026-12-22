# MuseME for Android — v0.4.4 companion + screen control + realtime free-form voice + flexible approval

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
    `version: "0.4.4"`, `mode`, `paused`, `paired`,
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
    consent card (or an exact-match remembered rule, below), then
    the package's launch intent; unknown / non-launchable package
    → `404`. With `{"kind":"clipboard_write","text":"…"}` → consent
    card or exact-text rule (preview shown on the card), then the
    clipboard is set; the audit log records length only. Every
    consent-gated response (pair, launch, clipboard, control_start)
    carries `consent_result` (and `result_type`, same value):
    `approved_once` | `approved_by_rule` | `denied_once` |
    `denied_always` | `snoozed`. Denied-always answers
    `retryable:false`; snoozed answers `retryable:true` with
    `snoozed_until`/`retry_after_sec` — retry later, not now.
  - Screen control (Tier 2, same kinds as Windows):
    `{"kind":"control_start","minutes":15}` (default 15, max 60) →
    consent card **and** Android's screen-capture dialog, every
    session; `{"kind":"control_stop"}` → no consent, works while
    paused; `{"kind":"screenshot","quality":60,"max_width":1280}` →
    JPEG `image_base64` + `width/height/screen_width/screen_height/
    scale` (never stored or audited);
    `{"kind":"input","action":{…}}` / `{"kind":"input","actions":[…]}`
    (max 20) with `move|click|drag|scroll|type|key|wait` actions
    in one request (no screenshot between), optional
    `"verify_screenshot":true` (or `"verify":{quality,max_width,
    region,if_none_match}`) for one verify screenshot in the same
    response (`verify_screenshot` / `verify_error` — a failed
    verify never retroactively fails actions that already ran),
    response carries `duration_ms` + per-action `action_timings`,
    audit records ms per action/screenshot/ui_tree. Fast motion
    is the default (cursor teleports, quick swipes);
    `"speed":"natural"` per action restores smooth demo motion —
    click = tap (right = long-press, count 1–3), drag = swipe,
    type inserts into the focused field (password fields refused,
    audited by length only), key = `back|home|recents|enter|escape`,
    optional `label` ≤ 120 chars shown on the pill/capsule;
    `{"kind":"ui_tree"}` → bounded accessibility node tree
    (depth ≤ 14, ≤ 300 nodes, password text redacted).
    `{"kind":"activity","state":"thinking","label":"Installing…"}`
    (aliases `activity_update`/`control_activity`; fields also
    accepted as `activity_state`/`activity_label`/`task_label`,
    optional `x`/`y` cursor target) updates the activity capsule;
    state ∈ `thinking|working|looking|typing|clicking|waiting|
    paused`, label ≤ 120 chars, no control characters, audited as
    length+hash only. The same state/label fields may ride on
    `input` (top-level batch or per-action), `screenshot` and
    `ui_tree`; without them the capsule is derived locally
    (screenshot/ui_tree=Looking, type=Typing, click=Clicking,
    batch/action labels, Thinking between actions).
    `{"kind":"control_resume"}` re-requests screen-capture consent
    for a suspended session and waits for the user's tap.
    Screenshot/input/ui_tree require a controllable session and an
    unlocked screen; while suspended they answer `409` with
    `retryable:true`, `control_status`
    (`suspended_screen_off|suspended_locked|awaiting_projection|
    awaiting_accessibility`), `control_suspend_reason` and a
    retry hint — remaining batch actions are not executed after a
    mid-batch suspend. `status` reports `capabilities.control/
    screenshot` honestly (false until all grants below are on,
    with `capability_reasons`), plus `control_active`,
    `control_status`, `control_suspended`,
    `control_suspend_reason`, `control_suspended_at`,
    `control_projection_ready`,
    `control_needs_projection_consent`,
    `control_physically_paused`, `screen_interactive`,
    `screen_locked`, `activity{state,label,elapsed_sec,x,y}`,
    `control_expires_at`, the display size (coordinate space) and
    `approval_rules{count,session_count,always_count,deny_count,
    snoozed_count,last_used_at}`.
- **Flexible approval (v0.4.0, dropdown card v0.4.1)**: the
  consent card (overlay and full-screen) has **exactly two
  buttons — Approve ▾ and Deny ▾** — each opening a dropdown
  menu, no other choice buttons. Approve menu: approve once,
  approve for this session, always allow this exact thing,
  approve for 1 hour, approve next 5 times. Deny menu: deny
  once, deny always this exact thing, deny + pause Muse, ask
  me later (snoozes that exact thing for 5 minutes; the client
  gets `snoozed`). The 800 ms anti-reflex guard keeps the
  Approve button (and its menu) disabled until it passes; deny
  is immediate; **Back on either surface denies once** (the
  overlay window is focusable for this; an open menu consumes
  the first Back to dismiss itself). Rules are exact-match only
  (category + exact package, or SHA-256 of the exact clipboard
  text/command — the text itself is never stored), no wildcards,
  stored only on this phone (`approval-rules.json` in
  app-private storage; session / 1-hour / next-5 rules and
  snoozes in memory, dying with the agent), never synced.
  "Always" expires after 30 days. **Never remembered**, fresh
  card + 800 ms guard every time (menus then offer approve-once
  and deny without "always"): pairing, screen-control start,
  and (hard-coded for any future surface) elevation, delete, git
  push, credential access, anything outside approved roots,
  software install. Every rule creation/use/expiry/revocation is
  hash-chained in the audit log. The app's **Approval rules**
  card lists count, scope, expiry, uses and last-used, with
  revoke-one and revoke-all (revoke-all restores
  ask-every-time). Pairing a new Muse or revoking the paired
  one clears all rules. Notification-shade Approve/Deny stay
  **once-only** (no rule creation from the shade), and voice can
  never create or use a remembered approval to skip consent. A
  rule-approved launch/clipboard shows no card; the action still
  runs through a brief foreground trampoline activity (Android
  clipboard/background-launch rules), so expect a short flash.
  (Legacy v0.4.0 wire choice `approve_limited` — 1 hour + max 5
  combined — still parses but is no longer offered.)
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
   for consent on the phone unless you remembered that exact
   thing on the card (Approval rules card lists/revokes them).

After a reboot, open MuseME once and start the agent again
(background foreground-service starts are restricted on modern
Android; auto-start is best-effort per OEM and never promised).

## Screen control grants (Tier 2)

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
density, cutout and orientation; amber while paused), a pill
(“MuseME is controlling your screen”, countdown, **Stop**), a
virtual cursor ring at the last input target (animated smoothly
to taps/swipes, pulse on tap) and an activity capsule near the
cursor (spinner + `Thinking (12s) · label`, edge-aware flip/clamp,
amber while you touch) stay on screen; all of them are hidden for
the instant of each screenshot so none appears in the image
(brief flicker). Touching the screen pauses Muse's input for
10 s (amber pill/capsule).

**Screen stays on, or the session suspends (v0.3.1).** While a
session is active the overlay windows carry
`FLAG_KEEP_SCREEN_ON` and MuseME holds a bounded wake lock, so
the display timeout no longer kills control mid-task — that uses
battery until Stop/expiry (max 60 min), which the consent card
and app say out loud. If you still turn the screen off or lock
the phone, the session **suspends instead of dying**: capture,
overlay and wake lock are torn down, the expiry clock keeps
running (an allow-while-idle alarm ends it cleanly at expiry
even if the screen stayed off), and input/screenshot/ui_tree
answer a retryable `409` with the suspended status/reason. On
unlock the frame/pill/capsule restore and Android's
screen-capture dialog is requested again — the MediaProjection
token is single-use, so you tap **Start now** to resume (or
**Resume** on the pill / in the app / `control_resume` after a
denial; no dialog loop). Accessibility loss suspends the same
way and resumes when the service reconnects. The session ends
on Stop, `control-stop`, expiry, pausing the agent, revoking
the pairing, turning the master switch off, revoking overlay
permission, revoking capture while awake, or stopping the agent.
`FLAG_SECURE` windows (banking, DRM) capture black by design and
are never worked around. No control while the screen is locked —
the lock is never bypassed.


## Voice push-to-talk (realtime session + free-form voice inbox, v0.4.4)

Hold the voice button (or tap, speak, tap again) and **talk
naturally, like to a human** — English, French or Arabic
(dialect as transcribed) in the pinned language. There is no
command list to memorize and no "I don't know this command":

- **Instant local ack (v0.4.4)**: pressing the voice button
  acknowledges immediately on the phone (listening/sent state)
  and fires the speaking alert that wakes/prewarms Muse while
  you are still talking — you never talk into silence while
  Muse wakes. The local ack is not Muse working, not consent
  and not execution.
- **Local fast-path only**: "status", "pause agent" and "stop
  screen control" (and their FR/AR forms) run instantly on the
  phone. Everything else — including a simple "open <app>",
  which Muse fast-paths by launching the package already
  known/confirmed on this phone, with no screenshot/discovery
  detour — is executed by Muse from the final transcript,
  through the normal consent gates.
- **Everything else is forwarded to your paired Muse** through
  the on-device **voice inbox**: the app shows
  `Sent to Muse: "<transcript>"`, Muse polls the inbox,
  interprets the utterance naturally, and acts through its
  existing tools. Sensitive actions (launch, clipboard, screen
  control, pairing…) still hit the consent card / remembered
  rules exactly as network requests do — **a voice utterance is
  never consent and can never approve a card**, create a rule,
  or use a remembered approval to skip consent. A destructive
  or ambiguous interpretation comes back as a confirmation
  question in the app, answered with a tap (Confirm / Cancel),
  never by voice. Muse's text reply arrives as a notification
  and in the voice card (activity capsule too, while a control
  session runs).

Voice inbox protocol (exact Windows parity; signed, pause
blocks it; `status` reports `pending_voice`, `voice_working`,
`voice_replies`, plus `rules_count` / `rules_last_used_at`):

- `POST /v1/voice/inbox` (device) `{transcript, language?,
  confidence?, source?}` → `{ok, id, status:"pending",
  expires_at}`
- `GET /v1/voice/inbox` (client) → `{ok, pending:[item],
  pending_voice}` — polling never acks
- `POST /v1/voice/ack` (client) `{id}` → `{ok, id,
  status:"working", item}` — idempotent claim
- `POST /v1/voice/reply` (client) `{id, text}` → `{ok, id,
  status:"replied"}` — **transcript deleted immediately**
- `GET /v1/voice/replies` (device) → `{ok, replies:[item],
  pending_voice, voice_working}`
- `POST /v1/voice/delivered` (device) `{id}` — deletes after
  showing
- `POST /v1/voice/cancel` (device) `{id}` or `{all:true}` →
  `{ok, cancelled}`
- Same operations as `/v1/session` kinds `voice_inbox` (list),
  `voice_ack`, `voice_reply`, `voice_replies`,
  `voice_delivered`, `voice_cancel`.
- Item: `{id, transcript, language, confidence, source, status,
  created_at, expires_at, reply?}`;
  `pending → working → replied → deleted`.

Realtime voice session (v0.4.4) sits in front of the inbox:
push-to-talk start **immediately** creates a speaking session —
the speaking alert — so Muse sees `speaking_alert: true` plus
the `voice_session` object on its next `GET /v1/status` poll
(status works while paused) or `GET /v1/voice/session`, before
any transcript exists. While you speak, **partial transcript
chunks** stream into the session with a monotonic `seq`
(bundled whisper transcribes the growing window on a side
thread every ~1.6 s of new audio, one partial in flight; the
system recognizer's partials are forwarded as they arrive), a
**heartbeat** every 2 s keeps the alert alive (it expires
after 20 s without one), and the **final** transcript
transitions `speaking → final` and is queued in the voice
inbox above — the inbox is the fallback/delivery path if Muse
was not watching the partials, and ack/reply/delivered are
unchanged. Cancel (button or listening notification) and
recognition errors are explicit session states and delete any
partial transcript. Muse's reply still arrives as a
notification + in-app (transcript deleted on reply, session
included); an optional **"Speak Muse's replies aloud"** toggle
in the voice card (off by default) reads replies with the
phone's local text-to-speech engine — reply text never leaves
the device for speech, and a missing TTS voice stays silent.
Audio is captured and transcribed on this phone only; only
transcript text reaches the session store, memory-only, capped
at 2000 chars, 30-minute expiry, audit length + SHA-256 only.
Muse receives the alert/partials/final through the held
`GET /v1/voice/wait` long-poll (status / session GET remain as
fallbacks): the **speaking** event wakes and prewarms Muse,
partials let it prepare the likely intent with no side
effects, and only the **final** transcript is executed.
Duplicate events/retries for one session are deduped to a
single execution, and each stage (speaking / first partial /
final / Muse ack / reply) is timestamped so latency can be
attributed (phone, tailnet, Muse waking, execution). Honest
limit: there is no direct push-wake endpoint a phone can call
on Muse, so prewarm overlaps Muse's wake with your speech but
cannot eliminate it — a very short utterance can finish before
Muse is ready, and the instant local ack covers that gap.
Whisper partials are best-effort and may lag or revise; the
final transcript is authoritative.

Voice session protocol (signed, pause blocks the session
endpoints; on-device push-to-talk writes the same store
directly, the POSTs are the wire-parity path):

- `POST /v1/voice/session/start` (device) `{id?, language?,
  source?}` → `{ok, id, state:"speaking", speaking_alert:true,
  session}` — `409` if a session is already speaking
- `POST /v1/voice/session/partial` (device) `{id, seq?,
  transcript|text}` → `{ok, id, seq, session}` — stale `seq`
  rejected `409`; identical text only refreshes the heartbeat
- `POST /v1/voice/session/final` (device) `{id, seq?,
  transcript|text, confidence?, language?}` → `{ok, id,
  state:"final", inbox_id, session}` — also enqueues the voice
  inbox exactly once (duplicate final is idempotent)
- `POST /v1/voice/session/cancel` (device) `{id}` → `{ok, id,
  state:"cancelled", cancelled:true}` (also cancels a queued
  inbox item from that session)
- `POST /v1/voice/session/heartbeat` (device) `{id}` → `{ok,
  id, state:"speaking", heartbeat_at, session}`
- `GET /v1/voice/session` (client) → `{ok, speaking_alert,
  voice_session: session|null, sessions:[session],
  pending_voice}`
- Same operations as `/v1/session` kinds `voice_session`
  (get), `voice_session_start`, `voice_session_partial`,
  `voice_session_final`, `voice_session_cancel`,
  `voice_session_heartbeat`.
- Session: `{id, state, status, speaking_alert, language,
  source, seq, partial_transcript, transcript, confidence,
  created_at, updated_at, heartbeat_at, expires_at, inbox_id?,
  reply?}`; `speaking → final → replied`, or
  `cancelled|error|expired`. `status` also reports
  `speaking_alert`, `voice_session_state` and `voice_session`.

Privacy: the queue is **memory-only** (never persisted; agent/
process restart empties it), max 20 items, transcript/reply
≤ 2000 chars, **30-minute expiry renewed at every state
change**, reply deletes the transcript at once, delivered/
cancel deletes the item, and the audit log records length +
SHA-256 only. If no Muse is paired, the agent is stopped, or
it is paused, the request waits in the inbox and the app says
so. The local fast-path (status/pause/stop, EN/FR/AR) is
confidence-gated: a low-confidence match is forwarded, not run
locally on a guess.

Recognition is **on-device only**, in a pinned language
(EN / FR / AR selector in the voice card, persisted; default from
the phone locale when supported, else English). Two engines, in
order:

1. **Bundled whisper** (default when ready): whisper.cpp running
   the tiny model (`ggml-tiny-q5_1.bin`) on the phone. The model
   is a one-time ~31 MB download from Hugging Face
   (`ggerganov/whisper.cpp`) into app-private storage
   (`files/voice/`), streamed to a `.part` file and only renamed
   into place after its pinned size (32,152,673 bytes) and
   SHA-256
   (`818710568da3ca15689e31a743197b520007872ff9576237bda97bd1b469c3d7`)
   verify; a size+mtime stamp then avoids re-hashing on every
   check. Download shows progress and can be cancelled; the model
   can be deleted from the voice card. This is what makes voice
   work on phones with no system recognizer (e.g. ColorOS).
   Capture is 16 kHz mono via `AudioRecord`, max 10 s, held in
   memory only and discarded after transcription. An energy/VAD
   gate runs before the engine (refuse when RMS < 0.005 or peak
   < 0.02, float PCM) because whisper hallucinates on silence
   (host test: 3 s of silence transcribed as "you"); leading/
   trailing silence is trimmed with 150 ms padding. If the native
   library fails to load, voice falls back to the system
   recognizer or refuses with the load error in the reason.
2. **System on-device recognizer** (Android 12+ with an offline
   voice pack installed), `EXTRA_PREFER_OFFLINE`, pinned
   language.

If neither engine is ready, voice refuses with a message telling
you to download the model — there is no cloud recognition
fallback and no setting to enable one. The voice card always
shows the microphone permission state, the active engine, the
pinned language and the model state (missing / downloading % /
checking / ready / failed).

**Licence:** whisper.cpp and the Whisper model are MIT-licensed
(© OpenAI for Whisper; whisper.cpp by Georgi Gerganov and
contributors). The model file is downloaded by the user from
Hugging Face, not redistributed in the APK.

## Known limits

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
- Screen-off resume needs your tap on Android's capture dialog
  every time (single-use MediaProjection token — by design, not
  worked around). OEM battery killers (ColorOS etc.) can still
  freeze the agent process itself; unrestricted battery +
  auto-launch + lock-in-Recents remain necessary.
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
