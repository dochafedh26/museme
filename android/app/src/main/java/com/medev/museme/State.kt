package com.medev.museme

import android.app.Activity
import android.app.Application
import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.os.Build
import android.os.Bundle
import android.content.SharedPreferences
import org.json.JSONObject
import java.io.File
import java.util.Base64
import java.util.UUID
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.locks.ReentrantLock

/**
 * Persisted agent state in app-private SharedPreferences:
 * the paired client public key, the pause switch and the SAF tree grant.
 * The pairing token is NEVER persisted (memory only, see AgentRuntime).
 */
object Prefs {
    private const val NAME = "museme"
    private const val KEY_CLIENT_PUB = "client_public_key_b64"
    private const val KEY_PAUSED = "paused"
    private const val KEY_SAF_URI = "saf_tree_uri"
    private const val KEY_SAF_NAME = "saf_tree_name"
    private const val KEY_CONTROL_ENABLED = "control_master_enabled"

    private fun prefs(ctx: Context): SharedPreferences =
        ctx.applicationContext.getSharedPreferences(NAME, Context.MODE_PRIVATE)

    fun clientPublicKey(ctx: Context): ByteArray? {
        val encoded = prefs(ctx).getString(KEY_CLIENT_PUB, null) ?: return null
        val raw = try {
            Base64.getDecoder().decode(encoded)
        } catch (e: IllegalArgumentException) {
            return null
        }
        return if (raw.size == 32) raw else null
    }

    fun setClientPublicKey(ctx: Context, key: ByteArray?) {
        val editor = prefs(ctx).edit()
        if (key == null) {
            editor.remove(KEY_CLIENT_PUB)
        } else {
            editor.putString(KEY_CLIENT_PUB, Base64.getEncoder().encodeToString(key))
        }
        editor.apply()
    }

    fun isPaired(ctx: Context): Boolean = clientPublicKey(ctx) != null

    fun clientKeyFingerprint(ctx: Context): String? =
        clientPublicKey(ctx)?.let { Proto.keyFingerprint(it) }

    fun isPaused(ctx: Context): Boolean = prefs(ctx).getBoolean(KEY_PAUSED, false)

    fun setPaused(ctx: Context, paused: Boolean) {
        prefs(ctx).edit().putBoolean(KEY_PAUSED, paused).apply()
    }

    /**
     * Screen-control master toggle (Tier 2). Default OFF; persisted.
     * One of three locks (with accessibility + overlay) and every
     * session still needs the consent card + MediaProjection dialog.
     */
    fun isControlEnabled(ctx: Context): Boolean =
        prefs(ctx).getBoolean(KEY_CONTROL_ENABLED, false)

    fun setControlEnabled(ctx: Context, enabled: Boolean) {
        prefs(ctx).edit().putBoolean(KEY_CONTROL_ENABLED, enabled).apply()
    }

    /**
     * v0.5.0 migration: voice was removed entirely. Delete ONLY
     * the legacy voice model/settings from app-private storage:
     * the two voice preference keys, the `<filesDir>/voice/`
     * model directory (model + .part + .verified stamp), and the
     * voice notification channels with any of their still-posted
     * notifications. Pairing, pause, SAF root, control toggle,
     * approval rules and the audit log are untouched. Idempotent
     * and cheap once done; safe to call from every entry point.
     * Symlinks are never followed: a symlinked `voice` entry is
     * unlinked itself, its target is left alone.
     */
    fun removeLegacyVoiceData(ctx: Context) {
        val appCtx = ctx.applicationContext
        var removed = false
        val store = prefs(appCtx)
        val legacyKeys = listOf("voice_language", "voice_tts_reply")
        if (legacyKeys.any { store.contains(it) }) {
            val editor = store.edit()
            legacyKeys.forEach { editor.remove(it) }
            editor.apply()
            removed = true
        }
        val filesDir = appCtx.filesDir
        val voiceDir = File(filesDir, "voice")
        if (voiceDir.exists() || java.nio.file.Files.isSymbolicLink(voiceDir.toPath())) {
            // Only ever delete the exact app-private voice dir.
            val canonicalParent = voiceDir.canonicalFile.parentFile
            if (java.nio.file.Files.isSymbolicLink(voiceDir.toPath()) ||
                canonicalParent == filesDir.canonicalFile
            ) {
                removed = deleteTreeNoFollow(voiceDir) || removed
            }
        }
        val nm = appCtx.getSystemService(NotificationManager::class.java)
        if (nm != null) {
            val legacyChannels = setOf("voice", "voice_heard", "voice_replies")
            try {
                for (active in nm.activeNotifications) {
                    if (active.notification.channelId in legacyChannels) {
                        nm.cancel(active.id)
                        removed = true
                    }
                }
            } catch (ignored: Exception) {
                // Channel deletion below still applies.
            }
            for (channel in legacyChannels) {
                if (nm.getNotificationChannel(channel) != null) {
                    nm.deleteNotificationChannel(channel)
                    removed = true
                }
            }
        }
        if (removed) {
            AuditLog.get(appCtx).log(
                "migration", "v0.5.0 voice removal",
                "legacy voice model/settings deleted",
            )
        }
    }

