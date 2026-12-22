package com.medev.museme

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import org.json.JSONObject
import java.util.UUID

/**
 * Free-form voice inbox (v0.4.0, Hafedh's K13 correction).
 *
 * Voice is no longer a strict command parser. The phone records
 * and transcribes locally (bundled whisper / on-device recognizer,
 * EN/FR/AR + dialect as transcribed), then:
 *
 *  - Obvious local fast-path only: status, pause agent, stop
 *    screen control run immediately on-device.
 *  - EVERYTHING else — any natural sentence, question, dictation,
 *    "open …", "type …", things the old parser called unknown /
 *    ambiguous / forbidden — is queued in this local voice inbox
 *    for the paired Muse, which polls it, interprets it like a
 *    human instruction, and acts through its existing tools.
 *    Sensitive actions still hit the consent card / remembered
 *    rules exactly as network requests do; a voice utterance is
 *    NEVER consent and can never approve anything, including a
 *    card that is already on screen.
 *  - Muse acks an item (working), posts a text reply
 *    (notification + in-app, capsule when controlling) — for a
 *    destructive/ambiguous interpretation the reply asks the
 *    question and the user answers with a new utterance or
 *    cancels; nothing destructive runs on a guess. Reply deletes
 *    the transcript immediately; the device marks the reply
 *    delivered after showing it, which deletes the item.
 *
 * Dedupe (v0.4.4): an item queued from a realtime session
 * carries its session_id and enqueueOnce queues at most one
 * item per session_id, so a duplicate final (on-device +
 * HTTP, in either order) can never double-queue. Latency
 * stamps (speaking/partial/final/local ack/ack/reply) and
 * the partial intent hint ride the item JSON.
 *
 * Privacy: the queue is memory-only, items expire after
 * 30 minutes (renewed per state change), reply deletes the
 * transcript immediately, delivered/cancel deletes the item,
 * and the audit log records length + SHA-256 only. Raw audio
 * is never stored (existing voice path).
 */
object VoiceRouter {
    sealed class Route {
        data class FastPath(val intent: VoiceIntent) : Route()
        data class Forward(val transcript: String) : Route()
        data object Empty : Route()
    }

    /**
     * Only the three obvious, safety-reducing/read-only intents
     * run locally, and only when the old parser matches exactly
     * one of them. Everything else forwards — unknown, ambiguous,
     * negated, forbidden-sounding and low-confidence utterances
     * included: Muse interprets, consent gates the action.
     */
    fun route(transcript: String, confidence: Float? = null): Route {
        val text = transcript.trim()
        if (text.isEmpty()) return Route.Empty
        val parsed = VoiceParser.parse(text, confidence)
        if (parsed is VoiceParse.Intent) {
            when (parsed.intent) {
                VoiceIntent.Status,
                VoiceIntent.PauseAgent,
                VoiceIntent.StopControl,
                -> return Route.FastPath(parsed.intent)
                else -> Unit // forwarded: Muse acts via its tools
            }
        }
        return Route.Forward(text.take(VoiceInbox.MAX_TRANSCRIPT_CHARS))
    }
}

enum class VoiceItemState(val wire: String) {
    PENDING("pending"),
    WORKING("working"),
    REPLIED("replied"),
    ;

    companion object {
        fun fromWire(wire: String?): VoiceItemState =
            entries.firstOrNull { it.wire == wire } ?: PENDING
    }
}

/**
 * One voice-inbox item, exact Windows protocol shape:
 * {id, transcript, language, confidence, source, status,
 * created_at, expires_at, reply?}
 * pending -> working -> replied -> deleted. On reply the
 * transcript is deleted immediately; only the reply remains
 * until the device marks it delivered (or expiry).
 */
