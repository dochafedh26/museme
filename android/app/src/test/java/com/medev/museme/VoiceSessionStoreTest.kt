package com.medev.museme

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

/** v0.4.1 realtime voice session: alert/partial/final/cancel. */
class VoiceSessionStoreTest {
    private val now = 1_700_000_000_000L

    @Test
    fun startIsImmediateSpeakingAlert() {
        val events = mutableListOf<String>()
        val core = VoiceSessionCore { e, d, r -> events.add("$e $d $r") }
        assertNull(core.speaking(now))
        val record = core.start("en", "android_voice", now)!!
        assertEquals(VoiceSessionState.SPEAKING, record.state)
        assertTrue(record.speaking)
        assertEquals(record.id, core.speaking(now)!!.id)
        assertEquals(record.id, core.latest(now)!!.id)
        val json = record.toJson()
        assertTrue(json.getBoolean("speaking_alert"))
        assertEquals("speaking", json.getString("state"))
        assertEquals("", json.getString("partial_transcript"))
        assertTrue(events.any { it.contains("speaking_alert=true") })
        // One utterance at a time.
        assertNull(core.start("en", "android_voice", now + 1))
    }

    @Test
    fun partialChunksMonotonicSeqAndDedupe() {
        val core = VoiceSessionCore()
        val record = core.start("fr", "android_voice", now)!!
        val p1 = core.partial(record.id, null, "ouvre les", now + 100)!!
        assertEquals(1L, p1.seq)
        assertEquals("ouvre les", p1.partialTranscript)
        // Identical repeat: heartbeat only, no seq bump.
        val repeat = core.partial(record.id, null, "ouvre les", now + 200)!!
        assertEquals(1L, repeat.seq)
        assertEquals(now + 200, repeat.heartbeatAtMs)
        // Sender seq honoured; stale seq cannot rewind.
        val p2 = core.partial(record.id, 5L, "ouvre les réglages", now + 300)!!
        assertEquals(5L, p2.seq)
        assertNull(core.partial(record.id, 5L, "ouvre", now + 400))
        assertNull(core.partial(record.id, 2L, "ouvre", now + 400))
        assertEquals(
            "ouvre les réglages",
            core.get(record.id, now + 400)!!.partialTranscript,
        )
        // Oversized partial refused; unknown id refused.
        assertNull(core.partial(record.id, null, "x".repeat(2001), now + 500))
        assertNull(core.partial("missing", null, "hi", now + 500))
    }

    @Test
    fun heartbeatKeepsAlertAliveStaleExpires() {
        val core = VoiceSessionCore()
        val record = core.start("en", "android_voice", now)!!
        core.heartbeat(record.id, now + 15_000)
        // 19 s after last heartbeat: still speaking.
        assertTrue(core.speaking(now + 15_000 + 19_000) != null)
        // 20 s without heartbeat: alert dies, state expired.
        val at = now + 15_000 + VoiceRealtime.STALE_SPEAKING_MS
        assertNull(core.speaking(at))
        assertEquals(
            VoiceSessionState.EXPIRED,
            core.latest(at)!!.state,
        )
        assertNull(core.heartbeat(record.id, at + 1))
        // A new utterance can start after expiry.
        assertTrue(core.start("en", "android_voice", at + 2) != null)
    }

    @Test
    fun finalTransitionOnceThenReplyDeletesTranscript() {
        val events = mutableListOf<String>()
        val core = VoiceSessionCore { e, d, r -> events.add("$e $d $r") }
        val record = core.start("ar", "android_voice", now)!!
        core.partial(record.id, null, "افتح", now + 100)
        val (final, transitioned) =
            core.final(record.id, null, "افتح الإعدادات", 0.9f, now + 200)!!
        assertTrue(transitioned)
        assertEquals(VoiceSessionState.FINAL, final.state)
        assertFalse(final.speaking)
        assertEquals("افتح الإعدادات", final.finalTranscript)
        // Duplicate final: idempotent, no second transition (so
        // the HTTP handler cannot double-queue the inbox).
        val (again, transitionedAgain) =
            core.final(record.id, null, "افتح الإعدادات", null, now + 300)!!
        assertFalse(transitionedAgain)
        assertEquals(final.seq, again.seq)
        // Partial after final refused.
        assertNull(core.partial(record.id, null, "x", now + 400))
        // Link inbox, reply deletes transcript immediately.
        assertTrue(core.linkInbox(record.id, "inbox-1", now + 500))
        val replied = core.markRepliedByInbox(
            "inbox-1", "تم فتح الإعدادات", now + 600,
        )!!
        assertEquals(VoiceSessionState.REPLIED, replied.state)
        assertEquals("", replied.finalTranscript)
        assertEquals("", replied.partialTranscript)
        assertEquals("تم فتح الإعدادات", replied.reply)
        assertEquals(
            "تم فتح الإعدادات",
            replied.toJson().getString("reply"),
        )
        // Delivered drops reply text.
        assertTrue(core.markDeliveredByInbox("inbox-1", now + 700))
        assertEquals("", core.get(record.id, now + 700)!!.reply)
        // Audit never contains transcript/reply text.
        assertTrue(events.none { it.contains("الإعدادات") })
        assertTrue(events.all { it.contains("transcript_sha256=") })
    }

