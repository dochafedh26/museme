# Realtime voice — talk to Muse (1.2.3 / Android v0.4.4)

You always talk to Muse, not to MuseME. Muse is the brain;
MuseME is only its ears here. The listener below is a sleeping
nerve on the Muse side: Muse is not awake watching, and there
is no busy polling. Muse exposes no direct push-wake endpoint
a device can call, so one held long-poll wakes Muse on the
speaking alert — the honest limit until such an endpoint exists.

## Latency flow (1.2.2/1.2.3): wake on speaking, prepare on partial, execute on final

The point of 1.2.2/1.2.3 is to overlap every slow step with the user
still talking, instead of starting everything after they finish:

| Stage | What happens | What must not happen yet |
|---|---|---|
| **Press → speaking** | Device instantly shows a local listening ack and POSTs `/v1/voice/session/start`. The held `voice-wait` long-poll returns the `speaking` event and wakes Muse, which **prewarms**: loads context/skill, checks device status, re-arms the listener for partials/final. | No interpretation, no action — there is no transcript yet. |
| **Speaking → partials** | Local transcription streams partial transcript chunks (`/v1/voice/session/partial`). Muse may **prepare** the likely intent: resolve the target device/app, check status, stage arguments. | No side effects: no launch, no typing, no consent card, no reply claiming anything is done. Partials revise and can be cancelled. |
| **Release → final** | Device POSTs `/v1/voice/session/final` (plus the inbox fallback item). The final transcript is authoritative: Muse acks at once (`voice-ack`), interprets free-form, acts through the normal consent gates, and replies on the device (`voice-reply`, optional local TTS). | Nothing from a partial is executed if the final says something else. |
| **Cancel / error** | `/session/cancel` (or a recognition error) ends the session; prepared intent is discarded, partial transcript deleted. | A cancelled session never executes. |

Supporting rules:

- **Instant local ack.** The device acknowledges at press time
  (listening/sent state) without waiting for Muse to wake, so
  the user is never talking into silence. It is a device-local
  signal only: not "Muse is working", not consent, not
  execution. Muse's own ack still comes on the final.
- **Session dedupe.** One push-to-talk session executes once.
  Duplicate speaking/partial/final events, client retries,
  listener re-arms and the inbox fallback copy of the same
  session are deduped by session/inbox identity (with the `seq`
  cursor below): a replayed or re-delivered final never re-runs
  the action, and a second ack/reply for a finished session is
  a no-op, not a second execution.
- **Latency timestamps.** Each stage — speaking, first partial,
  final, Muse ack, action/reply — carries a timestamp, so a
  slow round trip can be attributed instead of guessed:
  device capture/transcription vs tailnet delivery vs brain
  wake vs the action itself. Use them when diagnosing "voice
  felt slow"; don't narrate them to the user unasked.
- **Simple-launch fast path.** For a plain final like "open
  <app>", Muse acks, launches directly using a package already
  known/confirmed on that device, and replies — no screenshot,
  no screen-control session, no search or app-discovery detour
  first (that detour is what made simple launches feel slow).
  This is Muse acting faster, not the device executing locally
  and not a consent bypass: launch still faces its consent
  card/remembered rule, and an unknown or ambiguous app is
  resolved or asked about, never guessed.

## Honest brain-wake latency

Prewarm overlaps the wake with speech; it does not eliminate
it. Waking Muse (listener returns → Muse is actually
reasoning) still takes real time, and there is no push-wake
endpoint a phone/PC can call to make it instant. On a
normal-length sentence most of the wake hides under the
talking; a very short utterance ("open Chrome") can finish
before Muse is ready, and then the final simply waits for the
wake to complete — the instant local ack covers that gap so it
reads as "heard, working on it", not silence. MuseME does not
claim an instant reply. Latency targets below are for the
MuseME leg (device → tailnet → listener); brain wake is
measured separately by the stage timestamps, not hidden inside
them.

Latency targets: speaking alert <300 ms on the tailnet,
partial every ~1.8 s on Windows (Android ~1.6 s), final <2 s after release
on the tiny model. Targets, not guarantees — device load,
model size and tailnet path all move them.

## Listener cursor and heartbeat

Listener cursor: `voice-wait [seconds] [-after <seq>|latest]
[-until final,cancelled] [-stream]`.

