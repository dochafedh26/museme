package com.medev.museme

import android.app.Activity
import android.content.ClipData
import android.content.ClipboardManager
import android.content.ContentValues
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Environment
import android.os.Handler
import android.os.Looper
import android.provider.AlarmClock
import android.provider.MediaStore
import android.provider.Settings
import android.widget.Toast
import java.util.concurrent.TimeUnit

/**
 * Executes one already-parsed (and, when required, user-confirmed)
 * voice intent locally on the phone.
 *
 * Voice never approves anything: StartControl goes through the
 * exact same consent card + MediaProjection system dialog as a
 * network control_start (mirroring AgentServer.handleControlStart),
 * and Screenshot only works inside an already-consented session.
 * Every outcome is audited as intent + transcript length/hash only
 * (see [VoiceAudit]); dictated text itself is never audited.
 */
object VoiceExecutor {
    private val mainHandler = Handler(Looper.getMainLooper())

    fun audit(ctx: Context, intentName: String, transcript: String, result: String) {
        AuditLog.get(ctx.applicationContext)
            .log("voice", VoiceAudit.detail(intentName, transcript), result)
    }

    fun statusText(ctx: Context): String {
        val running = AgentRuntime.running
        val paused = Prefs.isPaused(ctx)
        val agent = when {
            running && paused -> "paused (status only)"
            running -> "listening on ${AgentRuntime.boundAddress ?: "?"}"
            else -> "stopped"
        }
        val control = if (ControlManager.isActive()) {
            val left = ControlLogic.formatCountdown(
                ControlManager.state.remainingMs(System.currentTimeMillis()),
            )
            if (ControlManager.isSuspended()) {
                "screen control SUSPENDED (${ControlManager.statusWire()}, " +
                    "$left left; unlock to resume)"
            } else {
                "screen control ACTIVE ($left left)"
            }
        } else {
            "no screen-control session"
        }
        val paired = if (Prefs.isPaired(ctx)) "a Muse is paired" else "no Muse paired"
        return "Agent $agent; $control; $paired."
    }

    /**
     * Run [intent]. Synchronous intents return their result message;
     * StartControl/Screenshot return an immediate message and report
     * the final outcome via [onMessage] (toast + audit) when done.
     * TypeText/ClipboardSet are handled by their own entry points so
     * the confirmation card can offer Type vs Copy.
     */
    fun execute(
        activity: Activity,
        intent: VoiceIntent,
        transcript: String,
        onMessage: (String) -> Unit,
    ): String {
        val ctx = activity.applicationContext
        val message: String = when (intent) {
            VoiceIntent.Status -> {
                audit(ctx, intent.auditName, transcript, "ok")
                statusText(ctx)
            }
            VoiceIntent.PauseAgent -> {
                Prefs.setPaused(ctx, true)
                ControlManager.stop(ctx, "agent paused by voice")
                audit(ctx, intent.auditName, transcript, "ok")
                "Agent paused. Screen control stopped; status only."
            }
            VoiceIntent.ResumeAgent -> {
                Prefs.setPaused(ctx, false)
                audit(ctx, intent.auditName, transcript, "ok")
                "Agent resumed."
            }
            VoiceIntent.StopControl -> {
                val wasActive = ControlManager.isActive()
                ControlManager.stop(ctx, "stopped by voice")
                audit(
                    ctx, intent.auditName, transcript,
                    if (wasActive) "ok" else "ok: no session was active",
                )
                if (wasActive) {
                    "Screen-control session stopped."
                } else {
                    "No screen-control session was active."
                }
            }
            VoiceIntent.StartControl -> startControl(activity, transcript, onMessage)
            VoiceIntent.Screenshot -> screenshot(activity, transcript, onMessage)
            is VoiceIntent.OpenApp -> openApp(activity, intent, transcript)
            is VoiceIntent.TypeText,
            is VoiceIntent.ClipboardSet,
            -> "Internal error: dictation needs its confirmation flow."
        }
        return message
    }

    // --- Dictation -------------------------------------------------------