    /** Recursive delete that unlinks symlinks instead of following. */
    private fun deleteTreeNoFollow(file: File): Boolean {
        var ok = true
        if (!java.nio.file.Files.isSymbolicLink(file.toPath()) &&
            file.isDirectory
        ) {
            file.listFiles()?.forEach { child ->
                if (!deleteTreeNoFollow(child)) ok = false
            }
        }
        if (!file.delete()) ok = false
        return ok
    }

    fun safTreeUri(ctx: Context): String? = prefs(ctx).getString(KEY_SAF_URI, null)

    fun safTreeName(ctx: Context): String? = prefs(ctx).getString(KEY_SAF_NAME, null)

    fun setSafTree(ctx: Context, uri: String?, name: String?) {
        val editor = prefs(ctx).edit()
        if (uri == null) {
            editor.remove(KEY_SAF_URI).remove(KEY_SAF_NAME)
        } else {
            editor.putString(KEY_SAF_URI, uri).putString(KEY_SAF_NAME, name ?: "")
        }
        editor.apply()
    }
}

/** Volatile runtime state shared by the service, server and UI. */
object AgentRuntime {
    @Volatile var running: Boolean = false
    @Volatile var boundAddress: String? = null // "100.x.y.z:8765"
    @Volatile var fingerprint: String? = null // TLS cert SHA-256 hex
    @Volatile var lastError: String? = null
    @Volatile var startedAtMs: Long = 0L

    /** The open pairing window, if any. Guarded by [pairLock]. */
    val pairLock = Any()
    @Volatile var pairWindow: PairingWindow? = null

    fun closePairWindow() {
        synchronized(pairLock) {
            pairWindow?.close()
            pairWindow = null
        }
    }

    /**
     * Started-activity count, for consent surface selection: when
     * our own UI is foreground the activity card is reliable; when
     * backgrounded the overlay card (if granted) is primary.
     */
    private val foregroundActivities = AtomicInteger(0)
    @Volatile private var foregroundTrackingInstalled = false

    fun isUiForeground(): Boolean = foregroundActivities.get() > 0

    /** Idempotent; call from MainActivity and AgentService. */
    fun ensureForegroundTracking(ctx: Context) {
        if (foregroundTrackingInstalled) return
        synchronized(this) {
            if (foregroundTrackingInstalled) return
            val app = ctx.applicationContext as? Application ?: return
            app.registerActivityLifecycleCallbacks(
                object : Application.ActivityLifecycleCallbacks {
                    override fun onActivityStarted(activity: Activity) {
                        foregroundActivities.incrementAndGet()
                    }
                    override fun onActivityStopped(activity: Activity) {
                        foregroundActivities.updateAndGet {
                            if (it > 0) it - 1 else 0
                        }
                    }
                    override fun onActivityCreated(a: Activity, b: Bundle?) {}
                    override fun onActivityResumed(activity: Activity) {}
                    override fun onActivityPaused(activity: Activity) {}
                    override fun onActivitySaveInstanceState(a: Activity, b: Bundle) {}
                    override fun onActivityDestroyed(activity: Activity) {}
                },
            )
            foregroundTrackingInstalled = true
        }
    }
}

/**
 * Append-only, hash-chained audit log (JSON lines) in app-private
 * storage. Same entry format and hash as the Go agent:
 * hash = sha256(prev \n ts \n event \n detail \n result).
 * Callers must never pass secrets (tokens, clipboard/file content);
 * detail is additionally truncated to 1000 chars like the Go agent.
 */
