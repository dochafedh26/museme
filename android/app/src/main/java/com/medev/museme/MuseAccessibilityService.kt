package com.medev.museme

import android.accessibilityservice.AccessibilityService
import android.accessibilityservice.AccessibilityServiceInfo
import android.accessibilityservice.GestureDescription
import android.content.ComponentName
import android.content.Context
import android.graphics.Path
import android.graphics.Rect
import android.os.Bundle
import android.provider.Settings
import android.view.accessibility.AccessibilityEvent
import android.view.accessibility.AccessibilityNodeInfo
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import kotlin.math.abs
import kotlin.math.hypot

/**
 * Tier 2 input + screen reading. The user enables this service in
 * Android Settings (sideloaded: App info → ⋮ → "Allow restricted
 * settings" first); MuseME can never enable it itself.
 *
 * Input: dispatchGesture tap/long-press/swipe, node actions for
 * typing (ACTION_SET_TEXT on the focused editable field) and Enter
 * (ACTION_IME_ENTER), global actions back/home/recents.
 *
 * Privacy: password nodes are never read — ui_tree redacts their
 * text and typing into a password field is refused. FLAG_SECURE
 * windows are respected by MediaProjection (black frames); this
 * service does not scrape secure windows as a workaround.
 *
 * Physical-input pause (best effort, documented limits): touch-
 * interaction / gesture-detection / click / long-click / scroll /
 * text-changed / window-state accessibility events (any package,
 * including MuseME itself) plus the control overlay's
 * FLAG_WATCH_OUTSIDE_TOUCH watcher (any touch outside the pill,
 * in any app — the v0.2.3 fix for background touches that emit
 * no click/scroll event) that arrive outside the suppression window
 * around our own gestures are treated as the user touching the
 * phone and pause Muse's input for 10 s. Touch exploration is
 * never requested (it breaks normal touch); where the OS only
 * delivers touch-interaction events in that mode, click/scroll
 * events carry the detection. Android gives no reliable
 * "this event was physical" bit, so a slow app reaction to our
 * tap (>1.2 s later) can false-trigger a pause, and a physical
 * touch that produces no such event (e.g. on a canvas) can be
 * missed. The Stop pill and session expiry remain the hard stops.
 */
class MuseAccessibilityService : AccessibilityService() {

    override fun onServiceConnected() {
        super.onServiceConnected()
        instance = this
        // Re-assert the subscription programmatically: all packages
        // (packageNames = null), expanded event set, no timeout.
        // Guards against a stale XML config after an app update
        // (Android only re-reads the XML on rebind) and against
        // OEMs narrowing delivery to the foreground package.
        // Copying the existing info preserves gestures/window
        // content capabilities granted by the XML.
        try {
            val info = serviceInfo
            if (info != null) {
                info.eventTypes =
                    AccessibilityEvent.TYPE_VIEW_CLICKED or
                    AccessibilityEvent.TYPE_VIEW_LONG_CLICKED or
                    AccessibilityEvent.TYPE_VIEW_CONTEXT_CLICKED or
                    AccessibilityEvent.TYPE_VIEW_SELECTED or
                    AccessibilityEvent.TYPE_VIEW_SCROLLED or
                    AccessibilityEvent.TYPE_VIEW_TEXT_CHANGED or
                    AccessibilityEvent.TYPE_VIEW_TEXT_SELECTION_CHANGED or
                    AccessibilityEvent.TYPE_WINDOW_STATE_CHANGED or
                    AccessibilityEvent.TYPE_VIEW_FOCUSED or
                    AccessibilityEvent.TYPE_TOUCH_INTERACTION_START or
                    AccessibilityEvent.TYPE_TOUCH_INTERACTION_END or
                    AccessibilityEvent.TYPE_GESTURE_DETECTION_START or
                    AccessibilityEvent.TYPE_GESTURE_DETECTION_END
                info.packageNames = null
                info.notificationTimeout = 0
                info.flags = info.flags or
                    AccessibilityServiceInfo.FLAG_REPORT_VIEW_IDS or
                    AccessibilityServiceInfo.FLAG_RETRIEVE_INTERACTIVE_WINDOWS
                serviceInfo = info
            }
        } catch (ignored: Exception) {
            // XML config still applies; detection degrades, not breaks.
        }
        AuditLog.get(this).log("accessibility", "service connected", "enabled")
        // A session suspended for accessibility_off resumes here
        // (still needs unlock + fresh capture consent).
        ControlManager.onAccessibilityConnected(this)
    }

