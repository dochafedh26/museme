package com.medev.museme

import android.content.Context
import java.io.ByteArrayInputStream
import java.io.ByteArrayOutputStream
import java.io.File
import java.net.InetAddress
import java.security.KeyFactory
import java.security.KeyPairGenerator
import java.security.PrivateKey
import java.security.SecureRandom
import java.security.Signature
import java.security.cert.CertificateFactory
import java.security.cert.X509Certificate
import java.security.spec.ECGenParameterSpec
import java.security.spec.PKCS8EncodedKeySpec
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale
import java.util.TimeZone
import javax.net.ssl.KeyManager
import javax.net.ssl.SSLContext
import javax.net.ssl.SSLEngine
import javax.net.ssl.X509ExtendedKeyManager

/**
 * The agent's TLS identity: a self-signed EC P-256 certificate, persisted
 * in app-private storage so the SHA-256 fingerprint the client pins at
 * pairing time stays stable across restarts (same model as the Go
 * agent's cert.pem/key.pem, 365-day validity).
 *
 * The certificate is built with a small hand-rolled DER encoder and
 * signed with the platform SHA256withECDSA, so no Bouncy Castle JCA
 * provider registration is needed (Android's stripped BC provider makes
 * that fragile). The client pins by fingerprint with manual
 * verification, exactly like museme-client; the SAN is cosmetic.
 */
class TlsIdentity(
    val certificate: X509Certificate,
    val privateKey: PrivateKey,
    val fingerprint: String,
) {
    fun sslContext(): SSLContext {
        val keyManager = object : X509ExtendedKeyManager() {
            override fun getClientAliases(keyType: String?, issuers: Array<out java.security.Principal>?) = null
            override fun chooseClientAlias(
                keyType: Array<out String>?,
                issuers: Array<out java.security.Principal>?,
                socket: java.net.Socket?,
            ): String? = null

            override fun getServerAliases(keyType: String?, issuers: Array<out java.security.Principal>?): Array<String> =
                arrayOf(ALIAS)

            override fun chooseServerAlias(
                keyType: String?,
                issuers: Array<out java.security.Principal>?,
                socket: java.net.Socket?,
            ): String = ALIAS

            override fun getCertificateChain(alias: String?): Array<X509Certificate> =
                arrayOf(certificate)

            override fun getPrivateKey(alias: String?): PrivateKey = privateKey

            // Conscrypt engine-based sockets ask the extended key
            // manager; without these the alias choice can silently
            // fall back on some Android builds.
            override fun chooseEngineClientAlias(
                keyType: Array<out String>?,
                issuers: Array<out java.security.Principal>?,
                engine: SSLEngine?,
            ): String? = null

            override fun chooseEngineServerAlias(
                keyType: String?,
                issuers: Array<out java.security.Principal>?,
                engine: SSLEngine?,
            ): String = ALIAS
        }
        val context = SSLContext.getInstance("TLS")
        context.init(arrayOf<KeyManager>(keyManager), null, SecureRandom())
        return context
    }

    companion object {
        private const val ALIAS = "museme"
        private const val CERT_FILE = "tls-cert.der"
        private const val KEY_FILE = "tls-key.pk8"

        /**
         * Load the persisted identity, generating (and persisting) a new
         * one when missing, unreadable or expiring within a day.
         * Regeneration changes the fingerprint: paired clients must
         * re-pair. [sanIp] is embedded in the SAN of a fresh cert.
         */
        fun loadOrCreate(ctx: Context, sanIp: InetAddress?): TlsIdentity {
            val dir = ctx.applicationContext.filesDir
            val certFile = File(dir, CERT_FILE)
            val keyFile = File(dir, KEY_FILE)
            try {
                if (certFile.exists() && keyFile.exists()) {
                    val der = certFile.readBytes()
                    val cert = CertificateFactory.getInstance("X.509")
                        .generateCertificate(ByteArrayInputStream(der)) as X509Certificate
                    val key = KeyFactory.getInstance("EC")
                        .generatePrivate(PKCS8EncodedKeySpec(keyFile.readBytes()))
                    val oneDayMs = 24L * 60 * 60 * 1000
                    if (cert.notAfter.time > System.currentTimeMillis() + oneDayMs) {
                        return TlsIdentity(cert, key, Proto.sha256Hex(der))
                    }
                }
            } catch (e: Exception) {
                // Fall through and regenerate.
            }
            val identity = generate(sanIp)
            certFile.writeBytes(identity.certificate.encoded)
            keyFile.writeBytes(identity.privateKey.encoded)
            return identity
        }

        private fun generate(sanIp: InetAddress?): TlsIdentity {
            val generator = KeyPairGenerator.getInstance("EC")
            generator.initialize(ECGenParameterSpec("secp256r1"), SecureRandom())
            val keyPair = generator.generateKeyPair()
            val der = Der.selfSignedCertificate(
                subjectPublicKeyInfo = keyPair.public.encoded,
                privateKey = keyPair.private,
                sanIp = sanIp?.address,
                notBeforeMs = System.currentTimeMillis() - 60L * 60 * 1000,
                notAfterMs = System.currentTimeMillis() + 365L * 24 * 60 * 60 * 1000,
            )
            val cert = CertificateFactory.getInstance("X.509")
                .generateCertificate(ByteArrayInputStream(der)) as X509Certificate
            return TlsIdentity(cert, keyPair.private, Proto.sha256Hex(der))
        }
    }
}

/** Minimal DER encoder, just enough for one self-signed certificate. */
private object Der {
    private fun length(out: ByteArrayOutputStream, len: Int) {
        if (len < 0x80) {
            out.write(len)
        } else {
            val bytes = mutableListOf<Int>()
            var v = len
            while (v > 0) {
                bytes.add(0, v and 0xFF)
                v = v ushr 8
            }
            out.write(0x80 or bytes.size)
            for (b in bytes) out.write(b)
        }
    }