class AuditLog private constructor(private val file: File) {
    private var prev: String = AuditHash.GENESIS

    init {
        try {
            if (file.exists() && file.length() > 0) {
                val last = file.readLines().lastOrNull { it.isNotBlank() }
                if (last != null) {
                    val hash = JSONObject(last).optString("hash", "")
                    if (hash.isNotEmpty()) prev = hash
                }
            }
        } catch (e: Exception) {
            // A damaged tail must not prevent the agent from starting;
            // verify() will report the break.
        }
    }

    @Synchronized
    fun log(event: String, detail: String, result: String) {
        val safeDetail = if (detail.length > 1000) {
            detail.substring(0, 1000) + "...[truncated]"
        } else {
            detail
        }
        val ts = Proto.rfc3339(System.currentTimeMillis())
        val hash = AuditHash.entryHash(prev, ts, event, safeDetail, result)
        val entry = JSONObject()
            .put("ts", ts)
            .put("event", event)
            .put("detail", safeDetail)
            .put("result", result)
            .put("prev", prev)
            .put("hash", hash)
        try {
            file.appendText(entry.toString() + "\n", Charsets.UTF_8)
            prev = hash
        } catch (e: Exception) {
            // Audit write failure is not fatal to the request path,
            // matching the Go agent (which logs to stderr).
        }
    }

    /** Last [max] raw lines, oldest first. */
    fun tail(max: Int): List<String> = try {
        if (!file.exists()) emptyList()
        else file.readLines().filter { it.isNotBlank() }.takeLast(max)
    } catch (e: Exception) {
        emptyList()
    }

    /** Returns (entryCount, errorOrNull). */
    fun verify(): Pair<Int, String?> {
        if (!file.exists()) return 0 to null
        var expectedPrev = AuditHash.GENESIS
        var count = 0
        try {
            for (line in file.readLines()) {
                if (line.isBlank()) continue
                val e = JSONObject(line)
                if (e.optString("prev") != expectedPrev) {
                    return count to "line ${count + 1}: prev hash mismatch"
                }
                val recomputed = AuditHash.entryHash(
                    e.optString("prev"), e.optString("ts"), e.optString("event"),
                    e.optString("detail"), e.optString("result"),
                )
                if (recomputed != e.optString("hash")) {
                    return count to "line ${count + 1}: hash mismatch"
                }
                expectedPrev = e.optString("hash")
                count++
            }
        } catch (e: Exception) {
            return count to "line ${count + 1}: ${e.message}"
        }
        return count to null
    }

    companion object {
        @Volatile private var instance: AuditLog? = null

        fun get(ctx: Context): AuditLog = instance ?: synchronized(this) {
            instance ?: AuditLog(File(ctx.applicationContext.filesDir, "audit.log"))
                .also { instance = it }
        }
    }
}

/**
 * On-device consent: a network request blocks here while the user
 * decides. Requests are serialized FIFO — one card at a time,
 * never stacked; a queued request's 120 s clock starts when it
 * reaches the front.
 *
 * Surfacing (v0.1.3): the notification is always posted (shade
 * Approve/Deny, plus full-screen intent for lock screen when the
 * Android 14+ per-app grant allows). The primary card is the
 * activity when our UI is foreground, the overlay card
 * (SYSTEM_ALERT_WINDOW) when backgrounded and granted — on
 * ColorOS an unlocked background request otherwise lands silently
 * in the shade with no heads-up/full-screen — and otherwise a
 * best-effort direct activity start (background-launch rules
 * usually block it; that was the v0.1.1 background timeout).
 * Whichever surface decides, decide() cancels the notification
 * and removes the overlay: exactly one decision. Network requests
 * can never approve themselves: only a physical tap completes a
 * request. Timeout (120 s) is a denial.
 */
object ConsentManager {
    const val CHANNEL_CONSENT = "consent"
    const val TIMEOUT_MS = 120_000L