    override fun onUnbind(intent: android.content.Intent?): Boolean {
        if (instance === this) instance = null
        // Input path gone: suspend (no input/screenshot) rather
        // than kill; re-enabling + unlock + capture consent resumes.
        ControlManager.onAccessibilityLost(this)
        AuditLog.get(this).log("accessibility", "service unbound", "disabled")
        return super.onUnbind(intent)
    }

    override fun onDestroy() {
        if (instance === this) instance = null
        ControlManager.onAccessibilityLost(this)
        super.onDestroy()
    }

    override fun onInterrupt() {
        // Nothing to interrupt: gestures are short and synchronous.
    }

    override fun onAccessibilityEvent(event: AccessibilityEvent?) {
        if (event == null) return
        // NOTE: events from our own package count. The user touches
        // the screen while MuseME is foreground just as often as in
        // other apps; ignoring own-package events (v0.2.1) meant
        // the amber pause never fired in that common case. Our own
        // injected gestures are excluded by the suppression window;
        // the Stop pill ends the session regardless.
        val now = System.currentTimeMillis()
        val category = PhysicalInputLogic.categoryOf(
            event.packageName?.toString(), packageName,
        )
        if (PhysicalInputLogic.isPhysical(
                event.eventType,
                ControlManager.isControllable(),
                now,
                suppressPhysicalUntilMs,
                category,
            )
        ) {
            ControlManager.notePhysicalInput(
                this,
                PhysicalInputLogic.eventName(event.eventType),
                category.name.lowercase(),
            )
        }
    }

    // --- Gestures ------------------------------------------------------

    /**
     * Dispatch one stroke and block until it completes/cancels.
     * Sets the physical-input suppression window before dispatch and
     * extends it past completion so our own click/scroll events are
     * not mistaken for the user's touch.
     */
    private fun gesture(path: Path, durationMs: Long): Boolean {
        suppressPhysicalUntilMs =
            System.currentTimeMillis() + durationMs + SUPPRESS_AFTER_MS
        val latch = CountDownLatch(1)
        var completed = false
        val description = GestureDescription.Builder()
            .addStroke(GestureDescription.StrokeDescription(path, 0, durationMs))
            .build()
        val dispatched = dispatchGesture(
            description,
            object : GestureResultCallback() {
                override fun onCompleted(gestureDescription: GestureDescription?) {
                    completed = true
                    suppressPhysicalUntilMs =
                        System.currentTimeMillis() + SUPPRESS_AFTER_MS
                    latch.countDown()
                }

                override fun onCancelled(gestureDescription: GestureDescription?) {
                    suppressPhysicalUntilMs =
                        System.currentTimeMillis() + SUPPRESS_AFTER_MS
                    latch.countDown()
                }
            },
            null,
        )
        if (!dispatched) return false
        latch.await(durationMs + 3000, TimeUnit.MILLISECONDS)
        return completed
    }

    fun tap(x: Int, y: Int, longPress: Boolean): Boolean {
        val path = Path().apply { moveTo(x.toFloat(), y.toFloat()) }
        return gesture(path, if (longPress) LONG_PRESS_MS else TAP_MS)
    }

    fun swipe(x1: Int, y1: Int, x2: Int, y2: Int, fast: Boolean): Boolean {
        val distance = hypot((x2 - x1).toDouble(), (y2 - y1).toDouble())
        val duration = if (fast) {
            150L
        } else {
            // Human-ish: ~0.35 ms/px clamped, like the Windows drag.
            (distance * 0.35).toLong().coerceIn(200L, 900L)
        }
        val path = Path().apply {
            moveTo(x1.toFloat(), y1.toFloat())
            lineTo(x2.toFloat(), y2.toFloat())
        }
        return gesture(path, duration)
    }

