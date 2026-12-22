# Voice — talk to Muse (push-to-talk) — v1.2.3 / Android v0.4.4

You always talk to Muse, not to MuseME. Muse is the brain;
MuseME is only its ears (and, when Muse acts, its arms/eyes).
MuseME voice is a **free-form instruction channel to your Muse**,
not a strict command parser. Talk like a human — English, French,
Arabic, dialect, half a sentence — the device transcribes locally
and forwards the transcript to Muse, who interprets it naturally
and acts through the normal MuseME tools. There is no
"I don't know this command" anymore.

Design rule, non-negotiable:

> **Voice is input only. It never approves its own sensitive
> action.** A transcript saying "approve" or "yes do it" is just
> text in an inbox. Consent cards, approval rules, UAC and master
> toggles remain the gate for whatever Muse attempts. Voice can
> never create or use an approval rule. No wake word, no
> always-listening.

## How it works

- **Windows:** tray menu *Push to talk — talk to Muse* or global
  hotkey **Ctrl+Alt+M** (configurable: `"voice_hotkey"` in
  `C:\ProgramData\MuseMETray\tray.json`). Listening shows a balloon
  + 🎙 tooltip. Press again to stop, **Esc** cancels, 10-second
  timeout.
- **Android:** mic button in the app, `RECORD_AUDIO` permission,
  visible listening state, cancel + timeout. (Android parity:
  same inbox protocol below.)
- **Local fast-path only:** obvious exact phrases for *stop
  control*, *pause* and *status* (EN/FR/AR) execute on-device
  immediately — safety/read-only actions that must not wait for
  Muse. **Everything else is forwarded**, including resume,
  open/type/clipboard/screenshot requests, destructive asks and
  gibberish. Muse interprets; if an instruction is destructive or
  ambiguous, Muse asks back via voice reply or the consent card
  gates the action — confirmation lives there, not in a parser.
- After sending, the device shows **"Sent to Muse: \<transcript\>"**
  and a waiting tooltip; when Muse acks, "Muse is working…";
  Muse's reply arrives as a notification. Pending requests can be
  cancelled/deleted from the tray menu.
- Muse side (internal nerve, user never runs this): `museme-client voice-wait [seconds] [-after <seq>|latest]` /
  `voice-list`, then `voice-ack <id>`, act, then
  `voice-reply <id> <text...>`. `GET /v1/status` carries
  `pending_voice` / `voice_working` / `voice_replies` counts.

### Latency flow (1.2.2/1.2.3): wake on speaking, prepare on partial, execute on final

- **Wake on speaking (prewarm):** the speaking alert fires at
  push-to-talk press, before any transcript, and wakes Muse
  through the sleeping `voice-wait` listener. Muse prewarms
  (context, device status, re-armed listener) while you are
  still talking.
- **Partial intent prepare:** partial transcripts let Muse
  prepare the likely intent (target device/app, staged
  arguments) with **no side effects** — no launch, no consent
  card, no "done" reply. Partials can revise or be cancelled.
- **Final execute:** only the final transcript is authoritative
  and executed, through the normal consent gates. For a simple
  "open <app>" final, Muse takes the fast path — ack, launch
  the package already known/confirmed on that device, reply —
  with no screenshot/screen-control/discovery detour. That is
  Muse acting sooner, not on-device execution and not a
  consent bypass; unknown/ambiguous apps are resolved or asked,
  never guessed.
- **Instant local ack:** the device acknowledges immediately at
  press (listening/sent) without waiting for Muse to wake. It
  is not Muse working, not consent and not execution.
- **Session dedupe:** one session executes once — duplicate
  events, retries, listener re-arms and the inbox fallback for
  the same session never re-run the action.
- **Latency timestamps:** speaking / first partial / final /
  Muse ack / action-reply stages are timestamped so slowness
  can be attributed (device, tailnet, brain wake, execution).
- **Honest brain-wake latency:** prewarm overlaps Muse's wake
  with your speech but cannot eliminate it — there is no
  direct push-wake endpoint a device can call. A very short
  utterance can finish before Muse is ready; the local ack
  covers the gap. No instant-reply claim. Detail:
  [VOICE-REALTIME.md](VOICE-REALTIME.md).

## Voice inbox protocol (Windows + Android parity)

Transcripts live **only in agent memory** — never on disk — expire
after **30 minutes** in any state, and are deleted on reply,
cancel, delivery or expiry. Audit records transcript/reply
**length + SHA-256 only**. Raw audio is never stored; raw
transcript in the device voice log only behind the explicit
`"voice_store_transcript": true` opt-in (default off).

