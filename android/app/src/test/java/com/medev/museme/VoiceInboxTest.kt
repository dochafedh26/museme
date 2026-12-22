package com.medev.museme

import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class VoiceInboxTest {
    private val now = 1_700_000_000_000L

    private fun enqueue(
        inbox: VoiceInboxCore,
        text: String = "open wifi settings",
        at: Long = now,
    ): VoiceItem = inbox.enqueue(text, "en", null, "android_voice", at)!!

    @Test
    fun onlyObviousFastPathRunsLocally() {
        for (utterance in listOf(
            "status", "pause agent", "stop screen control",
            "arrête le contrôle", "الحالة",
        )) {
            assertTrue(
                utterance,
                VoiceRouter.route(utterance) is VoiceRouter.Route.FastPath,
            )
        }
        // Confidence-gated: a low-confidence "pause" is forwarded,
        // never run locally on a guess.
        assertTrue(
            VoiceRouter.route("pause agent", 0.2f)
                is VoiceRouter.Route.Forward,
        )
    }

    @Test
    fun everythingElseForwardsToClaude() {
        for (utterance in listOf(
            "can you check why the clinic printer is not working",
            "open settings and turn on wifi please",
            "type hello Hafedh into the message",
            "resume agent",
            "start screen control",
            "delete that file",
            "approve this request",
            "don't pause, instead open the camera",
            "شنو أخبار الطقس اليوم",
            "dis-moi ce que tu vois sur l'écran",
            "screenshot and also status",
        )) {
            val route = VoiceRouter.route(utterance)
            assertTrue(utterance, route is VoiceRouter.Route.Forward)
            assertEquals(
                utterance,
                (route as VoiceRouter.Route.Forward).transcript,
            )
        }
        assertTrue(VoiceRouter.route("  ") is VoiceRouter.Route.Empty)
    }

    @Test
    fun pendingWorkingRepliedDeleted() {
        val events = mutableListOf<String>()
        val inbox = VoiceInboxCore { e, d, r -> events.add("$e $d $r") }
        val item = enqueue(inbox)
        assertEquals(VoiceItemState.PENDING, item.status)
        assertEquals(1, inbox.pending(now).size)
        // Polling never acks.
        assertEquals(1, inbox.pending(now).size)
        assertEquals(VoiceItemState.PENDING, item.status)

        // Ack = claim, idempotent.
        val acked = inbox.ack(item.id, now + 1)!!
        assertEquals(VoiceItemState.WORKING, acked.status)
        assertEquals(0, inbox.pending(now + 1).size)
        assertEquals(
            VoiceItemState.WORKING,
            inbox.ack(item.id, now + 2)!!.status,
        )

        // Reply deletes the transcript immediately.
        val replied = inbox.reply(item.id, "Opened Wi-Fi settings.", now + 3)!!
        assertEquals(VoiceItemState.REPLIED, replied.status)
        assertEquals("", replied.transcript)
        assertEquals("Opened Wi-Fi settings.", replied.reply)
        assertEquals(1, inbox.replies(now + 3).size)

        // Delivered deletes the item.
        assertTrue(inbox.delivered(item.id, now + 4))
        assertTrue(inbox.all(now + 4).isEmpty())
        assertFalse(inbox.delivered(item.id, now + 4))
        // Audit never contains transcript/reply text.
        assertTrue(events.none { it.contains("wifi", ignoreCase = true) })
        assertTrue(events.all { it.contains("transcript_sha256=") })
    }

    @Test
    fun cancelOneAndAll() {
        val inbox = VoiceInboxCore()
        val a = enqueue(inbox, "first")
        enqueue(inbox, "second")
        assertEquals(1, inbox.cancel(a.id, all = false, nowMs = now))
        assertEquals(1, inbox.all(now).size)
        assertEquals(1, inbox.cancel(null, all = true, nowMs = now))
        assertTrue(inbox.all(now).isEmpty())
        assertEquals(0, inbox.cancel("missing", all = false, nowMs = now))
    }

    @Test
    fun expiry30MinRenewedPerState() {
        val inbox = VoiceInboxCore()
        val item = enqueue(inbox)
        assertEquals(now + VoiceInbox.EXPIRY_MS, item.expiresAtMs())
        assertEquals(1, inbox.all(now + VoiceInbox.EXPIRY_MS - 1).size)

        // Ack renews expiry from the state change.
        inbox.ack(item.id, now + 10 * 60_000)
        assertEquals(
            now + 10 * 60_000 + VoiceInbox.EXPIRY_MS,
            item.expiresAtMs(),
        )
        assertEquals(
            1,
            inbox.all(now + VoiceInbox.EXPIRY_MS + 1).size,
        )
        // Reply renews again.
        val replyAt = now + 20 * 60_000
        inbox.reply(item.id, "Done.", replyAt)
        assertEquals(replyAt + VoiceInbox.EXPIRY_MS, item.expiresAtMs())
        assertTrue(inbox.all(replyAt + VoiceInbox.EXPIRY_MS).isEmpty())
    }

    @Test
    fun caps() {
        val inbox = VoiceInboxCore()
        repeat(VoiceInbox.MAX_ITEMS + 3) { i ->
            enqueue(inbox, "request $i", now + i)
        }
        assertEquals(VoiceInbox.MAX_ITEMS, inbox.all(now).size)
        // Transcript/reply hard caps: 2000 chars.
        assertNull(
            inbox.enqueue(
                "x".repeat(2001), "en", null, "android_voice", now,
            ),
        )
        val item = enqueue(inbox, "x".repeat(2000))
        assertNull(inbox.reply(item.id, "y".repeat(2001), now))
        assertEquals(
            VoiceItemState.REPLIED,
            inbox.reply(item.id, "y".repeat(2000), now)!!.status,
        )
        assertNull(inbox.enqueue("   ", "en", null, "android_voice", now))
    }

    @Test
    fun wireJsonExactShape() {
        val inbox = VoiceInboxCore()
        val item = inbox.enqueue(
            "افتح الإعدادات", "ar", 0.9f, "android_voice", now,
        )!!
        val json: JSONObject = item.toJson()
        assertEquals(item.id, json.getString("id"))
        assertEquals("افتح الإعدادات", json.getString("transcript"))
        assertEquals("ar", json.getString("language"))
        assertEquals(0.9, json.getDouble("confidence"), 0.001)
        assertEquals("android_voice", json.getString("source"))
        assertEquals("pending", json.getString("status"))
        assertTrue(json.getString("created_at").isNotEmpty())
        assertTrue(json.getString("expires_at").isNotEmpty())
        assertFalse(json.has("reply"))

        inbox.ack(item.id, now + 1)
        inbox.reply(item.id, "تم فتح الإعدادات", now + 2)
        val replied = item.toJson()
        assertEquals("replied", replied.getString("status"))
        assertEquals("", replied.getString("transcript"))
        assertEquals("تم فتح الإعدادات", replied.getString("reply"))

        // No confidence -> JSON null, key still present.
        val noConf = enqueue(inbox, "hello")
        assertTrue(noConf.toJson().isNull("confidence"))
    }
}
