package com.medev.museme

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test
import java.io.ByteArrayInputStream
import java.io.File
import java.io.InputStream
import java.net.HttpURLConnection
import java.net.URL
import java.nio.file.Files

class WhisperModelLogicTest {

    // --- Pinned model identity ----------------------------------------

    @Test
    fun modelConstantsArePinned() {
        assertEquals("ggml-tiny-q5_1.bin", WhisperModelLogic.MODEL_FILE_NAME)
        assertEquals(32_152_673L, WhisperModelLogic.MODEL_SIZE_BYTES)
        assertEquals(
            "818710568da3ca15689e31a743197b520007872ff9576237bda97bd1b469c3d7",
            WhisperModelLogic.MODEL_SHA256,
        )
        assertTrue(WhisperModelLogic.MODEL_URL.startsWith("https://"))
        assertTrue(
            WhisperModelLogic.MODEL_URL.endsWith("ggml-tiny-q5_1.bin"),
        )
        assertTrue(WhisperModelLogic.isExpectedSize(32_152_673L))
        assertFalse(WhisperModelLogic.isExpectedSize(32_152_672L))
        assertFalse(WhisperModelLogic.isExpectedSize(0L))
    }

    @Test
    fun sha256KnownVectorsAndHashMatch() {
        // Well-known SHA-256 test vectors.
        assertEquals(
            "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
            WhisperModelLogic.sha256Hex(ByteArray(0)),
        )
        assertEquals(
            "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
            WhisperModelLogic.sha256Hex("abc".toByteArray()),
        )
        assertEquals(
            WhisperModelLogic.sha256Hex("abc".toByteArray()),
            WhisperModelLogic.sha256Hex(
                ByteArrayInputStream("abc".toByteArray()),
            ),
        )
        assertTrue(WhisperModelLogic.hashMatches(WhisperModelLogic.MODEL_SHA256))
        assertTrue(
            WhisperModelLogic.hashMatches(
                WhisperModelLogic.MODEL_SHA256.uppercase(),
            ),
        )
        assertFalse(WhisperModelLogic.hashMatches("0".repeat(64)))
        assertFalse(WhisperModelLogic.hashMatches(""))
    }

    @Test
    fun progressAndSizeLabels() {
        assertEquals(0, WhisperModelLogic.progressPercent(0))
        assertEquals(0, WhisperModelLogic.progressPercent(-5))
        assertEquals(50, WhisperModelLogic.progressPercent(500, 1000))
        // Half of the odd pinned size floors to 49%.
        assertEquals(
            49,
            WhisperModelLogic.progressPercent(
                WhisperModelLogic.MODEL_SIZE_BYTES / 2,
            ),
        )
        assertEquals(
            100,
            WhisperModelLogic.progressPercent(
                WhisperModelLogic.MODEL_SIZE_BYTES,
            ),
        )
        // Over-download clamps instead of reporting >100%.
        assertEquals(
            100,
            WhisperModelLogic.progressPercent(
                WhisperModelLogic.MODEL_SIZE_BYTES * 2,
            ),
        )
        assertEquals("32.2 MB", WhisperModelLogic.formatMb(32_152_673L))
        assertEquals("0.0 MB", WhisperModelLogic.formatMb(0L))
    }

    // --- State decisions ------------------------------------------------

    @Test
    fun stateForDiskFacts() {
        val size = WhisperModelLogic.MODEL_SIZE_BYTES
        assertEquals(
            WhisperModelState.Missing,
            WhisperModelLogic.stateFor(false, 0, false, null),
        )
        // A download failure stays visible (retry) with no file.
        assertTrue(
            WhisperModelLogic.stateFor(false, 0, false, "boom")
                is WhisperModelState.Failed,
        )
        // Wrong size on disk: corrupt, never used.
        assertTrue(
            WhisperModelLogic.stateFor(true, size - 1, false, null)
                is WhisperModelState.Failed,
        )
        assertTrue(
            WhisperModelLogic.stateFor(true, size + 1, true, null)
                is WhisperModelState.Failed,
        )
        // Right size + verified stamp: ready without re-hashing.
        assertEquals(
            WhisperModelState.Ready,
            WhisperModelLogic.stateFor(true, size, true, null),
        )
        // Right size, no stamp yet: full verify first.
        assertEquals(
            WhisperModelState.Verifying,
            WhisperModelLogic.stateFor(true, size, false, null),
        )
        // Already proven corrupt (same size+mtime): stays Failed,
        // refresh must not loop re-verifying it.
        assertTrue(
            WhisperModelLogic.stateFor(
                true, size, false, "corrupt",
                knownBadStampMatches = true,
            ) is WhisperModelState.Failed,
        )
    }