    class Pending(
        val id: String,
        val title: String,
        val detail: String,
        val createdMs: Long,
        val deadlineMs: Long,
        /** Run by ConsentActivity on Approve, while it is still the
         *  foreground window (needed for background-launch exemption). */
        val approvedAction: (() -> Unit)?,
        /** Exact thing being decided (v0.4.0 flexible approval).
         *  Null / never-remember categories get Approve-once only. */
        val target: RuleTarget? = null,
    ) {
        val latch = CountDownLatch(1)
        @Volatile var approved: Boolean = false
        @Volatile var decided: Boolean = false
        @Volatile var actionError: String? = null
        @Volatile var choice: ConsentChoice = ConsentChoice.DENY_ONCE
        @Volatile var surface: String = RuleEngine.SURFACE_ACTIVITY
        /** Approved action runs exactly once, whichever surface. */
        val actionClaimed = java.util.concurrent.atomic.AtomicBoolean(false)

        val rememberable: Boolean get() = target?.rememberable == true

        fun runApprovedActionOnce() {
            val action = approvedAction ?: return
            if (!actionClaimed.compareAndSet(false, true)) return
            try {
                action()
            } catch (e: Exception) {
                actionError = e.message ?: e.javaClass.simpleName
            }
        }
    }

    private val pending = ConcurrentHashMap<String, Pending>()

    /** Fair FIFO: one consent card at a time, in arrival order. */
    private val requestLock = ReentrantLock(true)

    fun get(id: String): Pending? = pending[id]

    /**
     * Called by ConsentActivity, the overlay card and the shade
     * receiver. First decision wins; every other surface is torn
     * down. Returns false if already decided.
     */
    fun decide(ctx: Context, id: String, approved: Boolean): Boolean =
        decideChoice(
            ctx, id,
            if (approved) ConsentChoice.APPROVE_ONCE
            else ConsentChoice.DENY_ONCE,
            RuleEngine.SURFACE_ACTIVITY,
        )

    /**
     * Record one card decision (v0.4.0). First decision wins.
     * Remembered choices create their rule here, from the card
     * surface that was tapped; notification surfaces cannot
     * create rules (the engine refuses them) and the shade only
     * ever passes once-only choices. Deny+pause pauses the agent
     * and stops any control session immediately.
     */
    fun decideChoice(
        ctx: Context,
        id: String,
        choice: ConsentChoice,
        surface: String,
    ): Boolean {
        val p = pending[id] ?: return false
        synchronized(p) {
            if (p.decided) return false
            p.decided = true
            p.approved = choice.approved
            p.choice = choice
            p.surface = surface
        }
        val appCtx = ctx.applicationContext
        val target = p.target
        if (target != null && choice.createsRule) {
            ApprovalRuleStore.createFromChoice(appCtx, target, choice, surface)
        }
        if (target != null && choice == ConsentChoice.SNOOZE) {
            ApprovalRuleStore.snooze(appCtx, target, surface)
        }
        if (choice == ConsentChoice.DENY_PAUSE) {
            Prefs.setPaused(appCtx, true)
            ControlManager.stop(appCtx, "agent paused from consent card (deny+pause)")
            AuditLog.get(appCtx).log(
                "control", "paused=true",
                "set from consent card deny+pause title=${p.title}",
            )
        }
        cancelNotification(ctx, id)
        ConsentOverlay.dismiss(id)
        p.latch.countDown()
        return true
    }

    /** Service stopping: deny anything pending, remove surfaces. */
    fun cancelAll(ctx: Context) {
        for (id in pending.keys.toList()) {
            decide(ctx, id, approved = false)
        }
        ConsentOverlay.dismiss(null)
    }

    /**
     * Notification-shade Approve/Deny. Approve honours the same
     * 800 ms anti-reflex guard, measured from request creation.
     * Only used when there is no foreground approvedAction (pairing);
     * launch/clipboard Approve opens ConsentActivity instead so the
     * action runs with a foreground window.
     */
    fun decideFromNotification(ctx: Context, id: String, approved: Boolean): Boolean {
        val p = pending[id] ?: return false
        if (approved && !ConsentGuard.approveAllowed(p.createdMs, System.currentTimeMillis())) {
            return false
        }
        // Shade actions are once-only, always: no rule can be
        // created from the notification, whatever was tapped.
        return decideChoice(
            ctx, id,
            if (approved) ConsentChoice.APPROVE_ONCE
            else ConsentChoice.DENY_ONCE,
            RuleEngine.SURFACE_NOTIFICATION,
        )
    }

