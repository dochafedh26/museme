package com.medev.museme

import android.app.Activity
import android.app.AlarmManager
import android.app.KeyguardManager
import android.app.PendingIntent
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.graphics.Bitmap
import android.graphics.PixelFormat
import android.hardware.display.DisplayManager
import android.hardware.display.VirtualDisplay
import android.media.Image
import android.media.ImageReader
import android.media.projection.MediaProjection
import android.media.projection.MediaProjectionManager
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.HandlerThread
import android.os.Looper
import android.os.PowerManager
import android.provider.Settings
import android.view.WindowManager
import java.io.ByteArrayOutputStream
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

/**
 * Tier 2 control session: one session at a time, bounded by the
 * consent card + per-session MediaProjection system consent +
 * master toggle + accessibility + overlay frame. Expiry, Stop
 * pill, pause, revoke, master-toggle-off and service stop tear
 * the session down completely (overlay removed, wake lock
 * released, VirtualDisplay/ImageReader released, MediaProjection
 * stopped, foreground-service type reverted).
 *
 * v0.3.1 screen-off behaviour: while a session is active the
 * overlay windows carry FLAG_KEEP_SCREEN_ON and a bounded
 * SCREEN_BRIGHT wake lock is held, so the display timeout does
 * not kill control mid-task (battery cost is bounded by the
 * session expiry and noted in the consent card / app). If the
 * user still turns the screen off or locks the phone, the
 * session SUSPENDS instead of dying: capture/projection/overlay/
 * wake lock are torn down, the expiry clock keeps running, and
 * input/screenshot answer a clear retryable error. On unlock the
 * overlay restores and a fresh MediaProjection system dialog is
 * requested (single-use token; the user taps Start now) before
 * control resumes. The lock is never bypassed: nothing runs
 * while the keyguard is locked. Expiry while suspended is
 * enforced by an allow-while-idle alarm plus the ticker.
 *
 * MediaProjection notes (Android 14+): the consent token is
 * single-use — getMediaProjection() is called exactly once per
 * system dialog, a callback is registered before the single
 * createVirtualDisplay(), and that VirtualDisplay is kept for the
 * whole session (a second one would throw). Rotation/resize is
 * handled by resizing the same VirtualDisplay and swapping its
 * ImageReader surface. FLAG_SECURE windows capture black by
 * design and are never worked around. Screenshots are returned
 * to the paired Muse over TLS and never stored or audited.
 */
object ControlManager {

    val state = ControlSessionState()

    private val mainHandler = Handler(Looper.getMainLooper())
    private val captureLock = Any()

    @Volatile private var projection: MediaProjection? = null
    @Volatile private var virtualDisplay: VirtualDisplay? = null
    @Volatile private var imageReader: ImageReader? = null
    @Volatile private var readerThread: HandlerThread? = null
    @Volatile private var displayListener: DisplayManager.DisplayListener? = null
    /** Activity capsule state (spinner/state/elapsed/label/cursor). */
    val activity = ActivityTracker()

    private val wakeGate = WakeLockGate()
    @Volatile private var wakeLock: PowerManager.WakeLock? = null
    @Volatile private var screenReceiver: BroadcastReceiver? = null
    @Volatile private var lastInteractive: Boolean = true
    @Volatile private var lastLocked: Boolean = false
    @Volatile private var resumeInFlight: Boolean = false
    @Volatile private var stopping: Boolean = false
    // Intentional projection.stop() (suspend/teardown/attach
    // failure) also fires onProjectionStopped; suppress that echo
    // so it is not mistaken for the user revoking capture.
    @Volatile private var suppressProjectionStopUntilMs: Long = 0L
    // Session context captured at start: the pill ticker must not
    // depend on any Activity or on AgentService.instance lookups,
    // so amber pause/countdown keep updating with MuseME in the
    // background. Cleared on stop.
    @Volatile private var sessionContext: Context? = null

    fun isActive(nowMs: Long = System.currentTimeMillis()): Boolean =
        state.isActive(nowMs)

    fun isLocked(ctx: Context): Boolean {
        val km = ctx.getSystemService(KeyguardManager::class.java) ?: return true
        return km.isKeyguardLocked
    }

    fun isControllable(nowMs: Long = System.currentTimeMillis()): Boolean =
        state.isControllable(nowMs)

    fun isSuspended(nowMs: Long = System.currentTimeMillis()): Boolean =
        state.isSuspended(nowMs)

    fun statusWire(nowMs: Long = System.currentTimeMillis()): String =
        state.statusWire(nowMs)

    fun hasProjection(): Boolean = projection != null

    fun screenInteractive(ctx: Context): Boolean =
        ctx.getSystemService(PowerManager::class.java)?.isInteractive ?: true

    /**
     * Clear retryable gate error for input/screenshot/ui_tree, or
     * null when control may run. Locked/screen-off always denies.
     */
    fun gateError(ctx: Context): String? = SessionLogic.gateError(
        phase = state.phase,
        alive = isActive(),
        interactive = screenInteractive(ctx),
        locked = isLocked(ctx),
    )

    fun grants(ctx: Context): ControlGrants = ControlGrants(
        accessibilityEnabled = MuseAccessibilityService.isEnabled(ctx),
        masterToggleOn = Prefs.isControlEnabled(ctx),
        overlayGranted = ConsentOverlay.canDraw(ctx),
    )

    fun capabilities(ctx: Context): ControlCapabilities =
        CapabilityLogic.evaluate(grants(ctx))

    /** Display size in pixels — the screenshot/input coordinate space. */
    fun screenSize(ctx: Context): Pair<Int, Int> {
        val wm = ctx.getSystemService(WindowManager::class.java)
        val bounds = wm?.currentWindowMetrics?.bounds
        return if (bounds != null && bounds.width() > 0) {
            bounds.width() to bounds.height()
        } else {
            val metrics = ctx.resources.displayMetrics
            metrics.widthPixels to metrics.heightPixels
        }
    }

    private fun showOverlay(ctx: Context): Boolean =
        ControlOverlay.show(
            ctx,
            onStop = { stop(ctx, "stopped from pill") },
            onOutsideTouch = {
                // Any physical touch outside the pill, in any app.
                // Our own injected gestures land outside the pill
                // too — excluded by the suppression window.
                if (!MuseAccessibilityService.isSuppressed()) {
                    notePhysicalInput(ctx, "overlay_outside_touch", "other")
                }
            },
            onResume = { requestResume(ctx, "pill") },
        )

