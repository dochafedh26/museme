package com.medev.museme

/**
 * Pure Tier 2 screen-control logic: input validation, session
 * expiry, physical-input pause and capability computation.
 * No Android APIs here so it is unit-testable on the JVM.
 * Bounds mirror the Windows agent (cmd/museme-agent validateInputAction,
 * normalizeControlMinutes) so the same Go client payloads are valid
 * on both platforms; Android-only restrictions (key set, button
 * mapping) are enforced here with explicit errors.
 */

/** One input action, as sent by museme-client `input` / `input-seq`. */
data class InputAction(
    val type: String,
    val x: Int = 0,
    val y: Int = 0,
    val x2: Int = 0,
    val y2: Int = 0,
    val button: String = "",
    val count: Int = 0,
    val delta: Int = 0,
    val text: String = "",
    val combo: String = "",
    val ms: Int = 0,
    val label: String = "",
    val speed: String = "",
)

object ControlLogic {
    const val DEFAULT_MINUTES = 15
    const val MAX_MINUTES = 60
    const val MAX_BATCH = 20
    const val MAX_COORD = 16384
    const val MAX_TYPE_BYTES = 10000
    const val MAX_WAIT_MS = 10000
    const val MAX_LABEL_CHARS = 80
    const val PHYSICAL_PAUSE_MS = 10_000L

    /** Keys Android can honour via accessibility global actions / IME. */
    val SUPPORTED_KEYS = setOf("back", "home", "recents", "enter", "escape")

    /** Windows parity: <=0 means the 15-minute default, cap 60. */
    fun normalizeMinutes(minutes: Int): Int = when {
        minutes <= 0 -> DEFAULT_MINUTES
        minutes > MAX_MINUTES -> MAX_MINUTES
        else -> minutes
    }

    /** Label is shown on the user's screen and audited: short, one line. */
    fun validateLabel(label: String): String? {
        if (label.length > MAX_LABEL_CHARS) {
            return "label too long (max $MAX_LABEL_CHARS chars)"
        }
        if (label.any { it < ' ' || it == '\u007F' }) {
            return "label contains control characters"
        }
        return null
    }

    /**
     * Validate one action. Returns an error message or null.
     * [screenWidth]/[screenHeight] > 0 additionally bounds coords to
     * the real display (screenshot coordinate space).
     */
    fun validateAction(
        a: InputAction,
        screenWidth: Int = 0,
        screenHeight: Int = 0,
    ): String? {
        validateLabel(a.label)?.let { return it }
        when (a.speed) {
            "", "natural", "fast" -> Unit
            else -> return "invalid speed \"${a.speed}\" (natural|fast)"
        }
        fun coord(v: Int): Boolean = v in 0..MAX_COORD
        fun inScreen(x: Int, y: Int): Boolean =
            screenWidth <= 0 || screenHeight <= 0 ||
                (x < screenWidth && y < screenHeight)
        return when (a.type) {
            "move" -> when {
                !coord(a.x) || !coord(a.y) -> "move coords out of bounds"
                !inScreen(a.x, a.y) -> "move coords outside screen ${screenWidth}x$screenHeight"
                else -> null
            }
            "click" -> when {
                !coord(a.x) || !coord(a.y) -> "click coords out of bounds"
                !inScreen(a.x, a.y) -> "click coords outside screen ${screenWidth}x$screenHeight"
                a.button !in setOf("", "left", "right", "middle") ->
                    "invalid button \"${a.button}\""
                a.button == "middle" ->
                    "middle button is not supported on Android (left=tap, right=long-press)"
                a.count < 0 || a.count > 3 -> "click count must be 1-3"
                else -> null
            }
            "drag" -> when {
                !coord(a.x) || !coord(a.y) || !coord(a.x2) || !coord(a.y2) ->
                    "drag coords out of bounds"
                !inScreen(a.x, a.y) || !inScreen(a.x2, a.y2) ->
                    "drag coords outside screen ${screenWidth}x$screenHeight"
                else -> null
            }
            "scroll" -> when {
                !coord(a.x) || !coord(a.y) -> "scroll coords out of bounds"
                !inScreen(a.x, a.y) -> "scroll coords outside screen ${screenWidth}x$screenHeight"
                a.delta == 0 || a.delta < -10000 || a.delta > 10000 ->
                    "scroll delta out of bounds"
                else -> null
            }
            "type" -> when {
                a.text.isEmpty() -> "type text must be 1-$MAX_TYPE_BYTES bytes"
                a.text.toByteArray(Charsets.UTF_8).size > MAX_TYPE_BYTES ->
                    "type text must be 1-$MAX_TYPE_BYTES bytes"
                else -> null
            }
            "key" -> {
                val key = a.combo.trim().lowercase()
                if (key in SUPPORTED_KEYS) {
                    null
                } else {
                    "unsupported key \"${a.combo}\" on Android " +
                        "(supported: back, home, recents, enter, escape)"
                }
            }
            "wait" ->
                if (a.ms < 0 || a.ms > MAX_WAIT_MS) {
                    "wait ms must be 0-$MAX_WAIT_MS"
                } else {
                    null
                }
            else -> "unknown input action \"${a.type}\""
        }
    }

