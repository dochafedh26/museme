package com.medev.museme

import android.content.Context
import android.content.res.Configuration
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.Paint
import android.graphics.PixelFormat
import android.graphics.RectF
import android.graphics.drawable.GradientDrawable
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import android.util.TypedValue
import android.view.Gravity
import android.view.View
import android.view.WindowInsets
import android.view.WindowManager
import android.widget.Button
import android.widget.LinearLayout
import android.widget.TextView
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

/**
 * Glowing control frame + top pill (Windows parity) as
 * TYPE_APPLICATION_OVERLAY windows:
 *  - frame: full-screen, FLAG_NOT_TOUCHABLE, layered gradient
 *    glow strokes (bright core fading inward) with a subtle
 *    1.6s pulse — touches pass straight through;
 *  - pill: top-center card "MuseME is controlling your screen"
 *    + countdown mm:ss + action label / paused state + Stop
 *    button (>=48dp touch target). Only the pill is touchable.
 *
 * Fully responsive: all sizes are dp-based via [GlowFrameLogic]
 * from the real display bounds (currentWindowMetrics), density,
 * status-bar/cutout insets; rotation, fold/unfold and resize
 * relayout both windows via onConfigurationChanged/onSizeChanged.
 *
 * Performance: hardware layer, pulse capped ~20fps and only the
 * frame view invalidates; pulse pauses while hidden for capture.
 *
 * Capture exclusion: MediaProjection captures overlay windows
 * (no public per-window exclusion for TYPE_APPLICATION_OVERLAY),
 * so screenshots hide both windows, wait for a fresh frame, then
 * restore — brief flicker, documented. The frame the user sees
 * is never in the image Muse receives.
 */
object ControlOverlay {

    private val mainHandler = Handler(Looper.getMainLooper())

    // Main-thread only state.
    private var windowManager: WindowManager? = null
    private var frameView: GlowFrameView? = null
    private var pillView: LinearLayout? = null
    private var pillBg: GradientDrawable? = null
    private var pillTitle: TextView? = null
    private var pillDetail: TextView? = null
    private var stopButton: Button? = null
    private var pausedState = false

    @Volatile
    var showing: Boolean = false
        private set

    fun show(ctx: Context, onStop: () -> Unit, onOutsideTouch: () -> Unit = {}): Boolean {
        if (!ConsentOverlay.canDraw(ctx)) return false
        val appCtx = ctx.applicationContext
        val latch = CountDownLatch(1)
        var result = false
        mainHandler.post {
            result = try {
                showOnMain(appCtx, onStop, onOutsideTouch)
            } catch (e: Exception) {
                false
            } finally {
                latch.countDown()
            }
        }
        return try {
            latch.await(3, TimeUnit.SECONDS) && result
        } catch (e: InterruptedException) {
            false
        }
    }

    fun hide() {
        mainHandler.post { hideOnMain() }
    }

    /** Update pill + frame state from any thread. */
    fun update(title: String, detail: String, paused: Boolean) {
        mainHandler.post {
            pausedState = paused
            val accent = if (paused) Ui.AMBER else Ui.ACCENT
            pillTitle?.text = title
            pillTitle?.setTextColor(accent)
            pillBg?.setStroke(Ui.dp(pillView?.context ?: return@post, 2), accent)
            pillDetail?.text = detail
            pillDetail?.visibility = if (detail.isEmpty()) View.GONE else View.VISIBLE
            frameView?.setAccent(accent)
        }
    }

    fun hideForCapture(): Boolean = runOnMainBlocking {
        frameView?.stopPulse()
        frameView?.visibility = View.INVISIBLE
        pillView?.visibility = View.INVISIBLE
    }

    fun showAfterCapture() {
        mainHandler.post {
            if (!showing) return@post
            frameView?.visibility = View.VISIBLE
            pillView?.visibility = View.VISIBLE
            frameView?.startPulse()
        }
    }

    private fun runOnMainBlocking(block: () -> Unit): Boolean {
        val latch = CountDownLatch(1)
        var ok = false
        mainHandler.post {
            try {
                block()
                ok = true
            } catch (e: Exception) {
                ok = false
            } finally {
                latch.countDown()
            }
        }
        return try {
            latch.await(2, TimeUnit.SECONDS) && ok
        } catch (e: InterruptedException) {
            false
        }
    }

    private fun metricsFor(ctx: Context, wm: WindowManager): GlowFrameLogic.Metrics {
        val bounds = wm.currentWindowMetrics.bounds
        val insets = wm.currentWindowMetrics.windowInsets
            .getInsets(WindowInsets.Type.statusBars() or WindowInsets.Type.displayCutout())
        return GlowFrameLogic.metrics(
            bounds.width(), bounds.height(),
            ctx.resources.displayMetrics.density, insets.top,
        )
    }

