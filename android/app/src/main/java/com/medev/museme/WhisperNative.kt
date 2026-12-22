package com.medev.museme

/**
 * JNI bridge to the bundled whisper.cpp engine
 * (libmuseme_whisper.so, built from the native sources).
 *
 * whisper.cpp and the Whisper model are MIT-licensed; see
 * android/README.md. Recognition is fully on-device: the model
 * file lives in app-private storage ([WhisperModelManager]) and
 * audio is handed over in memory only, never stored or sent.
 *
 * [available] is false when the native library is missing or
 * fails to load (e.g. an APK built without the .so): voice then
 * falls back to the system on-device recognizer, or refuses with
 * a clear message — it never crashes and never uses the cloud.
 */
object WhisperNative {
    /** True when libmuseme_whisper loaded. When false, voice
     *  falls back to the system recognizer or refuses with
     *  [loadError] in the reason — never a crash, never cloud. */
    var available: Boolean = false
        private set

    /** Why the library did not load, for the unavailable reason. */
    var loadError: String? = null
        private set

    init {
        try {
            System.loadLibrary("museme_whisper")
            available = true
        } catch (e: UnsatisfiedLinkError) {
            available = false
            loadError = e.message
        } catch (e: SecurityException) {
            available = false
            loadError = e.message
        }
    }

    /**
     * Transcribe 16 kHz mono float PCM ([WhisperAudio.prepare]).
     * [language] is a whisper code ("en" / "fr" / "ar"), pinned by
     * the user's voice-language setting — never auto-detected.
     * Returns the transcript, or null on native failure. Blocking:
     * call from a background thread only. Check [available] first;
     * calling without the library throws UnsatisfiedLinkError.
     */
    external fun transcribe(
        modelPath: String,
        pcm: FloatArray,
        language: String,
        threads: Int,
    ): String?
}
