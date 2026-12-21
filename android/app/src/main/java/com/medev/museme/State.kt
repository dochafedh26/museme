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
    ) {
        val latch = CountDownLatch(1)
        @Volatile var approved: Boolean = false
        @Volatile var decided: Boolean = false
        @Volatile var actionError: String? = null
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
    fun decide(ctx: Context, id: String, approved: Boolean): Boolean {
        val p = pending[id] ?: return false
        synchronized(p) {
            if (p.decided) return false
            p.decided = true
            p.approved = approved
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
        return decide(ctx, id, approved)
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

    data class Outcome(val approved: Boolean, val timedOut: Boolean, val actionError: String?)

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
    ): Outcome {
        val appCtx = ctx.applicationContext
        requestLock.lock()
        try {
            val id = UUID.randomUUID().toString()
            val now = System.currentTimeMillis()
            val p = Pending(id, title, detail, now, now + TIMEOUT_MS, approvedAction)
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
                    return Outcome(approved = false, timedOut = true, actionError = null)
                }
                return Outcome(p.approved, timedOut = false, actionError = p.actionError)
            } finally {
                pending.remove(id)
            }
        } finally {
            requestLock.unlock()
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
                Intent(openIntent).putExtra(ConsentActivity.EXTRA_AUTO_APPROVE, true),
                PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
            )
        }
        val builder = Notification.Builder(ctx, CHANNEL_CONSENT)
            .setSmallIcon(R.drawable.ic_stat_museme)
            .setContentTitle(p.title)
            .setContentText("MuseME is waiting for your decision (auto-deny in 120s)")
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