    @Test
    fun downloadAndDeleteAvailability() {
        assertTrue(WhisperModelLogic.canDownload(WhisperModelState.Missing))
        assertTrue(
            WhisperModelLogic.canDownload(WhisperModelState.Failed("x")),
        )
        assertFalse(WhisperModelLogic.canDownload(WhisperModelState.Ready))
        assertFalse(
            WhisperModelLogic.canDownload(
                WhisperModelState.Downloading(1, 1),
            ),
        )
        assertFalse(WhisperModelLogic.canDownload(WhisperModelState.Verifying))

        assertTrue(WhisperModelLogic.canDelete(WhisperModelState.Ready))
        assertTrue(
            WhisperModelLogic.canDelete(WhisperModelState.Failed("x")),
        )
        assertFalse(WhisperModelLogic.canDelete(WhisperModelState.Missing))
        assertFalse(
            WhisperModelLogic.canDelete(
                WhisperModelState.Downloading(1, 1),
            ),
        )
    }

    @Test
    fun engineSelectionPrefersWhisperThenSystemThenRefuses() {
        // Model ready + native lib: whisper, even if a system
        // recognizer also exists.
        assertEquals(
            VoiceEngine.WHISPER,
            WhisperModelLogic.selectEngine(true, true, true),
        )
        assertEquals(
            VoiceEngine.WHISPER,
            WhisperModelLogic.selectEngine(true, true, false),
        )
        // Model missing: system recognizer when present.
        assertEquals(
            VoiceEngine.SYSTEM,
            WhisperModelLogic.selectEngine(false, true, true),
        )
        // Model ready but native lib missing: system, not a crash.
        assertEquals(
            VoiceEngine.SYSTEM,
            WhisperModelLogic.selectEngine(true, false, true),
        )
        // Neither: refuse (never cloud).
        assertEquals(
            VoiceEngine.NONE,
            WhisperModelLogic.selectEngine(false, true, false),
        )
        assertEquals(
            VoiceEngine.NONE,
            WhisperModelLogic.selectEngine(true, false, false),
        )
        assertEquals(
            VoiceEngine.NONE,
            WhisperModelLogic.selectEngine(false, false, false),
        )
    }

    @Test
    fun whisperThreadCountIsBounded() {
        assertEquals(1, WhisperModelLogic.whisperThreads(1))
        assertEquals(1, WhisperModelLogic.whisperThreads(2))
        assertEquals(3, WhisperModelLogic.whisperThreads(4))
        assertEquals(4, WhisperModelLogic.whisperThreads(8))
        assertEquals(4, WhisperModelLogic.whisperThreads(64))
    }

    // --- Audio preparation ----------------------------------------------

    @Test
    fun pcmConversionAndSilenceGate() {
        assertEquals(0f, WhisperAudio.pcm16ToFloat(0), 0.0001f)
        assertEquals(0.5f, WhisperAudio.pcm16ToFloat(16384), 0.0001f)
        assertEquals(-1f, WhisperAudio.pcm16ToFloat(-32768), 0.0001f)

        val silence = FloatArray(WhisperAudio.SAMPLE_RATE_HZ)
        assertTrue(WhisperAudio.isSilent(silence, silence.size))
        assertTrue(WhisperAudio.isSilent(silence, 0))

        val speech = FloatArray(WhisperAudio.SAMPLE_RATE_HZ) { 0.1f }
        assertFalse(WhisperAudio.isSilent(speech, speech.size))
        assertEquals(0.1f, WhisperAudio.rms(speech, speech.size), 0.0001f)
    }

