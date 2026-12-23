package com.medev.museme

import android.animation.ValueAnimator
import android.content.Context
import android.content.res.ColorStateList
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
import android.view.animation.DecelerateInterpolator
import android.widget.Button
import android.widget.LinearLayout
import android.widget.ProgressBar
import android.widget.TextView
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

/**
 * Glowing control frame + top pill + virtual cursor + activity
 * capsule (Windows/Antigravity parity) as TYPE_APPLICATION_OVERLAY
 * windows:
 *  - frame: full-screen, FLAG_NOT_TOUCHABLE, layered gradient
 *    glow strokes with a subtle 1.6s pulse — touches pass through;
 *  - pill: top-center card "Muse is controlling your screen"
 *    + countdown + Stop (>=48dp), plus a Resume button while the
 *    session is suspended awaiting screen-capture re-consent;
 *  - cursor: a ring+dot at the last input target, animated
 *    smoothly to each tap/swipe target, with a pulse on tap;
 *  - capsule: floating dark pill near the cursor (edge-aware
 *    flip/clamp) with spinner + "Thinking (12s) · label".
 * Only the pill is touchable. Every window carries
 * FLAG_KEEP_SCREEN_ON so an active consented session does not die
 * to the display timeout (the wake lock in ControlManager is the
 * second belt); windows are removed on suspend/stop, which is
 * what releases the keep-screen-on effect.
 *
 * Capture exclusion: MediaProjection captures overlay windows
 * (no public per-window exclusion for TYPE_APPLICATION_OVERLAY),
 * so screenshots hide ALL windows (frame, pill, cursor, capsule),
 * wait for a fresh frame, then restore — brief flicker,
 * documented. Nothing of MuseME's chrome is in the image.
 *
 * Rotation/resize: the frame view's size change relayouts the
 * pill and rescales/clamps cursor + capsule to the new bounds.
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
    private var resumeButton: Button? = null
    private var cursorView: CursorView? = null
    private var cursorParams: WindowManager.LayoutParams? = null
    private var capsuleView: LinearLayout? = null
    private var capsuleBg: GradientDrawable? = null
    private var capsuleSpinner: ProgressBar? = null
    private var capsuleText: TextView? = null
    private var capsuleParams: WindowManager.LayoutParams? = null
    private var pausedState = false
    @Volatile private var cursorX = 0
    @Volatile private var cursorY = 0
    private var lastScreenW = 0
    private var lastScreenH = 0
    private var cursorAnimator: ValueAnimator? = null
    private var appContext: Context? = null

    @Volatile
    var showing: Boolean = false
        private set

    fun show(
        ctx: Context,
        onStop: () -> Unit,
        onOutsideTouch: () -> Unit = {},
        onResume: () -> Unit = {},
    ): Boolean {
        if (!ConsentOverlay.canDraw(ctx)) return false
        val appCtx = ctx.applicationContext
        if (Looper.myLooper() == Looper.getMainLooper()) {
            // Resume path runs on main (broadcast/ticker/pill tap):
            // posting + waiting would deadlock until the timeout.
            return try {
                showOnMain(appCtx, onStop, onOutsideTouch, onResume)
            } catch (e: Exception) {
                false
            }
        }
        val latch = CountDownLatch(1)
        var result = false
        mainHandler.post {
            result = try {
                showOnMain(appCtx, onStop, onOutsideTouch, onResume)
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
    fun update(
        title: String,
        detail: String,
        paused: Boolean,
        resumeVisible: Boolean = false,
    ) {
        mainHandler.post {
            pausedState = paused
            val accent = if (paused) Ui.AMBER else Ui.ACCENT
            pillTitle?.text = title
            pillTitle?.setTextColor(accent)
            pillBg?.setStroke(Ui.dp(pillView?.context ?: return@post, 2), accent)
            pillDetail?.text = detail
            pillDetail?.visibility = if (detail.isEmpty()) View.GONE else View.VISIBLE
            resumeButton?.visibility = if (resumeVisible) View.VISIBLE else View.GONE
            frameView?.setAccent(accent)
            capsuleBg?.setStroke(Ui.dp(pillView?.context ?: return@post, 1), accent)
            capsuleSpinner?.indeterminateTintList = ColorStateList.valueOf(accent)
            cursorView?.setAccent(accent)
        }
    }

    /** Capsule text/spinner from any thread (ticker + updates). */
    fun updateActivity(snapshot: ActivitySnapshot, nowMs: Long, paused: Boolean) {
        mainHandler.post {
            val text = capsuleText ?: return@post
            val rendered = snapshot.displayText(nowMs)
            if (text.text?.toString() != rendered) {
                text.text = rendered
                // Width may have changed: re-place against the edge.
                capsuleView?.post { placeCapsule() }
            }
            val accent = if (paused) Ui.AMBER else Ui.ACCENT
            capsuleSpinner?.indeterminateTintList = ColorStateList.valueOf(accent)
            capsuleView?.context?.let { ctx ->
                capsuleBg?.setStroke(Ui.dp(ctx, 1), accent)
            }
        }
    }

    /**
     * Animate the virtual cursor (and capsule with it) to a target.
     * Blocking variant waits for arrival so the tap lands where the
     * user saw the cursor go; non-blocking rides along a swipe.
     */
    fun moveCursor(x: Int, y: Int, durationMs: Long, blocking: Boolean) {
        if (!showing) return
        if (!blocking) {
            mainHandler.post { animateCursorTo(x, y, durationMs, null) }
            return
        }
        val latch = CountDownLatch(1)
        mainHandler.post {
            animateCursorTo(x, y, durationMs) { latch.countDown() }
        }
        try {
            latch.await(durationMs + 1500, TimeUnit.MILLISECONDS)
        } catch (e: InterruptedException) {
            // Input proceeds; cursor catches up visually.
        }
    }

    fun cursorPosition(): Pair<Int, Int> = cursorX to cursorY

    /**
     * Toggle FLAG_KEEP_SCREEN_ON on all control windows. On while
     * control can run / capture consent is being asked; off after
     * a resume denial or while awaiting accessibility, so an
     * ignored pill cannot hold the display awake until expiry.
     */
    fun setKeepScreenOn(enabled: Boolean) {
        mainHandler.post {
            val wm = windowManager ?: return@post
            for (view in listOf(frameView, pillView, cursorView, capsuleView)) {
                if (view == null) continue
                try {
                    val params =
                        view.layoutParams as WindowManager.LayoutParams
                    params.flags = if (enabled) {
                        params.flags or
                            WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON
                    } else {
                        params.flags and
                            WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON.inv()
                    }
                    wm.updateViewLayout(view, params)
                } catch (e: Exception) {
                    // Window gone; hide() will clean up.
                }
            }
        }
    }

    /** Tap pulse ring at the cursor. */
    fun pulseCursor() {
        mainHandler.post { cursorView?.pulse() }
    }

    fun hideForCapture(): Boolean = runOnMainBlocking {
        frameView?.stopPulse()
        frameView?.visibility = View.INVISIBLE
        pillView?.visibility = View.INVISIBLE
        cursorView?.visibility = View.INVISIBLE
        capsuleView?.visibility = View.INVISIBLE
    }

    fun showAfterCapture() {
        mainHandler.post {
            if (!showing) return@post
            frameView?.visibility = View.VISIBLE
            pillView?.visibility = View.VISIBLE
            cursorView?.visibility = View.VISIBLE
            capsuleView?.visibility = View.VISIBLE
            frameView?.startPulse()
        }
    }

    private fun runOnMainBlocking(block: () -> Unit): Boolean {
        if (Looper.myLooper() == Looper.getMainLooper()) {
            return try {
                block()
                true
            } catch (e: Exception) {
                false
            }
        }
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

    private fun overlayParams(
        width: Int,
        height: Int,
        touchable: Boolean,
        watchOutside: Boolean = false,
    ): WindowManager.LayoutParams {
        var flags = WindowManager.LayoutParams.FLAG_NOT_FOCUSABLE or
            WindowManager.LayoutParams.FLAG_LAYOUT_IN_SCREEN or
            // Keep the display awake for the consented session;
            // removing the windows (suspend/stop) releases this.
            WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON
        if (!touchable) flags = flags or WindowManager.LayoutParams.FLAG_NOT_TOUCHABLE
        if (watchOutside) {
            flags = flags or WindowManager.LayoutParams.FLAG_NOT_TOUCH_MODAL or
                WindowManager.LayoutParams.FLAG_WATCH_OUTSIDE_TOUCH
        }
        return WindowManager.LayoutParams(
            width, height,
            WindowManager.LayoutParams.TYPE_APPLICATION_OVERLAY,
            flags,
            PixelFormat.TRANSLUCENT,
        ).apply {
            gravity = Gravity.TOP or Gravity.START
            layoutInDisplayCutoutMode =
                WindowManager.LayoutParams.LAYOUT_IN_DISPLAY_CUTOUT_MODE_ALWAYS
        }
    }

    private fun showOnMain(
        ctx: Context,
        onStop: () -> Unit,
        onOutsideTouch: () -> Unit,
        onResume: () -> Unit,
    ): Boolean {
        hideOnMain()
        val wm = ctx.getSystemService(WindowManager::class.java) ?: return false
        val metrics = metricsFor(ctx, wm)
        val bounds = wm.currentWindowMetrics.bounds
        lastScreenW = bounds.width()
        lastScreenH = bounds.height()
        if (cursorX == 0 && cursorY == 0) {
            cursorX = lastScreenW / 2
            cursorY = lastScreenH / 2
        }
        cursorX = cursorX.coerceIn(0, lastScreenW)
        cursorY = cursorY.coerceIn(0, lastScreenH)
        appContext = ctx

        val frame = GlowFrameView(ctx) { relayout(ctx) }
        val frameParams = overlayParams(
            WindowManager.LayoutParams.MATCH_PARENT,
            WindowManager.LayoutParams.MATCH_PARENT,
            touchable = false,
        ).apply {
            flags = flags or WindowManager.LayoutParams.FLAG_LAYOUT_NO_LIMITS
        }

        val pill = LinearLayout(ctx)
        pill.orientation = LinearLayout.VERTICAL
        pill.gravity = Gravity.CENTER_HORIZONTAL
        val bg = GradientDrawable()
        bg.shape = GradientDrawable.RECTANGLE
        bg.cornerRadius = metrics.pillCornerRadiusPx
        bg.setColor(Color.parseColor("#E60B2138"))
        bg.setStroke(Ui.dp(ctx, 2), Ui.ACCENT)
        pill.background = bg
        val pad = Ui.dp(ctx, 12)
        pill.setPadding(pad, pad, pad, pad)

        val title = Ui.title(ctx, "Muse is controlling your screen", 15f)
        title.setTextColor(Ui.ACCENT)
        title.gravity = Gravity.CENTER
        title.setAutoSizeTextTypeUniformWithConfiguration(
            12, 15, 1, TypedValue.COMPLEX_UNIT_SP,
        )
        pill.addView(title)
        val detail = Ui.body(ctx, "", muted = true)
        detail.gravity = Gravity.CENTER
        detail.visibility = View.GONE
        pill.addView(detail)
        val resume = Ui.secondaryButton(ctx, "Resume screen control")
        resume.minHeight = metrics.stopMinHeightPx
        resume.visibility = View.GONE
        resume.setOnClickListener { onResume() }
        pill.addView(resume)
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

        val pillParams = overlayParams(
            metrics.pillWidthPx,
            WindowManager.LayoutParams.WRAP_CONTENT,
            touchable = true,
            watchOutside = true,
        ).apply {
            gravity = Gravity.TOP or Gravity.CENTER_HORIZONTAL
            y = metrics.pillTopMarginPx
        }

        // Virtual cursor: ring + dot, centred on the target.
        val cursorSize = Ui.dp(ctx, 36)
        val cursor = CursorView(ctx)
        val cParams = overlayParams(cursorSize, cursorSize, touchable = false).apply {
            x = cursorX - cursorSize / 2
            y = cursorY - cursorSize / 2
        }

        // Activity capsule: spinner + state/elapsed/label.
        val capsule = LinearLayout(ctx)
        capsule.orientation = LinearLayout.HORIZONTAL
        capsule.gravity = Gravity.CENTER_VERTICAL
        val capsuleBackground = GradientDrawable()
        capsuleBackground.shape = GradientDrawable.RECTANGLE
        capsuleBackground.cornerRadius = Ui.dp(ctx, 999).toFloat()
        capsuleBackground.setColor(Color.parseColor("#E60B2138"))
        capsuleBackground.setStroke(Ui.dp(ctx, 1), Ui.ACCENT)
        capsule.background = capsuleBackground
        capsule.setPadding(Ui.dp(ctx, 12), Ui.dp(ctx, 7), Ui.dp(ctx, 14), Ui.dp(ctx, 7))
        val spinner = ProgressBar(ctx).apply {
            isIndeterminate = true
            indeterminateTintList = ColorStateList.valueOf(Ui.ACCENT)
            layoutParams = LinearLayout.LayoutParams(Ui.dp(ctx, 16), Ui.dp(ctx, 16))
        }
        capsule.addView(spinner)
        val capsuleLabel = TextView(ctx).apply {
            text = "Thinking (0s)"
            setTextColor(Ui.TEXT)
            setTextSize(TypedValue.COMPLEX_UNIT_SP, 13f)
            typeface = android.graphics.Typeface.create(
                android.graphics.Typeface.DEFAULT, android.graphics.Typeface.BOLD,
            )
            maxLines = 1
            ellipsize = android.text.TextUtils.TruncateAt.END
            maxWidth = Ui.dp(ctx, 250)
            setPadding(Ui.dp(ctx, 8), 0, 0, 0)
        }
        capsule.addView(capsuleLabel)
        val capParams = overlayParams(
            WindowManager.LayoutParams.WRAP_CONTENT,
            WindowManager.LayoutParams.WRAP_CONTENT,
            touchable = false,
        )

        val added = mutableListOf<View>()
        try {
            for ((view, params) in listOf(
                frame to frameParams,
                pill to pillParams,
                cursor to cParams,
                capsule to capParams,
            )) {
                wm.addView(view, params)
                added.add(view)
            }
        } catch (e: Exception) {
            for (view in added) {
                try { wm.removeView(view) } catch (ignored: Exception) {}
            }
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
        resumeButton = resume
        cursorView = cursor
        cursorParams = cParams
        capsuleView = capsule
        capsuleBg = capsuleBackground
        capsuleSpinner = spinner
        capsuleText = capsuleLabel
        capsuleParams = capParams
        pausedState = false
        showing = true
        frame.startPulse()
        capsule.post { placeCapsule() }
        return true
    }

    private fun animateCursorTo(
        targetX: Int,
        targetY: Int,
        durationMs: Long,
        onDone: (() -> Unit)?,
    ) {
        val wm = windowManager
        val cursor = cursorView
        val params = cursorParams
        if (!showing || wm == null || cursor == null || params == null) {
            cursorX = targetX
            cursorY = targetY
            onDone?.invoke()
            return
        }
        cursorAnimator?.cancel()
        val startX = cursorX
        val startY = cursorY
        if (durationMs <= 0 || (startX == targetX && startY == targetY)) {
            cursorX = targetX
            cursorY = targetY
            applyCursorPosition()
            onDone?.invoke()
            return
        }
        val animator = ValueAnimator.ofFloat(0f, 1f).apply {
            duration = durationMs
            interpolator = DecelerateInterpolator()
            addUpdateListener { anim ->
                val f = anim.animatedValue as Float
                cursorX = (startX + (targetX - startX) * f).toInt()
                cursorY = (startY + (targetY - startY) * f).toInt()
                applyCursorPosition()
            }
            addListener(object : android.animation.AnimatorListenerAdapter() {
                override fun onAnimationEnd(animation: android.animation.Animator) {
                    cursorX = targetX
                    cursorY = targetY
                    applyCursorPosition()
                    onDone?.invoke()
                }

                override fun onAnimationCancel(animation: android.animation.Animator) {
                    // A newer move superseded this one; its own
                    // completion fires the waiting latch via timeout
                    // or the new animation. Still release waiters.
                    onDone?.invoke()
                }
            })
        }
        cursorAnimator = animator
        animator.start()
    }

    private fun applyCursorPosition() {
        val wm = windowManager ?: return
        val cursor = cursorView ?: return
        val params = cursorParams ?: return
        try {
            params.x = cursorX - params.width / 2
            params.y = cursorY - params.height / 2
            wm.updateViewLayout(cursor, params)
        } catch (e: Exception) {
            // Window gone; hide() will clean up.
        }
        placeCapsule()
    }

    /** Edge-aware capsule placement next to the cursor. */
    private fun placeCapsule() {
        val wm = windowManager ?: return
        val capsule = capsuleView ?: return
        val params = capsuleParams ?: return
        val ctx = appContext ?: return
        val bounds = wm.currentWindowMetrics.bounds
        lastScreenW = bounds.width()
        lastScreenH = bounds.height()
        val capsuleW = if (capsule.width > 0) capsule.width else Ui.dp(ctx, 180)
        val capsuleH = if (capsule.height > 0) capsule.height else Ui.dp(ctx, 36)
        val placement = ActivityLogic.placeCapsule(
            screenWidth = lastScreenW,
            screenHeight = lastScreenH,
            capsuleWidth = capsuleW,
            capsuleHeight = capsuleH,
            cursorX = cursorX,
            cursorY = cursorY,
            marginPx = Ui.dp(ctx, 8),
            gapPx = Ui.dp(ctx, 26),
        )
        try {
            params.x = placement.x
            params.y = placement.y
            wm.updateViewLayout(capsule, params)
        } catch (e: Exception) {
            // Window gone; hide() will clean up.
        }
    }

    /** Rotation / fold / resize: recompute pill + cursor geometry. */
    private fun relayout(ctx: Context) {
        val wm = windowManager ?: return
        val pill = pillView ?: return
        try {
            val bounds = wm.currentWindowMetrics.bounds
            val newW = bounds.width()
            val newH = bounds.height()
            if (lastScreenW > 0 && lastScreenH > 0 &&
                (newW != lastScreenW || newH != lastScreenH)
            ) {
                // Keep the cursor at the same relative spot.
                cursorX = (cursorX.toLong() * newW / lastScreenW).toInt()
                    .coerceIn(0, newW)
                cursorY = (cursorY.toLong() * newH / lastScreenH).toInt()
                    .coerceIn(0, newH)
            }
            lastScreenW = newW
            lastScreenH = newH
            val metrics = metricsFor(ctx, wm)
            val params = pill.layoutParams as WindowManager.LayoutParams
            params.width = metrics.pillWidthPx
            params.y = metrics.pillTopMarginPx
            pillBg?.cornerRadius = metrics.pillCornerRadiusPx
            stopButton?.minWidth = metrics.stopMinWidthPx
            stopButton?.minHeight = metrics.stopMinHeightPx
            resumeButton?.minHeight = metrics.stopMinHeightPx
            wm.updateViewLayout(pill, params)
            applyCursorPosition()
        } catch (e: Exception) {
            // Window gone (permission revoked); hide() will clean up.
        }
    }

    private fun hideOnMain() {
        cursorAnimator?.cancel()
        cursorAnimator = null
        frameView?.stopPulse()
        val wm = windowManager
        for (view in listOf(frameView, pillView, cursorView, capsuleView)) {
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
        resumeButton = null
        cursorView = null
        cursorParams = null
        capsuleView = null
        capsuleBg = null
        capsuleSpinner = null
        capsuleText = null
        capsuleParams = null
        windowManager = null
        showing = false
    }

    /** Virtual cursor: accent ring + centre dot + tap pulse. */
    private class CursorView(ctx: Context) : View(ctx) {
        private val paint = Paint(Paint.ANTI_ALIAS_FLAG)
        private var accent: Int = Ui.ACCENT
        private var pulseStartMs = 0L
        private var pulsing = false

        init {
            importantForAccessibility = IMPORTANT_FOR_ACCESSIBILITY_NO
        }

        fun setAccent(color: Int) {
            if (accent != color) {
                accent = color
                invalidate()
            }
        }

        fun pulse() {
            pulsing = true
            pulseStartMs = SystemClock.uptimeMillis()
            invalidate()
        }

        override fun onDraw(canvas: Canvas) {
            super.onDraw(canvas)
            if (width == 0 || height == 0) return
            val cx = width / 2f
            val cy = height / 2f
            val density = resources.displayMetrics.density
            // Soft halo, ring, centre dot.
            paint.style = Paint.Style.FILL
            paint.color = (accent and 0x00FFFFFF) or (48 shl 24)
            canvas.drawCircle(cx, cy, 15f * density, paint)
            paint.style = Paint.Style.STROKE
            paint.strokeWidth = 2.2f * density
            paint.color = accent
            canvas.drawCircle(cx, cy, 11f * density, paint)
            paint.style = Paint.Style.FILL
            paint.color = Color.WHITE
            canvas.drawCircle(cx, cy, 3f * density, paint)
            paint.color = accent
            canvas.drawCircle(cx, cy, 1.8f * density, paint)
            if (pulsing) {
                val elapsed = SystemClock.uptimeMillis() - pulseStartMs
                if (elapsed >= 380) {
                    pulsing = false
                } else {
                    val f = elapsed / 380f
                    paint.style = Paint.Style.STROKE
                    paint.strokeWidth = 2f * density * (1f - f * 0.6f)
                    paint.color = (accent and 0x00FFFFFF) or
                        (((1f - f) * 200).toInt() shl 24)
                    canvas.drawCircle(cx, cy, (11f + 7f * f) * density, paint)
                    postInvalidateDelayed(16)
                }
            }
        }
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