    /** Android 14+ gates FSI per-app; older versions allow it. */
    fun canUseFullScreenIntent(ctx: Context): Boolean {
        if (Build.VERSION.SDK_INT < 34) return true
        val nm = ctx.getSystemService(NotificationManager::class.java) ?: return false
        return nm.canUseFullScreenIntent()
    }

    fun notificationsEnabled(ctx: Context): Boolean {
        val nm = ctx.getSystemService(NotificationManager::class.java) ?: return false
        return nm.areNotificationsEnabled()
    }

    data class Outcome(
        val approved: Boolean,
        val timedOut: Boolean,
        val actionError: String?,
        /** approved_once|approved_by_rule|denied_once|denied_always|snoozed */
        val resultType: String = ConsentResult.DENIED_ONCE,
        val choice: ConsentChoice = ConsentChoice.DENY_ONCE,
        val ruleId: String? = null,
        val snoozedUntilMs: Long = 0L,
    )

    /**
     * Block the calling (server) thread until the user decides.
     * [approvedAction] runs inside ConsentActivity on Approve
     * (overlay/shade Approve hand off to it; see ConsentOverlay).
     * Queued FIFO behind any consent already on screen.
     */
    fun request(
        ctx: Context,
        title: String,
        detail: String,
        approvedAction: (() -> Unit)? = null,
        target: RuleTarget? = null,
    ): Outcome {
        val appCtx = ctx.applicationContext
        requestLock.lock()
        try {
            // Flexible approval (v0.4.0): an exact-match remembered
            // rule decides without a card. Never-remember targets
            // always fall through to the card. Only the signed
            // network surface may use a remembered approval.
            if (target != null && target.rememberable) {
                when (val check = ApprovalRuleStore.check(
                    appCtx, target, RuleEngine.SURFACE_NETWORK,
                )) {
                    is RuleCheck.Deny -> return Outcome(
                        approved = false, timedOut = false, actionError = null,
                        resultType = ConsentResult.DENIED_ALWAYS,
                        choice = ConsentChoice.DENY_ALWAYS,
                        ruleId = check.rule.id,
                    )
                    is RuleCheck.Snoozed -> return Outcome(
                        approved = false, timedOut = false, actionError = null,
                        resultType = ConsentResult.SNOOZED,
                        choice = ConsentChoice.SNOOZE,
                        snoozedUntilMs = check.untilMs,
                    )
                    is RuleCheck.Allow -> return runRuleApproved(
                        appCtx, title, detail, approvedAction, target, check.rule,
                    )
                    RuleCheck.Ask -> Unit // fall through to the card
                }
            }
            val id = UUID.randomUUID().toString()
            val now = System.currentTimeMillis()
            val p = Pending(
                id, title, detail, now, now + TIMEOUT_MS, approvedAction, target,
            )
            pending[id] = p
            try {
                val overlayGranted = ConsentOverlay.canDraw(appCtx)
                val uiForeground = AgentRuntime.isUiForeground()
                val primary = ConsentSurfacePolicy.primary(overlayGranted, uiForeground)
                AuditLog.get(appCtx).log(
                    "consent_surface", "title=$title",
                    "overlay=$overlayGranted " +
                        "notifications=${notificationsEnabled(appCtx)} " +
                        "full_screen_intent=${canUseFullScreenIntent(appCtx)} " +
                        "ui_foreground=$uiForeground primary=$primary",
                )
                // Always posted: shade Approve/Deny + lock-screen FSI.
                showNotification(appCtx, p)
                var overlayShown = false
                if (primary == ConsentSurfacePolicy.Primary.OVERLAY) {
                    overlayShown = ConsentOverlay.show(appCtx, p)
                    if (!overlayShown) {
                        AuditLog.get(appCtx).log(
                            "consent_surface", "title=$title",
                            "overlay_show_failed=true fallback=notification",
                        )
                    }
                }
                if (!overlayShown) {
                    // Foreground UI, no overlay grant, or overlay add
                    // failed: best-effort direct start. Background-
                    // activity-launch rules may block it when another
                    // app is foreground; the notification (shade /
                    // FSI) remains as the reliable path.
                    try {
                        val intent = Intent(appCtx, ConsentActivity::class.java)
                            .putExtra(ConsentActivity.EXTRA_ID, id)
                            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                        appCtx.startActivity(intent)
                    } catch (e: Exception) {
                        // Notification remains as the reliable path.
                    }
                }
                val decidedInTime = p.latch.await(TIMEOUT_MS, TimeUnit.MILLISECONDS)
                if (!decidedInTime) {
                    synchronized(p) { p.decided = true; p.approved = false }
                    cancelNotification(appCtx, id)
                    ConsentOverlay.dismiss(id)
                    return Outcome(
                        approved = false, timedOut = true, actionError = null,
                        resultType = ConsentResult.DENIED_ONCE,
                    )
                }
                return Outcome(
                    p.approved, timedOut = false, actionError = p.actionError,
                    resultType = ConsentResult.forChoice(p.choice),
                    choice = p.choice,
                )
            } finally {
                pending.remove(id)
            }
        } finally {
            requestLock.unlock()
        }
    }