    @Test
    fun vadGateRefusesSilenceHissAndClicksButPassesSpeech() {
        val n = WhisperAudio.SAMPLE_RATE_HZ * 3 // 3 s, like the host test

        // Pure silence: whisper hallucinated "you" on this; the
        // gate must refuse it before any native call.
        assertTrue(WhisperAudio.isSilent(FloatArray(n), n))

        // Steady hiss above the RMS floor but with no speech peak.
        val hiss = FloatArray(n) { 0.006f }
        assertTrue(WhisperAudio.rms(hiss, n) >= WhisperAudio.SILENCE_RMS)
        assertTrue(WhisperAudio.isSilent(hiss, n))

        // Sparse clicks: peak present, RMS far below speech.
        val clicks = FloatArray(n)
        for (i in 0 until n step 16000) clicks[i] = 0.5f // RMS ~0.004
        assertTrue(WhisperAudio.peak(clicks, n) >= WhisperAudio.SILENCE_PEAK)
        assertTrue(WhisperAudio.isSilent(clicks, n))

        // Low-level room tone under both thresholds.
        val roomTone = FloatArray(n) { if (it % 2 == 0) 0.003f else -0.003f }
        assertTrue(WhisperAudio.isSilent(roomTone, n))

        // Speech-like bursts (10% duty cycle at 0.2 amplitude):
        // RMS ~0.063, peak 0.2 -> passes.
        val speech = FloatArray(n) { if (it % 10 == 0) 0.2f else 0f }
        assertFalse(WhisperAudio.isSilent(speech, speech.size))

        // Quiet speech: low RMS but real peaks -> passes.
        val quiet = FloatArray(n) { if (it % 20 == 0) 0.08f else 0.001f }
        assertTrue(WhisperAudio.peak(quiet, n) >= WhisperAudio.SILENCE_PEAK)
        assertFalse(WhisperAudio.isSilent(quiet, quiet.size))

        assertEquals(0.005f, WhisperAudio.SILENCE_RMS, 0.000001f)
        assertEquals(0.02f, WhisperAudio.SILENCE_PEAK, 0.000001f)
        assertEquals(0.2f, WhisperAudio.peak(speech, speech.size), 0.0001f)
        assertEquals(0f, WhisperAudio.peak(speech, 0), 0.0001f)
    }

    @Test
    fun trimRemovesLeadingAndTrailingSilenceWithPadding() {
        val rate = WhisperAudio.SAMPLE_RATE_HZ
        // 1 s silence + 1 s speech + 1 s silence.
        val samples = FloatArray(rate * 3)
        for (i in rate until rate * 2) samples[i] = 0.2f
        val range = WhisperAudio.trimmedRange(samples, samples.size)
        // 150 ms padding kept on both sides of the speech.
        assertEquals(rate - WhisperAudio.TRIM_PADDING_SAMPLES, range.first)
        assertEquals(
            rate * 2 + WhisperAudio.TRIM_PADDING_SAMPLES - 1, range.last,
        )

        val prepared = WhisperAudio.prepare(samples, samples.size)
        assertEquals(
            rate + WhisperAudio.TRIM_PADDING_SAMPLES * 2, prepared.size,
        )
        assertEquals(0f, prepared[0], 0.0001f)
        assertEquals(
            0.2f, prepared[WhisperAudio.TRIM_PADDING_SAMPLES], 0.0001f,
        )

        // Speech at the very start/end is never trimmed away.
        val edge = FloatArray(rate) { 0.2f }
        assertEquals(0, WhisperAudio.trimmedRange(edge, rate).first)
        assertEquals(rate - 1, WhisperAudio.trimmedRange(edge, rate).last)

        // All silence: full range (gate refuses it upstream).
        val silence = FloatArray(rate)
        val silenceRange = WhisperAudio.trimmedRange(silence, rate)
        assertEquals(0, silenceRange.first)
        assertEquals(rate - 1, silenceRange.last)
    }