    private fun tlv(tag: Int, content: ByteArray): ByteArray {
        val out = ByteArrayOutputStream()
        out.write(tag)
        length(out, content.size)
        out.write(content)
        return out.toByteArray()
    }

    private fun seq(vararg parts: ByteArray): ByteArray {
        val out = ByteArrayOutputStream()
        for (p in parts) out.write(p)
        return tlv(0x30, out.toByteArray())
    }

    private fun setOf(part: ByteArray): ByteArray = tlv(0x31, part)

    private fun oid(dotted: String): ByteArray {
        val arcs = dotted.split('.').map { it.toInt() }
        val out = ByteArrayOutputStream()
        out.write(arcs[0] * 40 + arcs[1])
        for (arc in arcs.drop(2)) {
            if (arc == 0) {
                out.write(0)
                continue
            }
            val stack = mutableListOf<Int>()
            var v = arc
            while (v > 0) {
                stack.add(0, v and 0x7F)
                v = v ushr 7
            }
            for (i in stack.indices) {
                out.write(if (i < stack.size - 1) stack[i] or 0x80 else stack[i])
            }
        }
        return tlv(0x06, out.toByteArray())
    }

    private fun integer(bytes: ByteArray): ByteArray {
        var content = bytes
        while (content.size > 1 && content[0].toInt() == 0 &&
            (content[1].toInt() and 0x80) == 0
        ) {
            content = content.copyOfRange(1, content.size)
        }
        if ((content[0].toInt() and 0x80) != 0) {
            content = byteArrayOf(0) + content
        }
        return tlv(0x02, content)
    }

    private fun utf8(s: String): ByteArray = tlv(0x0C, s.toByteArray(Charsets.UTF_8))

    private fun generalizedTime(epochMs: Long): ByteArray {
        val fmt = SimpleDateFormat("yyyyMMddHHmmss'Z'", Locale.US)
        fmt.timeZone = TimeZone.getTimeZone("UTC")
        return tlv(0x18, fmt.format(Date(epochMs)).toByteArray(Charsets.US_ASCII))
    }

    private fun octetString(content: ByteArray): ByteArray = tlv(0x04, content)

    private fun bitString(content: ByteArray): ByteArray =
        tlv(0x03, byteArrayOf(0) + content)

    private fun explicit(tagNumber: Int, content: ByteArray): ByteArray =
        tlv(0xA0 or tagNumber, content)

    private fun name(cn: String): ByteArray =
        seq(setOf(seq(oid("2.5.4.3"), utf8(cn))))

    private fun extension(oidDotted: String, critical: Boolean, valueDer: ByteArray): ByteArray {
        return if (critical) {
            seq(oid(oidDotted), tlv(0x01, byteArrayOf(0xFF.toByte())), octetString(valueDer))
        } else {
            seq(oid(oidDotted), octetString(valueDer))
        }
    }

    fun selfSignedCertificate(
        subjectPublicKeyInfo: ByteArray,
        privateKey: PrivateKey,
        sanIp: ByteArray?,
        notBeforeMs: Long,
        notAfterMs: Long,
    ): ByteArray {
        val signatureAlgorithm = seq(oid("1.2.840.10045.4.3.2")) // ecdsa-with-SHA256
        val serial = ByteArray(16)
        SecureRandom().nextBytes(serial)
        serial[0] = (serial[0].toInt() and 0x7F).toByte()
        if (serial.all { it.toInt() == 0 }) serial[15] = 1

        val extensions = mutableListOf<ByteArray>()
        // BasicConstraints CA:FALSE (empty sequence), critical.
        extensions.add(extension("2.5.29.19", critical = true, valueDer = seq()))
        // KeyUsage digitalSignature only, critical.
        extensions.add(
            extension(
                "2.5.29.15", critical = true,
                valueDer = tlv(0x03, byteArrayOf(7, 0x80.toByte())),
            ),
        )
        // ExtKeyUsage serverAuth.
        extensions.add(
            extension(
                "2.5.29.37", critical = false,
                valueDer = seq(oid("1.3.6.1.5.5.7.3.1")),
            ),
        )
        // SubjectAltName: DNS localhost + tailnet IP when known.
        val sanParts = mutableListOf<ByteArray>()
        sanParts.add(tlv(0x82, "localhost".toByteArray(Charsets.US_ASCII)))
        if (sanIp != null && sanIp.size == 4) {
            sanParts.add(tlv(0x87, sanIp))
        }
        val sanSeq = ByteArrayOutputStream()
        for (p in sanParts) sanSeq.write(p)
        extensions.add(
            extension("2.5.29.17", critical = false, valueDer = tlv(0x30, sanSeq.toByteArray())),
        )
        val extSeq = ByteArrayOutputStream()
        for (e in extensions) extSeq.write(e)

        val tbs = seq(
            explicit(0, integer(byteArrayOf(2))), // version v3
            integer(serial),
            signatureAlgorithm,
            name("MuseME"),
            seq(generalizedTime(notBeforeMs), generalizedTime(notAfterMs)),
            name("MuseME"),
            subjectPublicKeyInfo, // already DER SubjectPublicKeyInfo
            explicit(3, tlv(0x30, extSeq.toByteArray())),
        )

        val signer = Signature.getInstance("SHA256withECDSA")
        signer.initSign(privateKey)
        signer.update(tbs)
        val signature = signer.sign() // DER ECDSA-Sig-Value

        return seq(tbs, signatureAlgorithm, bitString(signature))
    }
}