    /**
     * A remembered allow rule approved this exact thing: no card,
     * no notification. The action still needs a foreground window
     * (clipboard focused-app rule, background-launch rules), so it
     * runs inside a brief ConsentActivity trampoline — the same
     * proven path as shade/overlay Approve, minus the decision.
     * If the activity never runs (background-launch refused), the
     * action is attempted directly as a best effort and any error
     * is reported, never silently swallowed.
     */
    private fun runRuleApproved(
        appCtx: Context,
        title: String,
        detail: String,
        approvedAction: (() -> Unit)?,
        target: RuleTarget,
        rule: ApprovalRule,
    ): Outcome {
        if (approvedAction == null) {
            return Outcome(
                approved = true, timedOut = false, actionError = null,
                resultType = ConsentResult.APPROVED_BY_RULE, ruleId = rule.id,
            )
        }
        val id = UUID.randomUUID().toString()
        val now = System.currentTimeMillis()
        val p = Pending(id, title, detail, now, now + TIMEOUT_MS, approvedAction, target)
        pending[id] = p
        try {
            var started = false
            try {
                appCtx.startActivity(
                    Intent(appCtx, ConsentActivity::class.java)
                        .putExtra(ConsentActivity.EXTRA_ID, id)
                        .putExtra(ConsentActivity.EXTRA_AUTO_APPROVE, true)
                        .putExtra(ConsentActivity.EXTRA_RULE_AUTO, true)
                        .addFlags(
                            Intent.FLAG_ACTIVITY_NEW_TASK or
                                Intent.FLAG_ACTIVITY_CLEAR_TOP,
                        ),
                )
                started = true
            } catch (e: Exception) {
                started = false
            }
            val decidedInTime = started &&
                p.latch.await(10, TimeUnit.SECONDS)
            if (!decidedInTime) {
                // Activity did not run the action in time: claim it
                // here (exactly-once) as a best effort.
                p.runApprovedActionOnce()
                synchronized(p) {
                    p.decided = true
                    p.approved = true
                    p.choice = ConsentChoice.APPROVE_ONCE
                }
                AuditLog.get(appCtx).log(
                    "consent_surface", "title=$title",
                    "rule_auto_activity_timeout=true fallback=direct_action",
                )
            }
            return Outcome(
                approved = true, timedOut = false,
                actionError = p.actionError,
                resultType = ConsentResult.APPROVED_BY_RULE,
                ruleId = rule.id,
            )
        } finally {
            pending.remove(id)
        }
    }

    private fun notificationId(id: String): Int = 10_000 + (id.hashCode() and 0x3FFF)