    /** Audit detail for one action. Type text is length-only, always. */
    fun auditDetail(a: InputAction): String {
        val base = when (a.type) {
            "type" -> "input type len=${a.text.toByteArray(Charsets.UTF_8).size}"
            "key" -> "input key ${a.combo.trim().lowercase()}"
            "drag" -> "input drag ${a.x},${a.y}->${a.x2},${a.y2}"
            "scroll" -> "input scroll ${a.x},${a.y} delta=${a.delta}"
            "click" -> "input click ${a.x},${a.y} button=${a.button.ifEmpty { "left" }} " +
                "count=${if (a.count <= 0) 1 else a.count}"
            "wait" -> "input wait ms=${a.ms}"
            else -> "input ${a.type} ${a.x},${a.y}"
        }
        return if (a.label.isEmpty()) base else "$base label=\"${a.label}\""
    }

    /** Screenshot params, Windows parity: 0 means default. */
    fun validateScreenshot(quality: Int, maxWidth: Int): String? = when {
        quality != 0 && quality !in 30..95 -> "quality must be 30-95"
        maxWidth != 0 && maxWidth !in 640..3840 -> "max_width must be 640-3840"
        else -> null
    }

    fun screenshotQuality(quality: Int): Int = if (quality == 0) 80 else quality

    /** mm:ss countdown for the control pill. */
    fun formatCountdown(remainingMs: Long): String {
        val totalSec = (remainingMs.coerceAtLeast(0) + 999) / 1000
        return "%d:%02d".format(java.util.Locale.US, totalSec / 60, totalSec % 60)
    }
}

/**
 * Control-session clock state. Pure so expiry / physical-pause
 * behaviour is unit-tested without Android.
 */
class ControlSessionState {
    @Volatile var expiresAtMs: Long = 0L
        private set
    @Volatile var physicalPauseUntilMs: Long = 0L
        private set

    fun start(nowMs: Long, minutes: Int) {
        expiresAtMs = nowMs + ControlLogic.normalizeMinutes(minutes) * 60_000L
        physicalPauseUntilMs = 0L
    }

    fun stop() {
        expiresAtMs = 0L
        physicalPauseUntilMs = 0L
    }

    fun isActive(nowMs: Long): Boolean = expiresAtMs > 0 && nowMs < expiresAtMs

    fun remainingMs(nowMs: Long): Long =
        if (isActive(nowMs)) expiresAtMs - nowMs else 0L

    /** User touched the screen: input pauses, session clock keeps running. */
    fun notePhysicalInput(nowMs: Long) {
        if (isActive(nowMs)) {
            physicalPauseUntilMs = nowMs + ControlLogic.PHYSICAL_PAUSE_MS
        }
    }

    fun physicalPauseRemainingMs(nowMs: Long): Long =
        (physicalPauseUntilMs - nowMs).coerceAtLeast(0)

    fun isPhysicallyPaused(nowMs: Long): Boolean =
        isActive(nowMs) && physicalPauseRemainingMs(nowMs) > 0
}

/** Grants that gate Tier 2, sampled live from the OS each status call. */
data class ControlGrants(
    val accessibilityEnabled: Boolean,
    val masterToggleOn: Boolean,
    val overlayGranted: Boolean,
)

data class ControlCapabilities(
    val control: Boolean,
    val screenshot: Boolean,
    val reasons: List<String>,
)

object CapabilityLogic {
    /**
     * Control and screenshot are only honest when all three locks
     * are on: accessibility service enabled, in-app master toggle
     * on, and overlay granted (the red frame + Stop pill is a safety
     * invariant, not decoration — no frame, no control).
     * Screenshot additionally needs the per-session MediaProjection
     * system consent, which is obtained inside control_start.
     */
    fun evaluate(grants: ControlGrants): ControlCapabilities {
        val reasons = mutableListOf<String>()
        if (!grants.accessibilityEnabled) {
            reasons.add("accessibility service not enabled")
        }
        if (!grants.masterToggleOn) {
            reasons.add("screen-control master toggle is off in the app")
        }
        if (!grants.overlayGranted) {
            reasons.add("display over other apps not granted (red frame required)")
        }
        val ok = reasons.isEmpty()
        return ControlCapabilities(control = ok, screenshot = ok, reasons = reasons)
    }
}