    private fun showOnMain(ctx: Context, onStop: () -> Unit, onOutsideTouch: () -> Unit): Boolean {
        hideOnMain()
        val wm = ctx.getSystemService(WindowManager::class.java) ?: return false
        val metrics = metricsFor(ctx, wm)

        val frame = GlowFrameView(ctx) { relayout(ctx) }
        val frameParams = WindowManager.LayoutParams(
            WindowManager.LayoutParams.MATCH_PARENT,
            WindowManager.LayoutParams.MATCH_PARENT,
            WindowManager.LayoutParams.TYPE_APPLICATION_OVERLAY,
            WindowManager.LayoutParams.FLAG_NOT_TOUCHABLE or
                WindowManager.LayoutParams.FLAG_NOT_FOCUSABLE or
                WindowManager.LayoutParams.FLAG_LAYOUT_IN_SCREEN or
                WindowManager.LayoutParams.FLAG_LAYOUT_NO_LIMITS,
            PixelFormat.TRANSLUCENT,
        ).apply {
            layoutInDisplayCutoutMode =
                WindowManager.LayoutParams.LAYOUT_IN_DISPLAY_CUTOUT_MODE_ALWAYS
        }

        val pill = LinearLayout(ctx)
        pill.orientation = LinearLayout.VERTICAL
        pill.gravity = Gravity.CENTER_HORIZONTAL
        val bg = GradientDrawable()
        bg.shape = GradientDrawable.RECTANGLE
        bg.cornerRadius = metrics.pillCornerRadiusPx
        bg.setColor(Color.parseColor("#E61E1E1E"))
        bg.setStroke(Ui.dp(ctx, 2), Ui.ACCENT)
        pill.background = bg
        val pad = Ui.dp(ctx, 12)
        pill.setPadding(pad, pad, pad, pad)

        val title = Ui.title(ctx, "MuseME is controlling your screen", 15f)
        title.setTextColor(Ui.ACCENT)
        title.gravity = Gravity.CENTER
        // Adaptive text: shrink on narrow screens / large font scale.
        title.setAutoSizeTextTypeUniformWithConfiguration(
            12, 15, 1, TypedValue.COMPLEX_UNIT_SP,
        )
        pill.addView(title)
        val detail = Ui.body(ctx, "", muted = true)
        detail.gravity = Gravity.CENTER
        detail.visibility = View.GONE
        pill.addView(detail)
        val stop = Ui.primaryButton(ctx, "Stop")
        stop.minWidth = metrics.stopMinWidthPx
        stop.minHeight = metrics.stopMinHeightPx
        stop.setOnClickListener { onStop() }
        pill.addView(stop)
        pill.setOnTouchListener { _, event ->
            if (event.actionMasked ==
                android.view.MotionEvent.ACTION_OUTSIDE
            ) {
                onOutsideTouch()
            }
            false // never consume; the touch belongs to the app below
        }

        val pillParams = WindowManager.LayoutParams(
            metrics.pillWidthPx,
            WindowManager.LayoutParams.WRAP_CONTENT,
            WindowManager.LayoutParams.TYPE_APPLICATION_OVERLAY,
            WindowManager.LayoutParams.FLAG_NOT_TOUCH_MODAL or
                WindowManager.LayoutParams.FLAG_NOT_FOCUSABLE or
                // Any touch outside the pill (any app) is reported
                // as ACTION_OUTSIDE without consuming it — the
                // primary background physical-touch detector.
                WindowManager.LayoutParams.FLAG_WATCH_OUTSIDE_TOUCH or
                WindowManager.LayoutParams.FLAG_LAYOUT_IN_SCREEN,
            PixelFormat.TRANSLUCENT,
        ).apply {
            gravity = Gravity.TOP or Gravity.CENTER_HORIZONTAL
            y = metrics.pillTopMarginPx
            layoutInDisplayCutoutMode =
                WindowManager.LayoutParams.LAYOUT_IN_DISPLAY_CUTOUT_MODE_ALWAYS
        }

        try {
            wm.addView(frame, frameParams)
            try {
                wm.addView(pill, pillParams)
            } catch (e: Exception) {
                try { wm.removeView(frame) } catch (ignored: Exception) {}
                throw e
            }
        } catch (e: Exception) {
            showing = false
            return false
        }
        windowManager = wm
        frameView = frame
        pillView = pill
        pillBg = bg
        pillTitle = title
        pillDetail = detail
        stopButton = stop
        pausedState = false
        showing = true
        frame.startPulse()
        return true
    }

    /** Rotation / fold / resize: recompute pill geometry. */
    private fun relayout(ctx: Context) {
        val wm = windowManager ?: return
        val pill = pillView ?: return
        try {
            val metrics = metricsFor(ctx, wm)
            val params = pill.layoutParams as WindowManager.LayoutParams
            params.width = metrics.pillWidthPx
            params.y = metrics.pillTopMarginPx
            pillBg?.cornerRadius = metrics.pillCornerRadiusPx
            stopButton?.minWidth = metrics.stopMinWidthPx
            stopButton?.minHeight = metrics.stopMinHeightPx
            wm.updateViewLayout(pill, params)
        } catch (e: Exception) {
            // Window gone (permission revoked); hide() will clean up.
        }
    }