    /**
     * Create the VirtualDisplay/ImageReader for an already
     * consented [proj]. Returns null on success, else an error
     * (capture fields cleaned up; caller stops the projection).
     */
    private fun setupCapture(ctx: Context, proj: MediaProjection): String? {
        return try {
            val (width, height) = screenSize(ctx)
            val density = ctx.resources.displayMetrics.densityDpi
            val thread = HandlerThread("museme-capture").apply { start() }
            val reader = ImageReader.newInstance(
                width, height, PixelFormat.RGBA_8888, 2,
            )
            val vd = proj.createVirtualDisplay(
                "MuseME control",
                width, height, density,
                DisplayManager.VIRTUAL_DISPLAY_FLAG_AUTO_MIRROR,
                reader.surface, null, Handler(thread.looper),
            ) ?: throw IllegalStateException("createVirtualDisplay returned null")
            projection = proj
            virtualDisplay = vd
            imageReader = reader
            readerThread = thread
            registerDisplayListener(ctx)
            null
        } catch (e: Exception) {
            cleanupCapture()
            "could not start screen capture: ${e.message}"
        }
    }

    /** Stop a projection we own, suppressing the callback echo. */
    fun stopProjectionQuietly(proj: MediaProjection?) {
        if (proj == null) return
        suppressProjectionStopUntilMs = System.currentTimeMillis() + 3000
        try {
            proj.stop()
        } catch (ignored: Exception) {
            // Already stopped by the system; nothing to release.
        }
    }

    private fun teardownCapture() {
        cleanupCapture()
        val proj = projection
        projection = null
        stopProjectionQuietly(proj)
        AgentService.instance?.setMediaProjectionFgs(false)
    }

    /**
     * Begin a session with an already-consented [projection].
     * Returns null on success, else an error (projection is
     * stopped and cleaned up on any failure).
     */
    @Synchronized
    fun start(ctx: Context, minutes: Int, proj: MediaProjection): String? {
        val appCtx = ctx.applicationContext
        if (isActive()) {
            stopProjectionQuietly(proj)
            AgentService.instance?.setMediaProjectionFgs(false)
            return "a control session is already ${statusWire()} until " +
                Proto.rfc3339(state.expiresAtMs) + "; resume or control-stop first"
        }
        // Frame first: no red frame + Stop pill, no session.
        if (!showOverlay(appCtx)) {
            stopProjectionQuietly(proj)
            AgentService.instance?.setMediaProjectionFgs(false)
            return "could not show the red control frame (overlay permission?)"
        }
        val captureError = setupCapture(appCtx, proj)
        if (captureError != null) {
            ControlOverlay.hide()
            stopProjectionQuietly(proj)
            AgentService.instance?.setMediaProjectionFgs(false)
            return captureError
        }
        stopping = false
        resumeInFlight = false
        sessionContext = appCtx
        val now = System.currentTimeMillis()
        state.start(now, minutes)
        val (screenW, screenH) = screenSize(appCtx)
        activity.reset(now, screenW / 2, screenH / 2)
        ControlOverlay.moveCursor(screenW / 2, screenH / 2, 0, blocking = false)
        lastInteractive = screenInteractive(appCtx)
        lastLocked = isLocked(appCtx)
        registerScreenReceiver(appCtx)
        scheduleExpiryAlarm(appCtx)
        acquireWakeLock(appCtx)
        mainHandler.removeCallbacks(ticker)
        mainHandler.post(ticker)
        updatePill()
        AuditLog.get(appCtx).log(
            "control_start", "minutes=${ControlLogic.normalizeMinutes(minutes)}",
            "active until ${Proto.rfc3339(state.expiresAtMs)}; " +
                "screen kept on (wake lock + overlay) until stop/expiry",
        )
        AgentService.instance?.refreshControlNotification()
        return null
    }

    /** Idempotent teardown. Safe from any thread, any state. */
    @Synchronized
    fun stop(ctx: Context, reason: String) {
        val wasAlive = state.expiresAtMs > 0L
        if (!wasAlive && projection == null && !ControlOverlay.showing) return
        stopping = true
        val wasSuspended = state.isSuspended(System.currentTimeMillis())
        state.stop()
        activity.clear()
        sessionContext = null
        resumeInFlight = false
        // Cancel any in-flight resume consent: the dialog result
        // must not resurrect a stopped session.
        ProjectionGate.pending?.let { ProjectionGate.cancel(it) }
        mainHandler.removeCallbacks(ticker)
        mainHandler.removeCallbacks(projectionStopCheck)
        unregisterScreenReceiver(ctx.applicationContext)
        cancelExpiryAlarm(ctx.applicationContext)
        releaseWakeLock()
        ControlOverlay.hide()
        teardownCapture()
        if (wasAlive) {
            AuditLog.get(ctx.applicationContext).log(
                "control_stop", reason,
                if (wasSuspended) "suspended session ended" else "session ended",
            )
        }
        AgentService.instance?.refreshControlNotification()
        stopping = false
    }

    /**
     * Suspend (screen off / locked / accessibility lost): capture,
     * overlay and wake lock go away, the session + expiry clock +
     * activity/cursor survive. No control runs while suspended.
     */
    @Synchronized
    fun suspendSession(ctx: Context, reason: String) {
        val appCtx = ctx.applicationContext
        val now = System.currentTimeMillis()
        if (!state.isActive(now)) return
        val changed = state.suspend(reason, now)
        teardownCapture()
        releaseWakeLock()
        if (reason == "accessibility_off" &&
            screenInteractive(appCtx) && !isLocked(appCtx)
        ) {
            // Keep frame/pill visible with Stop + Resume (settings)
            // so the preserved session is never invisible while the
            // user is looking at the phone. Screen may time out:
            // keep-screen-on off, then screen_off suspends fully.
            if (!ControlOverlay.showing) showOverlay(appCtx)
            ControlOverlay.setKeepScreenOn(false)
            updatePill()
        } else {
            ControlOverlay.hide()
        }
        if (changed) {
            AuditLog.get(appCtx).log(
                "session_suspended", "reason=$reason",
                "session preserved until ${Proto.rfc3339(state.expiresAtMs)}; " +
                    "resume needs unlock + screen-capture consent",
            )
        }
        AgentService.instance?.refreshControlNotification()
    }

