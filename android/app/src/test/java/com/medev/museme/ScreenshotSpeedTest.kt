package com.medev.museme

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class ScreenshotSpeedTest {
    @Test
    fun fastDefaults() {
        assertEquals(1280, ControlLogic.DEFAULT_SCREENSHOT_MAX_WIDTH)
        assertEquals(55, ControlLogic.DEFAULT_SCREENSHOT_QUALITY)
        assertEquals(1280, ControlLogic.screenshotMaxWidth(0))
        assertEquals(55, ControlLogic.screenshotQuality(0))
        // Explicit values still win.
        assertEquals(800, ControlLogic.screenshotMaxWidth(800))
        assertEquals(85, ControlLogic.screenshotQuality(85))
    }

    @Test
    fun fastMotionIsDefaultNaturalIsOptIn() {
        assertTrue(ControlLogic.isFastMotion(""))
        assertTrue(ControlLogic.isFastMotion("fast"))
        assertFalse(ControlLogic.isFastMotion("natural"))
        // Fast cursor teleports; natural keeps smooth travel.
        assertEquals(0L, ControlLogic.cursorTravelMs(0, 0, 900, 900, ""))
        assertTrue(ControlLogic.cursorTravelMs(0, 0, 900, 900, "natural") > 0)
    }

    @Test
    fun regionClamp() {
        val error = arrayOfNulls<String>(1)
        val inside = ScreenshotLogic.clampRegion(
            ScreenshotRegion(100, 200, 300, 400), 1080, 2400, error,
        )
        assertEquals(ScreenshotRegion(100, 200, 300, 400), inside)
        // Partially outside clamps to the screen edge.
        val clamped = ScreenshotLogic.clampRegion(
            ScreenshotRegion(1000, 2300, 500, 500), 1080, 2400, error,
        )
        assertEquals(ScreenshotRegion(1000, 2300, 80, 100), clamped)
        // Nonsense is rejected with a reason.
        assertNull(
            ScreenshotLogic.clampRegion(
                ScreenshotRegion(0, 0, 0, 100), 1080, 2400, error,
            ),
        )
        assertTrue(error[0]!!.contains("positive"))
        assertNull(
            ScreenshotLogic.clampRegion(
                ScreenshotRegion(2000, 0, 100, 100), 1080, 2400, error,
            ),
        )
        assertTrue(error[0]!!.contains("outside"))
        assertNull(
            ScreenshotLogic.clampRegion(
                ScreenshotRegion(-1, 0, 100, 100), 1080, 2400, error,
            ),
        )
    }

    @Test
    fun frameHashUnchangedDetection() {
        val pixels = IntArray(4 * 3) { 0xFF112233.toInt() }
        val hash = ScreenshotLogic.frameHash(pixels, 4, 3, null)
        assertEquals(64, hash.length)
        assertEquals(hash, ScreenshotLogic.frameHash(pixels.copyOf(), 4, 3, null))
        assertTrue(ScreenshotLogic.isUnchanged(hash, hash))
        assertTrue(ScreenshotLogic.isUnchanged(hash, hash.uppercase()))
        assertFalse(ScreenshotLogic.isUnchanged(hash, null))
        assertFalse(ScreenshotLogic.isUnchanged(hash, ""))
        // One pixel differs: different frame.
        val changed = pixels.copyOf().also { it[0] = 0xFF445566.toInt() }
        assertFalse(
            ScreenshotLogic.isUnchanged(
                ScreenshotLogic.frameHash(changed, 4, 3, null), hash,
            ),
        )
        // Same pixels, different crop: different hash domain.
        val cropped = ScreenshotLogic.frameHash(
            pixels, 4, 3, ScreenshotRegion(0, 0, 4, 3),
        )
        assertFalse(cropped == hash)
    }
}