    @Test
    fun preparePadsToOneSecondAndCapsAtTen() {
        val short = FloatArray(100) { 0.25f }
        val padded = WhisperAudio.prepare(short, 100)
        assertEquals(WhisperAudio.SAMPLE_RATE_HZ, padded.size)
        assertEquals(0.25f, padded[99], 0.0001f)
        assertEquals(0f, padded[100], 0.0001f)

        val long = FloatArray(WhisperAudio.MAX_SAMPLES + 5000) { 0.5f }
        val capped = WhisperAudio.prepare(long, long.size)
        assertEquals(WhisperAudio.MAX_SAMPLES, capped.size)

        assertEquals(160_000, WhisperAudio.MAX_SAMPLES)
        assertTrue(WhisperAudio.MIN_SAMPLES < WhisperAudio.SAMPLE_RATE_HZ)
    }

    // --- Manager: download / verify / delete (fake connection) ----------

    private class FakeConnection(
        url: String,
        private val body: ByteArray,
        private val code: Int = HttpURLConnection.HTTP_OK,
        private val chunkDelayMs: Long = 0,
    ) : HttpURLConnection(URL(url)) {
        override fun connect() {}
        override fun disconnect() {}
        override fun usingProxy(): Boolean = false
        override fun getResponseCode(): Int = code
        override fun getInputStream(): InputStream =
            object : ByteArrayInputStream(body) {
                override fun read(b: ByteArray, off: Int, len: Int): Int {
                    if (chunkDelayMs > 0) Thread.sleep(chunkDelayMs)
                    return super.read(b, off, minOf(len, 4096))
                }
            }
    }

    private fun tempDir(): File =
        Files.createTempDirectory("museme-whisper-test").toFile()

    private fun payload(size: Int = 100_000): ByteArray =
        ByteArray(size) { (it * 31 % 251).toByte() }

    private fun manager(
        dir: File,
        body: ByteArray,
        expectedSize: Long = body.size.toLong(),
        expectedSha: String = WhisperModelLogic.sha256Hex(body),
        code: Int = HttpURLConnection.HTTP_OK,
        chunkDelayMs: Long = 0,
    ): WhisperModelManager = WhisperModelManager(
        baseDir = dir,
        expectedSizeBytes = expectedSize,
        expectedSha256 = expectedSha,
        downloadUrl = "https://example.invalid/ggml-tiny-q5_1.bin",
        openConnection = { url -> FakeConnection(url, body, code, chunkDelayMs) },
    )

    private fun awaitState(
        manager: WhisperModelManager,
        description: String,
        predicate: (WhisperModelState) -> Boolean,
    ): WhisperModelState {
        val deadline = System.currentTimeMillis() + 10_000
        while (System.currentTimeMillis() < deadline) {
            val state = manager.refresh()
            if (predicate(state)) return state
            Thread.sleep(10)
        }
        fail("timed out waiting for $description; state=${manager.state}")
        throw AssertionError("unreachable")
    }

    @Test
    fun downloadVerifiesAndBecomesReadyThenDeletes() {
        val dir = tempDir()
        val body = payload()
        val manager = manager(dir, body)
        assertEquals(WhisperModelState.Missing, manager.refresh())

        val seen = mutableListOf<WhisperModelState>()
        assertTrue(manager.download { seen.add(it) })
        awaitState(manager, "Ready") { it is WhisperModelState.Ready }

        assertTrue(manager.modelFile.isFile)
        assertTrue(body.contentEquals(manager.modelFile.readBytes()))
        assertTrue(
            File(
                manager.modelFile.parentFile,
                WhisperModelLogic.MODEL_FILE_NAME + ".part",
            ).exists().not(),
        )
        assertTrue(seen.any { it is WhisperModelState.Downloading })
        assertTrue(seen.last() is WhisperModelState.Ready)
        // Second download refused while ready.
        assertFalse(manager.download())

        manager.deleteModel()
        assertEquals(WhisperModelState.Missing, manager.refresh())
        assertFalse(manager.modelFile.exists())
    }

