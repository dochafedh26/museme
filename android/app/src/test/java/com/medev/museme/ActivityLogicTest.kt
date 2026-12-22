package com.medev.museme

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class ActivityLogicTest {

    @Test
    fun stateNormalizationAndValidation() {
        assertEquals(ActivityState.THINKING, ActivityLogic.normalizeState("thinking"))
        assertEquals(ActivityState.THINKING, ActivityLogic.normalizeState(" Think "))
        assertEquals(ActivityState.CLICKING, ActivityLogic.normalizeState("click"))
        assertEquals(ActivityState.PAUSED, ActivityLogic.normalizeState("physical-pause"))
        assertEquals(ActivityState.LOOKING, ActivityLogic.normalizeState("ui_tree"))
        assertNull(ActivityLogic.normalizeState(""))
        assertNull(ActivityLogic.normalizeState("dancing"))
        assertNull(ActivityLogic.validateUpdate("thinking", "Installing"))
        assertNull(ActivityLogic.validateUpdate("", "label only"))
        assertNotNull(ActivityLogic.validateUpdate("dancing", "x"))
        assertNotNull(ActivityLogic.validateUpdate("", ""))
        assertNull(ActivityLogic.validateUpdate("working", "x".repeat(120)))
        assertNotNull(ActivityLogic.validateUpdate("working", "x".repeat(121)))
        assertNotNull(ActivityLogic.validateUpdate("working", "two\nlines"))
        assertNotNull(ActivityLogic.validateUpdate("working", "tab\there"))
        assertNotNull(ActivityLogic.validateUpdate("working", "bell\u0007"))
    }

    @Test
    fun derivedStatesAndLabels() {
        assertEquals(
            ActivityState.CLICKING,
            ActivityLogic.deriveState(InputAction("click", x = 1, y = 2)),
        )
        assertEquals(
            ActivityState.TYPING,
            ActivityLogic.deriveState(InputAction("type", text = "hi")),
        )
        assertEquals(
            ActivityState.WAITING,
            ActivityLogic.deriveState(InputAction("wait", ms = 500)),
        )
        assertEquals(
            ActivityState.WORKING,
            ActivityLogic.deriveState(InputAction("drag", x = 0, y = 0, x2 = 9, y2 = 9)),
        )
        assertEquals(
            ActivityState.THINKING,
            ActivityLogic.deriveState(InputAction("move", x = 3, y = 4)),
        )
        // Explicit state on the action wins over derivation.
        assertEquals(
            ActivityState.THINKING,
            ActivityLogic.deriveState(
                InputAction("click", x = 1, y = 2, activityState = "thinking"),
            ),
        )
        assertEquals("Long-pressing", ActivityLogic.deriveLabel(
            InputAction("click", button = "right"),
        ))
        // Derived label never contains typed text.
        assertEquals("Typing", ActivityLogic.deriveLabel(
            InputAction("type", text = "hunter2-secret"),
        ))
    }

    @Test
    fun elapsedClockRestartsOnlyOnChange() {
        val tracker = ActivityTracker()
        tracker.reset(nowMs = 1_000, cursorX = 100, cursorY = 200)
        assertEquals("Thinking (0s)", tracker.snapshot.displayText(1_000))
        assertEquals("Thinking (12s)", tracker.snapshot.displayText(13_000))
        // Identical update + cursor move: clock keeps running.
        assertFalse(tracker.update(ActivityState.THINKING, null, 13_000, 300, 400))
        assertEquals(12L, tracker.snapshot.elapsedSec(13_000))
        assertEquals(300, tracker.snapshot.cursorX)
        // Label change restarts; state change restarts.
        assertTrue(tracker.update(null, "Installing the app", 14_000))
        assertEquals(
            "Thinking (0s) · Installing the app",
            tracker.snapshot.displayText(14_000),
        )
        assertTrue(tracker.update(ActivityState.CLICKING, null, 16_500))
        assertEquals(
            "Clicking (2s) · Installing the app",
            tracker.snapshot.displayText(18_500),
        )
        // Long labels truncate for display, validation bound is 120.
        val long = "x".repeat(120)
        tracker.update(ActivityState.WORKING, long, 20_000)
        val shown = tracker.snapshot.displayText(20_000)
        assertTrue(shown.endsWith("…"))
        assertTrue(shown.length < 70)
    }

    @Test
    fun capsuleEdgeFlipAndClamp() {
        // Centre cursor: capsule to the right, vertically centred.
        val centre = ActivityLogic.placeCapsule(
            1080, 2400, 400, 90, 540, 1200, marginPx = 24, gapPx = 70,
        )
        assertFalse(centre.flippedLeft)
        assertEquals(610, centre.x)
        assertEquals(1155, centre.y)
        // Right edge: flips left of the cursor.
        val right = ActivityLogic.placeCapsule(
            1080, 2400, 400, 90, 1040, 1200, marginPx = 24, gapPx = 70,
        )
        assertTrue(right.flippedLeft)
        assertEquals(1040 - 70 - 400, right.x)
        // Left edge stays right-side but clamped inside margin.
        val left = ActivityLogic.placeCapsule(
            1080, 2400, 400, 90, 10, 1200, marginPx = 24, gapPx = 70,
        )
        assertFalse(left.flippedLeft)
        assertTrue(left.x >= 24)
        // Top/bottom clamp.
        val top = ActivityLogic.placeCapsule(
            1080, 2400, 400, 90, 540, 0, marginPx = 24, gapPx = 70,
        )
        assertEquals(24, top.y)
        val bottom = ActivityLogic.placeCapsule(
            1080, 2400, 400, 90, 540, 2400, marginPx = 24, gapPx = 70,
        )
        assertEquals(2400 - 90 - 24, bottom.y)
        // Capsule wider than the screen still lands inside margins.
        val wide = ActivityLogic.placeCapsule(
            360, 640, 500, 90, 180, 320, marginPx = 16, gapPx = 40,
        )
        assertEquals(16, wide.x)
    }

    @Test
    fun wakeLockGateIsIdempotent() {
        val gate = WakeLockGate()
        assertFalse(gate.held)
        assertEquals(WakeLockGate.Transition.ACQUIRED, gate.sync(true))
        assertEquals(WakeLockGate.Transition.NONE, gate.sync(true))
        assertEquals(WakeLockGate.Transition.NONE, gate.sync(true))
        assertTrue(gate.held)
        assertEquals(WakeLockGate.Transition.RELEASED, gate.sync(false))
        assertEquals(WakeLockGate.Transition.NONE, gate.sync(false))
        assertFalse(gate.held)
        // Re-acquire after release (resume path).
        assertEquals(WakeLockGate.Transition.ACQUIRED, gate.sync(true))
        gate.forget()
        assertFalse(gate.held)
        assertEquals(WakeLockGate.Transition.ACQUIRED, gate.sync(true))
    }

    @Test
    fun screenOffSuspendsAndResumeNeedsProjectionConsent() {
        val state = ControlSessionState()
        state.start(nowMs = 0, minutes = 15)
        assertTrue(state.isControllable(1_000))
        assertFalse(state.needsProjectionConsent(1_000))

        // Screen off: alive but inert, capture consent required.
        assertTrue(state.suspend("screen_off", 2_000))
        assertTrue(state.isActive(3_000))
        assertFalse(state.isControllable(3_000))
        assertTrue(state.isSuspended(3_000))
        assertEquals("suspended_screen_off", state.statusWire(3_000))
        assertTrue(state.needsProjectionConsent(3_000))
        assertFalse(state.projectionReady)
        // Re-suspend same reason is not a new transition.
        assertFalse(state.suspend("screen_off", 3_500))

        // Screen on but locked: refine to suspended_locked.
        assertTrue(state.onScreenOnLocked(4_000))
        assertEquals("suspended_locked", state.statusWire(4_000))
        assertFalse(state.isControllable(4_000))

        // Unlock: awaiting projection, still not controllable until
        // the fresh capture consent attaches.
        assertTrue(state.onUnlocked(5_000))
        assertEquals("awaiting_projection", state.statusWire(5_000))
        assertFalse(state.isControllable(5_000))
        assertTrue(state.needsProjectionConsent(5_000))

        assertTrue(state.markProjectionReady(6_000))
        assertTrue(state.isControllable(6_000))
        assertEquals("active", state.statusWire(6_000))
        assertEquals("", state.suspendReason)

        // Expiry clock kept running through the whole suspension.
        assertEquals(15 * 60_000L, state.expiresAtMs)
        assertFalse(state.isActive(15 * 60_000L))
    }

    @Test
    fun lockedAndScreenOffGateDeniesRetryably() {
        // Even if phase has not caught up, locked/off denies.
        assertNotNull(
            SessionLogic.gateError(SessionPhase.ACTIVE, true, interactive = true, locked = true),
        )
        assertNotNull(
            SessionLogic.gateError(SessionPhase.ACTIVE, true, interactive = false, locked = false),
        )
        assertTrue(
            SessionLogic.gateError(
                SessionPhase.SUSPENDED_LOCKED, true, interactive = true, locked = true,
            )!!.contains("suspended (locked)"),
        )
        assertTrue(
            SessionLogic.gateError(
                SessionPhase.SUSPENDED_SCREEN_OFF, true, interactive = false, locked = true,
            )!!.contains("suspended (screen_off)"),
        )
        assertNull(
            SessionLogic.gateError(SessionPhase.ACTIVE, true, interactive = true, locked = false),
        )
        assertEquals(
            "no active control session",
            SessionLogic.gateError(SessionPhase.NONE, false, interactive = true, locked = false),
        )
        assertTrue(SessionLogic.isRetryable(SessionPhase.SUSPENDED_LOCKED, true))
        assertFalse(SessionLogic.isRetryable(SessionPhase.ACTIVE, true))
        assertFalse(SessionLogic.isRetryable(SessionPhase.NONE, false))
    }

    @Test
    fun wakeLockDesiredOnlyWhileRunnable() {
        assertTrue(SessionLogic.wakeLockDesired(SessionPhase.ACTIVE, true))
        assertTrue(SessionLogic.wakeLockDesired(SessionPhase.AWAITING_PROJECTION, true, resumeInFlight = true))
        assertFalse(SessionLogic.wakeLockDesired(SessionPhase.AWAITING_PROJECTION, true))
        assertFalse(SessionLogic.wakeLockDesired(SessionPhase.SUSPENDED_SCREEN_OFF, true))
        assertFalse(SessionLogic.wakeLockDesired(SessionPhase.SUSPENDED_LOCKED, true))
        assertFalse(SessionLogic.wakeLockDesired(SessionPhase.AWAITING_ACCESSIBILITY, true))
        assertFalse(SessionLogic.wakeLockDesired(SessionPhase.ACTIVE, false))
    }

    @Test
    fun accessibilitySuspendAndExpiryWhileSuspended() {
        val state = ControlSessionState()
        state.start(nowMs = 0, minutes = 1)
        assertTrue(state.suspend("accessibility_off", 1_000))
        assertEquals("awaiting_accessibility", state.statusWire(1_000))
        // Unlock alone does not resume past missing accessibility.
        assertFalse(state.onUnlocked(2_000))
        // Expiry while suspended: session simply ends.
        assertTrue(state.isActive(59_999))
        assertFalse(state.isActive(60_000))
        assertEquals("inactive", state.statusWire(60_000))
        state.stop()
        assertEquals(SessionPhase.NONE, state.phase)
    }

    @Test
    fun physicalPauseOnlyWhileControllable() {
        val state = ControlSessionState()
        state.start(nowMs = 0, minutes = 15)
        state.notePhysicalInput(1_000)
        assertTrue(state.isPhysicallyPaused(1_000))
        state.suspend("screen_off", 2_000)
        assertFalse(state.isPhysicallyPaused(2_000))
        state.notePhysicalInput(3_000)
        assertFalse(state.isPhysicallyPaused(3_000))
    }

    @Test
    fun labelAuditIsLengthAndHashOnly() {
        val audit = ActivityLogic.labelAudit("Installing secret app")
        assertTrue(audit.startsWith("label_len=21 label_sha256="))
        assertFalse(audit.contains("secret"))
        assertEquals(16, audit.substringAfter("label_sha256=").length)
    }

    @Test
    fun cursorTravelBounded() {
        assertEquals(90L, ActivityLogic.cursorTravelMs(0, 0, 0, 0))
        val far = ActivityLogic.cursorTravelMs(0, 0, 4000, 4000)
        assertTrue(far in 90L..420L)
        assertTrue(
            ActivityLogic.cursorTravelMs(0, 0, 500, 0) >
                ActivityLogic.cursorTravelMs(0, 0, 50, 0),
        )
    }
}
