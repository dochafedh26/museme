# Screen control + activity capsule — v1.2

Screen control is opt-in: tray master toggle (default OFF) plus a
consent popup per session. While a session runs, the overlay shows
a glowing frame, a top pill with countdown and a clickable red
**Stop**, a cursor halo, click ripples — and, since 1.1.0-rc2, a
floating **activity capsule** that follows the cursor so the user
can see what their Muse is doing *between* actions, not just
during clicks:

```
◌ Thinking (12s)
  Navigate to settings
```

Spinner, state, elapsed seconds in that state, and a short task
label. The capsule is dark, click-through, never takes focus, is
excluded from screenshots/recordings (display affinity, with the
same hide-around-capture fallback as the rest of the overlay),
fades in/out, lags smoothly behind the cursor instead of covering
the click target, flips to the other side near screen edges, and
avoids the top pill. **Stop stays on the top pill** — a stop
button on a cursor-following capsule would flee the user's own
cursor. Physical mouse/keyboard input turns the capsule (and
frame) amber **Paused**, as before. Overlay failure is non-fatal:
control continues without it.

Honest limits: **primary monitor only**, physical pixels (the
tray is DPI-aware; on a scaled display the capsule is
proportionally smaller, like the pill and frame).

## Setting activity from Muse

```sh
museme-client activity -state thinking -label 'Navigate to settings'
museme-client activity -state working  -label 'Fill search box'
museme-client activity -label 'Waiting for installer'   # state defaults to working
museme-client activity clear                            # hide until next update
```

States: `thinking | working | looking | typing | clicking |
waiting | paused`. Label: optional, ≤120 chars, single line, no
control characters. Elapsed resets when state or label changes
(re-setting the identical update does not reset it).

Set `thinking` before a reasoning gap so the user is not staring
at a frozen cursor wondering if Muse died. The explicit activity
persists until replaced or cleared.

## Auto-derived activity

The capsule also derives activity from existing actions, so it
stays truthful even if Muse never sets it. Auto-derived updates
are transient: they show while the action runs (plus a short
linger), then revert to the explicit activity, whose elapsed time
kept counting underneath.

| Action | Capsule |
|---|---|
| `screenshot` | Looking — "Looking at the screen" |
| `ui-tree` (Android) | Looking — "Reading the screen layout" |
| `input -label 'Clicking Install' click …` | Clicking — the label |
| `input click …` (no label) | Clicking |
| `input -label 'Fill search box' type …` | Typing — the label |
| `input type …` / `input key …` | Typing (text/combo never shown) |
| `input move/scroll …` | Working — label or default |
| `input wait …` | Waiting |
| `input-seq` batch | each action's label in turn |

On control start the capsule shows `Working — Screen control
active`; on stop/expiry/pause-disable it clears with the session.
`activity clear` hides it until the next explicit or auto-derived
update.

## Protocol

Session kind `activity` on the existing signed `POST /v1/session`
(same auth as screenshot/input; Android implements the same kind):

```json
{"kind": "activity", "activity_state": "thinking", "activity_label": "Navigate"}
{"kind": "activity", "activity_clear": true}
```

- Setting activity requires an **active control session**
  (checked agent-side and again in the tray); `activity clear`
  (also accepted as `"activity_state": "clear"`) is always
  allowed, including while the agent is paused.
- Invalid state, over-long label or control characters → 400.
- The tray applies it without queueing behind input batches, and
  the client waits at most ~5 s for the tray ack — a stale
  "Thinking" must never block Muse. A clear that the tray does
  not ack still returns ok (`tray_ack: false`); the overlay dies
  with the session anyway.

## Privacy

The label is shown on the user's screen — write it for them, and
never put secrets, typed text or file contents in it. The audit
log records `activity state=thinking label_len=8
label_sha256=…` — **length + hash only, never the label text**
(input-action `-label`s audit the same way). Typed text and key
combos are never shown in the capsule or audited.

## Speed (v1.2)

- **Fast motion is the default for work** (teleport + short settle;
  drags take a few intermediate steps). `natural` eased motion is
  the demo option: `input -speed natural …`, `input-seq -speed
  natural …`, or per-action `"speed":"natural"` in the JSON.
- **Fast screenshots by default**: 1280 wide, JPEG q60.
  `screenshot -full` (1920/q85) for small text; `-quality`,
  `-max-width` to tune; `-region x,y,w,h` (screen px) crops before
  encoding — response `region` + `scale` map image px back to
  screen px (screen = region origin + image/scale).
- **Unchanged-frame detection**: every screenshot returns
  `frame_hash` (SHA-256 of the exact cropped pixels). Pass it back
  as `-if-changed <hash>`: if the frame is identical the agent
  returns `unchanged: true` with no image, and the client keeps
  the previous file instead of re-reading the screen.
- **Batch in one request**: `input-seq` executes click+type+Enter+
  wait with no screenshot between; `-verify after.jpg` captures one
  fast screenshot at the end in the same request. Audit records
  `duration_ms` + `action_ms[]` per batch and screenshot timing, so
  the control loop is measurable (target <1 s excluding thinking).