data class VoiceItem(
    val id: String,
    var transcript: String,
    val language: String,
    val confidence: Float?,
    val source: String,
    val createdAtMs: Long,
    var status: VoiceItemState = VoiceItemState.PENDING,
    var reply: String = "",
    var stateChangedAtMs: Long = createdAtMs,
    /** Realtime session this item came from; dedupe key. */
    val sessionId: String? = null,
    // Latency stamps (v0.4.4), copied from the session at
    // enqueue; ack/reply stamped here on transition.
    var speakingAtMs: Long? = null,
    var firstPartialAtMs: Long? = null,
    var lastPartialAtMs: Long? = null,
    var finalAtMs: Long? = null,
    var localAckAtMs: Long? = null,
    var ackAtMs: Long? = null,
    var replyAtMs: Long? = null,
    var intentHint: VoiceIntentHint? = null,
) {
    /** 30-minute expiry, renewed at every state change. */
    fun expiresAtMs(): Long = stateChangedAtMs + VoiceInbox.EXPIRY_MS

    fun isExpired(nowMs: Long): Boolean = nowMs >= expiresAtMs()

    fun toJson(): JSONObject {
        val json = JSONObject()
            .put("id", id)
            .put("transcript", transcript)
            .put("language", language)
            .put("source", source)
            .put("status", status.wire)
            .put("created_at", Proto.rfc3339(createdAtMs))
            .put("expires_at", Proto.rfc3339(expiresAtMs()))
        if (confidence != null) {
            json.put("confidence", confidence.toDouble())
        } else {
            json.put("confidence", JSONObject.NULL)
        }
        if (status == VoiceItemState.REPLIED) json.put("reply", reply)
        if (sessionId != null) {
            json.put("session_id", sessionId)
        } else {
            json.put("session_id", JSONObject.NULL)
        }
        json.put("local_ack", localAckAtMs != null)
        if (localAckAtMs != null) {
            json.put("local_ack_text", VoiceRealtime.LOCAL_ACK_TEXT)
        }
        if (intentHint != null && status != VoiceItemState.REPLIED) {
            json.put("intent_hint", intentHint!!.toJson())
        } else {
            json.put("intent_hint", JSONObject.NULL)
        }
        VoiceLatencyJson.putStamps(
            json, speakingAtMs, firstPartialAtMs, lastPartialAtMs,
            finalAtMs, localAckAtMs, ackAtMs, replyAtMs,
        )
        return json
    }
}

/**
 * Pure inbox core (no Android I/O) for unit tests. Memory-only
 * by design (exact Windows protocol): nothing is persisted, so
 * an agent/process restart empties the queue. [onEvent] receives
 * audit events with length + SHA-256 detail only.
 */
