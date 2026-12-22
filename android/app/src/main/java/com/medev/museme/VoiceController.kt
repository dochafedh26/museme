package com.medev.museme

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.media.AudioFormat
import android.media.AudioRecord
import android.media.MediaRecorder
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.speech.RecognitionListener
import android.speech.RecognizerIntent
import android.speech.SpeechRecognizer

/**
 * Push-to-talk speech session. Recognition is ON-DEVICE ONLY,
 * with two engines (v0.3.2):
 *
 *  1. Bundled whisper (default when ready): whisper.cpp tiny via
 *     [WhisperNative], model downloaded once into app-private
 *     storage and SHA-256-verified ([WhisperModelManager]). Works
 *     on phones with no system recognizer (e.g. ColorOS). Audio is
 *     captured with [AudioRecord] (16 kHz mono), held in memory
 *     only (max 10 s), transcribed on a background thread in the
 *     pinned voice language, then discarded.
 *  2. System on-device recognizer: API 31+ with an on-device
 *     recognizer installed, [SpeechRecognizer
 *     .createOnDeviceSpeechRecognizer] + EXTRA_PREFER_OFFLINE,
 *     pinned language.
 *
 * Anything else is REFUSED with a clear message (download the
 * model in the voice card). There is deliberately no cloud
 * fallback and no setting to enable one silently.
 *
 * One session at a time, 10 s recording cap (auto finish +
 * transcribe), explicit cancel (in-app button or the listening
 * notification's Cancel action; cancel also discards a transcript
 * that is still being computed). Visible while listening: in-app
 * card (MainActivity) plus an ongoing notification. Raw audio is
 * never stored and never leaves the phone.
 *
 * Realtime (v0.4.1): push start immediately creates the speaking
 * alert in [VoiceRealtime] (visible to the paired Muse via
 * status / GET /v1/voice/session before any transcript exists),
 * partial transcript chunks stream in while speaking (whisper
 * growing-window partials on a side thread; system-recognizer
 * partials), a 2 s heartbeat keeps the alert alive, and the
 * final transcript lands in the session store + the existing
 * voice inbox (ack/reply fallback). On final the user gets an
 * instant local ack — "Muse heard you" in-app (MainActivity)
 * and as a notification here, replacing the listening one,
 * before Muse acks/replies over the network (v0.4.4). A final
 * is delivered to the listener at most once per realtime
 * session_id, however many times an engine repeats it.
 * Voice is input only: it can never approve a consent card.
 */
object VoiceSession {
    const val TIMEOUT_MS = 10_000L
    private const val FINISH_GRACE_MS = 3_000L
    private const val CHANNEL_VOICE = "voice"
    private const val CHANNEL_HEARD = "voice_heard"
    private const val NOTIFICATION_ID = 1002
    const val ACTION_CANCEL = "com.medev.museme.action.VOICE_CANCEL"

    interface Listener {
        fun onListening()
        fun onPartial(text: String)
        fun onFinal(text: String, confidence: Float?)
        fun onError(message: String)
        fun onCancelled()
    }

    private enum class Phase { IDLE, LISTENING, TRANSCRIBING }

    private val handler = Handler(Looper.getMainLooper())
    private var recognizer: SpeechRecognizer? = null
    private var listener: Listener? = null
    private var appCtx: Context? = null
    private var sessionId = 0
    private var sessionEngine: VoiceEngine = VoiceEngine.NONE
    private var sessionLanguage: String = VoiceLanguage.EN

    @Volatile
    private var phase: Phase = Phase.IDLE

    /** Whisper capture controls, checked by the record thread. */
    @Volatile
    private var whisperStopRequested = false

    @Volatile
    private var whisperCancelledSessionId = -1

    /** Realtime session id for the live/last utterance (v0.4.1).
     *  Kept after cleanup so MainActivity can link the inbox
     *  item queued from the final transcript. */
    @Volatile
    private var realtimeId: String? = null

    val currentRealtimeId: String? get() = realtimeId

