package com.medev.museme

import kotlin.math.min
import kotlin.math.roundToInt
import kotlin.math.sin

/**
 * Pure layout math for the glowing control frame + pill.
 * No Android types, so every screen size / density / orientation
 * combination is unit-testable on the JVM.
 *
 * All dimensions are defined in dp and scaled by density, so the
 * frame looks the same physical thickness on a small low-density
 * phone and a large high-density foldable. Glow depth shrinks on
 * narrow screens so it never eats a meaningful share of the UI.
 */
object GlowFrameLogic {

    /** One glow stroke layer: width in dp, base alpha 0..255. */
    data class GlowLayer(val widthDp: Float, val alpha: Int)

    data class Metrics(
        val coreWidthPx: Float,
        val cornerRadiusPx: Float,
        val glowLayers: List<Pair<Float, Int>>, // widthPx to alpha
        val pillWidthPx: Int,
        val pillTopMarginPx: Int,
        val pillCornerRadiusPx: Float,
        val stopMinWidthPx: Int,
        val stopMinHeightPx: Int,
    )

    // Windows parity: bright core, soft glow fading inward.
    private val BASE_LAYERS = listOf(
        GlowLayer(30f, 26),
        GlowLayer(23f, 42),
        GlowLayer(17f, 66),
        GlowLayer(12f, 96),
        GlowLayer(8f, 140),
        GlowLayer(5f, 200),
    )
    const val CORE_WIDTH_DP = 3.5f
    const val PULSE_PERIOD_MS = 1600L
    const val PULSE_FRAME_MS = 50L // ~20 fps cap

    /**
     * @param widthPx real display width (currentWindowMetrics bounds)
     * @param heightPx real display height
     * @param density display density (1.0 = mdpi)
     * @param topInsetPx status-bar + display-cutout top inset
     */
    fun metrics(
        widthPx: Int,
        heightPx: Int,
        density: Float,
        topInsetPx: Int,
    ): Metrics {
        val safeDensity = density.coerceIn(0.75f, 4.5f)
        val widthDp = widthPx / safeDensity
        val heightDp = heightPx / safeDensity
        val shortSideDp = min(widthDp, heightDp)

        // Glow depth: full on normal phones/tablets, scaled down
        // on narrow screens (split-screen, foldable cover, watch-
        // like widths) so layers stay under ~9% of the short side.
        val glowScale = (shortSideDp / 360f).coerceIn(0.45f, 1.15f)
        val layers = BASE_LAYERS.map { layer ->
            (layer.widthDp * glowScale * safeDensity) to layer.alpha
        }
        // Corner radius follows the display: generous on phones,
        // capped so landscape/tablet corners stay frame-like.
        val cornerDp = (shortSideDp * 0.07f).coerceIn(14f, 34f)

        // Pill: 92% of width, capped 420dp, never below 260dp
        // unless the screen itself is narrower than that.
        val pillWidthDp = min(widthDp * 0.92f, 420f)
            .coerceAtLeast(min(260f, widthDp * 0.96f))

        return Metrics(
            coreWidthPx = CORE_WIDTH_DP * safeDensity,
            cornerRadiusPx = cornerDp * safeDensity,
            glowLayers = layers,
            pillWidthPx = (pillWidthDp * safeDensity).roundToInt(),
            pillTopMarginPx = topInsetPx + (12f * safeDensity).roundToInt(),
            pillCornerRadiusPx = 16f * safeDensity,
            stopMinWidthPx = (120f * safeDensity).roundToInt(),
            stopMinHeightPx = (48f * safeDensity).roundToInt(),
        )
    }

    /** Pulse alpha multiplier 0.72..1.0, smooth sine, 1.6s period. */
    fun pulseScale(elapsedMs: Long): Float {
        val phase = (elapsedMs % PULSE_PERIOD_MS).toFloat() / PULSE_PERIOD_MS
        val sine = sin(phase * 2.0 * Math.PI).toFloat() // -1..1
        return 0.86f + 0.14f * sine
    }

    /** Effective alpha for a layer at a pulse scale, clamped. */
    fun layerAlpha(baseAlpha: Int, pulse: Float): Int =
        (baseAlpha * pulse).roundToInt().coerceIn(0, 255)
}