/**
 * Pure classification of accessibility events for physical-input
 * pause. Event-type ints mirror AccessibilityEvent constants
 * (inlined, so unit tests need no Android runtime).
 *
 * Root cause of v0.2.1 amber pause never firing on the K13: the
 * handler ignored every event from MuseME's own package, and the
 * user naturally touches the screen while MuseME itself is in the
 * foreground. Own-package clicks/scrolls are physical input too —
 * our own injected gestures are excluded by the suppression
 * window, and the Stop pill ends the session anyway. Touch-
 * interaction events are subscribed as well; on devices that only
 * deliver them in touch-exploration mode they simply never arrive
 * (we never enable touch exploration — it breaks normal touch),
 * and click/scroll/text events plus the control overlay's
 * FLAG_WATCH_OUTSIDE_TOUCH watcher (any touch outside the pill,
 * in any app) carry the detection — v0.2.2 background touches
 * that produced no click/scroll event were missed.
 */
object PhysicalInputLogic {
    // AccessibilityEvent constants.
    const val TYPE_VIEW_CLICKED = 0x00000001
    const val TYPE_VIEW_LONG_CLICKED = 0x00000002
    const val TYPE_VIEW_SELECTED = 0x00000004
    const val TYPE_VIEW_SCROLLED = 0x00001000
    const val TYPE_VIEW_TEXT_CHANGED = 0x00000010
    const val TYPE_VIEW_TEXT_SELECTION_CHANGED = 0x00002000
    const val TYPE_WINDOW_STATE_CHANGED = 0x00000020
    const val TYPE_TOUCH_INTERACTION_START = 0x00100000
    const val TYPE_TOUCH_INTERACTION_END = 0x00200000
    const val TYPE_GESTURE_DETECTION_START = 0x00080000
    const val TYPE_GESTURE_DETECTION_END = 0x00040000
    const val TYPE_VIEW_CONTEXT_CLICKED = 0x00800000

    /** Where an event came from — category only, never content. */
    enum class PackageCategory { OWN, OTHER, SYSTEM, UNKNOWN }

    fun categoryOf(packageName: String?, ownPackage: String): PackageCategory =
        when {
            packageName.isNullOrEmpty() -> PackageCategory.UNKNOWN
            packageName == ownPackage -> PackageCategory.OWN
            packageName == "android" ||
                packageName.startsWith("com.android.systemui") ||
                packageName.startsWith("com.android.settings") ->
                PackageCategory.SYSTEM
            else -> PackageCategory.OTHER
        }

    // Strong evidence of a finger, in ANY app (incl. MuseME itself
    // and the launcher). v0.2.2 relied on these alone; many
    // background apps / home-screen touches emit none of them, so
    // the overlay outside-touch watcher is the primary detector
    // and these are the corroborating one.
    private val STRONG_TYPES = setOf(
        TYPE_VIEW_CLICKED,
        TYPE_VIEW_LONG_CLICKED,
        TYPE_VIEW_CONTEXT_CLICKED,
        TYPE_VIEW_SCROLLED,
        TYPE_VIEW_TEXT_CHANGED,
        TYPE_TOUCH_INTERACTION_START,
        TYPE_GESTURE_DETECTION_START,
    )

    // Weaker: selection/focus-style changes a physical touch causes
    // in other apps. Own-package ones are excluded here (overlay
    // hide/show for screenshots and pill updates churn own windows
    // and would false-pause after every screenshot).
    private val OTHER_PACKAGE_TYPES = setOf(
        TYPE_VIEW_SELECTED,
        TYPE_VIEW_TEXT_SELECTION_CHANGED,
        TYPE_WINDOW_STATE_CHANGED,
    )

    fun isPhysical(
        eventType: Int,
        sessionActive: Boolean,
        nowMs: Long,
        suppressUntilMs: Long,
        category: PackageCategory = PackageCategory.OTHER,
    ): Boolean {
        if (!sessionActive) return false
        // Our own injected gesture echo.
        if (nowMs < suppressUntilMs) return false
        if (eventType in STRONG_TYPES) return true
        if (eventType in OTHER_PACKAGE_TYPES) {
            return category == PackageCategory.OTHER ||
                category == PackageCategory.SYSTEM
        }
        return false
    }

    /** Short audit-safe name for an event type. */
    fun eventName(eventType: Int): String = when (eventType) {
        TYPE_VIEW_CLICKED -> "view_clicked"
        TYPE_VIEW_LONG_CLICKED -> "view_long_clicked"
        TYPE_VIEW_CONTEXT_CLICKED -> "view_context_clicked"
        TYPE_VIEW_SELECTED -> "view_selected"
        TYPE_VIEW_SCROLLED -> "view_scrolled"
        TYPE_VIEW_TEXT_CHANGED -> "view_text_changed"
        TYPE_VIEW_TEXT_SELECTION_CHANGED -> "view_text_selection_changed"
        TYPE_WINDOW_STATE_CHANGED -> "window_state_changed"
        TYPE_TOUCH_INTERACTION_START -> "touch_interaction_start"
        TYPE_GESTURE_DETECTION_START -> "gesture_detection_start"
        else -> "event_$eventType"
    }
}