    /**
     * System stopped the projection. While screen-off/locked that
     * is the expected suspend path; while awake+unlocked it is
     * usually the user revoking capture, which ends the session —
     * but a screen-off broadcast can race the callback, so give
     * the observation 1.2s to settle before deciding.
     */
    fun onProjectionStopped(ctx: Context) {
        if (stopping || !isActive()) return
        if (System.currentTimeMillis() < suppressProjectionStopUntilMs) return
        val appCtx = ctx.applicationContext
        AuditLog.get(appCtx).log(
            "projection_stopped",
            "interactive=${screenInteractive(appCtx)} locked=${isLocked(appCtx)}",
            "capture stopped by the system",
        )
        when {
            !screenInteractive(appCtx) -> suspendSession(appCtx, "screen_off")
            isLocked(appCtx) -> suspendSession(appCtx, "locked")
            else -> {
                // Inert while deciding: gates deny as awaiting.
                synchronized(this) {
                    state.suspend("projection_stopped", System.currentTimeMillis())
                    teardownCapture()
                    updatePill()
                }
                mainHandler.removeCallbacks(projectionStopCheck)
                mainHandler.postDelayed(projectionStopCheck, 1200)
            }
        }
    }

    private val projectionStopCheck = Runnable {
        val ctx = sessionContext ?: return@Runnable
        if (!isActive() || state.phase != SessionPhase.AWAITING_PROJECTION) {
            return@Runnable
        }
        when {
            !screenInteractive(ctx) -> suspendSession(ctx, "screen_off")
            isLocked(ctx) -> suspendSession(ctx, "locked")
            else -> stop(ctx, "screen capture stopped by the system (revoked)")
        }
    }

    // --- Screen off / lock / unlock -------------------------------------

    fun onScreenOff(ctx: Context) {
        val appCtx = ctx.applicationContext
        if (!isActive()) return
        if (lastInteractive) {
            lastInteractive = false
            AuditLog.get(appCtx).log(
                "screen_off", "phase=${state.phase.wire}",
                "display turned off during control session",
            )
        }
        suspendSession(appCtx, "screen_off")
    }

    fun onScreenOn(ctx: Context) {
        val appCtx = ctx.applicationContext
        if (!isActive()) return
        if (!lastInteractive) {
            lastInteractive = true
            AuditLog.get(appCtx).log(
                "screen_on", "locked=${isLocked(appCtx)}",
                "display turned on; session ${state.phase.wire}",
            )
        }
        if (isLocked(appCtx)) {
            lastLocked = true
            // Still on the keyguard: stay suspended, no overlay,
            // no capture dialog, lock never bypassed.
            synchronized(this) {
                if (state.onScreenOnLocked(System.currentTimeMillis())) {
                    AuditLog.get(appCtx).log(
                        "session_suspended", "reason=locked",
                        "screen on but locked; waiting for unlock",
                    )
                }
            }
            AgentService.instance?.refreshControlNotification()
        } else {
            lastLocked = false
            maybeResume(appCtx, "screen_on")
        }
    }

    fun onUserPresent(ctx: Context) {
        val appCtx = ctx.applicationContext
        if (!isActive()) return
        lastInteractive = true
        lastLocked = false
        AuditLog.get(appCtx).log(
            "screen_on", "event=user_present",
            "phone unlocked; session ${state.phase.wire}",
        )
        maybeResume(appCtx, "user_present")
    }

    fun onAccessibilityLost(ctx: Context) {
        val appCtx = ctx.applicationContext
        if (!isActive()) return
        AuditLog.get(appCtx).log(
            "accessibility", "service lost during session",
            "suspending until it is re-enabled",
        )
        suspendSession(appCtx, "accessibility_off")
    }

    fun onAccessibilityConnected(ctx: Context) {
        val appCtx = ctx.applicationContext
        if (!isActive()) return
        if (state.phase == SessionPhase.AWAITING_ACCESSIBILITY &&
            screenInteractive(appCtx) && !isLocked(appCtx)
        ) {
            AuditLog.get(appCtx).log(
                "accessibility", "service reconnected",
                "resuming suspended session",
            )
            maybeResume(appCtx, "accessibility_connected")
        }
    }

