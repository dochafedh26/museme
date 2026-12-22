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
    /** Optional explicit activity-capsule state (v0.3.1). */
    val activityState: String = "",
)

object ControlLogic {
    const val DEFAULT_MINUTES = 15
    const val MAX_MINUTES = 60
    const val MAX_BATCH = 20
    const val MAX_COORD = 16384
    const val MAX_TYPE_BYTES = 10000
    const val MAX_WAIT_MS = 10000
    const val MAX_LABEL_CHARS = ActivityLogic.MAX_LABEL_CHARS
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
        if (!ActivityLogic.isKnownState(a.activityState)) {
            return "unknown activity state \"${a.activityState}\" " +
                "(thinking|working|looking|typing|clicking|waiting|paused)"
        }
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
        return if (a.label.isEmpty()) {
            base
        } else {
            "$base ${ActivityLogic.labelAudit(a.label)}"
        }
    }

    /** Screenshot params, Windows parity: 0 means default. */
    fun validateScreenshot(quality: Int, maxWidth: Int): String? = when {
        quality != 0 && quality !in 30..95 -> "quality must be 30-95"
        maxWidth != 0 && maxWidth !in 320..3840 -> "max_width must be 320-3840"
        else -> null
    }

    /**
     * Fast screenshot defaults (v0.4.0): 1280 wide, lower JPEG
     * quality. Explicit quality/max_width still win (e.g. a
     * detailed region crop at quality 85).
     */
    const val DEFAULT_SCREENSHOT_MAX_WIDTH = 1280
    const val DEFAULT_SCREENSHOT_QUALITY = 55

    fun screenshotQuality(quality: Int): Int =
        if (quality == 0) DEFAULT_SCREENSHOT_QUALITY else quality

    fun screenshotMaxWidth(maxWidth: Int): Int =
        if (maxWidth == 0) DEFAULT_SCREENSHOT_MAX_WIDTH else maxWidth

    /** Fast motion is the work default; "natural" is demo opt-in. */
    fun isFastMotion(speed: String): Boolean = speed != "natural"

    /** Cursor travel: teleport-ish when fast, smooth when natural. */
    fun cursorTravelMs(
        fromX: Int, fromY: Int, toX: Int, toY: Int, speed: String,
    ): Long = if (isFastMotion(speed)) {
        0L
    } else {
        ActivityLogic.cursorTravelMs(fromX, fromY, toX, toY)
    }

    /** mm:ss countdown for the control pill. */
    fun formatCountdown(remainingMs: Long): String {
        val totalSec = (remainingMs.coerceAtLeast(0) + 999) / 1000
        return "%d:%02d".format(java.util.Locale.US, totalSec / 60, totalSec % 60)
    }
}

/**
 * Control-session clock + phase state. Pure so expiry, physical
 * pause and screen-off/lock suspension are unit-tested without
 * Android.
 *
 * v0.3.1: screen off / lock SUSPENDS the session instead of
 * killing it. The session (and its expiry clock) survives until
 * expiry; capture is torn down on suspend, so resuming always
 * needs a fresh MediaProjection system consent (the token is
 * single-use) after the user unlocks. [isActive] means "session
 * alive" (active or suspended); [isControllable] is the stricter
 * "input/screenshot may run right now" check.
 */
class ControlSessionState {
    @Volatile var expiresAtMs: Long = 0L
        private set
    @Volatile var physicalPauseUntilMs: Long = 0L
        private set
    @Volatile var phase: SessionPhase = SessionPhase.NONE
        private set
    @Volatile var suspendReason: String = ""
        private set
    @Volatile var suspendedAtMs: Long = 0L
        private set
    @Volatile var projectionReady: Boolean = false
        private set

    @Synchronized
    fun start(nowMs: Long, minutes: Int) {
        expiresAtMs = nowMs + ControlLogic.normalizeMinutes(minutes) * 60_000L
        physicalPauseUntilMs = 0L
        phase = SessionPhase.ACTIVE
        suspendReason = ""
        suspendedAtMs = 0L
        projectionReady = true
    }

    @Synchronized
    fun stop() {
        expiresAtMs = 0L
        physicalPauseUntilMs = 0L
        phase = SessionPhase.NONE
        suspendReason = ""
        suspendedAtMs = 0L
        projectionReady = false
    }

    /** Session alive (active or suspended), expiry clock running. */
    fun isActive(nowMs: Long): Boolean =
        expiresAtMs > 0 && nowMs < expiresAtMs && phase != SessionPhase.NONE

    fun isControllable(nowMs: Long): Boolean =
        isActive(nowMs) && phase == SessionPhase.ACTIVE && projectionReady

    fun isSuspended(nowMs: Long): Boolean =
        isActive(nowMs) && phase != SessionPhase.ACTIVE

    /** Resuming always needs a fresh projection consent. */
    fun needsProjectionConsent(nowMs: Long): Boolean =
        isActive(nowMs) && !projectionReady &&
            phase != SessionPhase.AWAITING_ACCESSIBILITY

    fun statusWire(nowMs: Long): String =
        if (isActive(nowMs)) phase.wire else SessionPhase.NONE.wire

    fun remainingMs(nowMs: Long): Long =
        if (isActive(nowMs)) expiresAtMs - nowMs else 0L

