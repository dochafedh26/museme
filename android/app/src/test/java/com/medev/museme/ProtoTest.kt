package com.medev.museme

import org.bouncycastle.crypto.generators.Ed25519KeyPairGenerator
import org.bouncycastle.crypto.params.Ed25519KeyGenerationParameters
import org.bouncycastle.crypto.params.Ed25519PrivateKeyParameters
import org.bouncycastle.crypto.params.Ed25519PublicKeyParameters
import org.bouncycastle.crypto.signers.Ed25519Signer
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.security.SecureRandom
import java.util.Base64

class ProtoTest {

    private fun keyPair(): Pair<Ed25519PrivateKeyParameters, Ed25519PublicKeyParameters> {
        val generator = Ed25519KeyPairGenerator()
        generator.init(Ed25519KeyGenerationParameters(SecureRandom()))
        val pair = generator.generateKeyPair()
        return pair.getPrivate() as Ed25519PrivateKeyParameters to
            pair.getPublic() as Ed25519PublicKeyParameters
    }

    private fun sign(
        privateKey: Ed25519PrivateKeyParameters,
        method: String,
        path: String,
        ts: Long,
        nonce: String,
        body: ByteArray,
    ): String {
        val message = Proto.signingString(method, path, ts, nonce, body)
            .toByteArray(Charsets.UTF_8)
        val signer = Ed25519Signer()
        signer.init(true, privateKey)
        signer.update(message, 0, message.size)
        return Base64.getEncoder().encodeToString(signer.generateSignature())
    }

    @Test
    fun signingStringMatchesGoFormat() {
        // sha256("") is the well-known empty hash; Go joins with "\n".
        val expected = "POST\n/v1/fs/list\n1700000000\nnonce-0123456789ab\n" +
            "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
        assertEquals(
            expected,
            Proto.signingString(
                "post", "/v1/fs/list", 1700000000L,
                "nonce-0123456789ab", ByteArray(0),
            ),
        )
    }

    @Test
    fun verifyAcceptsValidSignature() {
        val (privateKey, publicKey) = keyPair()
        val body = """{"path":"notes"}""".toByteArray(Charsets.UTF_8)
        val ts = 1_700_000_000L
        val nonce = "0123456789abcdef0123"
        val signature = sign(privateKey, "POST", "/v1/fs/list", ts, nonce, body)
        assertNull(
            Proto.verify(
                publicKey.encoded, "POST", "/v1/fs/list",
                ts.toString(), nonce, signature, body, ts + 30,
            ),
        )
    }

    @Test
    fun verifyRejectsTamperedBodyAndWrongKey() {
        val (privateKey, publicKey) = keyPair()
        val (_, otherPublic) = keyPair()
        val body = "{}".toByteArray(Charsets.UTF_8)
        val ts = 1_700_000_000L
        val nonce = "0123456789abcdef0123"
        val signature = sign(privateKey, "GET", "/v1/status", ts, nonce, body)
        assertEquals(
            "signature mismatch",
            Proto.verify(
                publicKey.encoded, "GET", "/v1/status", ts.toString(), nonce,
                signature, "{\"x\":1}".toByteArray(Charsets.UTF_8), ts,
            ),
        )
        assertEquals(
            "signature mismatch",
            Proto.verify(
                otherPublic.encoded, "GET", "/v1/status", ts.toString(), nonce,
                signature, body, ts,
            ),
        )
    }

    @Test
    fun verifyRejectsSkewAndBadNonceAndBadEncoding() {
        val (privateKey, publicKey) = keyPair()
        val body = ByteArray(0)
        val ts = 1_700_000_000L
        val nonce = "0123456789abcdef0123"
        val signature = sign(privateKey, "GET", "/v1/status", ts, nonce, body)
        assertEquals(
            "timestamp outside allowed skew",
            Proto.verify(
                publicKey.encoded, "GET", "/v1/status", ts.toString(), nonce,
                signature, body, ts + 121,
            ),
        )
        assertEquals(
            "timestamp outside allowed skew",
            Proto.verify(
                publicKey.encoded, "GET", "/v1/status", ts.toString(), nonce,
                signature, body, ts - 121,
            ),
        )
        assertEquals(
            "bad nonce",
            Proto.verify(
                publicKey.encoded, "GET", "/v1/status", ts.toString(), "short",
                signature, body, ts,
            ),
        )
        assertEquals(
            "bad signature encoding",
            Proto.verify(
                publicKey.encoded, "GET", "/v1/status", ts.toString(), nonce,
                "not-base64!!", body, ts,
            ),
        )
        assertEquals(
            "bad timestamp",
            Proto.verify(
                publicKey.encoded, "GET", "/v1/status", "soon", nonce,
                signature, body, ts,
            ),
        )
    }

    @Test
    fun pairingCodeIsBase64UrlNoPadJson() {
        val fingerprint = "ab".repeat(32)
        val token = "0123456789abcdef".repeat(2)
        val code = PairingCode.encode(
            "100.64.1.2:8765", fingerprint, token, "2026-12-21T12:10:00Z",
        )
        assertFalse(code.contains('='))
        assertFalse(code.contains('+'))
        assertFalse(code.contains('/'))
        val json = JSONObject(
            String(Base64.getUrlDecoder().decode(code), Charsets.UTF_8),
        )
        assertEquals("100.64.1.2:8765", json.getString("addr"))
        assertEquals(fingerprint, json.getString("fingerprint"))
        assertEquals(token, json.getString("token"))
        assertEquals("2026-12-21T12:10:00Z", json.getString("expires_at"))
        assertEquals(4, json.length())
    }

