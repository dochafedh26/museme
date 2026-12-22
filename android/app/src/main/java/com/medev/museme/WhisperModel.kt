package com.medev.museme

import java.io.File
import java.io.IOException
import java.io.InputStream
import java.net.HttpURLConnection
import java.net.URL
import java.security.MessageDigest
import java.util.Locale

/**
 * Bundled-whisper voice model (v0.3.2): download, verify and state
 * for the ggml-tiny-q5_1 model used by the native whisper.cpp
 * engine ([WhisperNative], libmuseme_whisper).
 *
 * Why: v0.3.1 voice used Android's on-device [android.speech
 * .SpeechRecognizer] only, and phones without an on-device
 * recognizer (e.g. ColorOS) had to refuse. The bundled engine runs
 * fully offline on the phone; the model is a one-time ~31 MB
 * download into app-private storage, verified by pinned size +
 * SHA-256 before it is ever used. Audio never leaves the phone
 * either way; there is still no cloud recognition fallback.
 *
 * This file is deliberately free of Android APIs (the manager takes
 * the app files dir as a [File]) so the state/hash/download logic
 * is unit-testable on the JVM.
 *
 * Model: ggml-tiny-q5_1.bin from the whisper.cpp Hugging Face repo.
 * whisper.cpp and the Whisper model are MIT-licensed (see
 * android/README.md).
 */
sealed class WhisperModelState {
    /** No usable model file. Voice falls back to the system
     *  on-device recognizer when one exists. */
    object Missing : WhisperModelState()

    /** Model file present with the right size; SHA-256 check is
     *  running on a background thread (first check only — a
     *  verified size+mtime stamp is cached afterwards). */
    object Verifying : WhisperModelState()

    data class Downloading(
        val bytesDownloaded: Long,
        val percent: Int,
    ) : WhisperModelState()

    /** Present, right size, SHA-256 verified. Whisper is the
     *  default voice engine. */
    object Ready : WhisperModelState()

    /** Download/verification failed, or the file on disk is
     *  corrupt. [message] is user-facing; retry or delete. */
    data class Failed(val message: String) : WhisperModelState()
}

/** Which speech engine a voice session will use. */
enum class VoiceEngine {
    /** Bundled whisper.cpp + downloaded tiny model (offline). */
    WHISPER,

    /** Android on-device SpeechRecognizer (offline, when present). */
    SYSTEM,

    /** Neither available: voice refuses, never cloud. */
    NONE,
}

/**
 * Pure decisions for the model + engine selection + whisper audio
 * preparation. No I/O except hashing a caller-supplied stream.
 */
object WhisperModelLogic {
    const val MODEL_FILE_NAME = "ggml-tiny-q5_1.bin"
    const val MODEL_DIR_NAME = "voice"
    const val MODEL_URL =
        "https://huggingface.co/ggerganov/whisper.cpp/resolve/main/" +
            "ggml-tiny-q5_1.bin"
    const val MODEL_SIZE_BYTES = 32_152_673L
    const val MODEL_SHA256 =
        "818710568da3ca15689e31a743197b520007872ff9576237bda97bd1b469c3d7"

    /** "~31 MB" for UI text (decimal MB, rounded). */
    const val MODEL_SIZE_LABEL = "31 MB"

    fun isExpectedSize(sizeBytes: Long): Boolean =
        sizeBytes == MODEL_SIZE_BYTES

    fun hashMatches(actualSha256Hex: String): Boolean =
        actualSha256Hex.equals(MODEL_SHA256, ignoreCase = true)

    fun sha256Hex(data: ByteArray): String =
        hex(MessageDigest.getInstance("SHA-256").digest(data))

    fun sha256Hex(input: InputStream): String {
        val digest = MessageDigest.getInstance("SHA-256")
        val buffer = ByteArray(64 * 1024)
        while (true) {
            val read = input.read(buffer)
            if (read < 0) break
            if (read > 0) digest.update(buffer, 0, read)
        }
        return hex(digest.digest())
    }