    /** Realtime session whose final was already delivered to
     *  the listener + acked locally (duplicate-final guard). */
    @Volatile
    private var finalDeliveredRealtimeId: String? = null

    @Volatile
    private var partialInFlight = false

    private val heartbeat = object : Runnable {
        override fun run() {
            val ctx = appCtx ?: return
            val id = realtimeId ?: return
            if (!busy) return
            VoiceRealtime.heartbeat(ctx, id)
            handler.postDelayed(this, VoiceRealtime.HEARTBEAT_MS)
        }
    }

    private fun realtimePartial(text: String) {
        val ctx = appCtx ?: return
        val id = realtimeId ?: return
        VoiceRealtime.partial(ctx, id, null, text)
    }

    /**
     * Deliver a final exactly once per realtime session_id
     * (v0.4.4): stamp the session final + local ack, post the
     * instant "Muse heard you" notification, then hand the
     * transcript to MainActivity (which queues it deduped by
     * session_id). A repeat final for the same session — or a
     * final for a cancelled/errored session — delivers nothing
     * and acks nothing. Main thread only.
     */
    private fun deliverFinal(
        ctx: Context?,
        text: String,
        confidence: Float?,
    ) {
        val id = realtimeId
        if (id != null && id == finalDeliveredRealtimeId) return
        val l = listener
        if (ctx != null && id != null) {
            // Null = cancelled/error/expired: not heard, no ack.
            VoiceRealtime.final(ctx, id, null, text, confidence)
                ?: run {
                    cleanup(ctx)
                    l?.onError(
                        "That voice session was cancelled. " +
                            "Nothing was done.",
                    )
                    return
                }
            finalDeliveredRealtimeId = id
            showHeardNotification(ctx)
        }
        // Keep the heard notification: cleanup must not cancel
        // the ack it just replaced the listening notice with.
        cleanup(ctx, cancelNotification = false)
        l?.onFinal(text, confidence)
    }

    private fun realtimeCancel() {
        val ctx = appCtx ?: return
        val id = realtimeId ?: return
        VoiceRealtime.cancel(ctx, id)
    }

    private fun realtimeError() {
        val ctx = appCtx ?: return
        val id = realtimeId ?: return
        VoiceRealtime.markError(ctx, id)
    }

    val listening: Boolean
        get() = phase == Phase.LISTENING

    /** Whisper only: recording done, transcript being computed. */
    val transcribing: Boolean
        get() = phase == Phase.TRANSCRIBING

    val busy: Boolean
        get() = phase != Phase.IDLE

    /** Engine of the live session (NONE when idle). */
    val activeEngine: VoiceEngine
        get() = if (busy) sessionEngine else VoiceEngine.NONE

    fun whisperModel(ctx: Context): WhisperModelManager =
        WhisperModelManager.get(ctx.applicationContext.filesDir)

    fun isOnDeviceAvailable(ctx: Context): Boolean =
        Build.VERSION.SDK_INT >= 31 &&
            SpeechRecognizer.isOnDeviceRecognitionAvailable(ctx)

    /** Engine a new session would use right now. */
    fun engine(ctx: Context): VoiceEngine =
        WhisperModelLogic.selectEngine(
            modelReady = whisperModel(ctx).isReady(),
            nativeAvailable = WhisperNative.available,
            systemRecognizerAvailable = isOnDeviceAvailable(ctx),
        )

    fun engineLabel(ctx: Context): String = when (engine(ctx)) {
        VoiceEngine.WHISPER -> "Bundled whisper tiny (offline, on this phone)"
        VoiceEngine.SYSTEM -> "System on-device recognizer (offline)"
        VoiceEngine.NONE -> "None — download the voice model below"
    }

