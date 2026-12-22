package com.medev.museme

import android.content.Context
import android.os.Handler
import android.os.Looper
import android.speech.tts.TextToSpeech
import org.json.JSONObject
import java.util.Locale
import java.util.UUID

/**
 * Realtime voice session (v0.4.1): the speaking alert + partial
 * transcript stream that sits in front of the v0.4.0 voice inbox.
 *
 * Push-to-talk start immediately creates a session in state
 * "speaking" — that IS the speaking alert: the paired Muse sees
 * `speaking_alert: true` (plus the session object) on its next
 * `GET /v1/status` poll or `GET /v1/voice/session`, before any
 * transcript exists. While the user speaks, partial transcript
 * chunks land here with a monotonic [VoiceSessionRecord.seq]
 * (whisper growing-window partials / system-recognizer partials),
 * a heartbeat every ~2 s proves the session is alive, and the
 * final transcript transitions speaking -> final and is queued
 * in the existing voice inbox (ack/reply/delivered unchanged —
 * the inbox is the fallback/delivery path if Muse was not
 * watching the partials). Cancel and error are explicit states.
 *
 * Audio never leaves the phone and is never stored: only
 * transcript text (partial/final) lives in this memory-only
 * store, capped like the inbox, expiring 30 minutes after the
 * last state change; a speaking session whose heartbeat goes
 * stale expires instead of alerting forever. On reply the
 * transcript is deleted immediately (inbox parity). The audit
 * log records length + SHA-256 only. A voice session is an
 * instruction to interpret, never consent.
 *
 * Latency (v0.4.4): speaking/first+last partial/final/local
 * ack ("Muse heard you", shown instantly on final)/client
 * ack/reply timestamps ride the session, wait-event, status
 * and inbox JSON (plus a latency_ms summary), and a partial
 * that looks like a simple launch carries an intent_hint
 * (metadata only, never executed; see [VoiceIntentHintLogic]).
 * Duplicate finals are deduped by session_id end to end: the
 * transition fires once, timestamps never move on a repeat,
 * and the inbox queues at most one item per session_id.
 *
 * Wire endpoints (signed like every client endpoint, pause
 * blocks session writes; status + voice/wait still report /
 * wake on the alert while paused, Windows parity):
 *   POST /v1/voice/session/start     {id?, language?, source?}
 *   POST /v1/voice/session/partial   {id, seq?, transcript|text}
 *   POST /v1/voice/session/final     {id, seq?, transcript|text,
 *                                     confidence?, language?}
 *   POST /v1/voice/session/cancel    {id}
 *   POST /v1/voice/session/heartbeat {id}
 *   GET  /v1/voice/session           alert + latest session(s)
 *   GET  /v1/voice/wait?after=<seq>&timeout=<sec>
 *        long-poll event stream (Windows parity): held request
 *        wakes instantly on speaking/partial/final/cancelled,
 *        returns {ok, events, seq, timeout, speaking,
 *        voice_speaking, heartbeat}; seq is the global event
 *        cursor (distinct from per-session chunk seq).
 * Same operations as /v1/session kinds voice_session_start |
 * voice_session_partial | voice_session_final |
 * voice_session_cancel | voice_session_heartbeat |
 * voice_session (get). The on-device push-to-talk path writes
 * this store directly (no HTTP to itself); the POST endpoints
 * exist for protocol parity with the Go agent, where the device
 * side is a separate process. A final posted over HTTP also
 * enqueues the inbox item (fallback) exactly once.
 */
enum class VoiceSessionState(val wire: String) {
    SPEAKING("speaking"),
    FINAL("final"),
    REPLIED("replied"),
    CANCELLED("cancelled"),
    ERROR("error"),
    EXPIRED("expired"),
    ;

    companion object {
        fun fromWire(wire: String?): VoiceSessionState =
            entries.firstOrNull { it.wire == wire } ?: SPEAKING
    }
}

/**
 * Shared latency JSON (v0.4.4) for session/event/status/inbox:
 * absolute RFC3339 stamps (null until reached) plus latency_ms
 * deltas for the stages that have both endpoints.
 */
