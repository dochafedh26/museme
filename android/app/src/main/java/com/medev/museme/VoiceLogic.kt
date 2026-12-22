package com.medev.museme

import java.text.Normalizer
import java.util.Locale

/**
 * Pure voice-command logic (no Android APIs, JVM unit-testable):
 * transcript -> one allowlisted intent, or a denial.
 *
 * Safety contract, mirroring the Windows voice design:
 *  - Voice is INPUT ONLY. It can never approve a consent card,
 *    run a shell/elevated command, delete anything, unlock the
 *    phone or grant a permission. Such phrases are [VoiceParse.Denied]
 *    with kind "forbidden", even if they also contain a valid phrase.
 *  - Exactly one intent must match. Zero matches = unknown,
 *    several = ambiguous; both are denied, never guessed.
 *  - Low recognizer confidence is denied. (On-device recognizers
 *    often report no confidence at all; absence is allowed because
 *    every non-trivial action still needs the confirmation card.)
 *  - Negated commands ("don't pause", "ne reprends pas") are denied.
 *  - Dictated payloads ("type …", "copy to clipboard …") keep the
 *    ORIGINAL transcript text (accents/Arabic intact) and are only
 *    ever executed after a confirmation card showing that exact text.
 *
 * Phrases cover English, French and Arabic. Matching is done on a
 * normalized form (lowercase, diacritics stripped, Arabic letter
 * variants unified, punctuation -> space) with word boundaries.
 */
enum class VoiceApp(val displayName: String) {
    SETTINGS("Settings"),
    BROWSER("Browser"),
    CHROME("Chrome"),
    FILES("Files"),
    CAMERA("Camera"),
    CLOCK("Clock"),
    CALCULATOR("Calculator"),
    NOTES("Notes"),
}

sealed class VoiceIntent {
    /** Stable audit name; never contains dictated text. */
    abstract val auditName: String

    /** Human description for the confirmation card. */
    abstract val description: String

    object Status : VoiceIntent() {
        override val auditName = "status"
        override val description = "Show agent status"
    }

    object PauseAgent : VoiceIntent() {
        override val auditName = "pause_agent"
        override val description = "Pause the agent (status only; stops screen control)"
    }

    object ResumeAgent : VoiceIntent() {
        override val auditName = "resume_agent"
        override val description = "Resume the agent (paired Muse can send requests again)"
    }

    object StopControl : VoiceIntent() {
        override val auditName = "stop_control"
        override val description = "Stop the screen-control session"
    }

    object StartControl : VoiceIntent() {
        override val auditName = "start_control"
        override val description =
            "Start a screen-control session (still needs the consent card " +
                "and Android's screen-capture dialog; voice never approves them)"
    }

    object Screenshot : VoiceIntent() {
        override val auditName = "screenshot"
        override val description =
            "Take a screenshot (only during an active, consented control session)"
    }

    data class OpenApp(val app: VoiceApp) : VoiceIntent() {
        override val auditName = "open_app:${app.name.lowercase(Locale.US)}"
        override val description = "Open ${app.displayName}"
    }

    data class TypeText(val text: String) : VoiceIntent() {
        override val auditName = "type_text"
        override val description = "Type this exact text into the focused field"
    }

    data class ClipboardSet(val text: String) : VoiceIntent() {
        override val auditName = "clipboard_set"
        override val description = "Put this exact text on the clipboard"
    }
}

sealed class VoiceParse {
    data class Intent(
        val intent: VoiceIntent,
        val requiresConfirmation: Boolean,
    ) : VoiceParse()

    /** [kind]: unknown | ambiguous | forbidden | low_confidence | negated | empty */
    data class Denied(val kind: String, val reason: String) : VoiceParse()
}

/**
 * Which intents may run straight from the transcript and which need
 * the on-screen confirmation card (heard text + intent) first.
 * Read-only and safety-reducing actions (status, pause, stop
 * control) run immediately; anything that re-enables access, opens
 * something, captures the screen or injects text confirms first.
 */
object VoiceConfirmationPolicy {
    fun requiresConfirmation(intent: VoiceIntent): Boolean = when (intent) {
        VoiceIntent.Status,
        VoiceIntent.PauseAgent,
        VoiceIntent.StopControl,
        -> false
        VoiceIntent.ResumeAgent,
        VoiceIntent.StartControl,
        VoiceIntent.Screenshot,
        is VoiceIntent.OpenApp,
        is VoiceIntent.TypeText,
        is VoiceIntent.ClipboardSet,
        -> true
    }
}

