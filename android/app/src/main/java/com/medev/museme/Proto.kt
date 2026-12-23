package com.medev.museme

import org.bouncycastle.crypto.params.Ed25519PublicKeyParameters
import org.bouncycastle.crypto.signers.Ed25519Signer
import java.security.MessageDigest
import java.text.SimpleDateFormat
import java.util.Base64
import java.util.Date
import java.util.Locale
import java.util.TimeZone
import kotlin.math.abs

/**
 * Pure protocol logic, byte-compatible with the Go reference
 * (internal/proto and internal/pairing in the MuseME repo).
 * No Android APIs here so it is unit-testable on the JVM.
 */
object Proto {
    const val HEADER_TIMESTAMP = "X-MuseME-Timestamp"
    const val HEADER_NONCE = "X-MuseME-Nonce"
    const val HEADER_SIGNATURE = "X-MuseME-Signature"

    /** Accepted clock drift for signed requests, seconds (Go: MaxClockSkew). */
    const val MAX_CLOCK_SKEW_SEC = 120L

    /** App version, single-sourced from versionName in app/build.gradle.kts
     *  via the generated BuildConfig (manual build generates it too).
     *  Never hardcode a version string here. */
    val VERSION: String = BuildConfig.VERSION_NAME
    const val PORT = 8765

    fun sha256(data: ByteArray): ByteArray =
        MessageDigest.getInstance("SHA-256").digest(data)

    fun sha256Hex(data: ByteArray): String = hex(sha256(data))

    fun hex(data: ByteArray): String {
        val sb = StringBuilder(data.size * 2)
        for (b in data) {
            val v = b.toInt() and 0xFF
            sb.append("0123456789abcdef"[v ushr 4])
            sb.append("0123456789abcdef"[v and 0x0F])
        }
        return sb.toString()
    }

    /** Canonical string covered by the Ed25519 signature (Go: SigningString). */
    fun signingString(
        method: String,
        path: String,
        timestamp: Long,
        nonce: String,
        body: ByteArray,
    ): String = listOf(
        method.uppercase(Locale.US),
        path,
        timestamp.toString(),
        nonce,
        sha256Hex(body),
    ).joinToString("\n")

    /**
     * Verify a signed request. Returns null when valid, otherwise a short
     * reason for the audit log (never sent to the client verbatim).
     * Replay tracking is the caller's job (NonceCache).
     */
    fun verify(
        publicKey: ByteArray,
        method: String,
        path: String,
        tsHeader: String?,
        nonce: String?,
        sigHeader: String?,
        body: ByteArray,
        nowEpochSec: Long,
    ): String? {
        if (publicKey.size != 32) return "bad public key"
        val ts = tsHeader?.toLongOrNull() ?: return "bad timestamp"
        if (abs(nowEpochSec - ts) > MAX_CLOCK_SKEW_SEC) {
            return "timestamp outside allowed skew"
        }
        if (nonce == null || nonce.length < 16 || nonce.length > 128) {
            return "bad nonce"
        }
        val sig = try {
            Base64.getDecoder().decode(sigHeader ?: "")
        } catch (e: IllegalArgumentException) {
            return "bad signature encoding"
        }
        if (sig.size != 64) return "bad signature encoding"
        val message = signingString(method, path, ts, nonce, body)
            .toByteArray(Charsets.UTF_8)
        val ok = try {
            val signer = Ed25519Signer()
            signer.init(false, Ed25519PublicKeyParameters(publicKey, 0))
            signer.update(message, 0, message.size)
            signer.verifySignature(sig)
        } catch (e: Exception) {
            false
        }
        return if (ok) null else "signature mismatch"
    }

    /** SHA-256 hex fingerprint of a raw Ed25519 public key (Go: KeyFingerprint). */
    fun keyFingerprint(publicKey: ByteArray): String = sha256Hex(publicKey)