    // --- Node actions --------------------------------------------------

    private fun focusedEditable(): AccessibilityNodeInfo? {
        val root = rootInActiveWindow ?: return null
        val focused = root.findFocus(AccessibilityNodeInfo.FOCUS_INPUT)
        if (focused != null && focused.isEditable) return focused
        return null
    }

    /**
     * Type into the focused editable field via ACTION_SET_TEXT,
     * inserting at the cursor (replacing any selection). Returns
     * null on success, else an error message. Password fields are
     * refused outright: Muse never types credentials.
     */
    fun typeText(text: String): String? {
        val node = focusedEditable()
            ?: return "no focused text field — tap a text field first, then type"
        if (node.isPassword) {
            return "refused: focused field is a password field"
        }
        suppressPhysicalUntilMs = System.currentTimeMillis() + SUPPRESS_AFTER_MS
        val existing = node.text?.toString() ?: ""
        // Hint text is exposed as text on empty fields by some apps;
        // isShowingHintText (API 26+) tells them apart.
        val current = if (node.isShowingHintText) "" else existing
        val selStart = node.textSelectionStart
        val selEnd = node.textSelectionEnd
        val newText: String
        val newCursor: Int
        if (selStart in 0..current.length && selEnd in selStart..current.length) {
            newText = current.substring(0, selStart) + text +
                current.substring(selEnd)
            newCursor = selStart + text.length
        } else {
            newText = current + text
            newCursor = newText.length
        }
        val args = Bundle().apply {
            putCharSequence(
                AccessibilityNodeInfo.ACTION_ARGUMENT_SET_TEXT_CHARSEQUENCE,
                newText,
            )
        }
        if (!node.performAction(AccessibilityNodeInfo.ACTION_SET_TEXT, args)) {
            return "the focused field refused ACTION_SET_TEXT"
        }
        val selArgs = Bundle().apply {
            putInt(AccessibilityNodeInfo.ACTION_ARGUMENT_SELECTION_START_INT, newCursor)
            putInt(AccessibilityNodeInfo.ACTION_ARGUMENT_SELECTION_END_INT, newCursor)
        }
        node.performAction(AccessibilityNodeInfo.ACTION_SET_SELECTION, selArgs)
        suppressPhysicalUntilMs = System.currentTimeMillis() + SUPPRESS_AFTER_MS
        return null
    }

    /** Enter key: IME action on the focused field (API 30+). */
    fun pressEnter(): String? {
        val node = focusedEditable()
            ?: return "enter needs a focused text field on Android"
        if (node.isPassword) return "refused: focused field is a password field"
        suppressPhysicalUntilMs = System.currentTimeMillis() + SUPPRESS_AFTER_MS
        val ok = node.performAction(
            AccessibilityNodeInfo.AccessibilityAction.ACTION_IME_ENTER.id,
        )
        suppressPhysicalUntilMs = System.currentTimeMillis() + SUPPRESS_AFTER_MS
        return if (ok) null else "the focused field refused the IME enter action"
    }

    fun globalAction(name: String): Boolean {
        suppressPhysicalUntilMs = System.currentTimeMillis() + SUPPRESS_AFTER_MS
        val action = when (name) {
            "back", "escape" -> GLOBAL_ACTION_BACK
            "home" -> GLOBAL_ACTION_HOME
            "recents" -> GLOBAL_ACTION_RECENTS
            else -> return false
        }
        val ok = performGlobalAction(action)
        suppressPhysicalUntilMs = System.currentTimeMillis() + SUPPRESS_AFTER_MS
        return ok
    }

    // --- UI tree -------------------------------------------------------

    data class UiNode(
        val depth: Int,
        val text: String,
        val description: String,
        val className: String,
        val viewId: String,
        val bounds: Rect,
        val clickable: Boolean,
        val editable: Boolean,
        val password: Boolean,
        val focused: Boolean,
        val scrollable: Boolean,
        val checked: Boolean?,
    )