class VoiceInboxCore(
    private val onEvent: (event: String, detail: String, result: String) -> Unit =
        { _, _, _ -> },
) {
    private val items = mutableListOf<VoiceItem>()

    @Synchronized
    fun all(nowMs: Long): List<VoiceItem> {
        pruneExpired(nowMs)
        return items.toList()
    }

    @Synchronized
    fun pending(nowMs: Long): List<VoiceItem> =
        all(nowMs).filter { it.status == VoiceItemState.PENDING }

    @Synchronized
    fun replies(nowMs: Long): List<VoiceItem> =
        all(nowMs).filter { it.status == VoiceItemState.REPLIED }

    @Synchronized
    fun count(nowMs: Long, status: VoiceItemState): Int =
        all(nowMs).count { it.status == status }

    fun enqueue(
        transcript: String,
        language: String,
        confidence: Float?,
        source: String,
        nowMs: Long,
        id: String = UUID.randomUUID().toString(),
        sessionId: String? = null,
        speakingAtMs: Long? = null,
        firstPartialAtMs: Long? = null,
        lastPartialAtMs: Long? = null,
        finalAtMs: Long? = null,
        localAckAtMs: Long? = null,
        intentHint: VoiceIntentHint? = null,
    ): VoiceItem? = enqueueOnce(
        transcript, language, confidence, source, nowMs, id,
        sessionId, speakingAtMs, firstPartialAtMs, lastPartialAtMs,
        finalAtMs, localAckAtMs, intentHint,
    )?.first

    /**
     * Queue exactly once per session_id (v0.4.4 duplicate-final
     * dedupe): a repeat enqueue for a session that already has
     * an item returns that item with created=false, whatever
     * transcript the repeat carried. Same for a repeat item id.
     * Items without a session_id keep the old behaviour.
     */
    @Synchronized
    fun enqueueOnce(
        transcript: String,
        language: String,
        confidence: Float?,
        source: String,
        nowMs: Long,
        id: String = UUID.randomUUID().toString(),
        sessionId: String? = null,
        speakingAtMs: Long? = null,
        firstPartialAtMs: Long? = null,
        lastPartialAtMs: Long? = null,
        finalAtMs: Long? = null,
        localAckAtMs: Long? = null,
        intentHint: VoiceIntentHint? = null,
    ): Pair<VoiceItem, Boolean>? {
        val text = transcript.trim()
        if (text.isEmpty() || text.length > VoiceInbox.MAX_TRANSCRIPT_CHARS) {
            return null
        }
        pruneExpired(nowMs)
        val existing = items.firstOrNull {
            it.id == id ||
                (!sessionId.isNullOrEmpty() && it.sessionId == sessionId)
        }
        if (existing != null) {
            onEvent(
                "voice_inbox", auditDetail(existing),
                "duplicate suppressed session_id=${sessionId ?: ""} " +
                    "status=${existing.status.wire}",
            )
            return existing to false
        }
        while (items.size >= VoiceInbox.MAX_ITEMS) {
            val dropped = items.removeAt(0)
            onEvent(
                "voice_inbox", auditDetail(dropped),
                "dropped: queue full (max ${VoiceInbox.MAX_ITEMS})",
            )
        }
        val item = VoiceItem(
            id = id,
            transcript = text,
            language = language,
            confidence = confidence,
            source = source.ifEmpty { "android_voice" },
            createdAtMs = nowMs,
            sessionId = sessionId?.ifEmpty { null },
            speakingAtMs = speakingAtMs,
            firstPartialAtMs = firstPartialAtMs,
            lastPartialAtMs = lastPartialAtMs,
            finalAtMs = finalAtMs,
            localAckAtMs = localAckAtMs,
            intentHint = intentHint,
        )
        items.add(item)
        onEvent("voice_inbox", auditDetail(item), "queued status=pending")
        return item to true
    }

    /** Item queued from a realtime session, if any. */
    @Synchronized
    fun bySessionId(sessionId: String, nowMs: Long): VoiceItem? {
        pruneExpired(nowMs)
        return items.firstOrNull { it.sessionId == sessionId }
    }

    /**
     * Client ack = claim: pending -> working, idempotent (acking
     * a working item returns it unchanged). Polling GET inbox
     * never acks.
     */
    @Synchronized
    fun ack(id: String, nowMs: Long): VoiceItem? {
        pruneExpired(nowMs)
        val item = items.firstOrNull { it.id == id } ?: return null
        if (item.status == VoiceItemState.PENDING) {
            item.status = VoiceItemState.WORKING
            if (item.ackAtMs == null) item.ackAtMs = nowMs
            item.stateChangedAtMs = nowMs
            onEvent("voice_inbox", auditDetail(item), "acked status=working")
        }
        return item
    }

    /**
     * Client reply: status -> replied and the transcript is
     * deleted immediately. Reply text is shown on the device
     * (notification + app) until delivered/expired.
     */
    @Synchronized
    fun reply(id: String, text: String, nowMs: Long): VoiceItem? {
        pruneExpired(nowMs)
        val item = items.firstOrNull { it.id == id } ?: return null
        val clean = text.trim()
        if (clean.isEmpty() || clean.length > VoiceInbox.MAX_REPLY_CHARS) {
            return null
        }
        val transcriptAudit = auditDetail(item)
        if (item.replyAtMs == null) item.replyAtMs = nowMs
        if (item.ackAtMs == null) item.ackAtMs = nowMs
        item.intentHint = null
        item.reply = clean
        item.transcript = ""
        item.status = VoiceItemState.REPLIED
        item.stateChangedAtMs = nowMs
        onEvent(
            "voice_reply", transcriptAudit,
            "status=replied reply_len=${clean.length} " +
                "reply_sha256=${Proto.sha256Hex(clean.toByteArray(Charsets.UTF_8))} " +
                "transcript_deleted=true",
        )
        return item
    }

    /** Device showed the reply: delete the item. */
    @Synchronized
    fun delivered(id: String, nowMs: Long): Boolean {
        pruneExpired(nowMs)
        val item = items.firstOrNull { it.id == id } ?: return false
        items.remove(item)
        onEvent("voice_inbox", auditDetail(item), "delivered; deleted")
        return true
    }

    /** Device cancel: one item, or all. Returns cancelled count. */
    @Synchronized
    fun cancel(id: String?, all: Boolean, nowMs: Long): Int {
        pruneExpired(nowMs)
        if (all) {
            val count = items.size
            for (item in items) {
                onEvent("voice_inbox", auditDetail(item), "cancelled (all); deleted")
            }
            items.clear()
            return count
        }
        val item = items.firstOrNull { it.id == id } ?: return 0
        items.remove(item)
        onEvent("voice_inbox", auditDetail(item), "cancelled; deleted")
        return 1
    }

    @Synchronized
    fun pruneExpired(nowMs: Long): Int {
        val expired = items.filter { it.isExpired(nowMs) }
        items.removeAll(expired)
        for (item in expired) {
            onEvent("voice_inbox", auditDetail(item), "expired; deleted")
        }
        return expired.size
    }

    fun auditDetail(item: VoiceItem): String =
        "id=${item.id} session_id=${item.sessionId ?: ""} " +
            "lang=${item.language} source=${item.source} " +
            "status=${item.status.wire} " +
            "transcript_len=${item.transcript.length} " +
            "transcript_sha256=" +
            Proto.sha256Hex(item.transcript.toByteArray(Charsets.UTF_8))
}