    /** Why voice is unavailable, or null when it can run. */
    fun unavailableReason(ctx: Context): String? {
        if (engine(ctx) != VoiceEngine.NONE) return null
        return when (val modelState = whisperModel(ctx).state) {
            is WhisperModelState.Verifying ->
                "Checking the downloaded voice model (SHA-256)… " +
                    "try again in a moment."
            is WhisperModelState.Downloading ->
                "The voice model is still downloading " +
                    "(${modelState.percent}%). Wait for it to finish, " +
                    "then push to talk."
            is WhisperModelState.Ready ->
                // Model verified but the native library did not
                // load and there is no system recognizer either.
                "The bundled whisper engine library could not load " +
                    "in this build" +
                    (WhisperNative.loadError?.let { " ($it)" } ?: "") +
                    ", and this phone has no on-device speech " +
                    "recognizer. Reinstall a complete MuseME build; " +
                    "MuseME won't send your voice to a cloud recognizer."
            is WhisperModelState.Missing,
            is WhisperModelState.Failed,
            -> buildString {
                append(
                    "No offline speech engine is ready on this phone. " +
                        "Download the bundled whisper voice model " +
                        "(${WhisperModelLogic.MODEL_SIZE_LABEL}, one-time) " +
                        "in the voice card below — after that, " +
                        "recognition runs fully on this phone. ",
                )
                if (Build.VERSION.SDK_INT < 31) {
                    append(
                        "The system recognizer needs Android 12+, " +
                            "but the bundled model works on this " +
                            "Android version. ",
                    )
                }
                append(
                    "MuseME won't send your voice to a cloud recognizer.",
                )
            }
        }
    }

    /**
     * Start listening. Returns an error message when the session
     * could not start (unavailable / already busy); on success
     * results arrive via [newListener] on the main thread.
     * Microphone permission must already be granted (MainActivity).
     */
    fun start(ctx: Context, newListener: Listener): String? {
        if (busy) return "Already listening."
        val app = ctx.applicationContext
        val selected = engine(app)
        if (selected == VoiceEngine.NONE) {
            return unavailableReason(app)
                ?: "Voice is unavailable. Nothing was done."
        }
        // Speaking alert FIRST (v0.4.1): the paired Muse can see
        // "user is speaking" via status/session poll immediately,
        // before the mic opens or any transcript exists. If the
        // engine then fails to start, the session flips to error.
        val record = VoiceRealtime.start(
            app, Prefs.effectiveVoiceLanguage(app),
        ) ?: return "Already listening."
        realtimeId = record.id
        finalDeliveredRealtimeId = null
        partialInFlight = false
        val error = when (selected) {
            VoiceEngine.WHISPER -> startWhisper(app, newListener)
            VoiceEngine.SYSTEM -> startSystem(app, newListener)
            VoiceEngine.NONE -> "Voice is unavailable. Nothing was done."
        }
        if (error != null) {
            VoiceRealtime.markError(app, record.id)
        } else {
            handler.removeCallbacks(heartbeat)
            handler.postDelayed(heartbeat, VoiceRealtime.HEARTBEAT_MS)
        }
        return error
    }

    /**
     * Push-to-talk released / tapped again: finalize and deliver.
     * Whisper: stop capturing and transcribe what was recorded.
     * System: stopListening and wait for the final result.
     */
    fun finish() {
        if (phase != Phase.LISTENING) return
        if (sessionEngine == VoiceEngine.WHISPER) {
            whisperStopRequested = true
            phase = Phase.TRANSCRIBING
            return
        }
        val id = sessionId
        try {
            recognizer?.stopListening()
        } catch (e: Exception) {
            // Timeout below still ends the session honestly.
        }
        handler.postDelayed({
            if (phase == Phase.LISTENING && sessionId == id) {
                val ctx = appCtx
                val l = listener
                realtimeError()
                cleanup(ctx)
                l?.onError("I didn't catch that. Nothing was done.")
            }
        }, FINISH_GRACE_MS)
    }