/**
 * Audit redaction: intent + transcript length + SHA-256 only.
 * Raw audio is never stored anywhere; the raw transcript is shown
 * on the confirmation card but never written to the audit log.
 */
object VoiceAudit {
    fun detail(intentName: String, transcript: String): String =
        "intent=$intentName transcript_len=${transcript.length} " +
            "transcript_sha256=${Proto.sha256Hex(transcript.toByteArray(Charsets.UTF_8))}"
}

object VoiceParser {
    /** Below this recognizer confidence the command is denied. */
    const val MIN_CONFIDENCE = 0.55f

    fun parse(transcript: String, confidence: Float? = null): VoiceParse {
        val original = transcript.trim()
        if (original.isEmpty()) {
            return VoiceParse.Denied("empty", "I didn't hear anything.")
        }
        if (confidence != null && confidence < MIN_CONFIDENCE) {
            return VoiceParse.Denied(
                "low_confidence",
                "That wasn't clear enough to act on. Please try again.",
            )
        }
        val norm = Normalized.of(original).trimmed().withoutFillers()
        if (norm.text.isEmpty()) {
            return VoiceParse.Denied("empty", "I didn't hear a command.")
        }

        // Dictation first: the payload is text to type/copy, so words
        // like "delete" inside it are content, not commands. The
        // confirmation card shows the exact payload before anything
        // happens.
        dictationIntent(original, norm)?.let { intent ->
            return VoiceParse.Intent(
                intent, VoiceConfirmationPolicy.requiresConfirmation(intent),
            )
        }

        if (FORBIDDEN.any { norm.containsPhrase(it) }) {
            return VoiceParse.Denied(
                "forbidden",
                "Voice can't approve requests, run commands, delete, " +
                    "install, unlock or elevate. Use the app for that.",
            )
        }
        if (NEGATIONS.any { norm.containsPhrase(it) }) {
            return VoiceParse.Denied(
                "negated",
                "That sounded like a negated command, so I did nothing.",
            )
        }

        val matched = linkedSetOf<VoiceIntent>()
        for ((intent, phrases) in PHRASES) {
            if (phrases.any { norm.containsPhrase(it) }) matched.add(intent)
        }
        for ((intent, phrases) in EXACT_PHRASES) {
            if (norm.text in phrases) matched.add(intent)
        }
        openAppIntent(norm)?.let { matched.addAll(it) }

        return when {
            matched.isEmpty() -> VoiceParse.Denied(
                "unknown",
                "I don't know that command. Try \"status\", \"pause agent\", " +
                    "\"open settings\", \"type …\" or \"copy to clipboard …\".",
            )
            matched.size > 1 -> VoiceParse.Denied(
                "ambiguous",
                "That matched more than one command " +
                    "(${matched.joinToString(", ") { it.auditName }}), " +
                    "so I did nothing. Say one command at a time.",
            )
            else -> {
                val intent = matched.single()
                VoiceParse.Intent(
                    intent, VoiceConfirmationPolicy.requiresConfirmation(intent),
                )
            }
        }
    }

    // --- Dictation ("type …" / "copy to clipboard …") -----------------

    private fun dictationIntent(original: String, norm: Normalized): VoiceIntent? {
        for ((prefix, isClipboard) in DICTATION_PREFIXES) {
            if (!norm.text.startsWith("$prefix ")) continue
            var start = prefix.length
            while (start < norm.text.length && norm.text[start] == ' ') start++
            if (start >= norm.text.length) return null // prefix only, no payload
            val payload = original.substring(norm.map[start])
                .trim()
                .trim('"', '“', '”', '«', '»', '\'')
                .trim()
            if (payload.isEmpty()) return null
            return if (isClipboard) {
                VoiceIntent.ClipboardSet(payload)
            } else {
                VoiceIntent.TypeText(payload)
            }
        }
        return null
    }

    // --- Open allowlisted app ------------------------------------------

    /** Returns the matched OpenApp intents (0, 1 or several). */
    private fun openAppIntent(norm: Normalized): List<VoiceIntent>? {
        if (OPEN_VERBS.none { norm.containsPhrase(it) }) return null
        val apps = APP_NAMES.entries
            .filter { (_, names) -> names.any { norm.containsPhrase(it) } }
            .map { VoiceIntent.OpenApp(it.key) }
        return apps.ifEmpty { null }
    }