    /** RFC 3339 UTC, e.g. 2026-12-21T12:00:00Z (Go: time.RFC3339). */
    fun rfc3339(epochMs: Long): String {
        val fmt = SimpleDateFormat("yyyy-MM-dd'T'HH:mm:ss'Z'", Locale.US)
        fmt.timeZone = TimeZone.getTimeZone("UTC")
        return fmt.format(Date(epochMs))
    }
}

/** Pairing-code encoding: base64url-no-pad of the JSON payload (Go: Code.Encode). */
object PairingCode {
    fun encode(addr: String, fingerprint: String, token: String, expiresAtRfc3339: String): String {
        // Values are addr/hex/RFC3339 by construction; still escape for safety.
        val json = "{" +
            "\"addr\":\"${escape(addr)}\"," +
            "\"fingerprint\":\"${escape(fingerprint)}\"," +
            "\"token\":\"${escape(token)}\"," +
            "\"expires_at\":\"${escape(expiresAtRfc3339)}\"" +
            "}"
        return Base64.getUrlEncoder().withoutPadding()
            .encodeToString(json.toByteArray(Charsets.UTF_8))
    }

    private fun escape(s: String): String =
        s.replace("\\", "\\\\").replace("\"", "\\\"")
}

enum class ClaimResult { OK, WRONG_TOKEN, EXPIRED, CLOSED }

/**
 * One open pairing window (Go: pairing.Window). In-memory only,
 * 10-minute TTL, single-use, max 5 wrong attempts, constant-time
 * token comparison. Not thread-safe: callers synchronize on it.
 */
class PairingWindow(
    private var token: String,
    val expiresAtMs: Long,
) {
    private var attempts = 0
    private var closed = false

    fun isOpen(nowMs: Long): Boolean = !closed && nowMs < expiresAtMs

    fun attempts(): Int = attempts

    fun close() {
        closed = true
        token = ""
    }

    fun claim(candidate: String, nowMs: Long): ClaimResult {
        if (closed) return ClaimResult.CLOSED
        if (nowMs >= expiresAtMs) {
            close()
            return ClaimResult.EXPIRED
        }
        if (MessageDigest.isEqual(
                candidate.toByteArray(Charsets.UTF_8),
                token.toByteArray(Charsets.UTF_8),
            )
        ) {
            close() // single-use, whatever the user decides next
            return ClaimResult.OK
        }
        attempts++
        if (attempts >= MAX_ATTEMPTS) close()
        return ClaimResult.WRONG_TOKEN
    }

    companion object {
        const val TTL_MS = 10L * 60L * 1000L
        const val MAX_ATTEMPTS = 5
    }
}

/** Anti-replay nonce cache: a nonce is accepted once per 10 minutes. */
class NonceCache(private val ttlMs: Long = 10L * 60L * 1000L) {
    private val seen = HashMap<String, Long>()

    /** Returns true if [nonce] is fresh (and records it), false on replay. */
    @Synchronized
    fun checkAndRecord(nonce: String, nowMs: Long): Boolean {
        val it = seen.entries.iterator()
        while (it.hasNext()) {
            if (nowMs > it.next().value) it.remove()
        }
        if (seen.containsKey(nonce)) return false
        seen[nonce] = nowMs + ttlMs
        return true
    }
}

/** Relative-path handling for the SAF shared folder. */
object Paths {
    /**
     * Split a client-supplied relative path into segments, or null when it
     * tries to escape the shared folder. "" and "." mean the root itself
     * (empty segment list). Absolute paths, "..", backslashes, NUL and
     * empty interior segments are rejected; a single leading/trailing
     * slash is tolerated.
     */
    fun segments(raw: String?): List<String>? {
        val path = (raw ?: "").trim()
        if (path.isEmpty() || path == ".") return emptyList()
        if (path.contains('\\') || path.contains('\u0000')) return null
        val trimmed = path.removePrefix("/").removeSuffix("/")
        if (trimmed.isEmpty()) return emptyList()
        val parts = trimmed.split('/')
        for (part in parts) {
            if (part.isEmpty() || part == "." || part == "..") return null
        }
        return parts
    }
}

