package com.medev.museme

import kotlin.math.hypot
import kotlin.math.roundToInt

/**
 * Pure activity-capsule + screen-session logic (v0.3.1).
 *
 * The capsule is the Antigravity-style companion near the virtual
 * cursor: a spinner, the current activity state with elapsed
 * seconds ("Thinking (12s)") and a short task label. Activity may
 * be pushed explicitly by the paired Muse (session kind
 * activity/activity_update, or state/label fields on input /
 * screenshot / ui_tree) and is always also derived locally from
 * what the agent is actually doing, so the capsule is truthful
 * even with an older client that only sends labels.
 *
 * No Android APIs here: validation, elapsed/state transitions,
 * capsule edge-flip layout and wake-lock idempotence are all
 * unit-tested on the JVM.
 */

enum class ActivityState(val wire: String, val display: String) {
    THINKING("thinking", "Thinking"),
    WORKING("working", "Working"),
    LOOKING("looking", "Looking"),
    TYPING("typing", "Typing"),
    CLICKING("clicking", "Clicking"),
    WAITING("waiting", "Waiting"),
    PAUSED("paused", "Paused"),
}

object ActivityLogic {
    /** Activity labels may be a little longer than legacy input labels. */
    const val MAX_LABEL_CHARS = 120
    const val DISPLAY_LABEL_CHARS = 44

    private val SYNONYMS = mapOf(
        "think" to ActivityState.THINKING,
        "thinking" to ActivityState.THINKING,
        "work" to ActivityState.WORKING,
        "working" to ActivityState.WORKING,
        "look" to ActivityState.LOOKING,
        "looking" to ActivityState.LOOKING,
        "screenshot" to ActivityState.LOOKING,
        "ui_tree" to ActivityState.LOOKING,
        "type" to ActivityState.TYPING,
        "typing" to ActivityState.TYPING,
        "click" to ActivityState.CLICKING,
        "clicking" to ActivityState.CLICKING,
        "tap" to ActivityState.CLICKING,
        "tapping" to ActivityState.CLICKING,
        "wait" to ActivityState.WAITING,
        "waiting" to ActivityState.WAITING,
        "pause" to ActivityState.PAUSED,
        "paused" to ActivityState.PAUSED,
        "physical_pause" to ActivityState.PAUSED,
    )

    /** Normalize a client-supplied state, or null when unknown/empty. */
    fun normalizeState(raw: String?): ActivityState? {
        val key = (raw ?: "").trim().lowercase()
            .replace('-', '_').replace(' ', '_')
        if (key.isEmpty()) return null
        return SYNONYMS[key]
    }

    fun isKnownState(raw: String?): Boolean =
        (raw ?: "").trim().isEmpty() || normalizeState(raw) != null

    /** Label is shown on the user's screen: bounded, one line. */
    fun validateLabel(label: String): String? {
        if (label.length > MAX_LABEL_CHARS) {
            return "activity label too long (max $MAX_LABEL_CHARS chars)"
        }
        if (label.any { it < ' ' || it == '\u007F' }) {
            return "activity label contains control characters"
        }
        return null
    }

    /**
     * Validate an explicit activity update. [stateRaw] may be empty
     * only when a label is present (label-only update keeps the
     * current state); a present-but-unknown state is rejected.
     */
    fun validateUpdate(stateRaw: String, label: String): String? {
        validateLabel(label)?.let { return it }
        if (stateRaw.trim().isNotEmpty() && normalizeState(stateRaw) == null) {
            return "unknown activity state \"$stateRaw\" " +
                "(thinking|working|looking|typing|clicking|waiting|paused)"
        }
        if (stateRaw.trim().isEmpty() && label.isEmpty()) {
            return "activity update needs a state or a label"
        }
        return null
    }

    /** Audit-safe label fingerprint: length + hash prefix, never text. */
    fun labelAudit(label: String): String =
        "label_len=${label.length} label_sha256=" +
            Proto.sha256Hex(label.toByteArray(Charsets.UTF_8)).take(16)

    /** Local derivation for one input action (explicit state wins). */
    fun deriveState(action: InputAction): ActivityState =
        normalizeState(action.activityState) ?: when (action.type) {
            "click" -> ActivityState.CLICKING
            "type" -> ActivityState.TYPING
            "wait" -> ActivityState.WAITING
            "move" -> ActivityState.THINKING
            else -> ActivityState.WORKING // drag, scroll, key
        }