**Two-stage listener (1.2.3).** Stage 1 (sleeping): background
`voice-wait 600 -after <seq>` wakes Muse on `speaking`. Stage 2
(pre-warmed, foreground): Muse immediately runs
`voice-wait 60 -after <seq> -until final,cancelled`, which loops
internally on one client/keep-alive connection through
speaking/partial batches (logged to stderr) and returns only the
final/cancelled batch — no process respawn, proxy re-dial, TLS or
signing handshake per stage. `-stream` instead emits each event
batch as one NDJSON line on stdout, flushed immediately, for a
persistent listener script; with `-until` it exits on the
matching batch. After `voice-reply`, Muse holds a **30 s
keep-warm** foreground `voice-wait 30 -after <seq>`: a follow-up
inside that window skips brain cold-start entirely (~1–3 s after
final); on timeout it re-arms the sleeping stage-1 listener.
Keep-warm cannot help the first turn after sleep — that cold
wake is inside Muse's runtime, overlapped with speech by the
speaking prewarm, and no MuseME change eliminates it.

**Windows transcription/reply shavings (1.2.3):** releasing
push-to-talk cancels any in-flight partial `whisper-cli.exe`
immediately so it never competes with the final pass; partials
snapshot every 1.8 s (was 3 s); the tray polls voice replies
every 500 ms while a request is pending/working (was ~2 s), so
the reply balloon lands ~1.5 s sooner. `whisper-server` (model
resident in RAM) is deliberately not adopted yet — measure
first; the sidecar stays simple and stateless.
Default arms at latest seq (timeout=0 snapshot probe) so re-arming
never replays old events; output `seq` is persisted by Muse and
passed back `-after <seq>` after ack/reply — events spoken during
the reply are captured, none replay. `-after 0` replays the
retained log (debug). Already-pending finals live in the inbox:
`voice-list` before first arm. A long-poll timeout returns
heartbeat=true; the client reconnects with its seq cursor, so no
events are missed. Dedupe (above) is the second line of defence
if an event is ever delivered twice despite the cursor.

## Hook prompt example — wake on speaking, not on final

Copy-paste prompt for setting up the Muse-side listener/hook.
The load-bearing line is the first one: wake on `speaking`.

```text
Set up a sleeping voice listener for MuseME and keep it armed:
run `museme-client voice-wait 600` in the background (after one
`voice-list` to catch anything already pending) and re-arm it
with `-after <seq>` using the seq it returns, every time.

Wake on the `speaking` event, not on the final transcript:
- speaking: I have just pressed push-to-talk. Prewarm now —
  load context, check device status, then foreground
  `voice-wait 60 -after <seq> -until final,cancelled` — while
  I am still talking. Do not reply or act yet.
- partial: prepare the likely intent only (resolve device/app,
  stage arguments). No side effects, no consent card, nothing
  executed — partials can change.
- final: ack immediately, execute the final transcript through
  the normal consent gates, then reply on the device. For a
  simple "open <app>", launch the known package directly and
  reply — no screenshot or discovery detour.
- Dedupe by session/inbox id: if the same session's final
  arrives twice, execute it once.
- cancelled/error: discard anything prepared, re-arm, stay silent.
- after replying: hold foreground `voice-wait 30 -after <seq>`
  keep-warm for follow-ups, then re-arm the background listener.
```

## Privacy and platform notes

Privacy: audio stays on device, transcribed locally. Transcript
streams to paired Muse over tailnet signed/pinned TLS, memory only,
30-min expiry, audit length/hash.

Honest limit: raw realtime audio directly into Muse LLM is not
available through MuseME protocol / Muse API exposed to us. We stream
transcript realtime, not audio. If Muse exposes realtime audio
endpoint, future relay/WebRTC can carry audio opt-in; until then
transcript streaming is pro equivalent without cloud recognizer.

Windows: tray downloads whisper.cpp sidecar zip + ggml-tiny-q5_1
model, pinned URLs, SHA-256 verified, delete in tray menu, language
EN/FR/AR menu. No Windows speech language pack needed.
Android v0.4.4: bundled whisper tiny, same session protocol +
/v1/voice/wait long-poll (partials ~1.6 s, speaking alert on press,
instant local ack, session dedupe, stage timestamps, final inbox
fallback, status voice_speaking).

Approval UI: exactly two buttons Approve/Deny, each dropdown menu.
Main click = once, arrow = session/always/limits or always/pause/later.
800 ms guard, Esc/Back deny once. Voice never approves its own
action, and preparing an intent from a partial never shows a card —
the card, if any, comes from executing the final.