    private fun hex(bytes: ByteArray): String {
        val sb = StringBuilder(bytes.size * 2)
        for (b in bytes) {
            val v = b.toInt() and 0xFF
            sb.append("0123456789abcdef"[v ushr 4])
            sb.append("0123456789abcdef"[v and 0x0F])
        }
        return sb.toString()
    }

    /** Download progress 0..100 against the pinned size. */
    fun progressPercent(
        bytesDownloaded: Long,
        totalBytes: Long = MODEL_SIZE_BYTES,
    ): Int {
        if (totalBytes <= 0L || bytesDownloaded <= 0L) return 0
        val pct = bytesDownloaded * 100L / totalBytes
        return pct.coerceIn(0L, 100L).toInt()
    }

    /** "13.5 MB" style label (decimal MB, one decimal). */
    fun formatMb(bytes: Long): String =
        String.format(Locale.US, "%.1f MB", bytes / 1_000_000.0)

    /**
     * The state implied by what is on disk. [stampMatches] means a
     * previously verified (size + mtime) stamp still matches the
     * file, so no re-hash is needed. [stickyFailure] is a download
     * failure to keep showing (with a retry button) until the user
     * retries or deletes. A present-but-wrong-size file is corrupt:
     * Failed, never silently used or silently deleted.
     */
    fun stateFor(
        fileExists: Boolean,
        fileSizeBytes: Long,
        stampMatches: Boolean,
        stickyFailure: String?,
        expectedSizeBytes: Long = MODEL_SIZE_BYTES,
        knownBadStampMatches: Boolean = false,
    ): WhisperModelState = when {
        !fileExists ->
            if (stickyFailure != null) {
                WhisperModelState.Failed(stickyFailure)
            } else {
                WhisperModelState.Missing
            }
        // A file already proven corrupt by SHA-256 (same size +
        // mtime) stays Failed; refresh() must not re-verify it in
        // a loop. Replacing/deleting the file changes the facts.
        knownBadStampMatches && stickyFailure != null ->
            WhisperModelState.Failed(stickyFailure)
        fileSizeBytes != expectedSizeBytes -> WhisperModelState.Failed(
            "The voice model file is incomplete or corrupt " +
                "(${formatMb(fileSizeBytes)} instead of " +
                "${formatMb(expectedSizeBytes)}). Delete it and " +
                "download it again.",
        )
        stampMatches -> WhisperModelState.Ready
        else -> WhisperModelState.Verifying
    }

    fun canDownload(state: WhisperModelState): Boolean =
        state is WhisperModelState.Missing ||
            state is WhisperModelState.Failed

    fun canDelete(state: WhisperModelState): Boolean =
        state is WhisperModelState.Ready ||
            state is WhisperModelState.Failed

    /**
     * Engine selection: bundled whisper wins when the model is
     * verified AND the native library loaded; otherwise the system
     * on-device recognizer; otherwise voice refuses. Never cloud.
     */
    fun selectEngine(
        modelReady: Boolean,
        nativeAvailable: Boolean,
        systemRecognizerAvailable: Boolean,
    ): VoiceEngine = when {
        modelReady && nativeAvailable -> VoiceEngine.WHISPER
        systemRecognizerAvailable -> VoiceEngine.SYSTEM
        else -> VoiceEngine.NONE
    }

    /** whisper.cpp thread count: leave a core for the UI, cap at 4
     *  (tiny model gains little beyond that and heats the phone). */
    fun whisperThreads(availableProcessors: Int): Int =
        (availableProcessors - 1).coerceIn(1, 4)
}