    @Test
    fun cancelSpeakingAndFinal() {
        val core = VoiceSessionCore()
        val a = core.start("en", "android_voice", now)!!
        core.partial(a.id, null, "delete that", now + 10)
        val cancelled = core.cancel(a.id, now + 20)!!
        assertEquals(VoiceSessionState.CANCELLED, cancelled.state)
        assertEquals("", cancelled.partialTranscript)
        assertNull(core.speaking(now + 20))
        // Final after cancel refused; cancel again idempotent.
        assertNull(core.final(a.id, null, "delete that", null, now + 30))
        assertEquals(
            VoiceSessionState.CANCELLED,
            core.cancel(a.id, now + 40)!!.state,
        )
        // Cancel a final via its inbox link.
        val b = core.start("en", "android_voice", now + 50)!!
        core.final(b.id, null, "open settings", null, now + 60)
        core.linkInbox(b.id, "inbox-2", now + 70)
        assertTrue(core.cancelByInbox("inbox-2", now + 80))
        assertEquals(
            VoiceSessionState.CANCELLED,
            core.get(b.id, now + 80)!!.state,
        )
        assertFalse(core.cancelByInbox("missing", now + 90))
    }

    @Test
    fun errorAndExpiryAndCaps() {
        val core = VoiceSessionCore()
        val record = core.start("en", "android_voice", now)!!
        assertEquals(
            VoiceSessionState.ERROR,
            core.markError(record.id, now + 10)!!.state,
        )
        assertNull(core.speaking(now + 10))
        // Sessions age out 30 min after last state change.
        assertTrue(core.all(now + 10 + VoiceRealtime.EXPIRY_MS).isEmpty())
        // Cap: oldest dropped beyond MAX_SESSIONS.
        repeat(VoiceRealtime.MAX_SESSIONS + 3) { i ->
            val r = core.start("en", "android_voice", now + i * 1000L)!!
            core.cancel(r.id, now + i * 1000L + 1)
        }
        assertEquals(
            VoiceRealtime.MAX_SESSIONS,
            core.all(now + 100_000).size,
        )
    }

    @Test
    fun wireJsonShape() {
        val core = VoiceSessionCore()
        val record = core.start("en", "android_voice", now, id = "sess-1")!!
        core.partial(record.id, null, "open wifi", now + 100)
        val json = core.get("sess-1", now + 100)!!.toJson()
        assertEquals("sess-1", json.getString("id"))
        assertEquals("speaking", json.getString("state"))
        assertEquals("speaking", json.getString("status"))
        assertTrue(json.getBoolean("speaking_alert"))
        assertEquals("en", json.getString("language"))
        assertEquals("android_voice", json.getString("source"))
        assertEquals(1L, json.getLong("seq"))
        assertEquals("open wifi", json.getString("partial_transcript"))
        assertEquals("open wifi", json.getString("transcript"))
        assertTrue(json.isNull("confidence"))
        assertTrue(json.getString("created_at").isNotEmpty())
        assertTrue(json.getString("heartbeat_at").isNotEmpty())
        assertTrue(json.getString("expires_at").isNotEmpty())
        assertFalse(json.has("inbox_id"))
        assertFalse(json.has("reply"))
    }

    @Test
    fun whisperPartialWindowPolicy() {
        val min = VoicePartialLogic.MIN_PARTIAL_SAMPLES
        val step = VoicePartialLogic.PARTIAL_STEP_SAMPLES
        // Too little audio yet.
        assertFalse(
            VoicePartialLogic.shouldTranscribe(min - 1, 0, false, false),
        )
        // First partial once min + step of new audio exists
        // (lastPartial=0, so count must reach step when step>min).
        assertTrue(
            VoicePartialLogic.shouldTranscribe(
                maxOf(min, step), 0, false, false,
            ),
        )
        // Not enough NEW audio since the last partial.
        assertFalse(
            VoicePartialLogic.shouldTranscribe(
                maxOf(min, step) + step - 1, maxOf(min, step),
                false, false,
            ),
        )
        assertTrue(
            VoicePartialLogic.shouldTranscribe(
                maxOf(min, step) + step, maxOf(min, step),
                false, false,
            ),
        )
        // Never while a partial is in flight or after stop.
        assertFalse(
            VoicePartialLogic.shouldTranscribe(
                WhisperAudio.MAX_SAMPLES, 0, true, false,
            ),
        )
        assertFalse(
            VoicePartialLogic.shouldTranscribe(
                WhisperAudio.MAX_SAMPLES, 0, false, true,
            ),
        )
    }
}