    /** User cancel (button or notification). Nothing is executed;
     *  a whisper transcript still being computed is discarded. */
    fun cancel() {
        if (phase == Phase.IDLE) return
        val ctx = appCtx
        val l = listener
        if (sessionEngine == VoiceEngine.WHISPER) {
            whisperCancelledSessionId = sessionId
            whisperStopRequested = true
        } else {
            try {
                recognizer?.cancel()
            } catch (e: Exception) {
                // Cleanup below is what matters.
            }
        }
        realtimeCancel()
        cleanup(ctx)
        if (l != null) {
            l.onCancelled()
        } else if (ctx != null) {
            AuditLog.get(ctx).log(
                "voice", VoiceAudit.detail("cancelled", ""), "cancelled by user",
            )
        }
    }

    /** Detach the UI listener (activity destroyed); session ends. */
    fun detach(l: Listener) {
        if (listener === l) {
            listener = null
            if (busy) cancel()
        }
    }

    private fun timeout(id: Int) {
        if (phase != Phase.LISTENING || sessionId != id) return
        if (sessionEngine == VoiceEngine.WHISPER) {
            // 10 s cap: finish and transcribe what was captured
            // (the record buffer caps at 10 s too; this is the
            // backstop if the record thread is stuck).
            finish()
            return
        }
        val ctx = appCtx
        val l = listener
        try {
            recognizer?.cancel()
        } catch (e: Exception) {
            // Cleanup below is what matters.
        }
        realtimeError()
        cleanup(ctx)
        l?.onError("Listening timed out after 10 seconds. Nothing was done.")
    }

    private fun cleanup(
        ctx: Context?,
        cancelNotification: Boolean = true,
    ) {
        handler.removeCallbacks(heartbeat)
        phase = Phase.IDLE
        sessionEngine = VoiceEngine.NONE
        handler.removeCallbacksAndMessages(null)
        try {
            recognizer?.destroy()
        } catch (e: Exception) {
            // Already gone.
        }
        recognizer = null
        listener = null
        if (ctx != null && cancelNotification) {
            cancelListeningNotification(ctx)
        }
    }

    // --- Bundled whisper engine ---------------------------------------

    private fun startWhisper(app: Context, newListener: Listener): String? {
        val recorder = createRecorder()
            ?: return "Microphone could not be opened. Check the " +
                "microphone permission and try again."
        appCtx = app
        listener = newListener
        sessionEngine = VoiceEngine.WHISPER
        sessionLanguage = Prefs.effectiveVoiceLanguage(app)
        val id = ++sessionId
        whisperStopRequested = false
        phase = Phase.LISTENING
        showListeningNotification(app, VoiceEngine.WHISPER)
        val thread = Thread(
            { runWhisperCapture(app, id, recorder) },
            "museme-whisper-record",
        )
        thread.isDaemon = true
        try {
            recorder.startRecording()
        } catch (e: Exception) {
            recorder.release()
            cleanup(app)
            return "Microphone could not start: ${e.message}"
        }
        if (recorder.recordingState != AudioRecord.RECORDSTATE_RECORDING) {
            recorder.release()
            cleanup(app)
            return "Microphone could not start. Nothing was recorded."
        }
        thread.start()
        handler.postDelayed({ timeout(id) }, TIMEOUT_MS)
        newListener.onListening()
        return null
    }

    /** 16 kHz mono PCM16; VOICE_RECOGNITION source, MIC fallback. */
    private fun createRecorder(): AudioRecord? {
        val minBuffer = AudioRecord.getMinBufferSize(
            WhisperAudio.SAMPLE_RATE_HZ,
            AudioFormat.CHANNEL_IN_MONO,
            AudioFormat.ENCODING_PCM_16BIT,
        )
        if (minBuffer <= 0) return null
        // At least half a second of buffer so reads never overrun.
        val bufferBytes = maxOf(minBuffer, WhisperAudio.SAMPLE_RATE_HZ)
        for (source in intArrayOf(
            MediaRecorder.AudioSource.VOICE_RECOGNITION,
            MediaRecorder.AudioSource.MIC,
        )) {
            val recorder = try {
                AudioRecord(
                    source,
                    WhisperAudio.SAMPLE_RATE_HZ,
                    AudioFormat.CHANNEL_IN_MONO,
                    AudioFormat.ENCODING_PCM_16BIT,
                    bufferBytes,
                )
            } catch (e: Exception) {
                null
            } ?: continue
            if (recorder.state == AudioRecord.STATE_INITIALIZED) {
                return recorder
            }
            recorder.release()
        }
        return null
    }