    private fun hideOnMain() {
        frameView?.stopPulse()
        val wm = windowManager
        for (view in listOf(frameView, pillView)) {
            if (view != null) {
                try {
                    wm?.removeView(view)
                } catch (e: Exception) {
                    // Already removed by the system (permission revoked).
                }
            }
        }
        frameView = null
        pillView = null
        pillBg = null
        pillTitle = null
        pillDetail = null
        stopButton = null
        windowManager = null
        showing = false
    }

    /**
     * Layered-stroke glow frame. Each layer is a rounded-rect
     * stroke centered on the display edge; wider layers are
     * fainter, producing a soft inward fade around the bright
     * core — same look as the Windows overlay, no blur filter
     * (unsupported under hardware acceleration).
     */
    private class GlowFrameView(
        ctx: Context,
        private val onGeometryChanged: () -> Unit,
    ) : View(ctx) {

        private val paint = Paint(Paint.ANTI_ALIAS_FLAG).apply {
            style = Paint.Style.STROKE
            strokeJoin = Paint.Join.ROUND
        }
        private val rect = RectF()
        private var accent: Int = Ui.ACCENT
        private var metrics: GlowFrameLogic.Metrics? = null
        private var pulseStartMs = 0L
        private var pulsing = false

        private val pulseRunnable = object : Runnable {
            override fun run() {
                if (!pulsing) return
                invalidate()
                postDelayed(this, GlowFrameLogic.PULSE_FRAME_MS)
            }
        }

        init {
            setLayerType(LAYER_TYPE_HARDWARE, null)
            importantForAccessibility = IMPORTANT_FOR_ACCESSIBILITY_NO
        }

        fun setAccent(color: Int) {
            if (accent != color) {
                accent = color
                invalidate()
            }
        }

        fun startPulse() {
            if (pulsing) return
            pulsing = true
            pulseStartMs = SystemClock.uptimeMillis()
            removeCallbacks(pulseRunnable)
            postDelayed(pulseRunnable, GlowFrameLogic.PULSE_FRAME_MS)
        }

        fun stopPulse() {
            pulsing = false
            removeCallbacks(pulseRunnable)
        }

        override fun onAttachedToWindow() {
            super.onAttachedToWindow()
            recompute()
        }

        override fun onDetachedFromWindow() {
            stopPulse()
            super.onDetachedFromWindow()
        }

        override fun onSizeChanged(w: Int, h: Int, oldw: Int, oldh: Int) {
            super.onSizeChanged(w, h, oldw, oldh)
            recompute()
            if (w != oldw || h != oldh) onGeometryChanged()
        }

        override fun onConfigurationChanged(newConfig: Configuration?) {
            super.onConfigurationChanged(newConfig)
            recompute()
            onGeometryChanged()
        }

        private fun recompute() {
            val w = if (width > 0) width else resources.displayMetrics.widthPixels
            val h = if (height > 0) height else resources.displayMetrics.heightPixels
            metrics = GlowFrameLogic.metrics(
                w, h, resources.displayMetrics.density, topInsetPx = 0,
            )
            invalidate()
        }

        override fun onDraw(canvas: Canvas) {
            super.onDraw(canvas)
            val m = metrics ?: return
            if (width == 0 || height == 0) return
            val pulse = if (pulsing) {
                GlowFrameLogic.pulseScale(SystemClock.uptimeMillis() - pulseStartMs)
            } else {
                1f
            }
            val base = accent and 0x00FFFFFF
            // Glow layers, widest/faintest first.
            for ((layerWidth, baseAlpha) in m.glowLayers) {
                paint.strokeWidth = layerWidth
                paint.color = base or
                    (GlowFrameLogic.layerAlpha(baseAlpha, pulse) shl 24)
                val inset = layerWidth / 2f
                rect.set(inset, inset, width - inset, height - inset)
                val radius = (m.cornerRadiusPx - inset).coerceAtLeast(0f)
                canvas.drawRoundRect(rect, radius, radius, paint)
            }
            // Bright core on the very edge.
            paint.strokeWidth = m.coreWidthPx
            paint.color = base or (255 shl 24)
            val coreInset = m.coreWidthPx / 2f
            rect.set(coreInset, coreInset, width - coreInset, height - coreInset)
            val coreRadius = (m.cornerRadiusPx - coreInset).coerceAtLeast(0f)
            canvas.drawRoundRect(rect, coreRadius, coreRadius, paint)
            // Inner highlight line for the Windows "glowing edge" feel.
            val highlightWidth = m.coreWidthPx * 0.35f
            paint.strokeWidth = highlightWidth
            paint.color = Color.WHITE or
                (GlowFrameLogic.layerAlpha(90, pulse) shl 24)
            val hiInset = m.coreWidthPx + highlightWidth / 2f
            rect.set(hiInset, hiInset, width - hiInset, height - hiInset)
            val hiRadius = (m.cornerRadiusPx - hiInset).coerceAtLeast(0f)
            canvas.drawRoundRect(rect, hiRadius, hiRadius, paint)
        }
    }
}