/**
 * Pure whisper audio preparation + energy/VAD gate: 16 kHz mono
 * float PCM in [-1, 1), at most 10 s.
 *
 * The gate exists because whisper hallucinates on silence: in
 * host testing, 3 s of silence transcribed as "you", which the
 * command parser would then have to reject. Below-threshold
 * audio is refused BEFORE the native call with "I didn't hear a
 * command" instead.
 *
 * Thresholds (float PCM, full scale 1.0): refuse when
 * RMS < 0.005 OR peak < 0.02. Tuning basis: normal speech at
 * arm's length is roughly RMS 0.02-0.2 with peaks above 0.1;
 * quiet speech still peaks above ~0.05 on vowels/plosives even
 * when its RMS is low, while microphone/room noise floor sits
 * around RMS 0.0005-0.003 with peaks under 0.01. Both thresholds
 * are therefore well below real speech and above the noise
 * floor; the OR form catches both steady hiss (low peak) and
 * sparse clicks (low RMS). If quiet speakers get refused on a
 * real device, lower SILENCE_PEAK first — it is the stricter
 * term for soft voices.
 */
object WhisperAudio {
    const val SAMPLE_RATE_HZ = 16_000
    const val MAX_SECONDS = 10
    const val MAX_SAMPLES = SAMPLE_RATE_HZ * MAX_SECONDS

    /** Shorter than this (~0.3 s) cannot be a command. */
    const val MIN_SAMPLES = SAMPLE_RATE_HZ * 3 / 10

    /** Gate: RMS below this counts as silence. See class doc. */
    const val SILENCE_RMS = 0.005f

    /** Gate: peak amplitude below this counts as silence. */
    const val SILENCE_PEAK = 0.02f

    /** Trim analysis frame: 10 ms. */
    const val TRIM_FRAME_SAMPLES = SAMPLE_RATE_HZ / 100

    /** Silence kept around speech after trimming: 150 ms. */
    const val TRIM_PADDING_SAMPLES = SAMPLE_RATE_HZ * 150 / 1000

    fun pcm16ToFloat(sample: Short): Float = sample / 32768f

    fun rms(samples: FloatArray, count: Int): Float {
        val n = count.coerceIn(0, samples.size)
        if (n == 0) return 0f
        var sum = 0.0
        for (i in 0 until n) {
            val v = samples[i].toDouble()
            sum += v * v
        }
        return kotlin.math.sqrt(sum / n).toFloat()
    }

    fun peak(samples: FloatArray, count: Int): Float {
        val n = count.coerceIn(0, samples.size)
        var max = 0f
        for (i in 0 until n) {
            val v = kotlin.math.abs(samples[i])
            if (v > max) max = v
        }
        return max
    }

    /**
     * Energy/VAD gate, checked before any native transcription:
     * true means "didn't hear a command", do not call whisper.
     */
    fun isSilent(samples: FloatArray, count: Int): Boolean =
        rms(samples, count) < SILENCE_RMS ||
            peak(samples, count) < SILENCE_PEAK

    /**
     * [start, end) sample range after trimming leading/trailing
     * silence: 10 ms frames whose RMS reaches [SILENCE_RMS] count
     * as speech, with [TRIM_PADDING_SAMPLES] kept on both sides so
     * soft onsets/endings survive. All-silence input returns the
     * full range (the gate refuses it before this matters).
     */
    fun trimmedRange(samples: FloatArray, count: Int): IntRange {
        val n = count.coerceIn(0, minOf(samples.size, MAX_SAMPLES))
        if (n == 0) return 0 until 0
        var firstActive = -1
        var lastActiveEnd = -1
        var frameStart = 0
        while (frameStart < n) {
            val frameEnd = minOf(frameStart + TRIM_FRAME_SAMPLES, n)
            var sum = 0.0
            for (i in frameStart until frameEnd) {
                val v = samples[i].toDouble()
                sum += v * v
            }
            val frameRms =
                kotlin.math.sqrt(sum / (frameEnd - frameStart)).toFloat()
            if (frameRms >= SILENCE_RMS) {
                if (firstActive < 0) firstActive = frameStart
                lastActiveEnd = frameEnd
            }
            frameStart = frameEnd
        }
        if (firstActive < 0) return 0 until n
        val start = maxOf(0, firstActive - TRIM_PADDING_SAMPLES)
        val end = minOf(n, lastActiveEnd + TRIM_PADDING_SAMPLES)
        return start until end
    }