    /**
     * Record thread: capture into a fixed 10 s float buffer, then
     * (unless cancelled) transcribe on this same background thread
     * and deliver on the main thread.
     */
    private fun runWhisperCapture(app: Context, id: Int, recorder: AudioRecord) {
        val samples = FloatArray(WhisperAudio.MAX_SAMPLES)
        var count = 0
        var lastPartialCount = 0
        var readError: String? = null
        try {
            val chunk = ShortArray(WhisperAudio.SAMPLE_RATE_HZ / 10) // 100 ms
            while (!whisperStopRequested && count < samples.size) {
                val want = minOf(chunk.size, samples.size - count)
                val read = recorder.read(chunk, 0, want)
                when {
                    read > 0 -> {
                        for (i in 0 until read) {
                            samples[count + i] =
                                WhisperAudio.pcm16ToFloat(chunk[i])
                        }
                        count += read
                        // Realtime partial (v0.4.1): snapshot the
                        // growing window and transcribe it on a
                        // side thread while capture continues.
                        // Audio stays in memory on this phone;
                        // only the partial text reaches the
                        // session store. One in flight at a time
                        // (native calls serialize anyway); the
                        // final pass below is authoritative.
                        if (VoicePartialLogic.shouldTranscribe(
                                count, lastPartialCount,
                                partialInFlight, whisperStopRequested,
                            ) && whisperCancelledSessionId != id
                        ) {
                            lastPartialCount = count
                            partialInFlight = true
                            val snapshot = samples.copyOf(count)
                            val snapshotCount = count
                            val language = sessionLanguage
                            val thread = Thread({
                                try {
                                    if (!WhisperAudio.isSilent(
                                            snapshot, snapshotCount,
                                        )
                                    ) {
                                        val partialText = try {
                                            WhisperNative.transcribe(
                                                whisperModel(app)
                                                    .modelFile.absolutePath,
                                                WhisperAudio.prepare(
                                                    snapshot, snapshotCount,
                                                ),
                                                VoiceLanguage.whisperCode(
                                                    language,
                                                ),
                                                WhisperModelLogic
                                                    .whisperThreads(
                                                        Runtime.getRuntime()
                                                            .availableProcessors(),
                                                    ),
                                            )?.trim().orEmpty()
                                        } catch (t: Throwable) {
                                            ""
                                        }
                                        if (partialText.isNotEmpty() &&
                                            whisperCancelledSessionId != id &&
                                            !whisperStopRequested
                                        ) {
                                            realtimePartial(partialText)
                                            handler.post {
                                                if (sessionId == id &&
                                                    phase == Phase.LISTENING
                                                ) {
                                                    listener?.onPartial(
                                                        partialText,
                                                    )
                                                }
                                            }
                                        }
                                    }
                                } finally {
                                    partialInFlight = false
                                }
                            }, "museme-whisper-partial")
                            thread.isDaemon = true
                            thread.start()
                        }
                    }
                    read == 0 -> {
                        // No data yet; brief wait, then re-check stop.
                        try {
                            Thread.sleep(10)
                        } catch (e: InterruptedException) {
                            break
                        }
                    }
                    else -> {
                        readError = "Microphone audio error " +
                            "(code $read). Nothing was done."
                        break
                    }
                }
            }
        } catch (e: Exception) {
            readError = "Microphone audio error: ${e.message}. Nothing was done."
        } finally {
            try {
                recorder.stop()
            } catch (e: Exception) {
                // Already stopped.
            }
            recorder.release()
        }

        if (whisperCancelledSessionId == id) return // discarded
        if (count >= samples.size && phase == Phase.LISTENING &&
            sessionId == id
        ) {
            // Buffer full = 10 s cap reached without a finish().
            handler.post { if (sessionId == id) finish() }
        }
        if (readError != null) {
            deliverWhisperError(app, id, readError)
            return
        }
        // Energy/VAD gate BEFORE the native call: whisper
        // hallucinates commands out of silence (host test: 3 s of
        // silence -> "you"), so below-threshold audio is refused
        // here and never reaches the engine. See WhisperAudio.
        if (count < WhisperAudio.MIN_SAMPLES ||
            WhisperAudio.isSilent(samples, count)
        ) {
            deliverWhisperError(
                app, id, "I didn't hear a command. Nothing was done.",
            )
            return
        }
        val text = try {
            WhisperNative.transcribe(
                whisperModel(app).modelFile.absolutePath,
                WhisperAudio.prepare(samples, count),
                VoiceLanguage.whisperCode(sessionLanguage),
                WhisperModelLogic.whisperThreads(
                    Runtime.getRuntime().availableProcessors(),
                ),
            )?.trim().orEmpty()
        } catch (t: Throwable) {
            // Includes UnsatisfiedLinkError if the .so vanished.
            deliverWhisperError(
                app, id,
                "Bundled whisper failed on this phone " +
                    "(${t.javaClass.simpleName}). Nothing was done.",
            )
            return
        }
        if (whisperCancelledSessionId == id) return // discarded
        handler.post {
            if (sessionId != id || phase == Phase.IDLE) return@post
            val l = listener
            if (text.isEmpty()) {
                realtimeError()
                cleanup(app)
                l?.onError("I didn't hear a command. Nothing was done.")
            } else {
                deliverFinal(app, text, null)
            }
        }
    }

