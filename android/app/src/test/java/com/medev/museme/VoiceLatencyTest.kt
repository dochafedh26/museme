package com.medev.museme

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * v0.4.4 voice latency parity: duplicate-final dedupe by
 * session_id, instant local ack stamps, speaking/partial/
 * final/ack/reply latency in session/event/inbox JSON, and
 * partial simple-launch intent hint (metadata, never executed).
 */
class VoiceLatencyTest {
    private val now = 1_700_000_000_000L

    @Test
    fun partialLaunchHintSimpleOnly() {
        assertEquals(
            "Facebook",
            VoiceIntentHintLogic.fromPartial("open Facebook")!!.target,
        )
        assertEquals(
            "Facebook",
            VoiceIntentHintLogic
                .fromPartial("please open the Facebook app")!!.target,
        )
        assertEquals(
            "Chrome",
            VoiceIntentHintLogic.fromPartial("ouvre Chrome")!!.target,
        )
        assertEquals(
            "الكاميرا",
            VoiceIntentHintLogic.fromPartial("افتح الكاميرا")!!.target,
        )
        assertEquals(
            "wifi settings",
            VoiceIntentHintLogic.fromPartial("open wifi settings")!!.target,
        )
        val json = VoiceIntentHintLogic.fromPartial("open Facebook")!!
            .toJson()
        assertEquals("launch_app", json.getString("kind"))
        assertEquals("partial", json.getString("source"))
        // Metadata only: never executable, final still required.
        assertFalse(json.getBoolean("executable"))
        assertTrue(json.getBoolean("requires_final"))

        // Not simple launches: no hint.
        for (partial in listOf(
            "open",
            "open settings and turn on wifi",
            "don't open the camera",
            "start screen control",
            "check why the clinic printer is not working",
            "open facebook and check my messages please",
            "delete that file",
            "status",
            "",
        )) {
            assertNull(partial, VoiceIntentHintLogic.fromPartial(partial))
        }
    }

    @Test
    fun sessionLatencyStampsAndDuplicateFinalDedupe() {
        val core = VoiceSessionCore()
        val record = core.start("en", "android_voice", now, id = "s-1")!!
        assertEquals(now, record.speakingAtMs)
        assertNull(record.finalAtMs)
        assertNull(record.localAckAtMs)

        core.partial(record.id, null, "open face", now + 100)
        assertEquals(now + 100, record.firstPartialAtMs)
        assertEquals("face", record.intentHint!!.target)
        core.partial(record.id, null, "open Facebook", now + 300)
        assertEquals(now + 100, record.firstPartialAtMs)
        assertEquals(now + 300, record.lastPartialAtMs)
        assertEquals("Facebook", record.intentHint!!.target)

        val (final, transitioned) = core.final(
            record.id, null, "open Facebook", null, now + 500,
        )!!
        assertTrue(transitioned)
        assertEquals(now + 500, final.finalAtMs)
        // Instant local ack lands with the final transition.
        assertEquals(now + 500, final.localAckAtMs)

        // Duplicate final (even with different text): no second
        // transition, transcript and stamps never move.
        val (again, transitionedAgain) = core.final(
            record.id, null, "open Chrome instead", null, now + 550,
        )!!
        assertFalse(transitionedAgain)
        assertEquals("open Facebook", again.finalTranscript)
        assertEquals(now + 500, again.finalAtMs)
        assertEquals(now + 500, again.localAckAtMs)

        assertTrue(core.linkInbox(record.id, "inbox-1", now + 600))
        core.markAckedByInbox("inbox-1", now + 800)
        assertEquals(now + 800, record.ackAtMs)
        // Duplicate ack never moves ack_at.
        core.markAckedByInbox("inbox-1", now + 1_000)
        assertEquals(now + 800, record.ackAtMs)

        core.markRepliedByInbox("inbox-1", "Opened Facebook.", now + 1_500)
        assertEquals(now + 1_500, record.replyAtMs)
        assertNull(record.intentHint)
        // Duplicate reply never moves reply_at.
        core.markRepliedByInbox("inbox-1", "Opened Facebook.", now + 2_000)
        assertEquals(now + 1_500, record.replyAtMs)

        // Session JSON: session_id alias, stamps, latency deltas.
        val json = record.toJson()
        assertEquals("s-1", json.getString("session_id"))
        assertTrue(json.getBoolean("local_ack"))
        assertEquals("Muse heard you", json.getString("local_ack_text"))
        for (key in listOf(
            "speaking_at", "partial_at", "first_partial_at",
            "last_partial_at", "final_at", "local_ack_at",
            "heard_at", "ack_at", "reply_at", "replied_at",
        )) {
            assertTrue(key, json.getString(key).isNotEmpty())
        }
        val latency = json.getJSONObject("latency_ms")
        assertEquals(100L, latency.getLong("speaking_to_partial_ms"))
        assertEquals(500L, latency.getLong("speaking_to_final_ms"))
        assertEquals(0L, latency.getLong("final_to_local_ack_ms"))
        assertEquals(300L, latency.getLong("final_to_ack_ms"))
        assertEquals(1_000L, latency.getLong("final_to_reply_ms"))
        assertEquals(1_500L, latency.getLong("speaking_to_reply_ms"))

        // Wait events carry the same snapshots; ack/replied
        // events carry no transcript, reply scrubs the hint.
        val events = core.waitEvents(0, 0).events
        assertEquals(
            listOf(
                "speaking", "partial", "partial", "final",
                "ack", "replied",
            ),
            events.map { it.type },
        )
        val finalEvent = events.first { it.type == "final" }.toJson()
        assertEquals("s-1", finalEvent.getString("session_id"))
        assertTrue(finalEvent.getBoolean("local_ack"))
        assertEquals(
            500L,
            finalEvent.getJSONObject("latency_ms")
                .getLong("speaking_to_final_ms"),
        )
        // Hint scrubbed from retained events once replied.
        assertTrue(finalEvent.isNull("intent_hint"))
        val repliedEvent = events.last().toJson()
        assertEquals("replied", repliedEvent.getString("type"))
        assertFalse(repliedEvent.has("transcript"))
        assertEquals(
            1_000L,
            repliedEvent.getJSONObject("latency_ms")
                .getLong("final_to_reply_ms"),
        )
    }