/**
 * Android store: MEMORY-ONLY (exact Windows protocol) — the queue
 * is never persisted, so stopping/restarting the agent or process
 * empties it. Reply notifications + capsule update while
 * controlling live here.
 */
object VoiceInbox {
    const val EXPIRY_MS = 30L * 60 * 1000
    const val MAX_ITEMS = 20
    const val MAX_TRANSCRIPT_CHARS = 2000
    const val MAX_REPLY_CHARS = 2000
    private const val CHANNEL_REPLIES = "voice_replies"

    private var core: VoiceInboxCore? = null

    @Synchronized
    private fun core(ctx: Context): VoiceInboxCore {
        core?.let { return it }
        val audit = AuditLog.get(ctx.applicationContext)
        val created = VoiceInboxCore { event, detail, result ->
            audit.log(event, detail, result)
        }
        core = created
        return created
    }

    @Synchronized
    fun enqueue(
        ctx: Context,
        transcript: String,
        language: String,
        confidence: Float? = null,
        source: String = "android_voice",
        sessionId: String? = null,
        session: VoiceSessionRecord? = null,
    ): VoiceItem? = enqueueOnce(
        ctx, transcript, language, confidence, source,
        sessionId, session,
    )?.first

    /**
     * Exactly-once queue per session_id (v0.4.4). Latency
     * stamps + intent hint are copied from [session] when the
     * caller has the realtime record (on-device final and the
     * HTTP final handler both do).
     */
    @Synchronized
    fun enqueueOnce(
        ctx: Context,
        transcript: String,
        language: String,
        confidence: Float? = null,
        source: String = "android_voice",
        sessionId: String? = null,
        session: VoiceSessionRecord? = null,
    ): Pair<VoiceItem, Boolean>? = core(ctx).enqueueOnce(
        transcript, language, confidence, source,
        System.currentTimeMillis(),
        sessionId = sessionId ?: session?.id,
        speakingAtMs = session?.speakingAtMs,
        firstPartialAtMs = session?.firstPartialAtMs,
        lastPartialAtMs = session?.lastPartialAtMs,
        finalAtMs = session?.finalAtMs,
        localAckAtMs = session?.localAckAtMs,
        intentHint = session?.intentHint,
    )

    @Synchronized
    fun bySessionId(ctx: Context, sessionId: String): VoiceItem? =
        core(ctx).bySessionId(sessionId, System.currentTimeMillis())

