package com.medev.museme

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class VoiceLogicTest {

    private fun intentOf(transcript: String, confidence: Float? = null): VoiceIntent =
        when (val parsed = VoiceParser.parse(transcript, confidence)) {
            is VoiceParse.Intent -> parsed.intent
            is VoiceParse.Denied -> throw AssertionError(
                "expected intent for \"$transcript\", denied: " +
                    "${parsed.kind} ${parsed.reason}",
            )
        }

    private fun deniedKind(transcript: String, confidence: Float? = null): String =
        when (val parsed = VoiceParser.parse(transcript, confidence)) {
            is VoiceParse.Denied -> parsed.kind
            is VoiceParse.Intent -> throw AssertionError(
                "expected denial for \"$transcript\", got ${parsed.intent}",
            )
        }

    // --- English --------------------------------------------------------

    @Test
    fun englishIntents() {
        assertEquals(VoiceIntent.Status, intentOf("status"))
        assertEquals(VoiceIntent.Status, intentOf("what's the status"))
        assertEquals(VoiceIntent.PauseAgent, intentOf("pause agent"))
        assertEquals(VoiceIntent.PauseAgent, intentOf("pause"))
        assertEquals(VoiceIntent.ResumeAgent, intentOf("resume agent"))
        assertEquals(VoiceIntent.StopControl, intentOf("stop screen control"))
        assertEquals(VoiceIntent.StartControl, intentOf("start screen control"))
        assertEquals(VoiceIntent.Screenshot, intentOf("take a screenshot"))
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.SETTINGS), intentOf("open settings"),
        )
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.CHROME), intentOf("open Chrome"),
        )
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.BROWSER), intentOf("open the browser"),
        )
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.FILES), intentOf("open files"),
        )
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.CAMERA), intentOf("launch camera"),
        )
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.CLOCK), intentOf("open clock"),
        )
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.CALCULATOR),
            intentOf("launch calculator"),
        )
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.NOTES), intentOf("open notes"),
        )
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.SETTINGS),
            intentOf("please open settings"),
        )
    }

    @Test
    fun englishDictationKeepsExactText() {
        assertEquals(
            VoiceIntent.TypeText("Hello Hafedh, see you at 5"),
            intentOf("type Hello Hafedh, see you at 5"),
        )
        assertEquals(
            VoiceIntent.ClipboardSet("rendezvous à 17h"),
            intentOf("copy to clipboard rendezvous à 17h"),
        )
        // Forbidden words inside a dictation payload are content,
        // not commands; the confirmation card shows the exact text.
        assertEquals(
            VoiceIntent.TypeText("delete this later"),
            intentOf("type delete this later"),
        )
    }

    // --- French -----------------------------------------------------------

    @Test
    fun frenchIntents() {
        assertEquals(VoiceIntent.Status, intentOf("quel est le statut"))
        assertEquals(VoiceIntent.PauseAgent, intentOf("mets en pause"))
        assertEquals(VoiceIntent.ResumeAgent, intentOf("reprends l'agent"))
        assertEquals(
            VoiceIntent.StopControl, intentOf("arrête le contrôle d'écran"),
        )
        assertEquals(
            VoiceIntent.StartControl, intentOf("lance le contrôle d'écran"),
        )
        assertEquals(
            VoiceIntent.Screenshot, intentOf("fais une capture d'écran"),
        )
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.SETTINGS),
            intentOf("ouvre les paramètres"),
        )
        // Accents/case from the recognizer must not matter.
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.SETTINGS),
            intentOf("OUVRE LES PARAMETRES"),
        )
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.CAMERA),
            intentOf("ouvre l'appareil photo"),
        )
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.CALCULATOR),
            intentOf("ouvre la calculatrice"),
        )
        assertEquals(
            VoiceIntent.TypeText("bonjour à demain"),
            intentOf("écris bonjour à demain"),
        )
        assertEquals(
            VoiceIntent.ClipboardSet("numéro 42"),
            intentOf("copie dans le presse-papiers numéro 42"),
        )
    }

    // --- Arabic -------------------------------------------------------------

    @Test
    fun arabicIntents() {
        assertEquals(VoiceIntent.Status, intentOf("ما الحالة"))
        assertEquals(VoiceIntent.PauseAgent, intentOf("أوقف الوكيل مؤقتا"))
        assertEquals(VoiceIntent.ResumeAgent, intentOf("استأنف الوكيل"))
        assertEquals(
            VoiceIntent.StopControl, intentOf("أوقف التحكم بالشاشة"),
        )
        assertEquals(
            VoiceIntent.StartControl, intentOf("ابدأ التحكم بالشاشة"),
        )
        assertEquals(VoiceIntent.Screenshot, intentOf("التقط لقطة شاشة"))
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.SETTINGS), intentOf("افتح الإعدادات"),
        )
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.SETTINGS),
            intentOf("من فضلك افتح الإعدادات"),
        )
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.CAMERA), intentOf("افتح الكاميرا"),
        )
        assertEquals(
            VoiceIntent.OpenApp(VoiceApp.CALCULATOR),
            intentOf("افتح الآلة الحاسبة"),
        )
        assertEquals(
            VoiceIntent.TypeText("مرحبا بالعالم"),
            intentOf("اكتب مرحبا بالعالم"),
        )
        assertEquals(
            VoiceIntent.ClipboardSet("اجتماع غدا"),
            intentOf("انسخ إلى الحافظة اجتماع غدا"),
        )
    }

    // --- Denials --------------------------------------------------------------

    @Test
    fun ambiguousAndUnknownAreDenied() {
        assertEquals(
            "ambiguous", deniedKind("pause agent and resume agent"),
        )
        assertEquals("ambiguous", deniedKind("open settings and camera"))
        assertEquals("unknown", deniedKind("stop"))
        assertEquals("unknown", deniedKind("open the thing"))
        assertEquals("unknown", deniedKind("play some music"))
        assertEquals("empty", deniedKind("   "))
        assertEquals("negated", deniedKind("don't pause agent"))
    }

    @Test
    fun forbiddenIsAlwaysDenied() {
        // Voice never approves, runs commands, deletes, installs,
        // unlocks or elevates — in any language.
        assertEquals("forbidden", deniedKind("approve this request"))
        assertEquals("forbidden", deniedKind("yes do it"))
        assertEquals("forbidden", deniedKind("run shell command"))
        assertEquals("forbidden", deniedKind("delete my files"))
        assertEquals("forbidden", deniedKind("unlock the phone"))
        assertEquals("forbidden", deniedKind("install this app"))
        assertEquals(
            "forbidden", deniedKind("ouvre les paramètres et supprime tout"),
        )
        assertEquals("forbidden", deniedKind("احذف الملفات"))
        assertEquals("forbidden", deniedKind("وافق على الطلب"))
    }

    @Test
    fun lowConfidenceIsDenied() {
        assertEquals("low_confidence", deniedKind("status", 0.3f))
        assertEquals(
            "low_confidence",
            deniedKind("open settings", VoiceParser.MIN_CONFIDENCE - 0.01f),
        )
        // No score reported (common on-device) and high scores pass;
        // the confirmation card still guards non-trivial actions.
        assertEquals(VoiceIntent.Status, intentOf("status", null))
        assertEquals(VoiceIntent.Status, intentOf("status", 0.9f))
    }

    // --- Confirmation policy ---------------------------------------------------

    @Test
    fun confirmationPolicy() {
        // Read-only / safety-reducing: immediate.
        assertFalse(VoiceConfirmationPolicy.requiresConfirmation(VoiceIntent.Status))
        assertFalse(
            VoiceConfirmationPolicy.requiresConfirmation(VoiceIntent.PauseAgent),
        )
        assertFalse(
            VoiceConfirmationPolicy.requiresConfirmation(VoiceIntent.StopControl),
        )
        // Everything else confirms with heard text + intent first.
        assertTrue(
            VoiceConfirmationPolicy.requiresConfirmation(VoiceIntent.ResumeAgent),
        )
        assertTrue(
            VoiceConfirmationPolicy.requiresConfirmation(VoiceIntent.StartControl),
        )
        assertTrue(
            VoiceConfirmationPolicy.requiresConfirmation(VoiceIntent.Screenshot),
        )
        assertTrue(
            VoiceConfirmationPolicy.requiresConfirmation(
                VoiceIntent.OpenApp(VoiceApp.SETTINGS),
            ),
        )
        assertTrue(
            VoiceConfirmationPolicy.requiresConfirmation(
                VoiceIntent.TypeText("hello"),
            ),
        )
        assertTrue(
            VoiceConfirmationPolicy.requiresConfirmation(
                VoiceIntent.ClipboardSet("hello"),
            ),
        )
        // Parser surfaces the same policy.
        val parsed = VoiceParser.parse("type hello")
        assertTrue(parsed is VoiceParse.Intent && parsed.requiresConfirmation)
    }

    // --- Audit redaction ---------------------------------------------------------

    @Test
    fun auditDetailNeverContainsTranscript() {
        val transcript = "type my secret dictated words"
        val detail = VoiceAudit.detail("type_text", transcript)
        assertFalse(detail.contains("secret"))
        assertFalse(detail.contains("dictated"))
        assertTrue(detail.contains("intent=type_text"))
        assertTrue(detail.contains("transcript_len=${transcript.length}"))
        assertTrue(
            detail.contains(
                "transcript_sha256=" +
                    Proto.sha256Hex(transcript.toByteArray(Charsets.UTF_8)),
            ),
        )
    }
}