    /**
     * Type [text] into the previously focused field: MuseME steps
     * back (moveTaskToBack) so the target app regains focus, then
     * the accessibility service inserts at the cursor. Password
     * fields are refused by MuseAccessibilityService.typeText.
     * Result is toasted + audited; nothing is typed without the
     * confirmation card having shown the exact text first.
     */
    fun typeText(activity: Activity, text: String, transcript: String) {
        val ctx = activity.applicationContext
        val a11y = MuseAccessibilityService.instance
        if (a11y == null) {
            audit(ctx, "type_text", transcript, "denied: accessibility not enabled")
            toast(
                ctx,
                "Accessibility isn't enabled, so I can't type. " +
                    "Use \"Copy instead\" on the confirmation card.",
            )
            return
        }
        activity.moveTaskToBack(true)
        mainHandler.postDelayed({
            val error = try {
                a11y.typeText(text)
            } catch (e: Exception) {
                "typing failed: ${e.message}"
            }
            if (error == null) {
                audit(ctx, "type_text", transcript, "ok len=${text.length}")
                toast(ctx, "Typed ${text.length} characters.")
            } else {
                audit(ctx, "type_text", transcript, "error: $error")
                toast(ctx, "Couldn't type: $error")
            }
        }, 700)
    }

    fun copyToClipboard(
        activity: Activity,
        text: String,
        transcript: String,
        auditIntentName: String,
    ): String {
        val ctx = activity.applicationContext
        val clipboard = ctx.getSystemService(ClipboardManager::class.java)
        if (clipboard == null) {
            audit(ctx, auditIntentName, transcript, "error: clipboard unavailable")
            return "Clipboard is unavailable on this phone."
        }
        // Android 10+ only lets the focused app set the clipboard;
        // the confirmation card runs in MainActivity, which is focused.
        clipboard.setPrimaryClip(ClipData.newPlainText("MuseME voice", text))
        audit(ctx, auditIntentName, transcript, "ok len=${text.length}")
        return "Copied ${text.length} characters to the clipboard."
    }

    // --- Open allowlisted app ---------------------------------------------