    /**
     * Suspend for [reason] (screen_off|locked|projection_stopped|
     * accessibility_off). Capture is gone in every case, so
     * projectionReady drops and resume needs re-consent.
     * Returns true on a real transition (for audit).
     */
    @Synchronized
    fun suspend(reason: String, nowMs: Long): Boolean {
        if (!isActive(nowMs)) return false
        val next = when (reason) {
            "screen_off" -> SessionPhase.SUSPENDED_SCREEN_OFF
            "locked" -> SessionPhase.SUSPENDED_LOCKED
            "accessibility_off" -> SessionPhase.AWAITING_ACCESSIBILITY
            else -> SessionPhase.AWAITING_PROJECTION
        }
        val changed = phase != next || suspendReason != reason
        phase = next
        suspendReason = reason
        if (changed || suspendedAtMs <= 0L) suspendedAtMs = nowMs
        projectionReady = false
        physicalPauseUntilMs = 0L
        return changed
    }

    /**
     * Screen came back / user unlocked while suspended: move to
     * awaiting-projection (or stay awaiting-accessibility).
     * Returns true when a resume attempt should be launched.
     */
    @Synchronized
    fun onUnlocked(nowMs: Long): Boolean {
        if (!isActive(nowMs)) return false
        return when (phase) {
            SessionPhase.SUSPENDED_SCREEN_OFF,
            SessionPhase.SUSPENDED_LOCKED -> {
                phase = SessionPhase.AWAITING_PROJECTION
                true
            }
            SessionPhase.AWAITING_PROJECTION -> true
            else -> false
        }
    }

    /** Screen on but still locked: refine screen_off -> locked. */
    @Synchronized
    fun onScreenOnLocked(nowMs: Long): Boolean {
        if (!isActive(nowMs)) return false
        if (phase == SessionPhase.SUSPENDED_SCREEN_OFF) {
            phase = SessionPhase.SUSPENDED_LOCKED
            suspendReason = "locked"
            return true
        }
        return phase == SessionPhase.SUSPENDED_LOCKED
    }

    /** Fresh projection attached after re-consent: fully active. */
    @Synchronized
    fun markProjectionReady(nowMs: Long): Boolean {
        if (!isActive(nowMs)) return false
        phase = SessionPhase.ACTIVE
        suspendReason = ""
        suspendedAtMs = 0L
        projectionReady = true
        physicalPauseUntilMs = 0L
        return true
    }

    /** User touched the screen: input pauses, session clock keeps running. */
    fun notePhysicalInput(nowMs: Long) {
        if (isControllable(nowMs)) {
            physicalPauseUntilMs = nowMs + ControlLogic.PHYSICAL_PAUSE_MS
        }
    }

    fun physicalPauseRemainingMs(nowMs: Long): Long =
        (physicalPauseUntilMs - nowMs).coerceAtLeast(0)

    fun isPhysicallyPaused(nowMs: Long): Boolean =
        isControllable(nowMs) && physicalPauseRemainingMs(nowMs) > 0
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


/** Region crop for screenshots, in screen (input) coordinates. */
data class ScreenshotRegion(
    val x: Int,
    val y: Int,
    val width: Int,
    val height: Int,
)

object ScreenshotLogic {
    /**
     * Validate a requested crop against the screen size. Returns
     * the region clamped to the screen, or null + sets [errorOut]
     * when the request is nonsense (non-positive, fully outside).
     * A partially-outside region is clamped, not rejected, so a
     * client working from a slightly stale size still gets pixels.
     */
    fun clampRegion(
        region: ScreenshotRegion,
        screenWidth: Int,
        screenHeight: Int,
        errorOut: Array<String?>,
    ): ScreenshotRegion? {
        if (region.width <= 0 || region.height <= 0) {
            errorOut[0] = "region width/height must be positive"
            return null
        }
        if (region.x < 0 || region.y < 0 ||
            region.x >= screenWidth || region.y >= screenHeight
        ) {
            errorOut[0] =
                "region origin outside screen ${screenWidth}x$screenHeight"
            return null
        }
        return ScreenshotRegion(
            x = region.x,
            y = region.y,
            width = minOf(region.width, screenWidth - region.x),
            height = minOf(region.height, screenHeight - region.y),
        )
    }

    /**
     * Unchanged-frame hash over final pixels (post crop/scale).
     * Dimensions + region are hashed in, so the same pixels at a
     * different crop never collide with a full-frame hash.
     */
    fun frameHash(
        pixels: IntArray,
        width: Int,
        height: Int,
        region: ScreenshotRegion?,
    ): String {
        val digest = java.security.MessageDigest.getInstance("SHA-256")
        val header = "museme-frame-v1 ${width}x$height " +
            "region=${region?.let { "${it.x},${it.y},${it.width}x${it.height}" } ?: "full"}\n"
        digest.update(header.toByteArray(Charsets.UTF_8))
        val row = ByteArray(width * 4)
        var i = 0
        while (i < pixels.size) {
            var j = 0
            val end = minOf(i + width, pixels.size)
            while (i < end) {
                val px = pixels[i]
                row[j++] = (px ushr 24).toByte()
                row[j++] = (px ushr 16).toByte()
                row[j++] = (px ushr 8).toByte()
                row[j++] = px.toByte()
                i++
            }
            digest.update(row, 0, j)
        }
        return Proto.hex(digest.digest())
    }

    /** Client sent a hash it already has: skip re-sending pixels. */
    fun isUnchanged(frameHash: String, knownHash: String?): Boolean =
        !knownHash.isNullOrEmpty() &&
            knownHash.equals(frameHash, ignoreCase = true)
}