    @Test
    fun partialHintDroppedWhenUtteranceGrows() {
        val core = VoiceSessionCore()
        val record = core.start("en", "android_voice", now)!!
        core.partial(record.id, null, "open Facebook", now + 100)
        assertEquals("Facebook", record.intentHint!!.target)
        core.partial(
            record.id, null,
            "open Facebook and check my messages", now + 200,
        )
        assertNull(record.intentHint)
        assertTrue(record.toJson().isNull("intent_hint"))
        // Cancel also drops the hint with the transcript.
        core.partial(record.id, null, "open Chrome", now + 300)
        assertEquals("Chrome", record.intentHint!!.target)
        core.cancel(record.id, now + 400)
        assertNull(record.intentHint)
    }

    @Test
    fun inboxDedupeBySessionIdAndLatency() {
        val inbox = VoiceInboxCore()
        val hint = VoiceIntentHint(target = "Facebook")
        val (item, created) = inbox.enqueueOnce(
            "open Facebook", "en", null, "android_voice", now + 500,
            sessionId = "s-1",
            speakingAtMs = now,
            firstPartialAtMs = now + 100,
            lastPartialAtMs = now + 300,
            finalAtMs = now + 500,
            localAckAtMs = now + 500,
            intentHint = hint,
        )!!
        assertTrue(created)
        assertEquals("s-1", item.sessionId)

        // Duplicate final queues nothing, whatever text it
        // carried; the existing item comes back.
        val (again, createdAgain) = inbox.enqueueOnce(
            "open Chrome instead", "en", null, "android_voice",
            now + 900, sessionId = "s-1",
        )!!
        assertFalse(createdAgain)
        assertEquals(item.id, again.id)
        assertEquals("open Facebook", again.transcript)
        assertEquals(1, inbox.all(now + 900).size)
        assertEquals(item.id, inbox.bySessionId("s-1", now + 900)!!.id)

        // No session_id: old behaviour, each enqueue queues.
        inbox.enqueue("hello", "en", null, "android_voice", now + 950)
        inbox.enqueue("hello", "en", null, "android_voice", now + 960)
        assertEquals(3, inbox.all(now + 960).size)

        // Ack/reply stamps, first transition only.
        inbox.ack(item.id, now + 800)
        assertEquals(now + 800, item.ackAtMs)
        inbox.ack(item.id, now + 1_000)
        assertEquals(now + 800, item.ackAtMs)
        inbox.reply(item.id, "Opened Facebook.", now + 1_500)
        assertEquals(now + 1_500, item.replyAtMs)
        assertNull(item.intentHint)

        val json = item.toJson()
        assertEquals("s-1", json.getString("session_id"))
        assertTrue(json.getBoolean("local_ack"))
        assertEquals("Muse heard you", json.getString("local_ack_text"))
        for (key in listOf(
            "speaking_at", "partial_at", "final_at",
            "local_ack_at", "ack_at", "reply_at",
        )) {
            assertTrue(key, json.getString(key).isNotEmpty())
        }
        val latency = json.getJSONObject("latency_ms")
        assertEquals(500L, latency.getLong("speaking_to_final_ms"))
        assertEquals(300L, latency.getLong("final_to_ack_ms"))
        assertEquals(1_000L, latency.getLong("final_to_reply_ms"))
    }
}
