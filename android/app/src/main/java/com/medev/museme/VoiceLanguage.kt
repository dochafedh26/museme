package com.medev.museme

/**
 * Pinned voice language (v0.3.2): English, French or Arabic.
 *
 * The language is chosen explicitly in the voice card and
 * persisted (SharedPreferences key `voice_language`, see Prefs)
 * instead of silently following the phone locale: whisper tiny
 * and on-device recognizers both do noticeably worse when they
 * have to guess, and a command language that changes with the
 * system locale is a surprise. Default for a fresh install: the
 * phone locale when it is one of the three, else English.
 *
 * Pure logic, JVM unit-testable.
 */
object VoiceLanguage {
    const val EN = "en"
    const val FR = "fr"
    const val AR = "ar"

    val SUPPORTED: List<String> = listOf(EN, FR, AR)

    /** "fr-FR" / "ar_EG" / "EN" -> "fr" / "ar" / "en"; null when
     *  the input is empty or not a supported language. */
    fun normalize(code: String?): String? {
        if (code.isNullOrBlank()) return null
        val base = code.trim().lowercase()
            .substringBefore('-').substringBefore('_')
        return if (base in SUPPORTED) base else null
    }

    /**
     * Effective language: the stored choice when valid, else the
     * locale language when supported, else English.
     */
    fun resolve(stored: String?, localeLanguage: String?): String =
        normalize(stored) ?: normalize(localeLanguage) ?: EN

    fun displayName(code: String): String = when (normalize(code)) {
        FR -> "Français"
        AR -> "العربية"
        else -> "English"
    }

    /** Short selector label: EN / FR / AR. */
    fun shortLabel(code: String): String =
        (normalize(code) ?: EN).uppercase()

    /**
     * BCP-47 tag for SpeechRecognizer EXTRA_LANGUAGE. Arabic is
     * left region-free ("ar") so any installed Arabic offline pack
     * matches; English/French use the most widely shipped packs.
     */
    fun recognizerTag(code: String): String = when (normalize(code)) {
        FR -> "fr-FR"
        AR -> "ar"
        else -> "en-US"
    }

    /** whisper.cpp language code: the bare ISO code. */
    fun whisperCode(code: String): String = normalize(code) ?: EN
}