    /**
     * User tapped Resume (pill/app) or the client asked to resume.
     * Returns null when a resume is under way / already active,
     * else a clear error. Never bypasses the lock.
     */
    fun requestResume(ctx: Context, source: String): String? {
        val appCtx = ctx.applicationContext
        if (!isActive()) return "no active control session"
        if (expireIfDue(appCtx)) return "control session expired"
        if (!screenInteractive(appCtx)) {
            return "screen is off; wake and unlock the phone first"
        }
        if (isLocked(appCtx)) return "screen is locked; unlock the phone first"
        if (state.phase == SessionPhase.AWAITING_ACCESSIBILITY) {
            // Resume here means: take the user to the switch.
            try {
                appCtx.startActivity(
                    Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS)
                        .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK),
                )
            } catch (e: Exception) {
                return "could not open accessibility settings: ${e.message}"
            }
            return null
        }
        maybeResume(appCtx, source)
        return null
    }

    /**
     * Restore overlay + request fresh projection consent after
     * unlock. Auto-launches the system dialog once per suspend;
     * after a denial the pill Resume button retries (no dialog
     * loop). Safe from main or server threads.
     */
    fun maybeResume(ctx: Context, source: String) {
        val appCtx = ctx.applicationContext
        synchronized(this) {
            val now = System.currentTimeMillis()
            if (!state.isActive(now)) return
            if (state.isControllable(now)) return
            if (!screenInteractive(appCtx) || isLocked(appCtx)) return
            if (!Prefs.isControlEnabled(appCtx)) {
                stop(appCtx, "master switch turned off")
                return
            }
            if (!ConsentOverlay.canDraw(appCtx)) {
                stop(appCtx, "overlay permission revoked")
                return
            }
            if (!MuseAccessibilityService.isEnabled(appCtx)) {
                val changed = state.suspend("accessibility_off", now)
                if (changed) {
                    AuditLog.get(appCtx).log(
                        "session_suspended", "reason=accessibility_off",
                        "waiting for accessibility service",
                    )
                }
                if (!ControlOverlay.showing) showOverlay(appCtx)
                ControlOverlay.setKeepScreenOn(false)
                syncOverlayCursor()
                releaseWakeLock()
                updatePill()
                AgentService.instance?.refreshControlNotification()
                return
            }
            if (!state.onUnlocked(now)) return
            // Overlay back first: frame + pill + capsule visible
            // before the system capture dialog appears.
            if (!ControlOverlay.showing && !showOverlay(appCtx)) {
                stop(appCtx, "could not restore control frame (overlay permission?)")
                return
            }
            ControlOverlay.setKeepScreenOn(true)
            syncOverlayCursor()
            acquireWakeLock(appCtx)
            updatePill()
            AgentService.instance?.refreshControlNotification()
            if (resumeInFlight || ProjectionGate.pending != null) return
            resumeInFlight = true
            val gate = ProjectionGate.begin()
            AuditLog.get(appCtx).log(
                "session_resume_requested", "source=$source",
                "asking for fresh screen-capture consent",
            )
            Thread({
                val decided = gate.latch.await(120, TimeUnit.SECONDS)
                attachResumedProjection(appCtx, gate, decided)
            }, "museme-resume").apply { isDaemon = true; start() }
            try {
                ProjectionConsentActivity.launch(appCtx)
            } catch (e: Exception) {
                ProjectionGate.complete(
                    gate, null,
                    "could not show screen-capture consent: ${e.message}",
                )
            }
        }
    }

    private fun attachResumedProjection(
        ctx: Context,
        gate: ProjectionGate.Pending,
        decided: Boolean,
    ) {
        synchronized(this) {
            resumeInFlight = false
            val projection = gate.projection
            if (!isActive()) {
                // Stopped/expired while the dialog was up.
                stopProjectionQuietly(projection)
                if (projection != null) {
                    AgentService.instance?.setMediaProjectionFgs(false)
                }
                return
            }
            if (!decided || projection == null) {
                val message = gate.error
                    ?: "screen-capture consent timed out on the phone"
                AuditLog.get(ctx).log(
                    "session_resume_denied", message,
                    "session stays suspended; tap Resume on the pill to retry",
                )
                releaseWakeLock()
                ControlOverlay.setKeepScreenOn(false)
                updatePill()
                AgentService.instance?.refreshControlNotification()
                return
            }
            if (!screenInteractive(ctx) || isLocked(ctx) ||
                !Prefs.isControlEnabled(ctx) || Prefs.isPaused(ctx) ||
                !MuseAccessibilityService.isEnabled(ctx)
            ) {
                stopProjectionQuietly(projection)
                AgentService.instance?.setMediaProjectionFgs(false)
                val reason = when {
                    !screenInteractive(ctx) -> "screen_off"
                    isLocked(ctx) -> "locked"
                    !MuseAccessibilityService.isEnabled(ctx) -> "accessibility_off"
                    else -> "projection_stopped"
                }
                suspendSession(ctx, reason)
                return
            }
            if (!ControlOverlay.showing && !showOverlay(ctx)) {
                stopProjectionQuietly(projection)
                AgentService.instance?.setMediaProjectionFgs(false)
                stop(ctx, "could not restore control frame (overlay permission?)")
                return
            }
            val captureError = setupCapture(ctx, projection)
            if (captureError != null) {
                stopProjectionQuietly(projection)
                AgentService.instance?.setMediaProjectionFgs(false)
                AuditLog.get(ctx).log(
                    "session_resume_denied", captureError,
                    "session stays suspended; tap Resume on the pill to retry",
                )
                releaseWakeLock()
                ControlOverlay.setKeepScreenOn(false)
                updatePill()
                return
            }
            state.markProjectionReady(System.currentTimeMillis())
            lastInteractive = true
            lastLocked = false
            ControlOverlay.setKeepScreenOn(true)
            syncOverlayCursor()
            acquireWakeLock(ctx)
            activity.update(
                ActivityState.THINKING, null, System.currentTimeMillis(),
            )
            updatePill()
            AuditLog.get(ctx).log(
                "session_resumed", "projection re-consented",
                "active until ${Proto.rfc3339(state.expiresAtMs)}",
            )
            AgentService.instance?.refreshControlNotification()
        }
    }

    private fun syncOverlayCursor() {
        val snap = activity.snapshot
        if (snap.hasCursor) {
            ControlOverlay.moveCursor(snap.cursorX, snap.cursorY, 0, blocking = false)
        }
    }

    /** Expiry check usable from alarm/ticker/server. True if expired. */
    fun expireIfDue(ctx: Context): Boolean {
        if (state.expiresAtMs > 0 &&
            System.currentTimeMillis() >= state.expiresAtMs
        ) {
            val suspended = state.phase != SessionPhase.ACTIVE
            stop(
                ctx,
                if (suspended) {
                    "session expired while suspended (${state.phase.wire})"
                } else {
                    "session expired"
                },
            )
            return true
        }
        return false
    }

    // --- Wake lock / receiver / expiry alarm ------------------------------

    private fun acquireWakeLock(ctx: Context) {
        if (wakeGate.sync(true) != WakeLockGate.Transition.ACQUIRED) return
        try {
            val pm = ctx.getSystemService(PowerManager::class.java)
            if (pm == null) {
                wakeGate.forget()
                return
            }
            @Suppress("DEPRECATION")
            val lock = pm.newWakeLock(
                PowerManager.SCREEN_BRIGHT_WAKE_LOCK or
                    PowerManager.ON_AFTER_RELEASE,
                "MuseME:control-session",
            )
            lock.setReferenceCounted(false)
            val timeoutMs = state.remainingMs(System.currentTimeMillis()) + 10_000L
            lock.acquire(timeoutMs.coerceAtLeast(10_000L))
            wakeLock = lock
        } catch (e: Exception) {
            wakeGate.forget()
            AuditLog.get(ctx).log(
                "wake_lock", "acquire", "error: ${e.message}",
            )
        }
    }

    private fun releaseWakeLock() {
        if (wakeGate.sync(false) != WakeLockGate.Transition.RELEASED) return
        try {
            if (wakeLock?.isHeld == true) wakeLock?.release()
        } catch (e: Exception) {
            // Already released by timeout; gate state is what matters.
        }
        wakeLock = null
    }

    private fun registerScreenReceiver(ctx: Context) {
        if (screenReceiver != null) return
        val receiver = object : BroadcastReceiver() {
            override fun onReceive(context: Context, intent: Intent) {
                when (intent.action) {
                    Intent.ACTION_SCREEN_OFF -> onScreenOff(context)
                    Intent.ACTION_SCREEN_ON -> onScreenOn(context)
                    Intent.ACTION_USER_PRESENT -> onUserPresent(context)
                }
            }
        }
        val filter = IntentFilter().apply {
            addAction(Intent.ACTION_SCREEN_OFF)
            addAction(Intent.ACTION_SCREEN_ON)
            addAction(Intent.ACTION_USER_PRESENT)
        }
        try {
            if (Build.VERSION.SDK_INT >= 33) {
                ctx.registerReceiver(receiver, filter, Context.RECEIVER_NOT_EXPORTED)
            } else {
                @Suppress("UnspecifiedRegisterReceiverFlag")
                ctx.registerReceiver(receiver, filter)
            }
            screenReceiver = receiver
        } catch (e: Exception) {
            AuditLog.get(ctx).log(
                "screen_receiver", "register", "error: ${e.message}",
            )
        }
    }

    private fun unregisterScreenReceiver(ctx: Context) {
        val receiver = screenReceiver ?: return
        screenReceiver = null
        try {
            ctx.unregisterReceiver(receiver)
        } catch (e: Exception) {
            // Already unregistered.
        }
    }

    private fun expiryPendingIntent(ctx: Context): PendingIntent =
        PendingIntent.getBroadcast(
            ctx, 4201,
            Intent(ctx, ControlExpiryReceiver::class.java)
                .setAction(ControlExpiryReceiver.ACTION_EXPIRE),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )

    private fun scheduleExpiryAlarm(ctx: Context) {
        try {
            val am = ctx.getSystemService(AlarmManager::class.java) ?: return
            // Inexact allow-while-idle: wakes the CPU briefly at
            // expiry even if the screen stayed off in doze, so a
            // suspended session still ends cleanly on time.
            am.setAndAllowWhileIdle(
                AlarmManager.RTC_WAKEUP, state.expiresAtMs,
                expiryPendingIntent(ctx),
            )
        } catch (e: Exception) {
            AuditLog.get(ctx).log(
                "expiry_alarm", "schedule", "error: ${e.message}",
            )
        }
    }

    private fun cancelExpiryAlarm(ctx: Context) {
        try {
            ctx.getSystemService(AlarmManager::class.java)
                ?.cancel(expiryPendingIntent(ctx))
        } catch (e: Exception) {
            // Best effort; expireIfDue also runs on ticker/requests.
        }
    }

    // --- Activity capsule --------------------------------------------------

    /**
     * Explicit activity update from the paired Muse (already
     * validated). Audited as state + label length/hash only.
     */
    fun updateActivityExplicit(
        ctx: Context,
        stateRaw: String,
        label: String,
        x: Int?,
        y: Int?,
    ) {
        val now = System.currentTimeMillis()
        val fromX = activity.snapshot.cursorX
        val fromY = activity.snapshot.cursorY
        activity.update(
            ActivityLogic.normalizeState(stateRaw),
            if (label.isEmpty() && stateRaw.isNotEmpty()) null else label,
            now, x, y,
        )
        if (x != null && y != null && isControllable(now)) {
            ControlOverlay.moveCursor(
                x, y,
                ActivityLogic.cursorTravelMs(fromX, fromY, x, y),
                blocking = false,
            )
        }
        AuditLog.get(ctx.applicationContext).log(
            "activity",
            "state=${activity.snapshot.state.wire} " +
                ActivityLogic.labelAudit(activity.snapshot.label),
            "capsule updated",
        )
        updatePill()
    }

    /** Explicit activity clear from the paired Muse. */
    fun clearActivity(ctx: Context) {
        activity.clear()
        AuditLog.get(ctx.applicationContext).log(
            "activity", "state=clear", "capsule cleared",
        )
        updatePill()
    }

    /** Locally derived activity (screenshot/input/ui_tree/...). */
    fun setDerivedActivity(
        derivedState: ActivityState,
        label: String?,
        x: Int? = null,
        y: Int? = null,
    ) {
        activity.update(derivedState, label, System.currentTimeMillis(), x, y)
        updatePill()
    }

    /** Between actions Muse is thinking about the next step. */
    fun activityThinking() {
        if (!isControllable()) return
        if (state.isPhysicallyPaused(System.currentTimeMillis())) return
        activity.update(ActivityState.THINKING, null, System.currentTimeMillis())
        updatePill()
    }

    /**
     * Physical touch anywhere (any foreground app): pause input
     * 10 s, amber frame/pill/capsule with resume countdown. Pause
     * state lives only in [state] — app switches / window events
     * never clear it; only the 10 s clock or teardown does.
     * Audit records source + package category, never content.
     */
    fun notePhysicalInput(
        ctx: Context,
        source: String = "accessibility_event",
        category: String = "other",
    ) {
        val now = System.currentTimeMillis()
        if (!state.isControllable(now)) return
        val alreadyPaused = state.isPhysicallyPaused(now)
        state.notePhysicalInput(now)
        activity.update(ActivityState.PAUSED, null, now)
        if (!alreadyPaused) {
            AuditLog.get(ctx.applicationContext).log(
                "physical_pause",
                "source=$source package_category=$category",
                "input paused ${ControlLogic.PHYSICAL_PAUSE_MS / 1000}s",
            )
        }
        updatePill()
    }

    private fun cleanupCapture() {
        displayListener?.let { listener ->
            // DisplayManager reference is re-fetched at unregister
            // time via the stored listener's registration context;
            // unregister is best-effort.
            try {
                lastDisplayManager?.unregisterDisplayListener(listener)
            } catch (ignored: Exception) {
            }
        }
        displayListener = null
        try { virtualDisplay?.release() } catch (ignored: Exception) {}
        virtualDisplay = null
        try { imageReader?.close() } catch (ignored: Exception) {}
        imageReader = null
        try { readerThread?.quitSafely() } catch (ignored: Exception) {}
        readerThread = null
    }

    @Volatile private var lastDisplayManager: DisplayManager? = null

    private fun registerDisplayListener(ctx: Context) {
        val dm = ctx.getSystemService(DisplayManager::class.java) ?: return
        lastDisplayManager = dm
        val listener = object : DisplayManager.DisplayListener {
            override fun onDisplayAdded(displayId: Int) {}
            override fun onDisplayRemoved(displayId: Int) {}
            override fun onDisplayChanged(displayId: Int) {
                if (displayId != android.view.Display.DEFAULT_DISPLAY) return
                resizeCapture(ctx)
            }
        }
        displayListener = listener
        dm.registerDisplayListener(listener, mainHandler)
    }

    /** Rotation/resize: same VirtualDisplay, new size + reader surface. */
    @Synchronized
    private fun resizeCapture(ctx: Context) {
        val vd = virtualDisplay ?: return
        val oldReader = imageReader ?: return
        val (width, height) = screenSize(ctx)
        if (oldReader.width == width && oldReader.height == height) return
        try {
            val density = ctx.resources.displayMetrics.densityDpi
            val thread = readerThread ?: return
            val reader = ImageReader.newInstance(
                width, height, PixelFormat.RGBA_8888, 2,
            )
            vd.resize(width, height, density)
            vd.surface = reader.surface
            imageReader = reader
            try { oldReader.close() } catch (ignored: Exception) {}
            // Keep the thread referenced for the new reader's lifetime.
            check(thread.isAlive)
        } catch (e: Exception) {
            AuditLog.get(ctx).log(
                "control_resize", "to ${width}x$height",
                "error: ${e.message}",
            )
        }
    }

    // --- Pill / expiry ticker ------------------------------------------

    private val ticker = object : Runnable {
        override fun run() {
            // Service-scoped context captured at session start —
            // ticker runs identically foreground or background.
            val ctx = sessionContext
                ?: AgentService.instance?.applicationContext
            val now = System.currentTimeMillis()
            if (ctx == null || !state.isActive(now)) {
                if (ctx != null) expireIfDue(ctx)
                return
            }
            if (expireIfDue(ctx)) return
            if (!Prefs.isControlEnabled(ctx)) {
                stop(ctx, "master switch turned off")
                return
            }
            if (!ConsentOverlay.canDraw(ctx)) {
                stop(ctx, "overlay permission revoked")
                return
            }
            // Observation fallback for missed/delayed broadcasts
            // (ColorOS): screen off / lock suspends, unlock resumes.
            val interactive = screenInteractive(ctx)
            val locked = isLocked(ctx)
            when {
                !interactive &&
                    state.phase != SessionPhase.SUSPENDED_SCREEN_OFF ->
                    onScreenOff(ctx)
                interactive && locked &&
                    state.phase != SessionPhase.SUSPENDED_LOCKED &&
                    state.phase != SessionPhase.SUSPENDED_SCREEN_OFF -> {
                    lastLocked = true
                    AuditLog.get(ctx).log(
                        "screen_locked", "phase=${state.phase.wire}",
                        "keyguard locked during control session",
                    )
                    suspendSession(ctx, "locked")
                }
                interactive && !locked &&
                    (state.phase == SessionPhase.SUSPENDED_SCREEN_OFF ||
                        state.phase == SessionPhase.SUSPENDED_LOCKED) -> {
                    lastInteractive = true
                    lastLocked = false
                    maybeResume(ctx, "ticker")
                }
            }
            if (!state.isActive(System.currentTimeMillis())) return
            // Physical pause over: capsule back to Thinking.
            if (state.isControllable(now) &&
                !state.isPhysicallyPaused(now) &&
                activity.snapshot.state == ActivityState.PAUSED
            ) {
                activity.update(ActivityState.THINKING, null, now)
            }
            if (ControlOverlay.showing) {
                val (ox, oy) = ControlOverlay.cursorPosition()
                activity.moveCursor(ox, oy)
            }
            updatePill()
            mainHandler.postDelayed(this, 500)
        }
    }

    private fun updatePill() {
        val now = System.currentTimeMillis()
        if (!state.isActive(now)) return
        val paused = state.isPhysicallyPaused(now)
        val countdown = ControlLogic.formatCountdown(state.remainingMs(now))
        val (title, detail, resumeVisible) = when (state.phase) {
            SessionPhase.ACTIVE -> {
                val t = if (paused) {
                    "Paused — your input"
                } else {
                    "Muse is controlling your screen"
                }
                val d = buildString {
                    append(countdown).append(" left · screen kept on")
                    if (paused) {
                        val secs =
                            (state.physicalPauseRemainingMs(now) + 999) / 1000
                        append(" · input resumes in ${secs}s")
                    }
                    val label = activity.snapshot.label
                    if (label.isNotEmpty()) {
                        append("\n").append(
                            ActivityLogic.truncateForDisplay(label),
                        )
                    }
                }
                Triple(t, d, false)
            }
            SessionPhase.AWAITING_PROJECTION -> Triple(
                "Control paused — capture consent needed",
                "$countdown left · approve Android's screen-capture " +
                    "dialog, or tap Resume",
                true,
            )
            SessionPhase.AWAITING_ACCESSIBILITY -> Triple(
                "Control paused — accessibility off",
                "$countdown left · re-enable \"MuseME screen " +
                    "control\" in Accessibility settings",
                true,
            )
            else -> Triple(
                "Control suspended",
                "$countdown left · unlock to resume",
                false,
            )
        }
        ControlOverlay.update(title, detail, paused, resumeVisible)
        ControlOverlay.updateActivity(activity.snapshot, now, paused)
    }

    // --- Screenshot ------------------------------------------------------

    data class Screenshot(
        val jpeg: ByteArray,
        val width: Int,
        val height: Int,
        val screenWidth: Int,
        val screenHeight: Int,
        /** SHA-256 of final pixels (unchanged-frame detection). */
        val frameHash: String = "",
        /** Crop actually applied, screen coordinates; null = full. */
        val region: ScreenshotRegion? = null,
        val quality: Int = 0,
        val durationMs: Long = 0L,
    )

    /**
     * Capture one JPEG. The overlay frame/pill are hidden, a frame
     * composed after the hide is awaited (timestamp-checked), then
     * the overlay is restored — so the image never contains the
     * frame. Returns null + sets [errorOut] on failure.
     */
    fun screenshot(
        ctx: Context,
        quality: Int,
        maxWidth: Int,
        errorOut: Array<String?>,
        activityLabel: String = "",
        activityState: String = "",
        region: ScreenshotRegion? = null,
    ): Screenshot? {
        val startedNs = System.nanoTime()
        synchronized(captureLock) {
            val reader = imageReader
            gateError(ctx)?.let {
                errorOut[0] = it
                return null
            }
            if (reader == null || projection == null) {
                errorOut[0] =
                    "control session awaiting screen-capture consent " +
                        "on the phone: approve it, then retry"
                return null
            }
            setDerivedActivity(
                ActivityLogic.normalizeState(activityState)
                    ?: ActivityState.LOOKING,
                activityLabel.ifEmpty { null },
            )
            // Drain stale frames so the next one is post-hide.
            drain(reader)
            val hideStartNs = System.nanoTime()
            if (!ControlOverlay.hideForCapture()) {
                errorOut[0] = "could not hide control frame for capture"
                return null
            }
            try {
                val image = awaitFreshFrame(reader, hideStartNs)
                if (image == null) {
                    errorOut[0] = "screen capture timed out (no frame)"
                    return null
                }
                try {
                    val bitmap = imageToBitmap(image)
                        ?: run {
                            errorOut[0] = "could not decode captured frame"
                            return null
                        }
                    val screenW = bitmap.width
                    val screenH = bitmap.height
                    // Region crop first (screen coordinates), then
                    // the fast-default downscale: a crop is usually
                    // already small, so it stays detailed.
                    var appliedRegion: ScreenshotRegion? = null
                    var working = bitmap
                    if (region != null) {
                        val clamped = ScreenshotLogic.clampRegion(
                            region, screenW, screenH, errorOut,
                        ) ?: run {
                            bitmap.recycle()
                            return null
                        }
                        appliedRegion = clamped
                        working = Bitmap.createBitmap(
                            bitmap, clamped.x, clamped.y,
                            clamped.width, clamped.height,
                        )
                    }
                    val effectiveMaxWidth =
                        ControlLogic.screenshotMaxWidth(maxWidth)
                    val scaled = if (effectiveMaxWidth in 1 until working.width) {
                        val scale = effectiveMaxWidth.toFloat() / working.width
                        Bitmap.createScaledBitmap(
                            working, effectiveMaxWidth,
                            (working.height * scale).toInt().coerceAtLeast(1),
                            true,
                        )
                    } else {
                        working
                    }
                    val outWidth = scaled.width
                    val outHeight = scaled.height
                    // Unchanged-frame hash over the exact pixels
                    // being sent, before JPEG.
                    val pixels = IntArray(outWidth * outHeight)
                    scaled.getPixels(pixels, 0, outWidth, 0, 0, outWidth, outHeight)
                    val frameHash = ScreenshotLogic.frameHash(
                        pixels, outWidth, outHeight, appliedRegion,
                    )
                    val effectiveQuality =
                        ControlLogic.screenshotQuality(quality)
                    val out = ByteArrayOutputStream()
                    scaled.compress(
                        Bitmap.CompressFormat.JPEG, effectiveQuality, out,
                    )
                    if (scaled !== working) scaled.recycle()
                    if (working !== bitmap) working.recycle()
                    bitmap.recycle()
                    return Screenshot(
                        jpeg = out.toByteArray(),
                        width = outWidth,
                        height = outHeight,
                        screenWidth = screenW,
                        screenHeight = screenH,
                        frameHash = frameHash,
                        region = appliedRegion,
                        quality = effectiveQuality,
                        durationMs =
                            (System.nanoTime() - startedNs) / 1_000_000,
                    )
                } finally {
                    image.close()
                }
            } finally {
                ControlOverlay.showAfterCapture()
                activityThinking()
                updatePill()
            }
        }
    }

    private fun drain(reader: ImageReader) {
        while (true) {
            val image = try {
                reader.acquireLatestImage()
            } catch (e: Exception) {
                null
            } ?: break
            image.close()
        }
    }

    private fun awaitFreshFrame(reader: ImageReader, hideStartNs: Long): Image? {
        // Accept only a frame composed after the overlay hid
        // (+80 ms slack for vsync/composition). Hiding the overlay
        // is itself a content change, so a fresh frame arrives
        // even on a static screen.
        val thresholdNs = hideStartNs + 80_000_000L
        val startMs = System.currentTimeMillis()
        val deadlineMs = startMs + 2500
        while (System.currentTimeMillis() < deadlineMs) {
            val image = try {
                reader.acquireLatestImage()
            } catch (e: Exception) {
                null
            }
            if (image != null) {
                // Primary: frame timestamp proves post-hide
                // composition. Fallback: a frame still arriving
                // 700 ms after the hide was composed long after
                // the overlay vanished (covers OEMs whose image
                // timestamp clock base differs from nanoTime).
                val acquiredAfterMs = System.currentTimeMillis() - startMs
                if (image.timestamp >= thresholdNs || acquiredAfterMs >= 700) {
                    return image
                }
                image.close()
            }
            Thread.sleep(30)
        }
        return null
    }

    private fun imageToBitmap(image: Image): Bitmap? {
        val plane = image.planes.firstOrNull() ?: return null
        val buffer = plane.buffer
        val pixelStride = plane.pixelStride
        val rowStride = plane.rowStride
        if (pixelStride <= 0) return null
        val paddedWidth = rowStride / pixelStride
        val bitmap = Bitmap.createBitmap(
            paddedWidth, image.height, Bitmap.Config.ARGB_8888,
        )
        bitmap.copyPixelsFromBuffer(buffer)
        return if (paddedWidth == image.width) {
            bitmap
        } else {
            val cropped = Bitmap.createBitmap(bitmap, 0, 0, image.width, image.height)
            bitmap.recycle()
            cropped
        }
    }

    // --- Input execution -------------------------------------------------

    /**
     * Execute one already-validated action. Returns null on
     * success, else an error message. Caller checks session /
     * lock / physical-pause state and audits. The virtual cursor
     * travels to the target first (capsule following), and the
     * activity state is derived locally: click=Clicking,
     * type=Typing, wait=Waiting, drag/scroll/key=Working,
     * move=Thinking — an explicit state/label on the action or
     * the batch wins, and a task label survives derived changes.
     */
    fun execute(
        ctx: Context,
        action: InputAction,
        batchLabel: String = "",
        batchState: String = "",
    ): String? {
        val derivedState = ActivityLogic.normalizeState(action.activityState)
            ?: ActivityLogic.normalizeState(batchState)
            ?: ActivityLogic.deriveState(action)
        val label = action.label.ifEmpty { batchLabel }
        val effectiveLabel = when {
            label.isNotEmpty() -> label
            activity.snapshot.label.isNotEmpty() -> null // keep task label
            else -> ActivityLogic.deriveLabel(action)
        }
        val hasTarget = action.type in setOf("move", "click", "drag", "scroll")
        val fromX = activity.snapshot.cursorX
        val fromY = activity.snapshot.cursorY
        setDerivedActivity(
            derivedState, effectiveLabel,
            if (hasTarget) action.x else null,
            if (hasTarget) action.y else null,
        )
        if (hasTarget) {
            // Fast motion default (v0.4.0): cursor teleports for
            // work; speed="natural" keeps the smooth demo travel.
            ControlOverlay.moveCursor(
                action.x, action.y,
                ControlLogic.cursorTravelMs(
                    fromX, fromY, action.x, action.y, action.speed,
                ),
                blocking = true,
            )
            activity.moveCursor(action.x, action.y)
        }
        val a11y = MuseAccessibilityService.instance
        return when (action.type) {
            "move" -> null // Cursor-only: capsule follows, no gesture.
            "wait" -> {
                Thread.sleep(action.ms.toLong())
                null
            }
            "click" -> {
                if (a11y == null) return "accessibility service not enabled"
                val count = if (action.count <= 0) 1 else action.count
                val longPress = action.button == "right"
                for (i in 0 until count) {
                    ControlOverlay.pulseCursor()
                    if (!a11y.tap(action.x, action.y, longPress)) {
                        return "tap gesture was cancelled"
                    }
                    if (i < count - 1) Thread.sleep(140)
                }
                null
            }
            "drag" -> {
                if (a11y == null) return "accessibility service not enabled"
                // Cursor rides the swipe path.
                val distance = kotlin.math.hypot(
                    (action.x2 - action.x).toDouble(),
                    (action.y2 - action.y).toDouble(),
                )
                val swipeMs = if (ControlLogic.isFastMotion(action.speed)) {
                    150L
                } else {
                    (distance * 0.35).toLong().coerceIn(200L, 900L)
                }
                ControlOverlay.moveCursor(
                    action.x2, action.y2, swipeMs, blocking = false,
                )
                activity.moveCursor(action.x2, action.y2)
                if (a11y.swipe(
                        action.x, action.y, action.x2, action.y2,
                        fast = ControlLogic.isFastMotion(action.speed),
                    )
                ) {
                    null
                } else {
                    "swipe gesture was cancelled"
                }
            }
            "scroll" -> {
                if (a11y == null) return "accessibility service not enabled"
                val (_, screenH) = screenSize(ctx)
                val dist = MuseAccessibilityService.scrollDistancePx(
                    action.delta, screenH,
                )
                // Wheel-up (delta > 0) = finger swipes down, and
                // vice versa, matching content movement on Windows.
                val half = dist / 2
                val y1: Int
                val y2: Int
                if (action.delta > 0) {
                    y1 = (action.y - half).coerceIn(10, screenH - 10)
                    y2 = (action.y + half).coerceIn(10, screenH - 10)
                } else {
                    y1 = (action.y + half).coerceIn(10, screenH - 10)
                    y2 = (action.y - half).coerceIn(10, screenH - 10)
                }
                ControlOverlay.moveCursor(
                    action.x, y2, 260, blocking = false,
                )
                activity.moveCursor(action.x, y2)
                if (a11y.swipe(
                        action.x, y1, action.x, y2,
                        fast = ControlLogic.isFastMotion(action.speed),
                    )
                ) {
                    null
                } else {
                    "scroll gesture was cancelled"
                }
            }
            "type" -> {
                if (a11y == null) return "accessibility service not enabled"
                a11y.typeText(action.text)
            }
            "key" -> {
                if (a11y == null) return "accessibility service not enabled"
                val key = action.combo.trim().lowercase()
                if (key == "enter") {
                    a11y.pressEnter()
                } else if (a11y.globalAction(key)) {
                    null
                } else {
                    "global action $key was refused"
                }
            }
            else -> "unknown input action \"${action.type}\""
        }
    }
}