    /** Default short label when neither action nor batch carries one. */
    fun deriveLabel(action: InputAction): String = when (action.type) {
        "click" -> if (action.button == "right") "Long-pressing" else "Clicking"
        "type" -> "Typing"
        "wait" -> "Waiting"
        "drag" -> "Dragging"
        "scroll" -> "Scrolling"
        "key" -> "Pressing ${action.combo.trim().lowercase()}"
        "move" -> "Moving"
        else -> "Working"
    }

    fun truncateForDisplay(label: String): String =
        if (label.length <= DISPLAY_LABEL_CHARS) {
            label
        } else {
            label.take(DISPLAY_LABEL_CHARS - 1).trimEnd() + "…"
        }

    /**
     * Capsule placement near the cursor, edge-aware: prefer the
     * right of the cursor, flip to the left when it would overflow,
     * and clamp vertically inside the screen margins. Pure so the
     * flip/clamp behaviour is unit-tested at every edge.
     */
    data class CapsulePlacement(val x: Int, val y: Int, val flippedLeft: Boolean)

    fun placeCapsule(
        screenWidth: Int,
        screenHeight: Int,
        capsuleWidth: Int,
        capsuleHeight: Int,
        cursorX: Int,
        cursorY: Int,
        marginPx: Int,
        gapPx: Int,
    ): CapsulePlacement {
        val maxX = (screenWidth - capsuleWidth - marginPx).coerceAtLeast(marginPx)
        val rightX = cursorX + gapPx
        val flipped = rightX > maxX
        val x = if (flipped) {
            (cursorX - gapPx - capsuleWidth).coerceIn(marginPx, maxX)
        } else {
            rightX.coerceIn(marginPx, maxX)
        }
        val maxY = (screenHeight - capsuleHeight - marginPx).coerceAtLeast(marginPx)
        val y = (cursorY - capsuleHeight / 2).coerceIn(marginPx, maxY)
        return CapsulePlacement(x, y, flipped)
    }

    /** Smooth cursor travel time: distance-based, bounded. */
    fun cursorTravelMs(fromX: Int, fromY: Int, toX: Int, toY: Int): Long {
        val distance = hypot((toX - fromX).toDouble(), (toY - fromY).toDouble())
        return (90 + distance * 0.22).roundToInt().toLong().coerceIn(90L, 420L)
    }
}

/** Immutable view of the capsule contents at one instant. */
data class ActivitySnapshot(
    val state: ActivityState = ActivityState.THINKING,
    val label: String = "",
    val startedAtMs: Long = 0L,
    val cursorX: Int = 0,
    val cursorY: Int = 0,
    val hasCursor: Boolean = false,
) {
    fun elapsedSec(nowMs: Long): Long =
        if (startedAtMs <= 0L) 0L else ((nowMs - startedAtMs) / 1000L).coerceAtLeast(0L)

    /** "Thinking (12s) · Installing the app" (label truncated). */
    fun displayText(nowMs: Long): String {
        val base = "${state.display} (${elapsedSec(nowMs)}s)"
        val shown = ActivityLogic.truncateForDisplay(label)
        return if (shown.isEmpty() || shown == state.display) base else "$base · $shown"
    }
}

/**
 * Mutable activity tracker. The elapsed clock restarts only when
 * the state or label actually changes — repeated identical updates
 * and pure cursor moves never reset "Thinking (12s)".
 */
class ActivityTracker {
    @Volatile
    var snapshot: ActivitySnapshot = ActivitySnapshot()
        private set

    @Synchronized
    fun reset(nowMs: Long, cursorX: Int, cursorY: Int) {
        snapshot = ActivitySnapshot(
            state = ActivityState.THINKING,
            label = "",
            startedAtMs = nowMs,
            cursorX = cursorX,
            cursorY = cursorY,
            hasCursor = true,
        )
    }

    @Synchronized
    fun clear() {
        snapshot = ActivitySnapshot()
    }