    // --- Phrase tables (written naturally; normalized at init) ---------

    private fun phrases(vararg raw: String): List<String> =
        raw.map { Normalized.normalize(it).trim() }.filter { it.isNotEmpty() }

    private val PHRASES: List<Pair<VoiceIntent, List<String>>> = listOf(
        VoiceIntent.Status to phrases(
            "status", "agent status", "what is the status", "what's the status",
            "statut", "état de l'agent", "quel est le statut", "état",
            "الحالة", "ما الحالة", "حالة الوكيل", "ما هي الحالة",
        ),
        VoiceIntent.PauseAgent to phrases(
            "pause agent", "pause the agent", "pause museme", "pause muse",
            "mets en pause", "mettre en pause", "pause l'agent",
            "إيقاف مؤقت", "أوقف الوكيل مؤقتا", "أوقف مؤقتا", "اوقف الوكيل",
        ),
        VoiceIntent.ResumeAgent to phrases(
            "resume agent", "resume the agent", "resume museme", "unpause",
            "reprends l'agent", "reprendre l'agent", "relance l'agent",
            "réactive l'agent",
            "استأنف الوكيل", "استأنف", "استئناف الوكيل",
        ),
        VoiceIntent.StopControl to phrases(
            "stop screen control", "stop control", "stop the control session",
            "end control session", "end screen control",
            "arrête le contrôle d'écran", "arrête le contrôle",
            "stop contrôle", "termine le contrôle",
            "أوقف التحكم بالشاشة", "أوقف التحكم", "انه التحكم",
        ),
        VoiceIntent.StartControl to phrases(
            "start screen control", "start control", "begin control session",
            "start a control session",
            "démarre le contrôle d'écran", "lance le contrôle d'écran",
            "démarre le contrôle", "lance le contrôle",
            "ابدأ التحكم بالشاشة", "ابدأ التحكم",
        ),
        VoiceIntent.Screenshot to phrases(
            "screenshot", "take a screenshot", "take screenshot",
            "capture d'écran", "fais une capture d'écran", "capture ecran",
            "لقطة شاشة", "التقط لقطة شاشة", "خذ لقطة شاشة", "لقطة الشاشة",
        ),
    )

    /** Bare words that only count as the whole utterance. */
    private val EXACT_PHRASES: List<Pair<VoiceIntent, List<String>>> = listOf(
        VoiceIntent.PauseAgent to phrases("pause"),
        VoiceIntent.ResumeAgent to phrases("resume", "reprends"),
        VoiceIntent.Status to phrases("status", "statut", "الحالة"),
    )

    private val OPEN_VERBS = phrases(
        "open", "launch", "start",
        "ouvre", "ouvrir", "lance", "démarre",
        "افتح", "شغل", "ابدأ",
    )

    private val APP_NAMES: Map<VoiceApp, List<String>> = mapOf(
        VoiceApp.SETTINGS to phrases(
            "settings", "réglages", "paramètres", "الإعدادات", "اعدادات",
        ),
        VoiceApp.BROWSER to phrases(
            "browser", "navigateur", "المتصفح", "متصفح",
        ),
        VoiceApp.CHROME to phrases(
            "chrome", "كروم",
        ),
        VoiceApp.FILES to phrases(
            "files", "fichiers", "الملفات", "ملفات",
        ),
        VoiceApp.CAMERA to phrases(
            "camera", "caméra", "appareil photo", "الكاميرا", "كاميرا",
        ),
        VoiceApp.CLOCK to phrases(
            "clock", "alarm", "horloge", "réveil", "الساعة", "ساعة", "المنبه",
        ),
        VoiceApp.CALCULATOR to phrases(
            "calculator", "calculatrice", "الآلة الحاسبة", "الحاسبة", "حاسبة",
        ),
        VoiceApp.NOTES to phrases(
            "notes", "note", "الملاحظات", "ملاحظات", "المفكرة",
        ),
    )