object VoiceLatencyJson {
    fun putStamps(
        json: JSONObject,
        speakingAtMs: Long?,
        firstPartialAtMs: Long?,
        lastPartialAtMs: Long?,
        finalAtMs: Long?,
        localAckAtMs: Long?,
        ackAtMs: Long?,
        replyAtMs: Long?,
    ): JSONObject {
        fun stamp(key: String, atMs: Long?) {
            if (atMs != null) {
                json.put(key, Proto.rfc3339(atMs))
            } else {
                json.put(key, JSONObject.NULL)
            }
        }
        stamp("speaking_at", speakingAtMs)
        stamp("partial_at", firstPartialAtMs)
        stamp("first_partial_at", firstPartialAtMs)
        stamp("last_partial_at", lastPartialAtMs)
        stamp("final_at", finalAtMs)
        stamp("local_ack_at", localAckAtMs)
        stamp("heard_at", localAckAtMs)
        stamp("ack_at", ackAtMs)
        stamp("reply_at", replyAtMs)
        stamp("replied_at", replyAtMs)
        val latency = JSONObject()
        fun delta(key: String, fromMs: Long?, toMs: Long?) {
            if (fromMs != null && toMs != null && toMs >= fromMs) {
                latency.put(key, toMs - fromMs)
            }
        }
        delta("speaking_to_partial_ms", speakingAtMs, firstPartialAtMs)
        delta("speaking_to_final_ms", speakingAtMs, finalAtMs)
        delta("partial_to_final_ms", firstPartialAtMs, finalAtMs)
        delta("final_to_local_ack_ms", finalAtMs, localAckAtMs)
        delta("final_to_ack_ms", finalAtMs, ackAtMs)
        delta("final_to_reply_ms", finalAtMs, replyAtMs)
        delta("speaking_to_reply_ms", speakingAtMs, replyAtMs)
        json.put("latency_ms", latency)
        return json
    }
}

