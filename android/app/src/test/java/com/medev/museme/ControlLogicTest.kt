package com.medev.museme

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class ControlLogicTest {

    @Test
    fun minutesNormalizeLikeWindows() {
        assertEquals(15, ControlLogic.normalizeMinutes(0))
        assertEquals(15, ControlLogic.normalizeMinutes(-5))
        assertEquals(1, ControlLogic.normalizeMinutes(1))
        assertEquals(15, ControlLogic.normalizeMinutes(15))
        assertEquals(60, ControlLogic.normalizeMinutes(60))
        assertEquals(60, ControlLogic.normalizeMinutes(600))
    }

    @Test
    fun labelBounds() {
        assertNull(ControlLogic.validateLabel(""))
        assertNull(ControlLogic.validateLabel("Clicking Install"))
        assertNull(ControlLogic.validateLabel("x".repeat(120)))
        assertNotNull(ControlLogic.validateLabel("x".repeat(121)))
        assertNotNull(ControlLogic.validateLabel("two\nlines"))
        assertNotNull(ControlLogic.validateLabel("tab\there"))
    }

    @Test
    fun clickValidation() {
        assertNull(ControlLogic.validateAction(InputAction("click", x = 10, y = 20)))
        assertNull(
            ControlLogic.validateAction(
                InputAction("click", x = 10, y = 20, button = "right", count = 2),
            ),
        )
        assertNotNull(ControlLogic.validateAction(InputAction("click", x = -1, y = 0)))
        assertNotNull(
            ControlLogic.validateAction(InputAction("click", x = 20000, y = 0)),
        )
        assertNotNull(
            ControlLogic.validateAction(
                InputAction("click", x = 1, y = 1, button = "middle"),
            ),
        )
        assertNotNull(
            ControlLogic.validateAction(
                InputAction("click", x = 1, y = 1, count = 4),
            ),
        )
        // Screen bounds: screenshot coordinate space is enforced.
        assertNull(
            ControlLogic.validateAction(
                InputAction("click", x = 1079, y = 2399), 1080, 2400,
            ),
        )
        assertNotNull(
            ControlLogic.validateAction(
                InputAction("click", x = 1080, y = 10), 1080, 2400,
            ),
        )
    }

    @Test
    fun dragScrollMoveValidation() {
        assertNull(
            ControlLogic.validateAction(
                InputAction("drag", x = 1, y = 2, x2 = 3, y2 = 4),
            ),
        )
        assertNotNull(
            ControlLogic.validateAction(
                InputAction("drag", x = 1, y = 2, x2 = -3, y2 = 4),
            ),
        )
        assertNull(
            ControlLogic.validateAction(
                InputAction("scroll", x = 5, y = 5, delta = -240),
            ),
        )
        assertNotNull(
            ControlLogic.validateAction(
                InputAction("scroll", x = 5, y = 5, delta = 0),
            ),
        )
        assertNotNull(
            ControlLogic.validateAction(
                InputAction("scroll", x = 5, y = 5, delta = 20000),
            ),
        )
        assertNull(ControlLogic.validateAction(InputAction("move", x = 0, y = 0)))
    }

    @Test
    fun typeKeyWaitValidation() {
        assertNull(ControlLogic.validateAction(InputAction("type", text = "hello")))
        assertNotNull(ControlLogic.validateAction(InputAction("type", text = "")))
        assertNotNull(
            ControlLogic.validateAction(
                InputAction("type", text = "x".repeat(10001)),
            ),
        )
        for (key in listOf("back", "home", "recents", "enter", "escape", "BACK")) {
            assertNull(
                "key $key",
                ControlLogic.validateAction(InputAction("key", combo = key)),
            )
        }
        for (key in listOf("ctrl+s", "alt+tab", "tab", "f5", "")) {
            assertNotNull(
                "key $key",
                ControlLogic.validateAction(InputAction("key", combo = key)),
            )
        }
        assertNull(ControlLogic.validateAction(InputAction("wait", ms = 0)))
        assertNull(ControlLogic.validateAction(InputAction("wait", ms = 10000)))
        assertNotNull(ControlLogic.validateAction(InputAction("wait", ms = 10001)))
        assertNotNull(ControlLogic.validateAction(InputAction("wait", ms = -1)))
        assertNotNull(ControlLogic.validateAction(InputAction("teleport")))
        assertNull(ControlLogic.validateAction(
            InputAction("click", x = 1, y = 1, activityState = "thinking"),
        ))
        assertNotNull(ControlLogic.validateAction(
            InputAction("click", x = 1, y = 1, activityState = "dancing"),
        ))
        assertNotNull(
            ControlLogic.validateAction(
                InputAction("click", x = 1, y = 1, speed = "warp"),
            ),
        )
    }

    @Test
    fun auditDetailNeverContainsTypedText() {
        val detail = ControlLogic.auditDetail(
            InputAction("type", text = "hunter2-secret"),
        )
        assertEquals("input type len=14", detail)
        assertFalse(detail.contains("hunter2"))
        val clickDetail = ControlLogic.auditDetail(
            InputAction("click", x = 10, y = 20, label = "Tap OK"),
        )
        assertTrue(clickDetail.startsWith(
            "input click 10,20 button=left count=1 label_len=6 label_sha256=",
        ))
        assertFalse(clickDetail.contains("Tap OK"))
        assertEquals(
            "input key back",
            ControlLogic.auditDetail(InputAction("key", combo = "Back")),
        )
    }

    @Test
    fun screenshotParams() {
        assertNull(ControlLogic.validateScreenshot(0, 0))
        assertNull(ControlLogic.validateScreenshot(60, 1280))
        assertNotNull(ControlLogic.validateScreenshot(29, 0))
        assertNotNull(ControlLogic.validateScreenshot(96, 0))
        assertNotNull(ControlLogic.validateScreenshot(0, 319))
        assertNotNull(ControlLogic.validateScreenshot(0, 3841))
        // Fast defaults (v0.4.0): 1280 wide, lower JPEG quality.
        assertEquals(55, ControlLogic.screenshotQuality(0))
        assertEquals(1280, ControlLogic.screenshotMaxWidth(0))
        assertEquals(60, ControlLogic.screenshotQuality(60))
        assertEquals(1920, ControlLogic.screenshotMaxWidth(1920))
    }

    @Test
    fun countdownFormat() {
        assertEquals("15:00", ControlLogic.formatCountdown(15 * 60_000L))
        assertEquals("0:09", ControlLogic.formatCountdown(9_000L))
        assertEquals("1:01", ControlLogic.formatCountdown(60_500L))
        assertEquals("0:00", ControlLogic.formatCountdown(0L))
        assertEquals("0:00", ControlLogic.formatCountdown(-5_000L))
    }

    @Test
    fun sessionExpiry() {
        val state = ControlSessionState()
        assertFalse(state.isActive(1000))
        state.start(nowMs = 1000, minutes = 15)
        assertTrue(state.isActive(1000))
        assertTrue(state.isActive(1000 + 15 * 60_000L - 1))
        assertFalse(state.isActive(1000 + 15 * 60_000L))
        assertEquals(15 * 60_000L, state.remainingMs(1000))
        assertEquals(0L, state.remainingMs(1000 + 16 * 60_000L))
        state.stop()
        assertFalse(state.isActive(1000))
        // Minutes are normalized inside start too.
        state.start(nowMs = 0, minutes = 600)
        assertEquals(60 * 60_000L, state.expiresAtMs)
    }

    @Test
    fun physicalPause() {
        val state = ControlSessionState()
        state.notePhysicalInput(5000)
        assertFalse(state.isPhysicallyPaused(5000)) // no session: no-op
        state.start(nowMs = 0, minutes = 15)
        state.notePhysicalInput(10_000)
        assertTrue(state.isPhysicallyPaused(10_000))
        assertTrue(state.isPhysicallyPaused(19_999))
        assertFalse(state.isPhysicallyPaused(20_000))
        assertEquals(10_000L, state.physicalPauseRemainingMs(10_000))
        // Session clock keeps running during the pause.
        assertTrue(state.isActive(20_000))
        state.stop()
        assertFalse(state.isPhysicallyPaused(10_000))
    }

    @Test
    fun capabilitiesNeedAllThreeLocks() {
        val all = CapabilityLogic.evaluate(
            ControlGrants(
                accessibilityEnabled = true,
                masterToggleOn = true,
                overlayGranted = true,
            ),
        )
        assertTrue(all.control)
        assertTrue(all.screenshot)
        assertTrue(all.reasons.isEmpty())

        val none = CapabilityLogic.evaluate(
            ControlGrants(
                accessibilityEnabled = false,
                masterToggleOn = false,
                overlayGranted = false,
            ),
        )
        assertFalse(none.control)
        assertFalse(none.screenshot)
        assertEquals(3, none.reasons.size)

        val noOverlay = CapabilityLogic.evaluate(
            ControlGrants(
                accessibilityEnabled = true,
                masterToggleOn = true,
                overlayGranted = false,
            ),
        )
        assertFalse(noOverlay.control)
        assertEquals(1, noOverlay.reasons.size)
        assertTrue(noOverlay.reasons[0].contains("overlay", ignoreCase = true) ||
            noOverlay.reasons[0].contains("red frame"))
    }
}