    /**
     * Exact-size copy for the native call: silence-trimmed,
     * capped at [MAX_SAMPLES], zero-padded to at least one second
     * (whisper.cpp behaves poorly on sub-second clips).
     */
    fun prepare(samples: FloatArray, count: Int): FloatArray {
        val range = trimmedRange(samples, count)
        val n = (range.last - range.first + 1).coerceAtLeast(0)
        val out = FloatArray(maxOf(n, SAMPLE_RATE_HZ))
        if (n > 0) samples.copyInto(out, 0, range.first, range.first + n)
        return out
    }
}

/**
 * Owns the model file under `<filesDir>/voice/`. One instance per
 * process (see [get]). All state changes are published through
 * [state] and the optional per-download callback; download and
 * verification run on background threads, never the caller's.
 *
 * Verification caching: after a successful SHA-256 check (after
 * download, or the first check of an existing file) a stamp of
 * size+mtime is kept in memory and in a small sidecar file, so UI
 * refreshes never re-hash 32 MB. The sidecar lives in the same
 * app-private directory as the model; anything that could forge
 * it already has the app's private data. A size or mtime change
 * forces a full re-verify.
 */
class WhisperModelManager(
    baseDir: File,
    private val expectedSizeBytes: Long = WhisperModelLogic.MODEL_SIZE_BYTES,
    private val expectedSha256: String = WhisperModelLogic.MODEL_SHA256,
    private val downloadUrl: String = WhisperModelLogic.MODEL_URL,
    private val openConnection: (String) -> HttpURLConnection = { url ->
        URL(url).openConnection() as HttpURLConnection
    },
) {
    private val voiceDir = File(baseDir, WhisperModelLogic.MODEL_DIR_NAME)
    val modelFile: File = File(voiceDir, WhisperModelLogic.MODEL_FILE_NAME)
    private val partFile = File(voiceDir, WhisperModelLogic.MODEL_FILE_NAME + ".part")
    private val stampFile = File(voiceDir, WhisperModelLogic.MODEL_FILE_NAME + ".verified")

    @Volatile
    var state: WhisperModelState = WhisperModelState.Missing
        private set

    private data class Stamp(val sizeBytes: Long, val mtimeMs: Long)

    @Volatile
    private var verifiedStamp: Stamp? = null

    @Volatile
    private var stickyFailure: String? = null

    /** Size+mtime of a file that already failed SHA-256, so
     *  refresh() reports Failed instead of re-verifying forever. */
    @Volatile
    private var failedStamp: Stamp? = null

    @Volatile
    private var cancelRequested = false

    @Volatile
    private var activeConnection: HttpURLConnection? = null

    @Volatile
    private var worker: Thread? = null

    private val lock = Any()

    /**
     * Cheap state refresh for UI polling / engine selection: stats
     * the file and compares the verified stamp, but never hashes
     * on the calling thread. If a full verify is needed it starts
     * one in the background and reports [WhisperModelState
     * .Verifying] until it lands.
     */
    fun refresh(): WhisperModelState {
        synchronized(lock) {
            val current = state
            if (current is WhisperModelState.Downloading ||
                current is WhisperModelState.Verifying
            ) {
                return current
            }
            val next = WhisperModelLogic.stateFor(
                fileExists = modelFile.isFile,
                fileSizeBytes = if (modelFile.isFile) modelFile.length() else 0L,
                stampMatches = stampMatchesLocked(),
                stickyFailure = stickyFailure,
                expectedSizeBytes = expectedSizeBytes,
                knownBadStampMatches = failedStampMatchesLocked(),
            )
            state = next
            if (next is WhisperModelState.Verifying) {
                startVerifyLocked()
            }
            return next
        }
    }

    fun isReady(): Boolean = refresh() is WhisperModelState.Ready

    /**
     * Download the model (background thread). [onState] is called
     * on the download thread for progress and the final state;
     * callers hop to the UI thread themselves. No-op (returns
     * false) unless the state allows a download.
     */
    fun download(onState: (WhisperModelState) -> Unit = {}): Boolean {
        synchronized(lock) {
            if (!WhisperModelLogic.canDownload(refreshLocked())) return false
            cancelRequested = false
            stickyFailure = null
            failedStamp = null
            state = WhisperModelState.Downloading(0L, 0)
        }
        onState(state)
        val thread = Thread({ runDownload(onState) }, "museme-whisper-download")
        thread.isDaemon = true
        worker = thread
        thread.start()
        return true
    }

    /** Cancel an in-flight download; the partial file is deleted. */
    fun cancelDownload() {
        cancelRequested = true
        try {
            activeConnection?.disconnect()
        } catch (e: Exception) {
            // The download thread's flag check still ends it.
        }
    }

    /** Delete model + partial + stamp. Cancels any download. */
    fun deleteModel() {
        cancelDownload()
        synchronized(lock) {
            verifiedStamp = null
            stickyFailure = null
            failedStamp = null
            modelFile.delete()
            partFile.delete()
            stampFile.delete()
            state = WhisperModelState.Missing
        }
    }

    // --- internals ---------------------------------------------------

    private fun refreshLocked(): WhisperModelState {
        // refresh() synchronizes on the same (reentrant) lock.
        return refresh()
    }

    private fun stampMatchesLocked(): Boolean {
        if (!modelFile.isFile) return false
        val size = modelFile.length()
        val mtime = modelFile.lastModified()
        verifiedStamp?.let { return it.sizeBytes == size && it.mtimeMs == mtime }
        val fromDisk = readStampFile() ?: return false
        return if (fromDisk.sizeBytes == size && fromDisk.mtimeMs == mtime) {
            verifiedStamp = fromDisk
            true
        } else {
            false
        }
    }

    private fun failedStampMatchesLocked(): Boolean {
        val failed = failedStamp ?: return false
        return modelFile.isFile &&
            failed.sizeBytes == modelFile.length() &&
            failed.mtimeMs == modelFile.lastModified()
    }

    private fun readStampFile(): Stamp? = try {
        val parts = stampFile.readText().trim().split(" ")
        if (parts.size != 3) {
            null
        } else {
            val size = parts[0].toLong()
            val mtime = parts[1].toLong()
            if (parts[2].equals(expectedSha256, ignoreCase = true)) {
                Stamp(size, mtime)
            } else {
                null
            }
        }
    } catch (e: Exception) {
        null
    }

    private fun writeStampLocked() {
        val stamp = Stamp(modelFile.length(), modelFile.lastModified())
        verifiedStamp = stamp
        try {
            voiceDir.mkdirs()
            stampFile.writeText(
                "${stamp.sizeBytes} ${stamp.mtimeMs} $expectedSha256",
            )
        } catch (e: IOException) {
            // In-memory stamp still covers this process.
        }
    }

    private fun startVerifyLocked() {
        val thread = Thread({
            val ok = try {
                modelFile.isFile &&
                    modelFile.length() == expectedSizeBytes &&
                    modelFile.inputStream().use {
                        WhisperModelLogic.sha256Hex(it)
                    }.equals(expectedSha256, ignoreCase = true)
            } catch (e: Exception) {
                false
            }
            synchronized(lock) {
                if (state !is WhisperModelState.Verifying) return@Thread
                if (ok) {
                    stickyFailure = null
                    writeStampLocked()
                    state = WhisperModelState.Ready
                } else {
                    val message =
                        "The voice model file failed SHA-256 " +
                            "verification, so it won't be used. " +
                            "Delete it and download it again."
                    stickyFailure = message
                    if (modelFile.isFile) {
                        failedStamp = Stamp(
                            modelFile.length(), modelFile.lastModified(),
                        )
                    }
                    state = WhisperModelState.Failed(message)
                }
            }
        }, "museme-whisper-verify")
        thread.isDaemon = true
        worker = thread
        thread.start()
    }

    private fun runDownload(onState: (WhisperModelState) -> Unit) {
        fun publish(next: WhisperModelState) {
            synchronized(lock) { state = next }
            onState(next)
        }

        fun fail(message: String) {
            partFile.delete()
            synchronized(lock) { stickyFailure = message }
            publish(WhisperModelState.Failed(message))
        }

        try {
            voiceDir.mkdirs()
            partFile.delete()
            val connection = openConnection(downloadUrl)
            activeConnection = connection
            // Hugging Face redirects to its CDN; https -> https is
            // followed, https -> http never is. The app also sets
            // usesCleartextTraffic=false.
            connection.instanceFollowRedirects = true
            connection.connectTimeout = 15_000
            connection.readTimeout = 30_000
            connection.setRequestProperty("User-Agent", "MuseME-Android")
            val code = connection.responseCode
            if (code != HttpURLConnection.HTTP_OK) {
                fail(
                    "Model download failed (HTTP $code). " +
                        "Check the connection and try again.",
                )
                return
            }
            var downloaded = 0L
            var lastPercent = -1
            connection.inputStream.use { input ->
                partFile.outputStream().use { output ->
                    val buffer = ByteArray(64 * 1024)
                    while (true) {
                        if (cancelRequested) break
                        val read = input.read(buffer)
                        if (read < 0) break
                        if (read == 0) continue
                        output.write(buffer, 0, read)
                        downloaded += read
                        val percent = WhisperModelLogic.progressPercent(
                            downloaded, expectedSizeBytes,
                        )
                        if (percent != lastPercent) {
                            lastPercent = percent
                            publish(
                                WhisperModelState.Downloading(downloaded, percent),
                            )
                        }
                        if (downloaded > expectedSizeBytes) break
                    }
                }
            }
            if (cancelRequested) {
                partFile.delete()
                synchronized(lock) { stickyFailure = null }
                publish(WhisperModelState.Missing)
                return
            }
            if (downloaded != expectedSizeBytes) {
                fail(
                    "Model download was incomplete " +
                        "(${WhisperModelLogic.formatMb(downloaded)} of " +
                        "${WhisperModelLogic.formatMb(expectedSizeBytes)}). " +
                        "Try again on a stable connection.",
                )
                return
            }
            publish(WhisperModelState.Verifying)
            val actualSha = partFile.inputStream().use {
                WhisperModelLogic.sha256Hex(it)
            }
            if (!actualSha.equals(expectedSha256, ignoreCase = true)) {
                fail(
                    "The downloaded model failed SHA-256 " +
                        "verification and was deleted. Try again.",
                )
                return
            }
            synchronized(lock) {
                modelFile.delete()
                if (!partFile.renameTo(modelFile)) {
                    // Same-directory rename should not fail; copy as
                    // a last resort rather than lose the download.
                    partFile.copyTo(modelFile, overwrite = true)
                    partFile.delete()
                }
                stickyFailure = null
                writeStampLocked()
                state = WhisperModelState.Ready
            }
            onState(state)
        } catch (e: Exception) {
            if (cancelRequested) {
                partFile.delete()
                synchronized(lock) { stickyFailure = null }
                publish(WhisperModelState.Missing)
            } else {
                fail(
                    "Model download failed: ${e.message ?: "network error"}. " +
                        "Check the connection and try again.",
                )
            }
        } finally {
            activeConnection = null
        }
    }

    companion object {
        @Volatile
        private var instance: WhisperModelManager? = null

        /** Process-wide manager rooted at the app files dir. */
        fun get(filesDir: File): WhisperModelManager =
            instance ?: synchronized(this) {
                instance ?: WhisperModelManager(filesDir).also { instance = it }
            }
    }
}