    private fun deliverWhisperError(app: Context, id: Int, message: String) {
        if (whisperCancelledSessionId == id) return
        handler.post {
            if (sessionId != id || phase == Phase.IDLE) return@post
            val l = listener
            realtimeError()
            cleanup(app)
            l?.onError(message)
        }
    }

    // --- System on-device recognizer engine ---------------------------

    private fun startSystem(app: Context, newListener: Listener): String? {
        appCtx = app
        listener = newListener
        sessionEngine = VoiceEngine.SYSTEM
        sessionLanguage = Prefs.effectiveVoiceLanguage(app)
        val id = ++sessionId
        val rec = try {
            SpeechRecognizer.createOnDeviceSpeechRecognizer(app)
        } catch (e: Exception) {
            cleanup(app)
            return "On-device speech recognizer could not start: ${e.message}"
        }
        recognizer = rec
        rec.setRecognitionListener(SessionListener(id))
        val language = VoiceLanguage.recognizerTag(sessionLanguage)
        val intent = Intent(RecognizerIntent.ACTION_RECOGNIZE_SPEECH).apply {
            putExtra(
                RecognizerIntent.EXTRA_LANGUAGE_MODEL,
                RecognizerIntent.LANGUAGE_MODEL_FREE_FORM,
            )
            putExtra(RecognizerIntent.EXTRA_LANGUAGE, language)
            putExtra(RecognizerIntent.EXTRA_LANGUAGE_PREFERENCE, language)
            // Belt and braces on top of the on-device recognizer.
            putExtra(RecognizerIntent.EXTRA_PREFER_OFFLINE, true)
            putExtra(RecognizerIntent.EXTRA_PARTIAL_RESULTS, true)
            putExtra(RecognizerIntent.EXTRA_MAX_RESULTS, 3)
            putExtra(RecognizerIntent.EXTRA_CALLING_PACKAGE, app.packageName)
        }
        phase = Phase.LISTENING
        showListeningNotification(app, VoiceEngine.SYSTEM)
        try {
            rec.startListening(intent)
        } catch (e: Exception) {
            cleanup(app)
            return "Speech recognizer refused to start: ${e.message}"
        }
        handler.postDelayed({ timeout(id) }, TIMEOUT_MS)
        newListener.onListening()
        return null
    }