| Endpoint | Role | Body → response |
|---|---|---|
| `POST /v1/voice/inbox` | device (tray) | `{transcript, language?, confidence?, source?}` → `{ok, id, status:"pending", expires_at}` |
| `GET /v1/voice/inbox` | client (Muse) | → `{ok, pending:[item…], pending_voice}` (polling never acks; pending+working listed for recovery) |
| `POST /v1/voice/ack` | client | `{id}` → `{ok, id, status:"working", item}` (idempotent while working) |
| `POST /v1/voice/reply` | client | `{id, text}` → `{ok, id, status:"replied"}` (transcript deleted immediately) |
| `GET /v1/voice/replies` | device | → `{ok, replies:[item…], pending_voice, voice_working}` |
| `POST /v1/voice/delivered` | device | `{id}` → `{ok}` (deletes the item after showing the reply) |
| `POST /v1/voice/cancel` | device | `{id}` or `{all:true}` → `{ok, cancelled}` |

Item: `{id, transcript, language, confidence, source, status,
created_at, expires_at, reply?}` with status
`pending → working → replied → (delivered: deleted)`. Each state
change renews the 30-minute expiry. Max 20 queued items,
transcript/reply ≤2000 chars. The client can never inject voice
requests (device role only); the device can never ack/reply as
Muse. All voice endpoints work while the agent is paused so Muse
can answer — the *actions* a transcript asks for still hit pause,
readonly, roots and consent gates.

Examples that now work: "open VS Code and run the tests", "chouf
l'écran w golili wach kayen", "efface le fichier temp" (Muse
asks/gates before deleting), "type this into the search box…".
If Muse is not polling, the request waits (30 min) and the device
says so — it is never silently dropped or locally guessed.

## Speech recognition — local only, honest tradeoffs

No audio leaves the machine by default on either platform, and
there is **no silent cloud fallback**: if no local recognizer is
available, voice reports that plainly instead of sending audio
anywhere.

### Windows

Recognizer chain:

1. **whisper.cpp sidecar (recommended, EN/FR/AR).** If
   `whisper-cli.exe` + a `ggml-*.bin` model exist in
   `C:\ProgramData\MuseMETray\voice\`, the tray records a temp
   16 kHz WAV (deleted after transcription) and runs whisper
   locally. whisper.cpp is MIT-licensed; multilingual models
   cover English/French/Arabic (avoid `.en` models for FR/AR).
   Model sizes (full precision): tiny ~75 MiB, base ~142 MiB,
   small ~466 MiB; quantized `small-q5_1` ≈ 190 MB,
   `base-q5_1` ≈ 60 MB. Quality is the constraint: French/Arabic
   word-error rates are poor on tiny/base and merely usable on
   small; Arabic generally wants medium (~515 MB quantized) and
   is labelled experimental. We do **not** bundle a model into
   Setup (installer size, updates); download once, verify
   SHA-256 against the pinned hash before use, then it works
   offline forever. Set `"voice_language": "fr"` / `"ar"` /
   `"auto"` in tray.json.
2. **Windows SAPI fallback (EN/FR).** `System.Speech` dictation
   via a hidden PowerShell helper, fully offline, zero download —
   but only if a speech-recognition language pack for that
   culture is installed, accuracy is well below Whisper, and
   **Arabic SAPI recognizers generally do not exist**. Set
   `"voice_language": "fr-FR"` / `"en-US"`, or leave empty for
   the default recognizer.
3. `Windows.Media.SpeechRecognition` was rejected: free dictation
   there is a remote service and the APIs require MSIX package
   identity (unpackaged tray cannot use them).

### Android

Only `createOnDeviceSpeechRecognizer()` (API 31+) with an
installed offline language pack. `EXTRA_PREFER_OFFLINE` alone is
not a privacy guarantee (Android documents it may have no
effect), so the default cloud recognizer is never used. If the
on-device recognizer or the language pack (EN/FR/AR) is missing,
voice is unavailable with guidance — download the offline pack
in system speech settings first. Availability varies by OEM
(ColorOS included): prove it on your device in airplane mode.

## Threats specific to voice

- **False triggers / mishearing:** push-to-talk only, visible
  listening state, "Sent to Muse: …" shows exactly what was
  heard, cancel in the tray menu, confidence forwarded so Muse
  can ask for clarification instead of guessing. Sensitive
  actions still need the consent card.
- **Voice spoofing / replay / someone else in the room:** voice
  is not authentication. Anything sensitive still needs your
  click/tap on the consent card (and UAC for elevation). A
  recording of you saying "start control" still faces the master
  toggle + consent popup.
- **Mic privacy:** recording only between your press and
  stop/Esc/timeout; temp audio deleted; transcript not stored by
  default; no cloud recognizer fallback.
- **Dictated text:** forwarded as an instruction to Muse;
  typing/clipboard actions Muse attempts hit their consent
  gates. Audit stores length+hash only.