/**
 * Expiry alarm target: ends a suspended session cleanly at expiry
 * even if the screen stayed off (allow-while-idle alarm). Not
 * exported; only our own PendingIntent delivers it.
 */
class ControlExpiryReceiver : BroadcastReceiver() {
    override fun onReceive(ctx: Context, intent: Intent) {
        if (intent.action == ACTION_EXPIRE) {
            ControlManager.expireIfDue(ctx)
        }
    }

    companion object {
        const val ACTION_EXPIRE = "com.medev.museme.action.CONTROL_EXPIRE"
    }
}

/**
 * One pending MediaProjection system-consent request. The server
 * thread creates it before the consent card, the consent card's
 * approved action launches [ProjectionConsentActivity], and the
 * activity completes it with the single-use projection (or a
 * denial). Exactly one at a time (control_start is serialized by
 * the consent FIFO).
 */
object ProjectionGate {
    class Pending {
        val latch = CountDownLatch(1)
        @Volatile var projection: MediaProjection? = null
        @Volatile var error: String? = null
    }

    @Volatile
    var pending: Pending? = null
        private set

    fun begin(): Pending {
        val p = Pending()
        pending = p
        return p
    }

    fun complete(p: Pending, projection: MediaProjection?, error: String?) {
        p.projection = projection
        p.error = error
        if (pending === p) pending = null
        p.latch.countDown()
    }