    @Test
    fun pairingWindowSingleUseAttemptsAndExpiry() {
        val now = 1_000_000L
        val window = PairingWindow("secret-token-0123456789abcdef", now + PairingWindow.TTL_MS)
        assertTrue(window.isOpen(now))
        assertEquals(ClaimResult.WRONG_TOKEN, window.claim("nope", now))
        assertEquals(1, window.attempts())
        assertEquals(
            ClaimResult.OK,
            window.claim("secret-token-0123456789abcdef", now + 1000),
        )
        // Single-use: even the correct token is refused afterwards.
        assertEquals(
            ClaimResult.CLOSED,
            window.claim("secret-token-0123456789abcdef", now + 2000),
        )

        val limited = PairingWindow("tok", now + PairingWindow.TTL_MS)
        repeat(PairingWindow.MAX_ATTEMPTS) {
            assertEquals(ClaimResult.WRONG_TOKEN, limited.claim("bad", now))
        }
        assertEquals(ClaimResult.CLOSED, limited.claim("tok", now))

        val expiring = PairingWindow("tok", now + 1000)
        assertEquals(ClaimResult.EXPIRED, expiring.claim("tok", now + 1000))
        assertEquals(ClaimResult.CLOSED, expiring.claim("tok", now + 1001))
    }

    @Test
    fun nonceCacheRejectsReplayUntilExpiry() {
        val cache = NonceCache(ttlMs = 1000)
        assertTrue(cache.checkAndRecord("nonce-0123456789", 0))
        assertFalse(cache.checkAndRecord("nonce-0123456789", 500))
        assertTrue(cache.checkAndRecord("nonce-0123456789", 1001))
    }

    @Test
    fun pathSegmentsRejectTraversal() {
        assertEquals(emptyList<String>(), Paths.segments(""))
        assertEquals(emptyList<String>(), Paths.segments("."))
        assertEquals(emptyList<String>(), Paths.segments("/"))
        assertEquals(listOf("a", "b.txt"), Paths.segments("a/b.txt"))
        assertEquals(listOf("a", "b.txt"), Paths.segments("/a/b.txt/"))
        assertNull(Paths.segments("../secret"))
        assertNull(Paths.segments("a/../../secret"))
        assertNull(Paths.segments("a/./b"))
        assertNull(Paths.segments("a//b"))
        assertNull(Paths.segments("a\\b"))
        assertNotNull(Paths.segments("my file (1).pdf"))
    }

    @Test
    fun tailnetRangeCheck() {
        assertTrue(NetCheck.isTailnetIpv4("100.64.0.1"))
        assertTrue(NetCheck.isTailnetIpv4("100.127.255.254"))
        assertFalse(NetCheck.isTailnetIpv4("100.63.0.1"))
        assertFalse(NetCheck.isTailnetIpv4("100.128.0.1"))
        assertFalse(NetCheck.isTailnetIpv4("192.168.1.10"))
        assertFalse(NetCheck.isTailnetIpv4("10.0.0.1"))
        assertFalse(NetCheck.isTailnetIpv4("100.064.0.1"))
        assertFalse(NetCheck.isTailnetIpv4("100.64.0"))
        assertFalse(NetCheck.isTailnetIpv4("not-an-ip"))
    }

    @Test
    fun auditHashIsDeterministicAndChained() {
        val first = AuditHash.entryHash(
            AuditHash.GENESIS, "2026-12-21T12:00:00Z", "start", "listen=x", "ok",
        )
        assertEquals(64, first.length)
        assertEquals(
            first,
            AuditHash.entryHash(
                AuditHash.GENESIS, "2026-12-21T12:00:00Z", "start", "listen=x", "ok",
            ),
        )
        val second = AuditHash.entryHash(
            first, "2026-12-21T12:01:00Z", "pair", "key_fp=ab", "paired",
        )
        assertFalse(first == second)
    }

    @Test
    fun httpReaderParsesRequestAcrossChunkBoundaries() {
        // One-byte-at-a-time stream: CRLF split across chunks must work.
        val raw = "POST /v1/pair HTTP/1.1\r\nHost: x\r\n" +
            "Content-Length: 5\r\n\r\nhello"
        val trickle = object : java.io.InputStream() {
            private val bytes = raw.toByteArray(Charsets.US_ASCII)
            private var pos = 0
            override fun read(): Int =
                if (pos < bytes.size) bytes[pos++].toInt() and 0xFF else -1
            override fun read(b: ByteArray, off: Int, len: Int): Int {
                if (pos >= bytes.size) return -1
                b[off] = bytes[pos++]
                return 1
            }
        }
        val reader = HttpReader(trickle)
        assertEquals("POST /v1/pair HTTP/1.1", reader.readLine(8192))
        assertEquals("Host: x", reader.readLine(8192))
        assertEquals("Content-Length: 5", reader.readLine(8192))
        assertEquals("", reader.readLine(8192))
        assertEquals("hello", String(reader.readFully(5), Charsets.US_ASCII))
    }

    @Test
    fun httpReaderCleanEofAndTruncation() {
        val empty = HttpReader(java.io.ByteArrayInputStream(ByteArray(0)))
        assertNull(empty.readLine(8192))
        val short = HttpReader(
            java.io.ByteArrayInputStream("abc".toByteArray(Charsets.US_ASCII)),
        )
        var threw = false
        try {
            short.readFully(5)
        } catch (e: IllegalArgumentException) {
            threw = true
        }
        assertTrue(threw)
    }
}
