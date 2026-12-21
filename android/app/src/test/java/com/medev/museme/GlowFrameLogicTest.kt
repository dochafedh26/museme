package com.medev.museme

import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

class GlowFrameLogicTest {

    // K13-class phone: 1080x2362 @ density 2.75.
    @Test
    fun phonePortrait() {
        val m = GlowFrameLogic.metrics(1080, 2362, 2.75f, topInsetPx = 80)
        assertEquals(3.5f * 2.75f, m.coreWidthPx, 0.01f)
        assertTrue(m.glowLayers.size >= 5)
        // Glow fades inward: widest layer faintest, narrowest strongest.
        assertTrue(m.glowLayers.first().first > m.glowLayers.last().first)
        assertTrue(m.glowLayers.first().second < m.glowLayers.last().second)
        // Pill capped at 420dp, top margin clears the inset.
        assertTrue(m.pillWidthPx <= (420 * 2.75).toInt() + 1)
        assertEquals(80 + (12 * 2.75).toInt(), m.pillTopMarginPx)
        assertTrue(m.stopMinHeightPx >= (48 * 2.75).toInt())
    }

    @Test
    fun phoneLandscapePillStillCapped() {
        val portrait = GlowFrameLogic.metrics(1080, 2362, 2.75f, 80)
        val landscape = GlowFrameLogic.metrics(2362, 1080, 2.75f, 0)
        assertEquals((420 * 2.75).toInt(), landscape.pillWidthPx)
        assertTrue(portrait.pillWidthPx < landscape.pillWidthPx)
        assertEquals(portrait.cornerRadiusPx, landscape.cornerRadiusPx, 0.01f)
        assertEquals((12 * 2.75).toInt(), landscape.pillTopMarginPx)
    }

    @Test
    fun smallLowDensityScreenGlowShrinks() {
        // 480x800 @ mdpi: glow must not dominate the short side.
        val m = GlowFrameLogic.metrics(480, 800, 1.0f, 24)
        val widest = m.glowLayers.first().first
        assertTrue("widest glow $widest too deep", widest <= 480 * 0.09f)
        assertTrue(m.pillWidthPx <= 480)
        assertTrue(m.cornerRadiusPx >= 14f)
    }

    @Test
    fun tabletHighDensityScalesInDp() {
        // Same dp size at two densities -> px scale with density.
        val mdpi = GlowFrameLogic.metrics(800, 1280, 1.0f, 24)
        val xhdpi = GlowFrameLogic.metrics(1600, 2560, 2.0f, 48)
        assertEquals(mdpi.coreWidthPx * 2, xhdpi.coreWidthPx, 0.01f)
        assertEquals(mdpi.pillWidthPx * 2, xhdpi.pillWidthPx)
        assertEquals(mdpi.cornerRadiusPx * 2, xhdpi.cornerRadiusPx, 0.01f)
    }

    @Test
    fun foldableCoverNarrowWidth() {
        // Narrow cover screen 904x2316 @ 3.0 (~301dp wide).
        val m = GlowFrameLogic.metrics(904, 2316, 3.0f, 90)
        assertTrue(m.pillWidthPx <= 904)
        assertTrue(m.pillWidthPx >= (260 * 3.0).toInt() - 1)
        assertTrue(m.glowLayers.first().first <= 904 * 0.10f)
    }

    @Test
    fun degenerateInputsStaySafe() {
        val m = GlowFrameLogic.metrics(0, 0, 0f, 0)
        assertTrue(m.coreWidthPx > 0)
        assertTrue(m.pillWidthPx >= 0)
        assertTrue(m.glowLayers.all { it.second in 0..255 })
    }

    @Test
    fun pulseIsBoundedAndSmooth() {
        var prev = GlowFrameLogic.pulseScale(0)
        for (t in 0..3200 step 50) {
            val s = GlowFrameLogic.pulseScale(t.toLong())
            assertTrue(s in 0.70f..1.0f)
            assertTrue(kotlin.math.abs(s - prev) < 0.05f)
            prev = s
        }
        assertEquals(
            GlowFrameLogic.pulseScale(0),
            GlowFrameLogic.pulseScale(GlowFrameLogic.PULSE_PERIOD_MS),
            0.001f,
        )
        assertEquals(255, GlowFrameLogic.layerAlpha(255, 1.0f))
        assertEquals(0, GlowFrameLogic.layerAlpha(0, 1.0f))
    }
}