    private class SessionListener(private val id: Int) : RecognitionListener {
        private fun stale(): Boolean = sessionId != id || !listening

        override fun onReadyForSpeech(params: Bundle?) {}
        override fun onBeginningOfSpeech() {}
        override fun onRmsChanged(rmsdB: Float) {}
        override fun onBufferReceived(buffer: ByteArray?) {}
        override fun onEndOfSpeech() {}

        override fun onPartialResults(partialResults: Bundle?) {
            if (stale()) return
            val text = partialResults
                ?.getStringArrayList(SpeechRecognizer.RESULTS_RECOGNITION)
                ?.firstOrNull()
            if (!text.isNullOrBlank()) {
                realtimePartial(text)
                listener?.onPartial(text)
            }
        }

        override fun onResults(results: Bundle?) {
            if (stale()) return
            val texts = results
                ?.getStringArrayList(SpeechRecognizer.RESULTS_RECOGNITION)
                .orEmpty()
            val scores = results
                ?.getFloatArray(SpeechRecognizer.CONFIDENCE_SCORES)
            val ctx = appCtx
            val l = listener
            val text = texts.firstOrNull()?.trim().orEmpty()
            if (text.isEmpty()) {
                realtimeError()
                cleanup(ctx)
                l?.onError("I didn't hear a command. Nothing was done.")
            } else {
                deliverFinal(ctx, text, scores?.firstOrNull())
            }
        }

        override fun onError(error: Int) {
            if (stale()) return
            val ctx = appCtx
            val l = listener
            realtimeError()
            cleanup(ctx)
            l?.onError(errorMessage(error))
        }

        override fun onEvent(eventType: Int, params: Bundle?) {}
    }

    private fun errorMessage(error: Int): String = when (error) {
        SpeechRecognizer.ERROR_NO_MATCH,
        SpeechRecognizer.ERROR_SPEECH_TIMEOUT,
        -> "I didn't hear a command. Nothing was done."
        SpeechRecognizer.ERROR_INSUFFICIENT_PERMISSIONS ->
            "Microphone permission is missing. Allow it and try again."
        SpeechRecognizer.ERROR_RECOGNIZER_BUSY ->
            "The speech recognizer is busy. Try again in a moment."
        SpeechRecognizer.ERROR_LANGUAGE_NOT_SUPPORTED,
        SpeechRecognizer.ERROR_LANGUAGE_UNAVAILABLE,
        -> "On-device recognition isn't available for " +
            "${VoiceLanguage.displayName(sessionLanguage)}. Download " +
            "the bundled whisper model in the voice card, or install " +
            "the offline voice pack in system Settings; MuseME " +
            "won't use the cloud."
        SpeechRecognizer.ERROR_NETWORK,
        SpeechRecognizer.ERROR_NETWORK_TIMEOUT,
        SpeechRecognizer.ERROR_SERVER,
        SpeechRecognizer.ERROR_SERVER_DISCONNECTED,
        -> "The on-device recognizer reported a network/server error, " +
            "so nothing was done. MuseME never falls back to cloud speech."
        SpeechRecognizer.ERROR_AUDIO ->
            "Microphone audio error. Nothing was done."
        SpeechRecognizer.ERROR_TOO_MANY_REQUESTS ->
            "Too many voice requests. Wait a moment and try again."
        else -> "Speech recognition failed (error $error). Nothing was done."
    }

    // --- Listening notification -----------------------------------------