    private fun showNotification(ctx: Context, p: Pending) {
        val nm = ctx.getSystemService(NotificationManager::class.java) ?: return
        if (nm.getNotificationChannel(CHANNEL_CONSENT) == null) {
            nm.createNotificationChannel(
                NotificationChannel(
                    CHANNEL_CONSENT, "Consent requests",
                    NotificationManager.IMPORTANCE_HIGH,
                ).apply {
                    description = "MuseME asks before sensitive actions"
                    lockscreenVisibility = Notification.VISIBILITY_PUBLIC
                },
            )
        }
        val openIntent = Intent(ctx, ConsentActivity::class.java)
            .putExtra(ConsentActivity.EXTRA_ID, p.id)
            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TOP)
        val openPi = PendingIntent.getActivity(
            ctx, p.id.hashCode(), openIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        // Deny always completes from the shade. Approve completes
        // from the shade only when no foreground action is needed
        // (pairing); launch/clipboard Approve opens ConsentActivity
        // (direct activity PendingIntent from a notification action
        // is background-launch exempt) and auto-decides there after
        // the guard, so the action runs with a foreground window.
        val denyPi = PendingIntent.getBroadcast(
            ctx, p.id.hashCode() xor 0x0DE17,
            Intent(ctx, ConsentActionReceiver::class.java)
                .setAction(ConsentActionReceiver.ACTION_DENY)
                .putExtra(ConsentActivity.EXTRA_ID, p.id),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        val approvePi = if (p.approvedAction == null) {
            PendingIntent.getBroadcast(
                ctx, p.id.hashCode() xor 0x0A991,
                Intent(ctx, ConsentActionReceiver::class.java)
                    .setAction(ConsentActionReceiver.ACTION_APPROVE)
                    .putExtra(ConsentActivity.EXTRA_ID, p.id),
                PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
            )
        } else {
            PendingIntent.getActivity(
                ctx, p.id.hashCode() xor 0x0A991,
                Intent(openIntent)
                    .putExtra(ConsentActivity.EXTRA_AUTO_APPROVE, true)
                    .putExtra(
                        ConsentActivity.EXTRA_CHOICE,
                        ConsentChoice.APPROVE_ONCE.wire,
                    )
                    .putExtra(
                        ConsentActivity.EXTRA_SURFACE,
                        RuleEngine.SURFACE_NOTIFICATION,
                    ),
                PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
            )
        }
        val builder = Notification.Builder(ctx, CHANNEL_CONSENT)
            .setSmallIcon(R.drawable.ic_stat_museme)
            .setContentTitle(p.title)
            .setContentText(
                "Muse is waiting for your decision (auto-deny in 120s). " +
                    "Shade Approve/Deny are once-only; open the card for " +
                    "session/always choices.",
            )
            .setCategory(Notification.CATEGORY_CALL)
            .setPriority(Notification.PRIORITY_HIGH)
            .setVisibility(Notification.VISIBILITY_PUBLIC)
            .setContentIntent(openPi)
            .setAutoCancel(true)
            .setOngoing(true)
            .setWhen(p.deadlineMs)
            .setShowWhen(true)
            .setUsesChronometer(true)
            .setChronometerCountDown(true)
            .setTimeoutAfter(TIMEOUT_MS)
            .addAction(Notification.Action.Builder(null, "Deny", denyPi).build())
            .addAction(Notification.Action.Builder(null, "Approve", approvePi).build())
        if (canUseFullScreenIntent(ctx)) {
            builder.setFullScreenIntent(openPi, true)
        }
        try {
            nm.notify(notificationId(p.id), builder.build())
        } catch (e: SecurityException) {
            // POST_NOTIFICATIONS denied: direct start attempt already made.
        }
    }

    private fun cancelNotification(ctx: Context, id: String) {
        try {
            ctx.getSystemService(NotificationManager::class.java)
                ?.cancel(notificationId(id))
        } catch (e: Exception) {
            // Best effort.
        }
    }
}

/** Pure 800 ms anti-reflex approve guard, shared by card + shade. */
object ConsentGuard {
    const val APPROVE_GUARD_MS = 800L
    fun approveAllowed(createdMs: Long, nowMs: Long): Boolean =
        nowMs - createdMs >= APPROVE_GUARD_MS
}

/** Notification-shade Approve/Deny for action-less consent (pairing). */
class ConsentActionReceiver : android.content.BroadcastReceiver() {
    override fun onReceive(ctx: Context, intent: Intent) {
        val id = intent.getStringExtra(ConsentActivity.EXTRA_ID) ?: return
        when (intent.action) {
            ACTION_APPROVE -> ConsentManager.decideFromNotification(ctx, id, true)
            ACTION_DENY -> ConsentManager.decideFromNotification(ctx, id, false)
        }
    }

    companion object {
        const val ACTION_APPROVE = "com.medev.museme.CONSENT_APPROVE"
        const val ACTION_DENY = "com.medev.museme.CONSENT_DENY"
    }
}