    @Test
    fun downloadHashMismatchFailsAndKeepsNothing() {
        val dir = tempDir()
        val body = payload()
        val manager = manager(
            dir, body,
            expectedSha = WhisperModelLogic.sha256Hex(payload(999)),
        )
        assertTrue(manager.download())
        val failed = awaitState(manager, "Failed") {
            it is WhisperModelState.Failed
        } as WhisperModelState.Failed
        assertTrue(failed.message.contains("SHA-256"))
        assertFalse(manager.modelFile.exists())
        assertFalse(
            File(
                dir, "voice/" + WhisperModelLogic.MODEL_FILE_NAME + ".part",
            ).exists(),
        )
        // Retry is allowed from Failed.
        assertTrue(WhisperModelLogic.canDownload(manager.state))
    }

    @Test
    fun downloadSizeMismatchAndHttpErrorFail() {
        val body = payload()
        val short = manager(
            tempDir(), body, expectedSize = body.size + 1L,
        )
        assertTrue(short.download())
        val failed = awaitState(short, "Failed (size)") {
            it is WhisperModelState.Failed
        } as WhisperModelState.Failed
        assertTrue(failed.message.contains("incomplete"))
        assertFalse(short.modelFile.exists())

        val http = manager(tempDir(), body, code = 404)
        assertTrue(http.download())
        val httpFailed = awaitState(http, "Failed (http)") {
            it is WhisperModelState.Failed
        } as WhisperModelState.Failed
        assertTrue(httpFailed.message.contains("404"))
    }

    @Test
    fun cancelDownloadDiscardsPartial() {
        val dir = tempDir()
        val body = payload(2_000_000)
        val manager = manager(dir, body, chunkDelayMs = 5)
        assertTrue(manager.download())
        awaitState(manager, "Downloading") {
            it is WhisperModelState.Downloading && it.percent > 0
        }
        manager.cancelDownload()
        awaitState(manager, "Missing after cancel") {
            it is WhisperModelState.Missing
        }
        assertFalse(manager.modelFile.exists())
        assertFalse(
            File(
                dir, "voice/" + WhisperModelLogic.MODEL_FILE_NAME + ".part",
            ).exists(),
        )
    }

    @Test
    fun existingFileVerifiesOnceThenUsesStamp() {
        val dir = tempDir()
        val body = payload()
        val voiceDir = File(dir, "voice").apply { mkdirs() }
        File(voiceDir, WhisperModelLogic.MODEL_FILE_NAME).writeBytes(body)

        val first = manager(dir, body)
        // First check: full SHA-256 in the background, then Ready.
        awaitState(first, "Ready after verify") {
            it is WhisperModelState.Ready
        }
        // A fresh manager (new process) trusts the size+mtime
        // stamp: Ready immediately, no Verifying state.
        val second = manager(dir, body)
        assertEquals(WhisperModelState.Ready, second.refresh())
    }

    @Test
    fun corruptExistingFileFailsVerification() {
        val dir = tempDir()
        val body = payload()
        val voiceDir = File(dir, "voice").apply { mkdirs() }
        val corrupt = body.copyOf().also { it[0] = (it[0] + 1).toByte() }
        File(voiceDir, WhisperModelLogic.MODEL_FILE_NAME).writeBytes(corrupt)

        val manager = manager(dir, body)
        val failed = awaitState(manager, "Failed (corrupt)") {
            it is WhisperModelState.Failed
        } as WhisperModelState.Failed
        assertTrue(failed.message.contains("SHA-256"))
        assertFalse(manager.isReady())
    }

    @Test
    fun wrongSizeExistingFileFailsImmediately() {
        val dir = tempDir()
        val body = payload()
        val voiceDir = File(dir, "voice").apply { mkdirs() }
        File(voiceDir, WhisperModelLogic.MODEL_FILE_NAME)
            .writeBytes(body.copyOf(body.size - 10))

        val manager = manager(dir, body)
        val state = manager.refresh()
        assertTrue(state is WhisperModelState.Failed)
        assertTrue(
            (state as WhisperModelState.Failed).message
                .contains("corrupt"),
        )
    }
}