data class VoiceSessionRecord(
    val id: String,
    var language: String,
    val source: String,
    val createdAtMs: Long,
    var state: VoiceSessionState = VoiceSessionState.SPEAKING,
    var partialTranscript: String = "",
    var finalTranscript: String = "",
    var confidence: Float? = null,
    /** Monotonic chunk counter; bumps on every accepted
     *  partial/final that changes the transcript. */
    var seq: Long = 0,
    var heartbeatAtMs: Long = createdAtMs,
    var updatedAtMs: Long = createdAtMs,
    /** Voice-inbox item queued from the final transcript. */
    var inboxId: String? = null,
    var reply: String = "",
    // Latency stamps (v0.4.4); speaking = session start.
    var speakingAtMs: Long = createdAtMs,
    var firstPartialAtMs: Long? = null,
    var lastPartialAtMs: Long? = null,
    var finalAtMs: Long? = null,
    /** Instant local "Muse heard you" ack on final. */
    var localAckAtMs: Long? = null,
    /** Paired Muse claimed the inbox item (working). */
    var ackAtMs: Long? = null,
    var replyAtMs: Long? = null,
    /** Partial simple-launch hint; metadata only. */
    var intentHint: VoiceIntentHint? = null,
) {
    val speaking: Boolean get() = state == VoiceSessionState.SPEAKING

    fun expiresAtMs(): Long = updatedAtMs + VoiceRealtime.EXPIRY_MS

    fun isExpired(nowMs: Long): Boolean = nowMs >= expiresAtMs()

    /** Speaking with no heartbeat/partial for too long: the
     *  alert must not stick if the device died mid-utterance. */
    fun isStaleSpeaking(nowMs: Long): Boolean =
        speaking && nowMs - heartbeatAtMs >= VoiceRealtime.STALE_SPEAKING_MS

    fun toJson(): JSONObject {
        val json = JSONObject()
            .put("id", id)
            .put("session_id", id)
            .put("state", state.wire)
            .put("status", state.wire)
            .put("speaking_alert", speaking)
            .put("language", language)
            .put("source", source)
            .put("seq", seq)
            .put("partial_transcript", partialTranscript)
            .put("transcript", finalTranscript.ifEmpty { partialTranscript })
            .put("created_at", Proto.rfc3339(createdAtMs))
            .put("updated_at", Proto.rfc3339(updatedAtMs))
            .put("heartbeat_at", Proto.rfc3339(heartbeatAtMs))
            .put("expires_at", Proto.rfc3339(expiresAtMs()))
        if (confidence != null) {
            json.put("confidence", confidence!!.toDouble())
        } else {
            json.put("confidence", JSONObject.NULL)
        }
        inboxId?.let { json.put("inbox_id", it) }
        if (state == VoiceSessionState.REPLIED) json.put("reply", reply)
        json.put("local_ack", localAckAtMs != null)
        if (localAckAtMs != null) {
            json.put("local_ack_text", VoiceRealtime.LOCAL_ACK_TEXT)
        }
        if (intentHint != null) {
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
 * One realtime voice event for the /v1/voice/wait long-poll
 * (v0.4.2, Windows voicert parity): global monotonic [seq]
 * cursor, type speaking|partial|final|cancelled. Transcript
 * scrubbed from retained events on cancel/error/reply so the
 * event log never outlives the session transcript.
 */
data class VoiceWaitEvent(
    val seq: Long,
    val type: String,
    val sessionId: String,
    var transcript: String,
    val language: String,
    val source: String,
    val atMs: Long,
    var inboxId: String? = null,
    // Latency snapshot at publish time (v0.4.4).
    val speakingAtMs: Long? = null,
    val firstPartialAtMs: Long? = null,
    val lastPartialAtMs: Long? = null,
    val finalAtMs: Long? = null,
    val localAckAtMs: Long? = null,
    val ackAtMs: Long? = null,
    val replyAtMs: Long? = null,
    var intentHint: VoiceIntentHint? = null,
) {
    fun toJson(): JSONObject {
        val json = JSONObject()
            .put("seq", seq)
            .put("type", type)
            .put("session_id", sessionId)
            .put("language", language)
            .put("source", source)
            .put("at", Proto.rfc3339(atMs))
        if (transcript.isNotEmpty()) json.put("transcript", transcript)
        inboxId?.let { json.put("inbox_id", it) }
        json.put("local_ack", localAckAtMs != null)
        if (localAckAtMs != null) {
            json.put("local_ack_text", VoiceRealtime.LOCAL_ACK_TEXT)
        }
        if (intentHint != null) {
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

/** Result of a long-poll wait: events after cursor, new cursor. */
data class VoiceWaitResult(
    val events: List<VoiceWaitEvent>,
    val seq: Long,
    val timeout: Boolean,
)

/**
 * Pure session-store core (no Android I/O) for unit tests.
 * Memory-only by design. [onEvent] receives audit events with
 * length + SHA-256 detail only, never transcript text.
 */
class VoiceSessionCore(
    private val onEvent: (event: String, detail: String, result: String) -> Unit =
        { _, _, _ -> },
) {
    private val sessions = mutableListOf<VoiceSessionRecord>()

    // Long-poll event log (v0.4.2). Guarded by eventLock only;
    // publishers hold the core monitor briefly then eventLock,
    // waiters hold eventLock and never take the core monitor
    // while holding it, so no lock-order inversion.
    private val eventLock = Object()
    private val events = mutableListOf<VoiceWaitEvent>()
    private var eventSeq = 0L

    private fun publish(
        type: String,
        record: VoiceSessionRecord,
        transcript: String,
        nowMs: Long,
    ) {
        synchronized(eventLock) {
            eventSeq++
            events.add(
                VoiceWaitEvent(
                    seq = eventSeq,
                    type = type,
                    sessionId = record.id,
                    transcript = transcript,
                    language = record.language,
                    source = record.source,
                    atMs = nowMs,
                    inboxId = record.inboxId,
                    speakingAtMs = record.speakingAtMs,
                    firstPartialAtMs = record.firstPartialAtMs,
                    lastPartialAtMs = record.lastPartialAtMs,
                    finalAtMs = record.finalAtMs,
                    localAckAtMs = record.localAckAtMs,
                    ackAtMs = record.ackAtMs,
                    replyAtMs = record.replyAtMs,
                    intentHint = record.intentHint,
                ),
            )
            while (events.size > VoiceRealtime.MAX_EVENTS) {
                events.removeAt(0)
            }
            eventLock.notifyAll()
        }
    }

    /** Scrub retained transcripts for a session (privacy). */
    private fun scrubEvents(sessionId: String) {
        synchronized(eventLock) {
            for (event in events) {
                if (event.sessionId == sessionId) {
                    event.transcript = ""
                    // Hint target is derived from the transcript:
                    // it must not outlive it either.
                    event.intentHint = null
                }
            }
        }
    }

    /** Current global event cursor (0 = no events yet). */
    fun eventCursor(): Long = synchronized(eventLock) { eventSeq }

    /**
     * Long-poll: block up to [timeoutMs] for events with
     * seq > [after]; return immediately when any exist (cursor
     * replay, Windows parity) or on publish. Timeout returns
     * empty events + current cursor + timeout=true (heartbeat).
     */
    fun waitEvents(after: Long, timeoutMs: Long): VoiceWaitResult {
        val deadline = System.currentTimeMillis() + timeoutMs.coerceAtLeast(0)
        synchronized(eventLock) {
            while (true) {
                val ready = events.filter { it.seq > after }
                if (ready.isNotEmpty()) {
                    return VoiceWaitResult(ready, eventSeq, false)
                }
                val remain = deadline - System.currentTimeMillis()
                if (remain <= 0) {
                    return VoiceWaitResult(emptyList(), eventSeq, true)
                }
                try {
                    eventLock.wait(remain)
                } catch (e: InterruptedException) {
                    Thread.currentThread().interrupt()
                    return VoiceWaitResult(emptyList(), eventSeq, true)
                }
            }
        }
    }

    @Synchronized
    fun all(nowMs: Long): List<VoiceSessionRecord> {
        prune(nowMs)
        return sessions.toList()
    }

    /** Latest session (any state), for the alert/status poll. */
    @Synchronized
    fun latest(nowMs: Long): VoiceSessionRecord? {
        prune(nowMs)
        return sessions.lastOrNull()
    }

    /** The live speaking session, if any — the speaking alert. */
    @Synchronized
    fun speaking(nowMs: Long): VoiceSessionRecord? {
        prune(nowMs)
        return sessions.lastOrNull { it.speaking }
    }

    @Synchronized
    fun get(id: String, nowMs: Long): VoiceSessionRecord? {
        prune(nowMs)
        return sessions.firstOrNull { it.id == id }
    }

    /**
     * Start = speaking alert, effective immediately. Refused
     * (null) while another session is still speaking: one
     * utterance at a time, matching the push-to-talk UI.
     */
    @Synchronized
    fun start(
        language: String,
        source: String,
        nowMs: Long,
        id: String = UUID.randomUUID().toString(),
    ): VoiceSessionRecord? {
        prune(nowMs)
        if (sessions.any { it.speaking }) return null
        if (sessions.any { it.id == id }) return null
        while (sessions.size >= VoiceRealtime.MAX_SESSIONS) {
            sessions.removeAt(0)
        }
        val record = VoiceSessionRecord(
            id = id,
            language = language,
            source = source.ifEmpty { "android_voice" },
            createdAtMs = nowMs,
        )
        sessions.add(record)
        publish("speaking", record, "", nowMs)
        onEvent(
            "voice_session", auditDetail(record),
            "speaking_alert=true state=speaking",
        )
        return record
    }

    /**
     * Partial chunk while speaking. [seq] is the sender's chunk
     * counter when it has one (HTTP path): stale/out-of-order
     * chunks (seq <= last accepted) are rejected so a delayed
     * partial can never rewind the transcript. The on-device
     * path passes null and the store assigns the next seq.
     * Identical repeat text only refreshes the heartbeat.
     */
    @Synchronized
    fun partial(
        id: String,
        seq: Long?,
        text: String,
        nowMs: Long,
    ): VoiceSessionRecord? {
        prune(nowMs)
        val record = sessions.firstOrNull { it.id == id } ?: return null
        if (!record.speaking) return null
        val clean = text.trim()
        if (clean.length > VoiceInbox.MAX_TRANSCRIPT_CHARS) return null
        if (seq != null && seq <= record.seq) return null
        record.heartbeatAtMs = nowMs
        if (clean == record.partialTranscript) return record
        record.partialTranscript = clean
        record.seq = seq ?: (record.seq + 1)
        record.updatedAtMs = nowMs
        if (clean.isNotEmpty()) {
            if (record.firstPartialAtMs == null) {
                record.firstPartialAtMs = nowMs
            }
            record.lastPartialAtMs = nowMs
            // Recomputed per partial: a launch-looking start
            // that grows into a sentence drops the hint.
            record.intentHint = VoiceIntentHintLogic.fromPartial(clean)
        }
        if (clean.isNotEmpty()) publish("partial", record, clean, nowMs)
        onEvent(
            "voice_session", auditDetail(record),
            "partial seq=${record.seq}",
        )
        return record
    }

    @Synchronized
    fun heartbeat(id: String, nowMs: Long): VoiceSessionRecord? {
        prune(nowMs)
        val record = sessions.firstOrNull { it.id == id } ?: return null
        if (!record.speaking) return null
        record.heartbeatAtMs = nowMs
        return record
    }

    /**
     * Final transcript: speaking -> final. Returns the record
     * plus whether THIS call made the transition (the HTTP
     * handler enqueues the inbox fallback only then, so a
     * duplicate final can never double-queue). A repeat final
     * on an already-final session is an idempotent no-op.
     */
    @Synchronized
    fun final(
        id: String,
        seq: Long?,
        text: String,
        confidence: Float?,
        nowMs: Long,
    ): Pair<VoiceSessionRecord, Boolean>? {
        prune(nowMs)
        val record = sessions.firstOrNull { it.id == id } ?: return null
        if (record.state == VoiceSessionState.FINAL ||
            record.state == VoiceSessionState.REPLIED
        ) {
            return record to false
        }
        if (!record.speaking) return null
        val clean = text.trim()
        if (clean.length > VoiceInbox.MAX_TRANSCRIPT_CHARS) return null
        if (seq != null && seq < record.seq) return null
        record.state = VoiceSessionState.FINAL
        record.finalAtMs = nowMs
        // Instant local ack: the device shows/posts
        // "Muse heard you" as part of this transition
        // (VoiceController/MainActivity), before any network
        // ack/reply from the paired Muse.
        record.localAckAtMs = nowMs
        record.finalTranscript = clean
        record.partialTranscript = clean
        record.confidence = confidence ?: record.confidence
        record.seq = maxOf(seq ?: (record.seq + 1), record.seq + 1)
        record.heartbeatAtMs = nowMs
        record.updatedAtMs = nowMs
        publish("final", record, clean, nowMs)
        onEvent(
            "voice_session", auditDetail(record),
            "final seq=${record.seq}",
        )
        return record to true
    }

    /** Link the inbox item queued from this session's final. */
    @Synchronized
    fun linkInbox(id: String, inboxId: String, nowMs: Long): Boolean {
        prune(nowMs)
        val record = sessions.firstOrNull { it.id == id } ?: return false
        record.inboxId = inboxId
        record.updatedAtMs = nowMs
        synchronized(eventLock) {
            for (event in events) {
                if (event.sessionId == id && event.type == "final") {
                    event.inboxId = inboxId
                }
            }
        }
        return true
    }

    /**
     * Muse acked/claimed the inbox item: stamp ack_at once
     * (duplicate ack never moves it) and publish an ack event
     * (no transcript) so waiters see final->ack latency.
     */
    @Synchronized
    fun markAckedByInbox(inboxId: String, nowMs: Long): VoiceSessionRecord? {
        prune(nowMs)
        val record = sessions.firstOrNull { it.inboxId == inboxId }
            ?: return null
        if (record.state != VoiceSessionState.FINAL ||
            record.ackAtMs != null
        ) {
            return record
        }
        record.ackAtMs = nowMs
        record.updatedAtMs = nowMs
        publish("ack", record, "", nowMs)
        onEvent("voice_session", auditDetail(record), "acked status=working")
        return record
    }

    /**
     * Muse replied (via the existing inbox reply): transcript
     * deleted immediately, reply kept until delivered/expiry.
     */
    @Synchronized
    fun markRepliedByInbox(
        inboxId: String,
        replyText: String,
        nowMs: Long,
    ): VoiceSessionRecord? {
        prune(nowMs)
        val record = sessions.firstOrNull { it.inboxId == inboxId }
            ?: return null
        val firstReply = record.state != VoiceSessionState.REPLIED
        record.state = VoiceSessionState.REPLIED
        if (firstReply) {
            record.replyAtMs = nowMs
            // Reply without a prior ack still implies the claim.
            if (record.ackAtMs == null) record.ackAtMs = nowMs
        }
        record.intentHint = null
        scrubEvents(record.id)
        record.reply = replyText.trim().take(VoiceInbox.MAX_REPLY_CHARS)
        record.partialTranscript = ""
        record.finalTranscript = ""
        record.updatedAtMs = nowMs
        if (firstReply) publish("replied", record, "", nowMs)
        onEvent(
            "voice_session", auditDetail(record),
            "replied reply_len=${record.reply.length} " +
                "transcript_deleted=true",
        )
        return record
    }

    /** Reply shown/dismissed on device: drop the reply text. */
    @Synchronized
    fun markDeliveredByInbox(inboxId: String, nowMs: Long): Boolean {
        prune(nowMs)
        val record = sessions.firstOrNull { it.inboxId == inboxId }
            ?: return false
        record.reply = ""
        record.updatedAtMs = nowMs
        return true
    }

    /** Cancel a speaking (or final, pre-reply) session. */
    @Synchronized
    fun cancel(id: String, nowMs: Long): VoiceSessionRecord? {
        prune(nowMs)
        val record = sessions.firstOrNull { it.id == id } ?: return null
        if (record.state == VoiceSessionState.CANCELLED) return record
        if (record.state == VoiceSessionState.REPLIED ||
            record.state == VoiceSessionState.ERROR ||
            record.state == VoiceSessionState.EXPIRED
        ) {
            return null
        }
        record.state = VoiceSessionState.CANCELLED
        record.intentHint = null
        record.partialTranscript = ""
        record.finalTranscript = ""
        record.updatedAtMs = nowMs
        scrubEvents(record.id)
        publish("cancelled", record, "", nowMs)
        onEvent("voice_session", auditDetail(record), "cancelled; transcript_deleted=true")
        return record
    }

    @Synchronized
    fun cancelByInbox(inboxId: String, nowMs: Long): Boolean {
        prune(nowMs)
        val record = sessions.firstOrNull { it.inboxId == inboxId }
            ?: return false
        return cancel(record.id, nowMs) != null
    }

    /** Recognition failed / mic refused after the alert. */
    @Synchronized
    fun markError(id: String, nowMs: Long): VoiceSessionRecord? {
        prune(nowMs)
        val record = sessions.firstOrNull { it.id == id } ?: return null
        if (!record.speaking) return null
        record.state = VoiceSessionState.ERROR
        record.intentHint = null
        record.partialTranscript = ""
        record.updatedAtMs = nowMs
        scrubEvents(record.id)
        publish("cancelled", record, "", nowMs)
        onEvent("voice_session", auditDetail(record), "error; transcript_deleted=true")
        return record
    }

    /**
     * Drop expired sessions; a speaking session with a stale
     * heartbeat first flips to expired (alert off) so a poller
     * can see why, then ages out like the rest.
     */
    @Synchronized
    fun prune(nowMs: Long): Int {
        var changed = 0
        for (record in sessions) {
            if (record.isStaleSpeaking(nowMs)) {
                record.state = VoiceSessionState.EXPIRED
                record.intentHint = null
                record.partialTranscript = ""
                record.updatedAtMs = nowMs
                scrubEvents(record.id)
                publish("cancelled", record, "", nowMs)
                changed++
                onEvent(
                    "voice_session", auditDetail(record),
                    "expired: stale heartbeat; speaking_alert=false",
                )
            }
        }
        val expired = sessions.filter { it.isExpired(nowMs) }
        sessions.removeAll(expired)
        return changed + expired.size
    }

    fun auditDetail(record: VoiceSessionRecord): String {
        val text = record.finalTranscript.ifEmpty { record.partialTranscript }
        return "id=${record.id} lang=${record.language} " +
            "source=${record.source} state=${record.state.wire} " +
            "seq=${record.seq} transcript_len=${text.length} " +
            "transcript_sha256=" +
            Proto.sha256Hex(text.toByteArray(Charsets.UTF_8))
    }
}

/**
 * Android store: MEMORY-ONLY, like the inbox — restart empties
 * it. Also nudges the control capsule while a session runs.
 */
object VoiceRealtime {
    const val EXPIRY_MS = 30L * 60 * 1000
    const val MAX_SESSIONS = 20
    /** Retained long-poll events (Windows parity: 200). */
    const val MAX_EVENTS = 200
    /** Heartbeat cadence from the push-to-talk controller. */
    const val HEARTBEAT_MS = 2_000L
    /** Speaking alert dies after this long without heartbeat. */
    const val STALE_SPEAKING_MS = 20_000L
    /** Instant local ack shown/posted on final (v0.4.4). */
    const val LOCAL_ACK_TEXT = "Muse heard you"

    private var core: VoiceSessionCore? = null

    @Synchronized
    private fun core(ctx: Context): VoiceSessionCore {
        core?.let { return it }
        val audit = AuditLog.get(ctx.applicationContext)
        val created = VoiceSessionCore { event, detail, result ->
            audit.log(event, detail, result)
        }
        core = created
        return created
    }

    @Synchronized
    fun start(
        ctx: Context,
        language: String,
        source: String = "android_voice",
        id: String = UUID.randomUUID().toString(),
    ): VoiceSessionRecord? {
        val record = core(ctx).start(
            language, source, System.currentTimeMillis(), id,
        )
        if (record != null && ControlManager.isActive()) {
            ControlManager.updateActivityExplicit(
                ctx.applicationContext, "waiting",
                "User is speaking…", null, null,
            )
        }
        return record
    }

    @Synchronized
    fun partial(
        ctx: Context,
        id: String,
        seq: Long?,
        text: String,
    ): VoiceSessionRecord? =
        core(ctx).partial(id, seq, text, System.currentTimeMillis())

    @Synchronized
    fun heartbeat(ctx: Context, id: String): VoiceSessionRecord? =
        core(ctx).heartbeat(id, System.currentTimeMillis())

    @Synchronized
    fun final(
        ctx: Context,
        id: String,
        seq: Long?,
        text: String,
        confidence: Float?,
    ): Pair<VoiceSessionRecord, Boolean>? =
        core(ctx).final(id, seq, text, confidence, System.currentTimeMillis())

    @Synchronized
    fun cancel(ctx: Context, id: String): VoiceSessionRecord? =
        core(ctx).cancel(id, System.currentTimeMillis())

    @Synchronized
    fun cancelByInbox(ctx: Context, inboxId: String): Boolean =
        core(ctx).cancelByInbox(inboxId, System.currentTimeMillis())

    @Synchronized
    fun markError(ctx: Context, id: String): VoiceSessionRecord? =
        core(ctx).markError(id, System.currentTimeMillis())

    @Synchronized
    fun linkInbox(ctx: Context, id: String, inboxId: String): Boolean =
        core(ctx).linkInbox(id, inboxId, System.currentTimeMillis())

    @Synchronized
    fun markAckedByInbox(
        ctx: Context,
        inboxId: String,
    ): VoiceSessionRecord? = core(ctx).markAckedByInbox(
        inboxId, System.currentTimeMillis(),
    )

    @Synchronized
    fun markRepliedByInbox(
        ctx: Context,
        inboxId: String,
        replyText: String,
    ): VoiceSessionRecord? = core(ctx).markRepliedByInbox(
        inboxId, replyText, System.currentTimeMillis(),
    )

    @Synchronized
    fun markDeliveredByInbox(ctx: Context, inboxId: String): Boolean =
        core(ctx).markDeliveredByInbox(inboxId, System.currentTimeMillis())

    @Synchronized
    fun get(ctx: Context, id: String): VoiceSessionRecord? =
        core(ctx).get(id, System.currentTimeMillis())

    @Synchronized
    fun latest(ctx: Context): VoiceSessionRecord? =
        core(ctx).latest(System.currentTimeMillis())

    @Synchronized
    fun speaking(ctx: Context): VoiceSessionRecord? =
        core(ctx).speaking(System.currentTimeMillis())

    @Synchronized
    fun all(ctx: Context): List<VoiceSessionRecord> =
        core(ctx).all(System.currentTimeMillis())

    /**
     * Long-poll wait (v0.4.2). Deliberately NOT @Synchronized
     * on this object: holding that monitor for up to 120 s
     * would block start/partial/final publishing the very
     * events the waiter waits for. Core wait uses its own lock.
     */
    fun waitEvents(
        ctx: Context,
        after: Long,
        timeoutMs: Long,
    ): VoiceWaitResult = core(ctx).waitEvents(after, timeoutMs)

    fun eventCursor(ctx: Context): Long = core(ctx).eventCursor()
}

/**
 * Pure whisper partial-window policy (unit-tested): transcribe
 * the growing window (audio so far, max 10 s) once enough new
 * audio arrived, one partial in flight at a time, never after
 * stop/cancel. The final pass always re-transcribes the full
 * utterance and is authoritative; partials are best-effort.
 */
object VoicePartialLogic {
    /** Don't bother whisper with less than ~1.2 s of audio. */
    const val MIN_PARTIAL_SAMPLES = WhisperAudio.SAMPLE_RATE_HZ * 12 / 10
    /** New audio needed before the next partial: ~1.6 s. */
    const val PARTIAL_STEP_SAMPLES = WhisperAudio.SAMPLE_RATE_HZ * 16 / 10

    fun shouldTranscribe(
        sampleCount: Int,
        lastPartialSampleCount: Int,
        partialInFlight: Boolean,
        stopRequested: Boolean,
    ): Boolean =
        !stopRequested && !partialInFlight &&
            sampleCount >= MIN_PARTIAL_SAMPLES &&
            sampleCount - lastPartialSampleCount >= PARTIAL_STEP_SAMPLES
}

/**
 * Optional local text-to-speech for Muse's voice replies
 * (v0.4.1, off by default, toggle in the voice card). Uses the
 * phone's own TTS engine — the reply text never leaves the
 * device for speech. If no engine/language is available it
 * stays silent; the notification + in-app reply still show.
 */
object VoiceReplySpeaker {
    private var tts: TextToSpeech? = null
    @Volatile private var ready = false
    private var pendingText: String? = null
    private var pendingLanguage: String = VoiceLanguage.EN

    fun speak(ctx: Context, text: String, language: String) {
        // Replies arrive on a server thread; TTS init/speak belong
        // on the main thread.
        if (Looper.myLooper() != Looper.getMainLooper()) {
            Handler(Looper.getMainLooper()).post { speak(ctx, text, language) }
            return
        }
        speakOnMain(ctx, text, language)
    }

    @Synchronized
    private fun speakOnMain(ctx: Context, text: String, language: String) {
        val clean = text.trim()
        if (clean.isEmpty()) return
        pendingText = clean.take(VoiceInbox.MAX_REPLY_CHARS)
        pendingLanguage = language
        val existing = tts
        if (existing != null && ready) {
            speakNow(existing)
            return
        }
        if (existing != null) return // init in flight; pending speaks then
        val appCtx = ctx.applicationContext
        tts = TextToSpeech(appCtx) { status ->
            synchronized(this) {
                ready = status == TextToSpeech.SUCCESS
                val engine = tts
                if (ready && engine != null) {
                    speakNow(engine)
                } else {
                    pendingText = null
                }
            }
        }
    }

    private fun speakNow(engine: TextToSpeech) {
        val text = pendingText ?: return
        pendingText = null
        val locale = when (pendingLanguage) {
            VoiceLanguage.FR -> Locale.FRENCH
            VoiceLanguage.AR -> Locale("ar")
            else -> Locale.ENGLISH
        }
        // Missing voice data: stay silent rather than speak the
        // reply in the wrong language.
        val langResult = try {
            engine.setLanguage(locale)
        } catch (e: Exception) {
            TextToSpeech.LANG_NOT_SUPPORTED
        }
        if (langResult == TextToSpeech.LANG_MISSING_DATA ||
            langResult == TextToSpeech.LANG_NOT_SUPPORTED
        ) {
            return
        }
        try {
            engine.speak(
                text, TextToSpeech.QUEUE_FLUSH, null,
                "museme-voice-reply",
            )
        } catch (e: Exception) {
            // TTS is best-effort; notification already posted.
        }
    }

    @Synchronized
    fun stop() {
        pendingText = null
        try {
            tts?.stop()
        } catch (e: Exception) {
            // Best effort.
        }
    }
}