    private fun showListeningNotification(ctx: Context, engine: VoiceEngine) {
        val nm = ctx.getSystemService(NotificationManager::class.java) ?: return
        if (nm.getNotificationChannel(CHANNEL_VOICE) == null) {
            nm.createNotificationChannel(
                NotificationChannel(
                    CHANNEL_VOICE, "Voice listening",
                    NotificationManager.IMPORTANCE_LOW,
                ).apply {
                    description = "Shown only while MuseME listens after " +
                        "you push to talk"
                    setShowBadge(false)
                },
            )
        }
        val openPi = PendingIntent.getActivity(
            ctx, 10,
            Intent(ctx, MainActivity::class.java)
                .addFlags(
                    Intent.FLAG_ACTIVITY_NEW_TASK or
                        Intent.FLAG_ACTIVITY_CLEAR_TOP,
                ),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        val cancelPi = PendingIntent.getBroadcast(
            ctx, 11,
            Intent(ctx, VoiceActionReceiver::class.java).setAction(ACTION_CANCEL),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        val text = when (engine) {
            VoiceEngine.WHISPER ->
                "Bundled whisper, on this phone only. Muse was " +
                    "alerted you are speaking; auto-stops in 10s."
            else ->
                "On-device only. Muse was alerted you are " +
                    "speaking; auto-stops in 10s."
        }
        val notification = Notification.Builder(ctx, CHANNEL_VOICE)
            .setSmallIcon(R.drawable.ic_stat_museme)
            .setContentTitle("Muse is listening…")
            .setContentText(text)
            .setContentIntent(openPi)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            // Whisper needs transcription time after the 10 s cap;
            // cleanup cancels the notification either way.
            .setTimeoutAfter(
                if (engine == VoiceEngine.WHISPER) {
                    TIMEOUT_MS + 50_000L
                } else {
                    TIMEOUT_MS + FINISH_GRACE_MS
                },
            )
            .addAction(Notification.Action.Builder(null, "Cancel", cancelPi).build())
            .build()
        try {
            nm.notify(NOTIFICATION_ID, notification)
        } catch (e: SecurityException) {
            // POST_NOTIFICATIONS denied: in-app card still shows state.
        }
    }

    /**
     * Instant local ack (v0.4.4): posted the moment the final
     * transcript lands, replacing the listening notification
     * (same id), so the user knows Muse heard them even if
     * the app is backgrounded and the network reply is slow.
     * No transcript in the notification (lock-screen privacy).
     */
    private fun showHeardNotification(ctx: Context) {
        val nm = ctx.getSystemService(NotificationManager::class.java)
            ?: return
        if (nm.getNotificationChannel(CHANNEL_HEARD) == null) {
            nm.createNotificationChannel(
                NotificationChannel(
                    CHANNEL_HEARD, "Muse heard you",
                    NotificationManager.IMPORTANCE_DEFAULT,
                ).apply {
                    description = "Instant local acknowledgement " +
                        "when push-to-talk finishes"
                    setShowBadge(false)
                },
            )
        }
        val openPi = PendingIntent.getActivity(
            ctx, 12,
            Intent(ctx, MainActivity::class.java)
                .addFlags(
                    Intent.FLAG_ACTIVITY_NEW_TASK or
                        Intent.FLAG_ACTIVITY_CLEAR_TOP,
                ),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        val notification = Notification.Builder(ctx, CHANNEL_HEARD)
            .setSmallIcon(R.drawable.ic_stat_museme)
            .setContentTitle(VoiceRealtime.LOCAL_ACK_TEXT)
            .setContentText("Working on it — Muse's reply will appear here.")
            .setContentIntent(openPi)
            .setAutoCancel(true)
            .setOnlyAlertOnce(true)
            .setTimeoutAfter(30_000L)
            .build()
        try {
            nm.notify(NOTIFICATION_ID, notification)
        } catch (e: SecurityException) {
            // POST_NOTIFICATIONS denied: in-app ack still shows.
        }
    }

    private fun cancelListeningNotification(ctx: Context) {
        try {
            ctx.getSystemService(NotificationManager::class.java)
                ?.cancel(NOTIFICATION_ID)
        } catch (e: Exception) {
            // Best effort.
        }
    }
}

/** Listening-notification Cancel. Not exported (manifest). */
class VoiceActionReceiver : BroadcastReceiver() {
    override fun onReceive(ctx: Context, intent: Intent) {
        if (intent.action == VoiceSession.ACTION_CANCEL) {
            VoiceSession.cancel()
        }
    }
}
