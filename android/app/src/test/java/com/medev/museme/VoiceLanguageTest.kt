package com.medev.museme

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

class VoiceLanguageTest {

    @Test
    fun normalizeAcceptsSupportedVariantsOnly() {
        assertEquals("en", VoiceLanguage.normalize("en"))
        assertEquals("fr", VoiceLanguage.normalize("fr-FR"))
        assertEquals("ar", VoiceLanguage.normalize("ar_EG"))
        assertEquals("en", VoiceLanguage.normalize("EN"))
        assertEquals("fr", VoiceLanguage.normalize(" fr "))
        assertNull(VoiceLanguage.normalize("de"))
        assertNull(VoiceLanguage.normalize("es-ES"))
        assertNull(VoiceLanguage.normalize(""))
        assertNull(VoiceLanguage.normalize(null))
    }

    @Test
    fun storedChoicePinsLanguageOverLocale() {
        // The pinned choice wins even when the phone locale differs.
        assertEquals("ar", VoiceLanguage.resolve("ar", "fr"))
        assertEquals("fr", VoiceLanguage.resolve("fr", "en"))
        assertEquals("en", VoiceLanguage.resolve("en", "ar"))
    }

    @Test
    fun defaultFromLocaleThenEnglish() {
        assertEquals("fr", VoiceLanguage.resolve(null, "fr"))
        assertEquals("ar", VoiceLanguage.resolve(null, "ar"))
        assertEquals("en", VoiceLanguage.resolve(null, "en"))
        // Unsupported locale: English, never a guess.
        assertEquals("en", VoiceLanguage.resolve(null, "de"))
        assertEquals("en", VoiceLanguage.resolve(null, null))
        // Corrupt stored value falls back instead of breaking voice.
        assertEquals("fr", VoiceLanguage.resolve("xx", "fr"))
        assertEquals("en", VoiceLanguage.resolve("xx", "de"))
    }

    @Test
    fun engineLanguageCodes() {
        assertEquals("en", VoiceLanguage.whisperCode("en"))
        assertEquals("fr", VoiceLanguage.whisperCode("fr"))
        assertEquals("ar", VoiceLanguage.whisperCode("ar"))
        assertEquals("en", VoiceLanguage.whisperCode("de"))

        assertEquals("en-US", VoiceLanguage.recognizerTag("en"))
        assertEquals("fr-FR", VoiceLanguage.recognizerTag("fr"))
        // Region-free so any Arabic offline pack matches.
        assertEquals("ar", VoiceLanguage.recognizerTag("ar"))
    }

    @Test
    fun labels() {
        assertEquals("EN", VoiceLanguage.shortLabel("en"))
        assertEquals("FR", VoiceLanguage.shortLabel("fr"))
        assertEquals("AR", VoiceLanguage.shortLabel("ar"))
        assertEquals("English", VoiceLanguage.displayName("en"))
        assertEquals("Français", VoiceLanguage.displayName("fr"))
        assertEquals("العربية", VoiceLanguage.displayName("ar"))
    }
}