/** v0.4.2 /v1/voice/wait long-poll event stream parity. */
class VoiceWaitEventTest {
    private val now = 1_700_000_000_000L

    @Test
    fun waitWakesOnSpeakingPartialFinalWithCursor() {
        val core = VoiceSessionCore()
        // Held wait wakes instantly on speaking alert.
        var result: VoiceWaitResult? = null
        val waiter = Thread { result = core.waitEvents(0, 5_000) }
        waiter.start()
        Thread.sleep(100)
        val record = core.start("en", "android_voice", now)!!
        waiter.join(2_000)
        assertFalse(waiter.isAlive)
        assertFalse(result!!.timeout)
        assertEquals(1, result!!.events.size)
        assertEquals("speaking", result!!.events[0].type)
        assertEquals(record.id, result!!.events[0].sessionId)
        assertEquals(1L, result!!.seq)
        // Cursor: partial + final after seq 1, replay instant.
        core.partial(record.id, null, "open set", now + 100)
        core.final(record.id, null, "open settings", null, now + 200)
        val next = core.waitEvents(result!!.seq, 0)
        assertFalse(next.timeout)
        assertEquals(listOf("partial", "final"), next.events.map { it.type })
        assertEquals("open settings", next.events[1].transcript)
        assertEquals(3L, next.seq)
        // Wire shape Windows parity.
        val json = next.events[1].toJson()
        assertEquals(3L, json.getLong("seq"))
        assertEquals("final", json.getString("type"))
        assertEquals(record.id, json.getString("session_id"))
        assertEquals("open settings", json.getString("transcript"))
        assertTrue(json.getString("at").isNotEmpty())
    }

    @Test
    fun waitTimeoutHeartbeatAndCursorAcrossSessions() {
        val core = VoiceSessionCore()
        val empty = core.waitEvents(0, 30)
        assertTrue(empty.timeout)
        assertTrue(empty.events.isEmpty())
        assertEquals(0L, empty.seq)
        val a = core.start("en", "android_voice", now)!!
        core.cancel(a.id, now + 10)
        val b = core.start("fr", "android_voice", now + 20)!!
        core.final(b.id, null, "bonjour", null, now + 30)
        val all = core.waitEvents(0, 0)
        assertEquals(
            listOf("speaking", "cancelled", "speaking", "final"),
            all.events.map { it.type },
        )
        assertEquals(listOf(1L, 2L, 3L, 4L), all.events.map { it.seq })
        // Nothing after cursor: timeout, cursor preserved.
        val none = core.waitEvents(all.seq, 30)
        assertTrue(none.timeout)
        assertEquals(4L, none.seq)
    }

    @Test
    fun cancelAndReplyScrubRetainedTranscripts() {
        val core = VoiceSessionCore()
        val a = core.start("en", "android_voice", now)!!
        core.partial(a.id, null, "secret partial", now + 10)
        core.cancel(a.id, now + 20)
        val events = core.waitEvents(0, 0).events
        assertTrue(events.none { it.transcript.contains("secret") })
        assertEquals("cancelled", events.last().type)
        // Final inbox link backfills event; reply scrubs it.
        val b = core.start("en", "android_voice", now + 30)!!
        core.final(b.id, null, "hello muse", null, now + 40)
        core.linkInbox(b.id, "inbox-9", now + 50)
        var finalEvent = core.waitEvents(3, 0).events.last()
        assertEquals("inbox-9", finalEvent.inboxId)
        assertEquals("hello muse", finalEvent.transcript)
        core.markRepliedByInbox("inbox-9", "hi", now + 60)
        finalEvent = core.waitEvents(3, 0).events.last()
        assertEquals("", finalEvent.transcript)
    }

    @Test
    fun dedupePartialAndHeartbeatPublishNoEvent() {
        val core = VoiceSessionCore()
        val record = core.start("en", "android_voice", now)!!
        core.partial(record.id, null, "same", now + 10)
        core.partial(record.id, null, "same", now + 20)
        core.heartbeat(record.id, now + 30)
        assertEquals(2L, core.eventCursor())
        // Stale-speaking expiry publishes cancelled, alert off.
        core.latest(now + 30 + VoiceRealtime.STALE_SPEAKING_MS)
        val events = core.waitEvents(2, 0).events
        assertEquals(listOf("cancelled"), events.map { it.type })
        assertNull(core.speaking(now + 30 + VoiceRealtime.STALE_SPEAKING_MS))
    }
}