/** Tailnet (Tailscale CGNAT 100.64.0.0/10) address check. */
object NetCheck {
    fun isTailnetIpv4(ip: String): Boolean {
        val parts = ip.split('.')
        if (parts.size != 4) return false
        val octets = IntArray(4)
        for (i in 0..3) {
            val n = parts[i].toIntOrNull() ?: return false
            if (n < 0 || n > 255) return false
            // Reject leading-zero forms ("010") that parsers disagree on.
            if (parts[i].length > 1 && parts[i][0] == '0') return false
            octets[i] = n
        }
        return octets[0] == 100 && octets[1] in 64..127
    }
}

/** Audit hash-chain entry hash (Go: entryHash). */
object AuditHash {
    val GENESIS: String = "0".repeat(64)

    fun entryHash(prev: String, ts: String, event: String, detail: String, result: String): String =
        Proto.sha256Hex(
            listOf(prev, ts, event, detail, result)
                .joinToString("\n")
                .toByteArray(Charsets.UTF_8),
        )
}

/**
 * Chunked HTTP request reader. Deliberately avoids
 * BufferedInputStream.read() single-byte reads on the Conscrypt
 * SSLSocket stream (the v0.1.0 live pairing EOF: handshake completed,
 * then the connection died with no response and no audit entry).
 * Reads the raw stream in 8 KiB chunks and parses lines/body from
 * the internal buffer, so the TLS layer only ever sees bulk reads.
 */
class HttpReader(private val input: java.io.InputStream) {
    private val buffer = ByteArray(8192)
    private var start = 0
    private var end = 0
    private var eof = false

    private fun fill(): Boolean {
        if (eof) return false
        if (start > 0) {
            System.arraycopy(buffer, start, buffer, 0, end - start)
            end -= start
            start = 0
        }
        if (end == buffer.size) return true // full; caller consumes first
        val read = input.read(buffer, end, buffer.size - end)
        if (read < 0) {
            eof = true
            return end > start
        }
        end += read
        return true
    }

    /** Next CRLF-terminated line without the CRLF, or null at clean EOF. */
    fun readLine(limit: Int): String? {
        val out = java.io.ByteArrayOutputStream()
        while (true) {
            if (start >= end) {
                if (!fill() || start >= end) {
                    return if (out.size() == 0) null
                    else out.toString(Charsets.UTF_8.name())
                }
            }
            var i = start
            while (i < end) {
                if (buffer[i] == '\n'.code.toByte() && i > start &&
                    buffer[i - 1] == '\r'.code.toByte()
                ) {
                    out.write(buffer, start, i - 1 - start)
                    start = i + 1
                    if (out.size() > limit) {
                        throw IllegalArgumentException("header line too long")
                    }
                    return out.toString(Charsets.UTF_8.name())
                }
                i++
            }
            // No CRLF in buffer: move all but a trailing CR (it may be
            // half of a CRLF split across chunks) to the accumulator.
            var keep = end
            if (end > start && buffer[end - 1] == '\r'.code.toByte()) keep = end - 1
            if (keep > start) {
                out.write(buffer, start, keep - start)
                start = keep
            }
            if (out.size() > limit) {
                throw IllegalArgumentException("header line too long")
            }
            if (eof) {
                // Flush any held-back CR and finish.
                if (start < end) {
                    out.write(buffer, start, end - start)
                    start = end
                }
                return if (out.size() == 0) null
                else out.toString(Charsets.UTF_8.name())
            }
            if (start == end) {
                start = 0
                end = 0
            }
            if (!fill() && start >= end && out.size() == 0) return null
        }
    }

    /** Exactly [count] body bytes, or throw on truncation. */
    fun readFully(count: Int): ByteArray {
        val body = ByteArray(count)
        var offset = 0
        while (offset < count) {
            if (start < end) {
                val take = minOf(count - offset, end - start)
                System.arraycopy(buffer, start, body, offset, take)
                start += take
                offset += take
            } else {
                start = 0
                end = 0
                if (!fill() || start >= end) {
                    throw IllegalArgumentException("truncated body")
                }
            }
        }
        return body
    }
}