    @Synchronized
    fun list(ctx: Context): List<VoiceItem> =
        core(ctx).all(System.currentTimeMillis())

    @Synchronized
    fun pending(ctx: Context): List<VoiceItem> =
        core(ctx).pending(System.currentTimeMillis())

    @Synchronized
    fun replies(ctx: Context): List<VoiceItem> =
        core(ctx).replies(System.currentTimeMillis())

    @Synchronized
    fun pendingCount(ctx: Context): Int =
        core(ctx).count(System.currentTimeMillis(), VoiceItemState.PENDING)

    @Synchronized
    fun workingCount(ctx: Context): Int =
        core(ctx).count(System.currentTimeMillis(), VoiceItemState.WORKING)

    @Synchronized
    fun repliesCount(ctx: Context): Int =
        core(ctx).count(System.currentTimeMillis(), VoiceItemState.REPLIED)

    /** Client ack = claim (pending -> working, idempotent). */
    @Synchronized
    fun ack(ctx: Context, id: String): VoiceItem? {
        val item = core(ctx).ack(id, System.currentTimeMillis())
        if (item != null) VoiceRealtime.markAckedByInbox(ctx, item.id)
        return item
    }

    @Synchronized
    fun reply(ctx: Context, id: String, text: String): VoiceItem? {
        val item = core(ctx).reply(id, text, System.currentTimeMillis())
        if (item != null) {
            // Realtime session (v0.4.1): mark replied + delete its
            // transcript too; notification below is unchanged.
            VoiceRealtime.markRepliedByInbox(ctx, item.id, item.reply)
            notifyReply(ctx, item)
            if (Prefs.isVoiceTtsReplyEnabled(ctx)) {
                VoiceReplySpeaker.speak(ctx, item.reply, item.language)
            }
            if (ControlManager.isActive()) {
                ControlManager.updateActivityExplicit(
                    ctx.applicationContext, "waiting",
                    "Muse replied to your voice request", null, null,
                )
            }
        }
        return item
    }

    @Synchronized
    fun delivered(ctx: Context, id: String): Boolean {
        val deleted = core(ctx).delivered(id, System.currentTimeMillis())
        if (deleted) VoiceRealtime.markDeliveredByInbox(ctx, id)
        return deleted
    }

    @Synchronized
    fun cancel(ctx: Context, id: String?, all: Boolean): Int {
        val cancelled = core(ctx).cancel(id, all, System.currentTimeMillis())
        if (cancelled > 0 && id != null) {
            VoiceRealtime.cancelByInbox(ctx, id)
        }
        return cancelled
    }

    /** Text reply notification; tap opens MuseME. */
    private fun notifyReply(ctx: Context, item: VoiceItem) {
        val appCtx = ctx.applicationContext
        val nm = appCtx.getSystemService(NotificationManager::class.java)
            ?: return
        if (nm.getNotificationChannel(CHANNEL_REPLIES) == null) {
            nm.createNotificationChannel(
                NotificationChannel(
                    CHANNEL_REPLIES, "Muse voice replies",
                    NotificationManager.IMPORTANCE_HIGH,
                ).apply {
                    description = "Replies from your Muse to voice requests"
                },
            )
        }
        val body = item.reply.ifEmpty { "Open MuseME to see the reply." }
        val openPi = PendingIntent.getActivity(
            appCtx, item.id.hashCode(),
            Intent(appCtx, MainActivity::class.java)
                .addFlags(
                    Intent.FLAG_ACTIVITY_NEW_TASK or
                        Intent.FLAG_ACTIVITY_CLEAR_TOP,
                ),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        val notification = Notification.Builder(appCtx, CHANNEL_REPLIES)
            .setSmallIcon(R.drawable.ic_stat_museme)
            .setContentTitle("Muse replied")
            .setContentText(body)
            .setStyle(Notification.BigTextStyle().bigText(body))
            .setContentIntent(openPi)
            .setAutoCancel(true)
            .build()
        try {
            nm.notify(20_000 + (item.id.hashCode() and 0x3FFF), notification)
        } catch (e: SecurityException) {
            // Notifications denied: reply still shows in the app.
        }
    }
}