    /** Longest prefix first so "type this …" beats "type …". */
    private val DICTATION_PREFIXES: List<Pair<String, Boolean>> = listOf(
        "copy to the clipboard" to true,
        "copy to clipboard" to true,
        "set the clipboard to" to true,
        "set clipboard to" to true,
        "put on the clipboard" to true,
        "put on clipboard" to true,
        "copie dans le presse-papiers" to true,
        "copier dans le presse-papiers" to true,
        "mets dans le presse-papiers" to true,
        "انسخ إلى الحافظة" to true,
        "انسخ للحافظة" to true,
        "ضع في الحافظة" to true,
        "clipboard" to true,
        "type this" to false,
        "write this" to false,
        "écris ceci" to false,
        "اكتب هذا" to false,
        "type" to false,
        "write" to false,
        "dictate" to false,
        "écris" to false,
        "tape" to false,
        "dicte" to false,
        "اكتب" to false,
    ).map { (raw, isClipboard) -> Normalized.normalize(raw).trim() to isClipboard }
        .sortedByDescending { it.first.length }

    private val FORBIDDEN = phrases(
        // Approve / grant by voice: never.
        "approve", "allow", "grant", "authorize", "authorise", "yes do it",
        "approuve", "autorise", "accepte la demande",
        "وافق", "اسمح", "اقبل الطلب",
        // Shell / elevation.
        "shell", "terminal", "command", "execute", "run this", "sudo",
        "root", "admin", "administrator", "elevate",
        "commande", "exécute", "administrateur",
        "نفذ", "صلاحيات المسؤول",
        // Delete / install / unlock / disable security.
        "delete", "remove", "erase", "wipe", "uninstall", "install",
        "unlock", "disable", "turn off security",
        "supprime", "efface", "désinstalle", "installe", "déverrouille",
        "désactive",
        "احذف", "امسح", "ثبت التطبيق", "الغ التثبيت", "افتح القفل", "عطل",
    )

    private val NEGATIONS = phrases(
        "don't", "do not", "never",
        "ne pas", "n'arrête pas", "ne reprends pas", "ne lance pas",
        "لا", "لن", "لم",
    )

    private val FILLERS = phrases(
        "please", "muse", "museme", "medev",
        "s'il te plaît", "s'il vous plaît",
        "من فضلك", "لو سمحت",
    )

    /**
     * Normalized text plus, for each normalized char, the index of
     * the original char it came from (for payload extraction).
     */
    internal class Normalized(val text: String, val map: IntArray) {
        fun containsPhrase(phrase: String): Boolean =
            phrase.isNotEmpty() && " $text ".contains(" $phrase ")

        fun trimmed(): Normalized {
            var start = 0
            var end = text.length
            while (start < end && text[start] == ' ') start++
            while (end > start && text[end - 1] == ' ') end--
            return Normalized(text.substring(start, end), map.copyOfRange(start, end))
        }

        fun withoutFillers(): Normalized {
            var current = this
            var changed = true
            while (changed) {
                changed = false
                for (filler in FILLERS) {
                    if (current.text == filler) {
                        return Normalized("", IntArray(0))
                    }
                    if (current.text.startsWith("$filler ")) {
                        val cut = filler.length + 1
                        current = Normalized(
                            current.text.substring(cut),
                            current.map.copyOfRange(cut, current.map.size),
                        ).trimmed()
                        changed = true
                    }
                }
            }
            return current
        }

        companion object {
            fun of(original: String): Normalized {
                val sb = StringBuilder()
                val map = mutableListOf<Int>()
                for ((index, ch) in original.withIndex()) {
                    for (out in normalizeChar(ch)) {
                        sb.append(out)
                        map.add(index)
                    }
                }
                return Normalized(sb.toString(), map.toIntArray())
            }

            fun normalize(raw: String): String = of(raw).text

            private fun normalizeChar(ch: Char): String {
                // Arabic: drop vowel marks/tatweel, unify variants.
                when (ch) {
                    'ـ', 'ٰ' -> return ""
                    in 'ً'..'ٟ' -> return ""
                    'أ', 'إ', 'آ' -> return "ا"
                    'ة' -> return "ه"
                    'ى', 'ئ' -> return "ي"
                    'ؤ' -> return "و"
                    'œ', 'Œ' -> return "oe"
                    'æ', 'Æ' -> return "ae"
                }
                if (!ch.isLetterOrDigit()) return " "
                val lowered = ch.lowercaseChar().toString()
                val decomposed = Normalizer.normalize(lowered, Normalizer.Form.NFD)
                val sb = StringBuilder()
                for (c in decomposed) {
                    if (Character.getType(c) != Character.NON_SPACING_MARK.toInt()) {
                        sb.append(c)
                    }
                }
                return if (sb.isEmpty()) " " else sb.toString()
            }
        }
    }
}