    /**
     * Apply a state/label update. A null [state] keeps the current
     * state; a null [label] keeps the current label (derived
     * updates pass null so the task label survives state changes).
     * Returns true when state/label changed (clock restarted).
     */
    @Synchronized
    fun update(
        state: ActivityState?,
        label: String?,
        nowMs: Long,
        cursorX: Int? = null,
        cursorY: Int? = null,
    ): Boolean {
        val cur = snapshot
        val nextState = state ?: cur.state
        val nextLabel = label ?: cur.label
        val changed = nextState != cur.state || nextLabel != cur.label ||
            cur.startedAtMs <= 0L
        snapshot = cur.copy(
            state = nextState,
            label = nextLabel,
            startedAtMs = if (changed) nowMs else cur.startedAtMs,
            cursorX = cursorX ?: cur.cursorX,
            cursorY = cursorY ?: cur.cursorY,
            hasCursor = cur.hasCursor || cursorX != null || cursorY != null,
        )
        return changed
    }

    @Synchronized
    fun moveCursor(x: Int, y: Int) {
        snapshot = snapshot.copy(cursorX = x, cursorY = y, hasCursor = true)
    }
}

/**
 * Idempotent wake-lock gate: the Android WakeLock is acquired or
 * released only on a real transition, however often the session
 * logic re-asserts the desired state (ticker, resume, stop...).
 */
class WakeLockGate {
    enum class Transition { ACQUIRED, RELEASED, NONE }

    @Volatile
    var held: Boolean = false
        private set

    @Synchronized
    fun sync(desired: Boolean): Transition = when {
        desired && !held -> {
            held = true
            Transition.ACQUIRED
        }
        !desired && held -> {
            held = false
            Transition.RELEASED
        }
        else -> Transition.NONE
    }

    /** The OS timed the lock out underneath us: forget we held it. */
    @Synchronized
    fun forget() {
        held = false
    }
}

/** Control-session phase. A suspended session is alive but inert. */
enum class SessionPhase(val wire: String) {
    NONE("inactive"),
    ACTIVE("active"),
    SUSPENDED_SCREEN_OFF("suspended_screen_off"),
    SUSPENDED_LOCKED("suspended_locked"),
    AWAITING_PROJECTION("awaiting_projection"),
    AWAITING_ACCESSIBILITY("awaiting_accessibility"),
}

object SessionLogic {
    /**
     * Whether control operations (input/screenshot/ui_tree) may run.
     * Locked or screen-off always denies, even if the phase has not
     * caught up yet (broadcast race) — the lock is never bypassed.
     */
    fun gateError(
        phase: SessionPhase,
        alive: Boolean,
        interactive: Boolean,
        locked: Boolean,
    ): String? = when {
        !alive -> "no active control session"
        !interactive ->
            "control session suspended (screen_off): wake and unlock " +
                "the phone, approve screen capture to resume, then retry"
        locked ->
            "control session suspended (locked): unlock the phone, " +
                "approve screen capture to resume, then retry"
        phase == SessionPhase.SUSPENDED_SCREEN_OFF ->
            "control session suspended (screen_off): wake and unlock " +
                "the phone, approve screen capture to resume, then retry"
        phase == SessionPhase.SUSPENDED_LOCKED ->
            "control session suspended (locked): unlock the phone, " +
                "approve screen capture to resume, then retry"
        phase == SessionPhase.AWAITING_PROJECTION ->
            "control session awaiting screen-capture consent on the " +
                "phone: approve it (or tap Resume on the pill), then retry"
        phase == SessionPhase.AWAITING_ACCESSIBILITY ->
            "control session suspended (accessibility_off): re-enable " +
                "the MuseME accessibility service, then retry"
        phase != SessionPhase.ACTIVE -> "no active control session"
        else -> null
    }

    fun isRetryable(phase: SessionPhase, alive: Boolean): Boolean =
        alive && phase != SessionPhase.ACTIVE && phase != SessionPhase.NONE

    /**
     * Wake lock is wanted only while the session can actually run
     * or capture consent is actively being asked. After a resume
     * denial it is released: an ignored pill must not hold the
     * display awake until expiry.
     */
    fun wakeLockDesired(
        phase: SessionPhase,
        alive: Boolean,
        resumeInFlight: Boolean = false,
    ): Boolean =
        alive && (phase == SessionPhase.ACTIVE ||
            (phase == SessionPhase.AWAITING_PROJECTION && resumeInFlight))
}