    data class UiTree(
        val packageName: String,
        val nodes: List<UiNode>,
        val truncated: Boolean,
    )

    /**
     * Bounded node-tree dump of the active window. Depth and count
     * caps keep the payload small; password node text is redacted
     * (never read into the response or audit), other text is
     * truncated per node.
     */
    fun uiTree(maxDepth: Int = MAX_TREE_DEPTH, maxNodes: Int = MAX_TREE_NODES): UiTree? {
        val root = rootInActiveWindow ?: return null
        val nodes = mutableListOf<UiNode>()
        var truncated = false
        fun walk(node: AccessibilityNodeInfo, depth: Int) {
            if (nodes.size >= maxNodes) {
                truncated = true
                return
            }
            val bounds = Rect()
            node.getBoundsInScreen(bounds)
            val password = node.isPassword
            nodes.add(
                UiNode(
                    depth = depth,
                    text = if (password) {
                        ""
                    } else {
                        (node.text?.toString() ?: "").take(MAX_NODE_TEXT)
                    },
                    description = (node.contentDescription?.toString() ?: "")
                        .take(MAX_NODE_TEXT),
                    className = node.className?.toString() ?: "",
                    viewId = node.viewIdResourceName ?: "",
                    bounds = bounds,
                    clickable = node.isClickable,
                    editable = node.isEditable,
                    password = password,
                    focused = node.isFocused,
                    scrollable = node.isScrollable,
                    checked = if (node.isCheckable) node.isChecked else null,
                ),
            )
            if (depth >= maxDepth) {
                if (node.childCount > 0) truncated = true
                return
            }
            for (i in 0 until node.childCount) {
                val child = node.getChild(i) ?: continue
                walk(child, depth + 1)
                if (nodes.size >= maxNodes) {
                    truncated = true
                    break
                }
            }
        }
        walk(root, 0)
        return UiTree(
            packageName = root.packageName?.toString() ?: "",
            nodes = nodes,
            truncated = truncated,
        )
    }

    companion object {
        @Volatile
        var instance: MuseAccessibilityService? = null
            private set

        /** Events before this instant are assumed to be our own echo. */
        @Volatile
        private var suppressPhysicalUntilMs: Long = 0L

        /** True while our own injected gesture echo is expected. */
        fun isSuppressed(nowMs: Long = System.currentTimeMillis()): Boolean =
            nowMs < suppressPhysicalUntilMs

        private const val TAP_MS = 60L
        private const val LONG_PRESS_MS = 600L
        private const val SUPPRESS_AFTER_MS = 1200L
        const val MAX_TREE_DEPTH = 14
        const val MAX_TREE_NODES = 300
        private const val MAX_NODE_TEXT = 200

        /**
         * True only when the service is both enabled in Settings
         * and actually bound (instance connected). Enabled-but-not-
         * bound (just toggled, OEM delay) reports false honestly.
         */
        fun isEnabled(ctx: Context): Boolean =
            instance != null && isEnabledInSettings(ctx)

        fun isEnabledInSettings(ctx: Context): Boolean {
            val enabled = Settings.Secure.getString(
                ctx.contentResolver,
                Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES,
            ) ?: return false
            val expected = ComponentName(
                ctx.packageName,
                MuseAccessibilityService::class.java.name,
            ).flattenToString()
            val expectedShort = ComponentName(
                ctx.packageName,
                ".MuseAccessibilityService",
            ).flattenToString()
            return enabled.split(':').any {
                it.equals(expected, ignoreCase = true) ||
                    it.equals(expectedShort, ignoreCase = true)
            }
        }

        /** Scroll swipe distance for a Windows wheel delta (120 = notch). */
        fun scrollDistancePx(delta: Int, screenHeight: Int): Int {
            val notches = abs(delta) / 120.0
            val px = (notches * screenHeight * 0.35).toInt()
            return px.coerceIn(screenHeight / 8, (screenHeight * 0.8).toInt())
        }
    }
}
