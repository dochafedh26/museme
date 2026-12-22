# Realtime voice — talk to Muse (1.2.0 / Android v0.4.3)

You always talk to Muse, not to MuseME. Muse is the brain;
MuseME is only its ears here. The listener below is a sleeping
nerve on the Muse side: Muse is not awake watching, and there
is no busy polling. Muse exposes no direct push-wake endpoint
a device can call, so one held long-poll wakes Muse on the
speaking alert — the honest limit until such an endpoint exists.


Pro strategy, no polling pain:

1. Push-to-talk press -> device POST /v1/voice/session/start instantly.
   Muse client held in `voice-wait` long-poll wakes immediately:
   event speaking. Muse knows user is speaking, like call ringing.
2. While speaking, local whisper windowed snapshots -> POST
   /v1/voice/session/partial transcript chunks. Muse sees words forming.
3. Release -> POST /v1/voice/session/final + inbox fallback item.
   Muse acks, interprets free-form, acts with consent gates, replies.
   Device shows reply, optional local TTS.
4. Cancel -> /session/cancel. Heartbeat: long-poll timeout returns
   heartbeat=true, client reconnects with seq cursor, no missed events.

Listener cursor (rc5): `voice-wait [seconds] [-after <seq>|latest]`.
Default arms at latest seq (timeout=0 snapshot probe) so re-arming
never replays old events; output `seq` is persisted by Muse and
passed back `-after <seq>` after ack/reply — events spoken during
the reply are captured, none replay. `-after 0` replays the
retained log (debug). Already-pending finals live in the inbox:
`voice-list` before first arm.

Latency target: speaking alert <300ms tailnet, partial every ~3s,
final <2s after release on tiny model.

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
Android v0.4.3: bundled whisper tiny, same session protocol +
/v1/voice/wait long-poll (partials ~1.6s, speaking alert on press,
final inbox fallback, status voice_speaking).

Approval UI: exactly two buttons Approve/Deny, each dropdown menu.
Main click = once, arrow = session/always/limits or always/pause/later.
800ms guard, Esc/Back deny once.