    fun cancel(p: Pending) {
        if (pending === p) pending = null
        p.latch.countDown()
    }
}

/**
 * Transparent activity that runs the MediaProjection system
 * consent dialog for one control session. On approval it first
 * switches the agent foreground service to include the
 * mediaProjection type (Android 14+ requires that FGS type to be
 * running before getMediaProjection()), then calls
 * getMediaProjection() exactly once with the single-use token
 * and registers the stop callback before any VirtualDisplay is
 * created. The user's single-app vs whole-screen choice in the
 * system dialog is respected as-is.
 */
class ProjectionConsentActivity : Activity() {

    private var completed = false

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        if (ProjectionGate.pending == null) {
            finish()
            return
        }
        val mpm = getSystemService(MediaProjectionManager::class.java)
        if (mpm == null) {
            complete(null, "MediaProjection unavailable on this device")
            finish()
            return
        }
        try {
            @Suppress("DEPRECATION")
            startActivityForResult(mpm.createScreenCaptureIntent(), REQUEST_CAPTURE)
        } catch (e: Exception) {
            complete(null, "could not show screen-capture consent: ${e.message}")
            finish()
        }
    }

    @Deprecated("Framework result API; no androidx ActivityResult in v0.2")
    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        super.onActivityResult(requestCode, resultCode, data)
        if (requestCode != REQUEST_CAPTURE) return
        if (resultCode != RESULT_OK || data == null) {
            complete(null, "screen-capture consent denied on the phone")
            finish()
            return
        }
        // Android 14+: mediaProjection-typed FGS must be running
        // before getMediaProjection().
        val service = AgentService.instance
        if (service == null) {
            complete(null, "agent service is not running")
            finish()
            return
        }
        service.setMediaProjectionFgs(true)
        val mpm = getSystemService(MediaProjectionManager::class.java)
        val projection = try {
            mpm?.getMediaProjection(resultCode, data)
        } catch (e: Exception) {
            null
        }
        if (projection == null) {
            service.setMediaProjectionFgs(false)
            complete(null, "screen capture could not be started")
            finish()
            return
        }
        // Callback before createVirtualDisplay (Android 14+ rule).
        projection.registerCallback(
            object : MediaProjection.Callback() {
                override fun onStop() {
                    ControlManager.onProjectionStopped(applicationContext)
                }
            },
            Handler(Looper.getMainLooper()),
        )
        complete(projection, null)
        finish()
    }

    override fun onDestroy() {
        if (!completed) {
            // Activity died without a result (e.g. OEM kill):
            // never leave the server thread waiting.
            ProjectionGate.pending?.let {
                ProjectionGate.complete(it, null, "screen-capture consent interrupted")
            }
            completed = true
        }
        super.onDestroy()
    }

    private fun complete(projection: MediaProjection?, error: String?) {
        completed = true
        val p = ProjectionGate.pending ?: run {
            // Server already gave up: do not leak a live projection.
            ControlManager.stopProjectionQuietly(projection)
            if (projection != null) {
                AgentService.instance?.setMediaProjectionFgs(false)
            }
            return
        }
        ProjectionGate.complete(p, projection, error)
    }

    companion object {
        private const val REQUEST_CAPTURE = 77

        fun launch(ctx: Context) {
            ctx.startActivity(
                Intent(ctx, ProjectionConsentActivity::class.java)
                    .addFlags(
                        Intent.FLAG_ACTIVITY_NEW_TASK or
                            Intent.FLAG_ACTIVITY_CLEAR_TOP,
                    ),
            )
        }
    }
}