    private fun openApp(
        activity: Activity,
        intent: VoiceIntent.OpenApp,
        transcript: String,
    ): String {
        val ctx = activity.applicationContext
        val launch = resolveAppIntent(ctx, intent.app)
        if (launch == null) {
            audit(
                ctx, intent.auditName, transcript,
                "denied: app not found on this phone",
            )
            return "I couldn't find ${intent.app.displayName} on this phone."
        }
        return try {
            activity.startActivity(
                Intent(launch).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK),
            )
            audit(ctx, intent.auditName, transcript, "ok")
            "Opening ${intent.app.displayName}…"
        } catch (e: Exception) {
            audit(ctx, intent.auditName, transcript, "error: ${e.message}")
            "Couldn't open ${intent.app.displayName}: ${e.message}"
        }
    }

    /**
     * Allowlist resolution only — voice can never launch an
     * arbitrary package. Standard intents first, known packages
     * for apps with no standard intent (Notes, OEM Files/Clock).
     */
    private fun resolveAppIntent(ctx: Context, app: VoiceApp): Intent? {
        val pm = ctx.packageManager
        fun resolvable(intent: Intent): Intent? =
            if (pm.resolveActivity(intent, PackageManager.MATCH_DEFAULT_ONLY) != null) {
                intent
            } else {
                null
            }
        fun launchPackage(vararg packages: String): Intent? {
            for (pkg in packages) {
                pm.getLaunchIntentForPackage(pkg)?.let { return it }
            }
            return null
        }
        return when (app) {
            VoiceApp.SETTINGS -> resolvable(Intent(Settings.ACTION_SETTINGS))
            VoiceApp.BROWSER -> resolvable(
                Intent.makeMainSelectorActivity(
                    Intent.ACTION_MAIN, Intent.CATEGORY_APP_BROWSER,
                ),
            ) ?: resolvable(
                Intent(Intent.ACTION_VIEW, Uri.parse("https://example.org")),
            )
            VoiceApp.CHROME -> launchPackage("com.android.chrome")
            VoiceApp.FILES -> resolvable(
                Intent.makeMainSelectorActivity(
                    Intent.ACTION_MAIN, Intent.CATEGORY_APP_FILES,
                ),
            ) ?: launchPackage(
                "com.google.android.documentsui",
                "com.android.documentsui",
                "com.coloros.filemanager",
                "com.mi.android.globalFileexplorer",
                "com.sec.android.app.myfiles",
            ) ?: resolvable(
                Intent(Intent.ACTION_OPEN_DOCUMENT)
                    .setType("*/*")
                    .addCategory(Intent.CATEGORY_OPENABLE),
            )
            VoiceApp.CAMERA -> resolvable(
                Intent(MediaStore.ACTION_IMAGE_CAPTURE),
            ) ?: launchPackage(
                "com.android.camera",
                "com.google.android.GoogleCamera",
                "com.coloros.camera",
                "com.sec.android.app.camera",
            )
            VoiceApp.CLOCK -> resolvable(
                Intent(AlarmClock.ACTION_SHOW_ALARMS),
            ) ?: launchPackage(
                "com.google.android.deskclock",
                "com.android.deskclock",
                "com.coloros.alarmclock",
                "com.sec.android.app.clockpackage",
            )
            VoiceApp.CALCULATOR -> resolvable(
                Intent.makeMainSelectorActivity(
                    Intent.ACTION_MAIN, Intent.CATEGORY_APP_CALCULATOR,
                ),
            ) ?: launchPackage(
                "com.google.android.calculator",
                "com.android.calculator2",
                "com.coloros.calculator",
                "com.sec.android.app.popupcalculator",
            )
            VoiceApp.NOTES -> launchPackage(
                "com.google.android.keep",
                "com.samsung.android.app.notes",
                "com.coloros.note",
                "com.miui.notes",
                "com.oneplus.note",
            )
        }
    }

    // --- Screenshot (active consented session only) ------------------------

    private fun screenshot(
        activity: Activity,
        transcript: String,
        onMessage: (String) -> Unit,
    ): String {
        val ctx = activity.applicationContext
        if (!ControlManager.isActive()) {
            audit(
                ctx, "screenshot", transcript,
                "denied: no active control session",
            )
            return "No screen-control session is active, so I can't take " +
                "a screenshot. Screenshots need a consented session first " +
                "(say \"start screen control\" or start one from your Muse)."
        }
        if (ControlManager.isLocked(ctx) || ControlManager.isSuspended()) {
            audit(
                ctx, "screenshot", transcript,
                "denied: ${ControlManager.statusWire()}",
            )
            return "Screen control is suspended " +
                "(${ControlManager.statusWire()}); unlock and approve " +
                "screen capture to resume first."
        }
        Thread {
            val errorOut = arrayOfNulls<String>(1)
            val shot = ControlManager.screenshot(ctx, 0, 0, errorOut)
            val message = if (shot == null) {
                val error = errorOut[0] ?: "screenshot failed"
                audit(ctx, "screenshot", transcript, "error: $error")
                "Screenshot failed: $error"
            } else {
                val saved = saveScreenshot(ctx, shot.jpeg)
                if (saved) {
                    // Dimensions only — image content is never audited.
                    audit(
                        ctx, "screenshot", transcript,
                        "ok ${shot.width}x${shot.height} saved to Pictures/MuseME",
                    )
                    "Screenshot saved to Pictures/MuseME " +
                        "(${shot.width}x${shot.height})."
                } else {
                    audit(ctx, "screenshot", transcript, "error: could not save image")
                    "Screenshot captured but could not be saved."
                }
            }
            mainHandler.post { onMessage(message) }
        }.start()
        return "Taking screenshot…"
    }

    /** MediaStore insert (scoped storage, no permission needed). */
    private fun saveScreenshot(ctx: Context, jpeg: ByteArray): Boolean {
        val name = "museme-voice-${System.currentTimeMillis()}.jpg"
        val values = ContentValues().apply {
            put(MediaStore.Images.Media.DISPLAY_NAME, name)
            put(MediaStore.Images.Media.MIME_TYPE, "image/jpeg")
            put(
                MediaStore.Images.Media.RELATIVE_PATH,
                Environment.DIRECTORY_PICTURES + "/MuseME",
            )
            put(MediaStore.Images.Media.IS_PENDING, 1)
        }
        val resolver = ctx.contentResolver
        val uri = try {
            resolver.insert(MediaStore.Images.Media.EXTERNAL_CONTENT_URI, values)
        } catch (e: Exception) {
            null
        } ?: return false
        return try {
            resolver.openOutputStream(uri)?.use { it.write(jpeg) }
                ?: return false
            values.clear()
            values.put(MediaStore.Images.Media.IS_PENDING, 0)
            resolver.update(uri, values, null, null)
            true
        } catch (e: Exception) {
            try {
                resolver.delete(uri, null, null)
            } catch (ignored: Exception) {
                // Best effort cleanup of the pending row.
            }
            false
        }
    }

    // --- Start screen control (existing consent path) ----------------------

    /**
     * Mirrors AgentServer.handleControlStart: capability locks ->
     * consent card (physical tap, 800 ms guard, FIFO) -> Android
     * MediaProjection dialog -> re-check locks -> session. The voice
     * confirmation card happens before this and approves nothing by
     * itself.
     */
    private fun startControl(
        activity: Activity,
        transcript: String,
        onMessage: (String) -> Unit,
    ): String {
        val ctx = activity.applicationContext
        val minutes = ControlLogic.DEFAULT_MINUTES
        fun deny(reason: String, message: String): String {
            audit(ctx, "start_control", transcript, "denied: $reason")
            return message
        }
        val caps = ControlManager.capabilities(ctx)
        if (!caps.control) {
            return deny(
                caps.reasons.joinToString("; "),
                "Screen control isn't ready: ${caps.reasons.joinToString("; ")}. " +
                    "Check the Screen control card in MuseME.",
            )
        }
        if (ControlManager.isActive()) {
            return deny(
                "session already active",
                "A screen-control session is already " +
                    "${ControlManager.statusWire()}; resume or stop it first.",
            )
        }
        if (ControlManager.isLocked(ctx)) {
            return deny("screen locked", "The screen is locked; unlock it first.")
        }
        if (Prefs.isPaused(ctx)) {
            return deny("agent paused", "The agent is paused; resume it first.")
        }
        Thread {
            val gate = ProjectionGate.begin()
            val outcome = ConsentManager.request(
                ctx,
                "Control this phone's screen?",
                "You asked by voice to start screen control for " +
                    "$minutes minutes.\n\n" +
                    "A red frame and Stop button stay on screen the whole " +
                    "time. Touching the screen pauses Muse's input. " +
                    "Next, Android will ask you to allow screen capture " +
                    "for this session. Voice alone never approves this.",
                approvedAction = { ProjectionConsentActivity.launch(ctx) },
                // Screen-control start is never remembered, and
                // voice can never create or use a remembered
                // approval to skip this card.
                target = RuleTarget.neverRemember(
                    ApprovalCategories.CONTROL_START, "Start screen control",
                ),
            )
            val message: String
            if (!outcome.approved || outcome.actionError != null) {
                ProjectionGate.cancel(gate)
                val reason = when {
                    outcome.actionError != null -> "error: ${outcome.actionError}"
                    outcome.timedOut -> "consent timed out (denied)"
                    else -> "denied on the phone"
                }
                audit(ctx, "start_control", transcript, reason)
                message = "Screen control not started: $reason."
            } else {
                val decided = gate.latch.await(120, TimeUnit.SECONDS)
                val projection = gate.projection
                message = when {
                    !decided || projection == null -> {
                        ProjectionGate.cancel(gate)
                        try {
                            projection?.stop()
                        } catch (ignored: Exception) {
                        }
                        val error = gate.error
                            ?: "screen-capture consent timed out on the phone"
                        audit(ctx, "start_control", transcript, "denied: $error")
                        "Screen control not started: $error."
                    }
                    !ControlManager.capabilities(ctx).control ||
                        ControlManager.isLocked(ctx) || Prefs.isPaused(ctx) -> {
                        try {
                            projection.stop()
                        } catch (ignored: Exception) {
                        }
                        AgentService.instance?.setMediaProjectionFgs(false)
                        audit(
                            ctx, "start_control", transcript,
                            "denied: grants changed during consent",
                        )
                        "Screen control not started: grants changed during consent."
                    }
                    else -> {
                        val startError = ControlManager.start(ctx, minutes, projection)
                        if (startError != null) {
                            audit(
                                ctx, "start_control", transcript,
                                "error: $startError",
                            )
                            "Screen control failed: $startError"
                        } else {
                            audit(
                                ctx, "start_control", transcript,
                                "ok minutes=$minutes",
                            )
                            "Screen-control session started for $minutes minutes. " +
                                "Stop it from the red pill, the app, or by voice."
                        }
                    }
                }
            }
            mainHandler.post { onMessage(message) }
        }.start()
        return "Asking for consent on screen — voice never approves it for you."
    }

    private fun toast(ctx: Context, message: String) {
        mainHandler.post {
            Toast.makeText(ctx, message, Toast.LENGTH_LONG).show()
        }
    }
}
