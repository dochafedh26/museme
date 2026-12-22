package com.medev.museme

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.os.BatteryManager
import android.os.Build
import android.os.Environment
import android.os.Handler
import android.os.Looper
import android.os.StatFs
import org.json.JSONArray
import org.json.JSONObject
import java.io.ByteArrayOutputStream
import java.io.OutputStream
import java.net.InetAddress
import java.net.Socket
import java.util.Base64
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import javax.net.ssl.SSLServerSocket
import javax.net.ssl.SSLSocket

/**
 * The MuseME agent HTTP API over TLS, bound ONLY to the tailnet IPv4
 * address. Raw ServerSocket/SSLSocket with manual HTTP/1.1 parsing —
 * no embedded HTTP library. One request per connection
 * (Connection: close), JSON via org.json.
 *
 * Routes (Go agent parity where Android v0.1 has the capability):
 *   GET  /healthz          unauthenticated {ok, version}
 *   POST /v1/pair          unsigned, token + on-device consent
 *   GET  /v1/status        signed, works while paused
 *   GET  /v1/device        signed, same payload as status (merged)
 *   POST /v1/fs/list|read|write   signed, SAF shared folder
 *   POST /v1/session       signed, kind=launch|clipboard_write (consent),
 *                          control_start (consent + MediaProjection dialog),
 *                          control_stop (no consent, works while paused),
 *                          control_resume (fresh capture consent after
 *                          screen-off/lock suspension),
 *                          activity|activity_update (capsule state/label),
 *                          screenshot|input|ui_tree (controllable session
 *                          only; suspended answers retryable 409)
 */
class AgentServer(
    private val ctx: Context,
    private val audit: AuditLog,
) {
    private val nonces = NonceCache()
    private val executor = Executors.newFixedThreadPool(8)
    @Volatile private var serverSocket: SSLServerSocket? = null
    @Volatile private var acceptThread: Thread? = null

    fun start(bindIp: InetAddress, identity: TlsIdentity) {
        val factory = identity.sslContext().serverSocketFactory
        val socket = factory.createServerSocket(Proto.PORT, 50, bindIp) as SSLServerSocket
        // TLS 1.2+ only, like the Go agent (MinVersion TLS12).
        socket.enabledProtocols = socket.supportedProtocols
            .filter { it == "TLSv1.2" || it == "TLSv1.3" }
            .toTypedArray()
        serverSocket = socket
        acceptThread = Thread({
            while (!socket.isClosed) {
                try {
                    val client = socket.accept()
                    try {
                        executor.execute { handleConnection(client) }
                    } catch (e: Exception) {
                        audit.log(
                            "conn_error", "stage=dispatch",
                            "${e.javaClass.simpleName}: ${e.message}",
                        )
                        try { client.close() } catch (ignored: Exception) {}
                    }
                } catch (e: Exception) {
                    if (socket.isClosed) break
                    // Transient accept failure: keep listening, but
                    // never silently (v0.1.0 EOF was undiagnosable).
                    audit.log(
                        "conn_error", "stage=accept",
                        "${e.javaClass.simpleName}: ${e.message}",
                    )
                    try { Thread.sleep(100) } catch (ignored: Exception) {}
                }
            }
        }, "museme-accept").apply { isDaemon = true; start() }
    }

    fun stop() {
        try {
            serverSocket?.close()
        } catch (e: Exception) {
            // Already closed.
        }
        serverSocket = null
        executor.shutdownNow()
    }

    // --- HTTP layer ---------------------------------------------------

    private data class Request(
        val method: String,
        val path: String,
        val query: Map<String, String> = emptyMap(),
        val headers: Map<String, String>,
        val body: ByteArray,
        val remote: String,
    )

    private data class Response(val status: Int, val json: JSONObject)

    private fun error(status: Int, message: String): Response =
        Response(status, JSONObject().put("ok", false).put("error", message))

    /**
     * Client result types (v0.4.0): every consent-gated response
     * carries consent_result (approved_once|approved_by_rule|
     * denied_once|denied_always|snoozed) so Muse stops re-asking
     * blocked things and retries snoozed things later, not now.
     * result_type is the same value under the other spelling.
     */
    private fun consentFields(json: JSONObject, outcome: ConsentManager.Outcome): JSONObject {
        json.put("consent_result", outcome.resultType)
            .put("result_type", outcome.resultType)
        outcome.ruleId?.let { json.put("rule_id", it) }
        if (outcome.resultType == ConsentResult.SNOOZED) {
            json.put("retryable", true)
            if (outcome.snoozedUntilMs > 0) {
                json.put("snoozed_until", Proto.rfc3339(outcome.snoozedUntilMs))
                json.put(
                    "retry_after_sec",
                    ((outcome.snoozedUntilMs - System.currentTimeMillis()) / 1000)
                        .coerceAtLeast(0),
                )
            }
            json.put(
                "retry_hint",
                "the user asked to be asked later; do not retry now",
            )
        }
        if (outcome.resultType == ConsentResult.DENIED_ALWAYS) {
            json.put("retryable", false)
            json.put(
                "retry_hint",
                "denied always for this exact thing; do not re-ask " +
                    "unless the user revokes the rule in Approval rules",
            )
        }
        return json
    }

    private fun consentError(
        status: Int,
        message: String,
        outcome: ConsentManager.Outcome,
    ): Response = Response(
        status,
        consentFields(
            JSONObject().put("ok", false).put("error", message), outcome,
        ),
    )

    /** Activity capsule snapshot as JSON (state/label/elapsed/cursor). */
    private fun activityJson(): JSONObject {
        val snap = ControlManager.activity.snapshot
        val now = System.currentTimeMillis()
        return JSONObject()
            .put("state", snap.state.wire)
            .put("label", snap.label)
            .put("elapsed_sec", snap.elapsedSec(now))
            .put("x", snap.cursorX)
            .put("y", snap.cursorY)
    }

    /** Session status fields shared by status/errors/responses. */
    private fun controlFields(json: JSONObject): JSONObject {
        val now = System.currentTimeMillis()
        val alive = ControlManager.isActive(now)
        return json
            .put("control_active", alive)
            .put("control_status", ControlManager.statusWire(now))
            .put("control_suspended", ControlManager.isSuspended(now))
            .put("control_suspend_reason", ControlManager.state.suspendReason)
            .put(
                "control_suspended_at",
                if (ControlManager.state.suspendedAtMs > 0) {
                    Proto.rfc3339(ControlManager.state.suspendedAtMs)
                } else {
                    ""
                },
            )
            .put("control_projection_ready", ControlManager.state.projectionReady)
            .put(
                "control_needs_projection_consent",
                ControlManager.state.needsProjectionConsent(now),
            )
            .put(
                "control_physically_paused",
                ControlManager.state.isPhysicallyPaused(now),
            )
            .put("screen_interactive", ControlManager.screenInteractive(ctx))
            .put("screen_locked", ControlManager.isLocked(ctx))
            .put("activity", activityJson())
    }

    /** Suspended/locked gate error: clear, structured, retryable. */
    private fun suspendedError(message: String): Response {
        val alive = ControlManager.isActive()
        val json = controlFields(
            JSONObject().put("ok", false).put("error", message),
        )
            .put("retryable", alive)
            .put(
                "retry_hint",
                if (alive) {
                    "wake/unlock the phone, approve screen capture " +
                        "to resume, then retry"
                } else {
                    "start a new control session first"
                },
            )
        return Response(if (alive) 409 else 403, json)
    }

    /** First non-empty of several activity field spellings. */
    private fun activityField(json: JSONObject, vararg names: String): String {
        for (name in names) {
            val value = json.optString(name, "")
            if (value.isNotEmpty()) return value
        }
        return ""
    }

    private fun handleConnection(socket: Socket) {
        var stage = "handshake"
        try {
            socket.soTimeout = 30_000
            // Explicit handshake BEFORE wrapping streams: on Android
            // Conscrypt the implicit handshake on first read, combined
            // with single-byte BufferedInputStream reads, killed live
            // v0.1.0 connections after a client-visible successful
            // handshake (pairing + healthz EOF, nothing audited).
            val ssl = socket as? SSLSocket
            if (ssl != null) {
                ssl.useClientMode = false
                ssl.startHandshake()
            }
            stage = "read"
            val reader = HttpReader(socket.getInputStream())
            val request = readRequest(socket, reader)
            if (request == null) {
                audit.log(
                    "conn_error", "stage=read from ${socket.remoteSocketAddress}",
                    "clean EOF before request line",
                )
                return
            }
            stage = "route"
            val response = route(request)
            stage = "write"
            writeResponse(socket.getOutputStream(), response)
            try { socket.shutdownOutput() } catch (ignored: Exception) {}
        } catch (e: Throwable) {
            // Throwable, not Exception: an Error in the request path
            // must still land in the audit log with its class, or the
            // next live failure is undiagnosable again. No secrets:
            // stage + exception class/message only.
            try {
                audit.log(
                    "conn_error",
                    "stage=$stage from ${socket.remoteSocketAddress}",
                    "${e.javaClass.name}: ${e.message}",
                )
            } catch (ignored: Throwable) {
                // Audit itself failed; still close cleanly below.
            }
            if (stage == "read" || stage == "route") {
                try {
                    writeResponse(socket.getOutputStream(), error(400, "bad request"))
                } catch (ignored: Throwable) {
                    // Peer already gone / TLS broken.
                }
            }
        } finally {
            try {
                socket.close()
            } catch (ignored: Exception) {
                // Already closed.
            }
        }
    }

    private fun readRequest(socket: Socket, reader: HttpReader): Request? {
        val requestLine = reader.readLine(8192) ?: return null
        val parts = requestLine.split(' ')
        if (parts.size != 3 || !parts[2].startsWith("HTTP/")) {
            throw IllegalArgumentException("bad request line")
        }
        val method = parts[0].uppercase()
        // Path is the signed canonical path (query stripped,
        // Go CanonicalPath parity); query kept for voice/wait.
        val path = parts[1].substringBefore('?')
        val query = parts[1].substringAfter('?', "")
            .split('&')
            .filter { it.isNotEmpty() }
            .associate {
                val k = it.substringBefore('=')
                val v = it.substringAfter('=', "")
                try {
                    java.net.URLDecoder.decode(k, "UTF-8") to
                        java.net.URLDecoder.decode(v, "UTF-8")
                } catch (e: Exception) {
                    k to v
                }
            }
        val headers = HashMap<String, String>()
        var headerBytes = 0
        while (true) {
            val line = reader.readLine(8192) ?: break
            if (line.isEmpty()) break
            headerBytes += line.length
            if (headerBytes > 32 * 1024) throw IllegalArgumentException("headers too large")
            val colon = line.indexOf(':')
            if (colon <= 0) throw IllegalArgumentException("bad header")
            headers[line.substring(0, colon).trim().lowercase()] =
                line.substring(colon + 1).trim()
        }
        if (headers["transfer-encoding"]?.contains("chunked") == true) {
            throw IllegalArgumentException("chunked encoding not supported")
        }
        if (headers["expect"]?.contains("100-continue") == true) {
            val out = socket.getOutputStream()
            out.write("HTTP/1.1 100 Continue\r\n\r\n".toByteArray(Charsets.US_ASCII))
            out.flush()
        }
        val contentLength = headers["content-length"]?.toIntOrNull() ?: 0
        if (contentLength < 0 || contentLength > MAX_BODY_BYTES) {
            throw IllegalArgumentException("body too large")
        }
        val body = reader.readFully(contentLength)
        val remote = socket.remoteSocketAddress?.toString() ?: "unknown"
        return Request(method, path, query, headers, body, remote)
    }

    private fun writeResponse(out: OutputStream, response: Response) {
        val body = response.json.toString().toByteArray(Charsets.UTF_8)
        val reason = when (response.status) {
            200 -> "OK"
            400 -> "Bad Request"
            401 -> "Unauthorized"
            403 -> "Forbidden"
            404 -> "Not Found"
            409 -> "Conflict"
            405 -> "Method Not Allowed"
            423 -> "Locked"
            500 -> "Internal Server Error"
            504 -> "Gateway Timeout"
            else -> "Error"
        }
        val head = "HTTP/1.1 ${response.status} $reason\r\n" +
            "Content-Type: application/json\r\n" +
            "Content-Length: ${body.size}\r\n" +
            "Connection: close\r\n\r\n"
        // One write for head+body: a single TLS record, so an
        // immediate close() can never strand the body.
        out.write(head.toByteArray(Charsets.US_ASCII) + body)
        out.flush()
    }

    // --- Routing + auth ----------------------------------------------

    private fun route(req: Request): Response {
        return try {
            when (req.path) {
                "/healthz" -> {
                    if (req.method != "GET") error(405, "GET only")
                    else Response(
                        200,
                        JSONObject().put("ok", true).put("version", Proto.VERSION),
                    )
                }
                "/v1/pair" -> handlePair(req)
                "/v1/status", "/v1/device" ->
                    authed(req, allowPaused = true) { handleStatus() }
                "/v1/fs/list" -> authed(req, allowPaused = false) { handleFsList(req) }
                "/v1/fs/read" -> authed(req, allowPaused = false) { handleFsRead(req) }
                "/v1/fs/write" -> authed(req, allowPaused = false) { handleFsWrite(req) }
                // Pause gate is inside handleSession: control_stop
                // must work while paused (Windows parity).
                "/v1/session" -> authed(req, allowPaused = true) { handleSession(req) }
                // Free-form voice inbox (v0.4.0). Signed like every
                // client endpoint; pause blocks it (status still
                // reports pending_voice so Muse knows to wait).
                "/v1/voice/inbox" ->
                    authed(req, allowPaused = false) { handleVoiceInbox(req) }
                "/v1/voice/ack" ->
                    authed(req, allowPaused = false) { handleVoiceAck(req) }
                "/v1/voice/reply" ->
                    authed(req, allowPaused = false) { handleVoiceReply(req) }
                "/v1/voice/replies" ->
                    authed(req, allowPaused = false) { handleVoiceReplies(req) }
                "/v1/voice/delivered" ->
                    authed(req, allowPaused = false) { handleVoiceDelivered(req) }
                "/v1/voice/cancel" ->
                    authed(req, allowPaused = false) { handleVoiceCancel(req) }
                // Realtime voice session (v0.4.1): speaking alert,
                // partial chunks, final, cancel, heartbeat. Signed;
                // pause blocks them, but status (allowPaused) still
                // reports speaking_alert + the session object.
                "/v1/voice/session" ->
                    authed(req, allowPaused = false) { handleVoiceSessionGet(req) }
                "/v1/voice/session/start" ->
                    authed(req, allowPaused = false) { handleVoiceSessionStart(req) }
                "/v1/voice/session/partial" ->
                    authed(req, allowPaused = false) { handleVoiceSessionPartial(req) }
                "/v1/voice/session/final" ->
                    authed(req, allowPaused = false) { handleVoiceSessionFinal(req) }
                "/v1/voice/session/cancel" ->
                    authed(req, allowPaused = false) { handleVoiceSessionCancel(req) }
                "/v1/voice/session/heartbeat" ->
                    authed(req, allowPaused = false) { handleVoiceSessionHeartbeat(req) }
                // Long-poll event stream (v0.4.2, Windows parity):
                // held request wakes instantly on speaking /
                // partial / final / cancelled. allowPaused like
                // status + Go agent: Muse must hear the alert
                // even while paused (voice never approves).
                "/v1/voice/wait" ->
                    authed(req, allowPaused = true) { handleVoiceWait(req) }
                else -> error(404, "unknown endpoint")
            }
        } catch (e: SafFiles.SafException) {
            error(403, e.message ?: "shared folder error")
        } catch (e: Exception) {
            audit.log("error", "${req.method} ${req.path}", e.message ?: e.javaClass.simpleName)
            error(500, "internal error")
        }
    }

    /**
     * Signature auth + replay + pause gate. Unpaired answers 403
     * "not paired" before signature checks (there is no key to verify
     * against), matching the Go agent's client-endpoint behaviour.
     */
    private fun authed(req: Request, allowPaused: Boolean, next: () -> Response): Response {
        val publicKey = Prefs.clientPublicKey(ctx)
        if (publicKey == null) {
            audit.log("denied", "${req.method} ${req.path} from ${req.remote}", "not paired")
            return error(403, "not paired")
        }
        val nonce = req.headers[Proto.HEADER_NONCE.lowercase()]
        val failure = Proto.verify(
            publicKey = publicKey,
            method = req.method,
            path = req.path,
            tsHeader = req.headers[Proto.HEADER_TIMESTAMP.lowercase()],
            nonce = nonce,
            sigHeader = req.headers[Proto.HEADER_SIGNATURE.lowercase()],
            body = req.body,
            nowEpochSec = System.currentTimeMillis() / 1000,
        )
        if (failure != null) {
            audit.log("auth_fail", "${req.method} ${req.path} from ${req.remote}", failure)
            return error(401, "unauthorized")
        }
        if (nonce == null || !nonces.checkAndRecord(nonce, System.currentTimeMillis())) {
            audit.log("auth_fail", "${req.method} ${req.path}", "nonce replay")
            return error(401, "unauthorized")
        }
        if (Prefs.isPaused(ctx) && !allowPaused) {
            audit.log("denied", "${req.method} ${req.path}", "paused")
            return error(423, "agent is paused")
        }
        return next()
    }

    private fun parseJson(req: Request): JSONObject? = try {
        if (req.body.isEmpty()) JSONObject() else JSONObject(String(req.body, Charsets.UTF_8))
    } catch (e: Exception) {
        null
    }

    // --- Pairing ------------------------------------------------------

    private fun handlePair(req: Request): Response {
        if (req.method != "POST") return error(405, "POST only")
        if (req.body.size > 4096) return error(400, "bad json")
        val json = parseJson(req) ?: return error(400, "bad json")
        // Validate key shape before claiming the token, so a buggy
        // client does not burn a good code (Go parity).
        val publicKey = try {
            Base64.getDecoder().decode(json.optString("public_key", ""))
        } catch (e: IllegalArgumentException) {
            null
        }
        if (publicKey == null || publicKey.size != 32) {
            return error(400, "public_key must be base64 Ed25519")
        }
        val keyFingerprint = Proto.keyFingerprint(publicKey)

        val result = synchronized(AgentRuntime.pairLock) {
            val window = AgentRuntime.pairWindow
            val claim = window?.claim(
                json.optString("token", ""), System.currentTimeMillis(),
            ) ?: ClaimResult.CLOSED
            if (window != null && !window.isOpen(System.currentTimeMillis())) {
                AgentRuntime.pairWindow = null
            }
            claim
        }
        when (result) {
            ClaimResult.OK -> Unit // proceed to consent below
            ClaimResult.WRONG_TOKEN -> {
                audit.log("pair", "key_fp=$keyFingerprint from ${req.remote}", "denied: wrong token")
                return error(403, "invalid pairing token")
            }
            ClaimResult.EXPIRED -> {
                audit.log("pair", "key_fp=$keyFingerprint from ${req.remote}", "denied: pairing window expired")
                return error(403, "pairing window expired; open a new one from the app")
            }
            ClaimResult.CLOSED -> {
                audit.log("pair", "key_fp=$keyFingerprint from ${req.remote}", "denied: no pairing window open")
                return error(403, "no pairing window open; tap Pair a Muse in the app first")
            }
        }

        val replacing = Prefs.isPaired(ctx)
        val detail = buildString {
            append("A Muse wants to pair with this phone.\n\n")
            append("Client key fingerprint (SHA256):\n").append(keyFingerprint)
            if (replacing) append("\n\nThis replaces the currently paired Muse.")
        }
        audit.log("pair_request", "key_fp=$keyFingerprint", "waiting for on-device confirmation")
        val outcome = ConsentManager.request(
            ctx, "Pair a Muse", detail,
            target = RuleTarget.neverRemember(
                ApprovalCategories.PAIRING, "Pair a Muse",
            ),
        )
        if (!outcome.approved) {
            val reason = if (outcome.timedOut) {
                "confirmation timed out (denied)"
            } else {
                "denied on the phone (${outcome.resultType})"
            }
            audit.log("pair", "key_fp=$keyFingerprint", reason)
            return consentError(
                if (outcome.timedOut) 504 else 403,
                if (outcome.timedOut) {
                    "pairing confirmation timed out on the phone"
                } else {
                    "pairing denied on the phone"
                },
                outcome,
            )
        }
        // A newly paired Muse never inherits remembered approvals
        // granted to a previous one.
        val clearedRules = ApprovalRuleStore.revokeAll(ctx)
        if (clearedRules > 0) {
            audit.log(
                "approval_rules", "pairing",
                "cleared $clearedRules rule(s) for new pairing",
            )
        }
        Prefs.setClientPublicKey(ctx, publicKey)
        audit.log("pair", "key_fp=$keyFingerprint", "paired")
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("paired", true)
                .put("hostname", Build.MODEL)
                .put("platform", "android")
                .put("roots", rootsJson())
                .put("version", Proto.VERSION)
                .put("client_key_fingerprint", keyFingerprint)
                .put("consent_result", outcome.resultType)
                .put("result_type", outcome.resultType),
        )
    }

    // --- Status / device ---------------------------------------------

    private fun rootsJson(): JSONArray {
        val name = SafFiles(ctx).rootName()
        return if (name.isNullOrEmpty()) JSONArray() else JSONArray().put(name)
    }

    private fun battery(): Pair<Int, Boolean> {
        val intent = ctx.registerReceiver(
            null, IntentFilter(Intent.ACTION_BATTERY_CHANGED),
        )
        if (intent == null) return -1 to false
        val level = intent.getIntExtra(BatteryManager.EXTRA_LEVEL, -1)
        val scale = intent.getIntExtra(BatteryManager.EXTRA_SCALE, -1)
        val percent = if (level >= 0 && scale > 0) level * 100 / scale else -1
        val status = intent.getIntExtra(BatteryManager.EXTRA_STATUS, -1)
        val charging = status == BatteryManager.BATTERY_STATUS_CHARGING ||
            status == BatteryManager.BATTERY_STATUS_FULL
        return percent to charging
    }

    private fun handleStatus(): Response {
        val (batteryPercent, charging) = battery()
        val saf = SafFiles(ctx)
        val pairingOpen: Boolean
        val pairingExpires: String
        synchronized(AgentRuntime.pairLock) {
            val window = AgentRuntime.pairWindow
            pairingOpen = window?.isOpen(System.currentTimeMillis()) == true
            pairingExpires = if (pairingOpen && window != null) {
                Proto.rfc3339(window.expiresAtMs)
            } else {
                ""
            }
        }
        val storageFree = try {
            StatFs(Environment.getDataDirectory().path).availableBytes
        } catch (e: Exception) {
            -1L
        }
        val controlCaps = ControlManager.capabilities(ctx)
        val controlActive = ControlManager.isActive()
        val (screenW, screenH) = ControlManager.screenSize(ctx)
        val capabilities = JSONObject()
            .put("files", saf.rootDocumentUri() != null)
            .put("launch", true)
            .put("clipboard_write", true)
            .put("clipboard_read", false)
            .put("notifications", false)
            .put("control", controlCaps.control)
            .put("screenshot", controlCaps.screenshot)
            .put("ui_tree", controlCaps.control)
            .put("shell", false)
            .put("exec", false)
        val device = JSONObject()
            .put("model", Build.MODEL)
            .put("manufacturer", Build.MANUFACTURER)
            .put("android_version", Build.VERSION.RELEASE ?: "")
            .put("sdk_int", Build.VERSION.SDK_INT)
            .put("battery_percent", batteryPercent)
            .put("battery_charging", charging)
            .put("storage_free_bytes", storageFree)
        val out = JSONObject()
            .put("ok", true)
            .put("version", Proto.VERSION)
            .put("hostname", Build.MODEL)
            .put("platform", "android")
            .put("android_version", Build.VERSION.RELEASE ?: "")
            .put("mode", "dev")
            .put("paused", Prefs.isPaused(ctx))
            .put("paired", Prefs.isPaired(ctx))
            .put("pairing_open", pairingOpen)
            .put("pairing_expires_at", pairingExpires)
            .put("capabilities", capabilities)
            .put(
                "capability_reasons",
                JSONObject().put(
                    "control",
                    JSONArray(controlCaps.reasons),
                ),
            )
            .put("control_active", controlActive)
            .put(
                "control_expires_at",
                if (controlActive) {
                    Proto.rfc3339(ControlManager.state.expiresAtMs)
                } else {
                    ""
                },
            )
            .put("screen_width", screenW)
            .put("screen_height", screenH)
            .put("battery_percent", batteryPercent)
            .put("battery_charging", charging)
            .put("roots", rootsJson())
            .put("device", device)
            .put(
                "uptime_sec",
                if (AgentRuntime.startedAtMs > 0) {
                    (System.currentTimeMillis() - AgentRuntime.startedAtMs) / 1000
                } else {
                    0
                },
            )
        controlFields(out)
        val rules = ApprovalRuleStore.summary(ctx)
        out.put(
            "approval_rules",
            JSONObject()
                .put("count", rules.count)
                .put("session_count", rules.sessionCount)
                .put("always_count", rules.alwaysCount)
                .put("deny_count", rules.denyCount)
                .put("snoozed_count", rules.snoozedCount)
                .put(
                    "last_used_at",
                    if (rules.lastUsedAtMs > 0) {
                        Proto.rfc3339(rules.lastUsedAtMs)
                    } else {
                        ""
                    },
                ),
        )
        out.put("pending_voice", VoiceInbox.pendingCount(ctx))
            .put("voice_working", VoiceInbox.workingCount(ctx))
            .put("voice_replies", VoiceInbox.repliesCount(ctx))
        // Realtime speaking alert (v0.4.1): status works while
        // paused, so Muse sees the alert + latest partial even
        // then. Signed client only; audio never leaves the phone.
        val voiceSession = VoiceRealtime.latest(ctx)
        out.put("speaking_alert", voiceSession?.speaking == true)
            .put("voice_speaking", voiceSession?.speaking == true)
            .put(
                "voice_session_state",
                voiceSession?.state?.wire ?: "",
            )
            .put("rules_count", rules.count)
            .put(
                "rules_last_used_at",
                if (rules.lastUsedAtMs > 0) {
                    Proto.rfc3339(rules.lastUsedAtMs)
                } else {
                    ""
                },
            )
        if (voiceSession != null) {
            val sessionJson = voiceSession.toJson()
            out.put("voice_session", sessionJson)
                .put("voice_session_id", voiceSession.id)
                // Latency + partial intent hint mirrors (v0.4.4)
                // so a status poller need not dig into the
                // nested session; same values, hint is metadata
                // only and never executed on-device.
                .put("voice_latency_ms", sessionJson.opt("latency_ms"))
                .put("voice_intent_hint", sessionJson.opt("intent_hint"))
                .put("voice_local_ack", voiceSession.localAckAtMs != null)
        }
        Prefs.clientKeyFingerprint(ctx)?.let { out.put("client_key_fingerprint", it) }
        return Response(200, out)
    }

    // --- Shared folder ------------------------------------------------

    private fun fsSegments(req: Request): Pair<JSONObject, List<String>>? {
        val json = parseJson(req) ?: return null
        val segments = Paths.segments(json.optString("path", "")) ?: return null
        return json to segments
    }

    private fun handleFsList(req: Request): Response {
        if (req.method != "POST") return error(405, "POST only")
        val parsed = fsSegments(req)
            ?: return error(403, "path outside shared folder")
        val (_, segments) = parsed
        val displayPath = segments.joinToString("/")
        val entries = SafFiles(ctx).list(segments)
        val out = JSONArray()
        for (entry in entries.take(500)) {
            val item = JSONObject()
                .put("name", entry.name)
                .put("dir", entry.dir)
                .put("size", entry.size)
            if (entry.mtimeMs > 0) item.put("mtime", Proto.rfc3339(entry.mtimeMs))
            out.put(item)
        }
        audit.log("fs_list", displayPath.ifEmpty { "." }, "ok ${out.length()} entries")
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("path", displayPath)
                .put("entries", out)
                .put("truncated", entries.size > 500),
        )
    }

    private fun handleFsRead(req: Request): Response {
        if (req.method != "POST") return error(405, "POST only")
        val parsed = fsSegments(req)
            ?: return error(403, "path outside shared folder")
        val (json, segments) = parsed
        if (segments.isEmpty()) return error(400, "path must name a file")
        var max = json.optInt("max_bytes", 0)
        if (max <= 0 || max > MAX_FILE_BYTES) max = 1 shl 20 // Go parity
        val displayPath = segments.joinToString("/")
        val data = SafFiles(ctx).read(segments, max)
        val truncated = data.size > max
        val payload = if (truncated) data.copyOf(max) else data
        audit.log("fs_read", displayPath, "ok ${payload.size} bytes")
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("path", displayPath)
                .put("size", payload.size)
                .put("truncated", truncated)
                .put("sha256", Proto.sha256Hex(payload))
                .put("content_base64", Base64.getEncoder().encodeToString(payload)),
        )
    }

    private fun handleFsWrite(req: Request): Response {
        if (req.method != "POST") return error(405, "POST only")
        val parsed = fsSegments(req)
            ?: return error(403, "path outside shared folder")
        val (json, segments) = parsed
        if (segments.isEmpty()) return error(400, "path must name a file")
        val data = try {
            Base64.getDecoder().decode(json.optString("content_base64", ""))
        } catch (e: IllegalArgumentException) {
            return error(400, "bad or oversized content")
        }
        if (data.size > MAX_FILE_BYTES) return error(400, "bad or oversized content")
        val displayPath = segments.joinToString("/")
        SafFiles(ctx).write(segments, data, createDirs = json.optBoolean("create_dirs", false))
        val sha = Proto.sha256Hex(data)
        audit.log("fs_write", displayPath, "ok ${data.size} bytes sha256=$sha")
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("path", displayPath)
                .put("size", data.size)
                .put("sha256", sha),
        )
    }

    // --- Session (launch / clipboard / screen control) ---------------

    private fun handleSession(req: Request): Response {
        if (req.method != "POST") return error(405, "POST only")
        val json = parseJson(req) ?: return error(400, "bad json")
        val kind = json.optString("kind", "")
        // Pause blocks session requests too, except control_stop
        // (Windows parity: stopping must always be possible).
        if (Prefs.isPaused(ctx) && kind != "control_stop") {
            audit.log("session", kind, "denied: paused")
            return error(423, "agent is paused")
        }
        return when (kind) {
            "launch" -> handleLaunch(json)
            "clipboard_write" -> handleClipboardWrite(json)
            "control_start" -> handleControlStart(json)
            "control_stop" -> handleControlStop()
            "control_resume", "resume" -> handleControlResume()
            "activity", "activity_update", "control_activity" ->
                handleActivity(json)
            "screenshot" -> handleScreenshot(json)
            "input" -> handleInput(json)
            "ui_tree" -> handleUiTree(json)
            // Voice inbox also as session kinds, for clients that
            // only speak /v1/session (same handlers, same JSON).
            "voice_inbox" -> voiceInboxListResponse()
            "voice_ack" -> voiceAckResponse(json)
            "voice_reply" -> voiceReplyResponse(json)
            "voice_replies" -> voiceRepliesResponse()
            "voice_delivered" -> voiceDeliveredResponse(json)
            "voice_cancel" -> voiceCancelResponse(json)
            // Realtime voice session kinds (v0.4.1), same handlers.
            "voice_session" -> voiceSessionGetResponse()
            "voice_session_start" -> voiceSessionStartResponse(json)
            "voice_session_partial" -> voiceSessionPartialResponse(json)
            "voice_session_final" -> voiceSessionFinalResponse(json)
            "voice_session_cancel" -> voiceSessionCancelResponse(json)
            "voice_session_heartbeat" -> voiceSessionHeartbeatResponse(json)
            else -> error(400, "unknown session kind $kind")
        }
    }

    private fun handleControlStart(json: JSONObject): Response {
        val minutes = ControlLogic.normalizeMinutes(json.optInt("minutes", 0))
        val caps = ControlManager.capabilities(ctx)
        if (!caps.control) {
            val reason = caps.reasons.joinToString("; ")
            audit.log("session", "control_start minutes=$minutes", "denied: $reason")
            return error(403, "screen control unavailable: $reason")
        }
        if (ControlManager.isActive()) {
            audit.log(
                "session", "control_start minutes=$minutes",
                "denied: session already active",
            )
            return suspendedError(
                "a control session is already " +
                    "${ControlManager.statusWire()} until " +
                    Proto.rfc3339(ControlManager.state.expiresAtMs) +
                    "; control-resume or control-stop first",
            )
        }
        if (ControlManager.isLocked(ctx)) {
            audit.log(
                "session", "control_start minutes=$minutes",
                "denied: screen locked",
            )
            return error(403, "screen is locked; unlock the phone first")
        }
        audit.log(
            "session_request", "control_start minutes=$minutes",
            "waiting for on-device confirmation",
        )
        // Consent card first; its approved action launches the
        // MediaProjection system dialog from a foreground window.
        // Both approvals are required, every session.
        val gate = ProjectionGate.begin()
        val outcome = ConsentManager.request(
            ctx,
            "Control this phone's screen?",
            "Your Muse wants to see and control this phone's screen " +
                "for $minutes minutes.\n\n" +
                "A red frame and Stop button stay on screen the whole " +
                "time. Touching the screen pauses Muse's input. " +
                "The screen stays on during the session (battery " +
                "use); if you turn it off or lock the phone, the " +
                "session suspends and resumes after you unlock and " +
                "approve screen capture again. Next, Android will " +
                "ask you to allow screen capture for this session.",
            approvedAction = { ProjectionConsentActivity.launch(ctx) },
            target = RuleTarget.neverRemember(
                ApprovalCategories.CONTROL_START, "Start screen control",
            ),
        )
        if (!outcome.approved || outcome.actionError != null) {
            ProjectionGate.cancel(gate)
            val reason = when {
                outcome.actionError != null -> "error: ${outcome.actionError}"
                outcome.timedOut -> "timed out waiting for confirmation (denied)"
                else -> "denied on the phone"
            }
            audit.log("session", "control_start minutes=$minutes", reason)
            return when {
                outcome.actionError != null ->
                    error(500, "control start failed: ${outcome.actionError}")
                outcome.timedOut -> consentError(
                    504, "control confirmation timed out on the phone", outcome,
                )
                else -> consentError(
                    403, "screen control denied on the phone", outcome,
                )
            }
        }
        val decided = gate.latch.await(120, TimeUnit.SECONDS)
        val projection = gate.projection
        if (!decided || projection == null) {
            ProjectionGate.cancel(gate)
            try { projection?.stop() } catch (ignored: Exception) {}
            val message = gate.error
                ?: "screen-capture consent timed out on the phone"
            audit.log("session", "control_start minutes=$minutes", "denied: $message")
            return if (decided) error(403, message) else error(504, message)
        }
        // Re-check the locks after the dialogs: the user may have
        // flipped the master toggle / locked the phone meanwhile.
        if (!ControlManager.capabilities(ctx).control ||
            ControlManager.isLocked(ctx) || Prefs.isPaused(ctx)
        ) {
            try { projection.stop() } catch (ignored: Exception) {}
            AgentService.instance?.setMediaProjectionFgs(false)
            audit.log(
                "session", "control_start minutes=$minutes",
                "denied: grants changed during consent",
            )
            return error(403, "screen control unavailable: grants changed during consent")
        }
        val startError = ControlManager.start(ctx, minutes, projection)
        if (startError != null) {
            audit.log(
                "session", "control_start minutes=$minutes",
                "error: $startError",
            )
            return error(500, startError)
        }
        val (screenW, screenH) = ControlManager.screenSize(ctx)
        return Response(
            200,
            controlFields(
                JSONObject()
                    .put("ok", true)
                    .put("kind", "control_start"),
            )
                .put("control_active", true)
                .put(
                    "control_expires_at",
                    Proto.rfc3339(ControlManager.state.expiresAtMs),
                )
                .put("minutes", minutes)
                .put("screen_width", screenW)
                .put("screen_height", screenH)
                .put("consent_result", outcome.resultType)
                .put("result_type", outcome.resultType),
        )
    }

    private fun handleControlStop(): Response {
        // No consent, works while paused: stopping is always allowed.
        ControlManager.stop(ctx, "stopped by Muse (control_stop)")
        audit.log("session", "control_stop", "ok")
        return Response(
            200,
            controlFields(
                JSONObject()
                    .put("ok", true)
                    .put("kind", "control_stop"),
            ),
        )
    }

    /** Shared gate for screenshot/input/ui_tree. Null = proceed. */
    private fun controlGate(kind: String): Response? {
        ControlManager.expireIfDue(ctx)
        if (ControlManager.isActive() && !Prefs.isControlEnabled(ctx)) {
            ControlManager.stop(ctx, "master switch turned off")
        }
        val gate = ControlManager.gateError(ctx) ?: return null
        audit.log(
            "session", kind,
            "denied: ${ControlManager.statusWire()} " +
                "reason=${ControlManager.state.suspendReason}",
        )
        return suspendedError(gate)
    }

    /**
     * Explicit activity-capsule update. Accepted while the session
     * is alive (even suspended — Thinking updates queue up for the
     * resume), never controls anything by itself.
     */
    private fun handleActivity(json: JSONObject): Response {
        if (json.optBoolean("activity_clear", false)) {
            ControlManager.clearActivity(ctx)
            return Response(
                200,
                controlFields(
                    JSONObject().put("ok", true).put("kind", "activity"),
                ),
            )
        }
        val stateRaw = activityField(json, "state", "activity_state")
        val label = activityField(json, "label", "activity_label", "task_label")
        ActivityLogic.validateUpdate(stateRaw, label)?.let {
            audit.log("session", "activity", "denied: $it")
            return error(400, it)
        }
        val hasX = json.has("x")
        val hasY = json.has("y")
        if (hasX != hasY) return error(400, "activity x and y go together")
        val x = if (hasX) json.optInt("x", -1) else null
        val y = if (hasY) json.optInt("y", -1) else null
        if (x != null && y != null) {
            val (screenW, screenH) = ControlManager.screenSize(ctx)
            if (x !in 0 until screenW || y !in 0 until screenH) {
                return error(400, "activity coords outside screen ${screenW}x$screenH")
            }
        }
        if (ControlManager.isActive() && !Prefs.isControlEnabled(ctx)) {
            ControlManager.stop(ctx, "master switch turned off")
        }
        if (!ControlManager.isActive() || ControlManager.expireIfDue(ctx)) {
            audit.log("session", "activity", "denied: no active control session")
            return suspendedError("no active control session")
        }
        ControlManager.updateActivityExplicit(ctx, stateRaw, label, x, y)
        return Response(
            200,
            controlFields(
                JSONObject().put("ok", true).put("kind", "activity"),
            ),
        )
    }

    /**
     * Resume a suspended session: restore overlay and request the
     * fresh MediaProjection consent, waiting for the user's tap
     * (like control_start). Locked/screen-off answers retryable.
     */
    private fun handleControlResume(): Response {
        if (!ControlManager.isActive() || ControlManager.expireIfDue(ctx)) {
            audit.log("session", "control_resume", "denied: no session")
            return suspendedError("no active control session")
        }
        if (ControlManager.isControllable()) {
            return Response(
                200,
                controlFields(
                    JSONObject().put("ok", true).put("kind", "control_resume"),
                ),
            )
        }
        val failure = ControlManager.requestResume(ctx, "client")
        if (failure != null) {
            audit.log(
                "session", "control_resume",
                "denied: ${ControlManager.statusWire()} $failure",
            )
            return suspendedError(failure)
        }
        // Wait for the user to decide the capture dialog (or for
        // accessibility to come back), bounded like consent.
        val deadline = System.currentTimeMillis() + 115_000
        while (System.currentTimeMillis() < deadline) {
            if (ControlManager.isControllable()) {
                audit.log("session", "control_resume", "ok")
                return Response(
                    200,
                    controlFields(
                        JSONObject()
                            .put("ok", true)
                            .put("kind", "control_resume"),
                    ),
                )
            }
            if (!ControlManager.isActive()) {
                return suspendedError("control session ended while resuming")
            }
            if (ControlManager.state.phase ==
                SessionPhase.AWAITING_ACCESSIBILITY
            ) {
                return suspendedError(
                    "control session suspended (accessibility_off): " +
                        "re-enable the MuseME accessibility service, " +
                        "then retry",
                )
            }
            if (ControlManager.state.phase ==
                SessionPhase.AWAITING_PROJECTION &&
                ProjectionGate.pending == null
            ) {
                // Dialog decided without a projection: denied.
                audit.log("session", "control_resume", "denied on the phone")
                return suspendedError(
                    "screen-capture consent denied on the phone; " +
                        "tap Resume on the pill or retry control-resume",
                )
            }
            Thread.sleep(250)
        }
        audit.log("session", "control_resume", "timed out")
        return Response(
            504,
            controlFields(
                JSONObject()
                    .put("ok", false)
                    .put(
                        "error",
                        "resume timed out waiting for screen-capture " +
                            "consent on the phone; retry",
                    ),
            ).put("retryable", true),
        )
    }

    private fun physicalPauseGate(kind: String): Response? {
        val remaining = ControlManager.state
            .physicalPauseRemainingMs(System.currentTimeMillis())
        if (remaining <= 0) return null
        val secs = (remaining + 999) / 1000
        audit.log(
            "session", kind,
            "denied: physical-input pause (${secs}s left)",
        )
        return error(
            409,
            "paused: the user touched the screen; retry in ${secs}s",
        )
    }

    /** Region crop from {region:{x,y,width,height}} or flat fields. */
    private fun parseRegion(json: JSONObject): ScreenshotRegion? {
        val region = json.optJSONObject("region")
        return if (region != null) {
            ScreenshotRegion(
                x = region.optInt("x", 0),
                y = region.optInt("y", 0),
                width = region.optInt("width", region.optInt("w", 0)),
                height = region.optInt("height", region.optInt("h", 0)),
            )
        } else if (json.has("region_x") || json.has("crop_x")) {
            ScreenshotRegion(
                x = json.optInt("region_x", json.optInt("crop_x", 0)),
                y = json.optInt("region_y", json.optInt("crop_y", 0)),
                width = json.optInt("region_width", json.optInt("crop_width", 0)),
                height = json.optInt(
                    "region_height", json.optInt("crop_height", 0),
                ),
            )
        } else {
            null
        }
    }

    private fun screenshotJson(
        shot: ControlManager.Screenshot,
        knownHash: String?,
    ): JSONObject {
        val unchanged = ScreenshotLogic.isUnchanged(shot.frameHash, knownHash)
        val scale = if (shot.screenWidth > 0) {
            shot.width.toDouble() / shot.screenWidth
        } else {
            1.0
        }
        val out = JSONObject()
            .put("ok", true)
            .put("kind", "screenshot")
            // Unchanged frame: pixels are not re-sent; the client
            // already has this exact frame_hash.
            .put(
                "image_base64",
                if (unchanged) "" else Base64.getEncoder().encodeToString(shot.jpeg),
            )
            .put("unchanged", unchanged)
            .put("frame_hash", shot.frameHash)
            .put("width", shot.width)
            .put("height", shot.height)
            .put("screen_width", shot.screenWidth)
            .put("screen_height", shot.screenHeight)
            .put("scale", scale)
            .put("quality", shot.quality)
            .put("bytes", if (unchanged) 0 else shot.jpeg.size)
            .put("duration_ms", shot.durationMs)
        shot.region?.let { region ->
            out.put(
                "region",
                JSONObject()
                    .put("x", region.x).put("y", region.y)
                    .put("width", region.width).put("height", region.height),
            )
        }
        return out
    }

    private fun knownFrameHash(json: JSONObject): String =
        activityField(
            json, "if_none_match", "known_frame_hash", "previous_frame_hash",
        )

    private fun handleScreenshot(json: JSONObject): Response {
        val quality = json.optInt("quality", 0)
        val maxWidth = json.optInt("max_width", 0)
        ControlLogic.validateScreenshot(quality, maxWidth)?.let {
            return error(400, it)
        }
        val region = parseRegion(json)
        if (region != null && (region.width <= 0 || region.height <= 0)) {
            return error(400, "region width/height must be positive")
        }
        val activityState = activityField(json, "state", "activity_state")
        val activityLabel =
            activityField(json, "label", "activity_label", "task_label")
        if (activityState.isNotEmpty() || activityLabel.isNotEmpty()) {
            ActivityLogic.validateUpdate(activityState, activityLabel)?.let {
                return error(400, it)
            }
        }
        controlGate("screenshot")?.let { return it }
        // Screenshot stays allowed during physical-input pause
        // (Windows parity: looking is fine, touching is paused).
        // Capsule derives Looking unless explicit state/label came.
        // Fast defaults (v0.4.0): 1280 wide, quality 55, optional
        // region crop, unchanged-frame hash.
        val errorOut = arrayOfNulls<String>(1)
        val shot = ControlManager.screenshot(
            ctx, quality, maxWidth, errorOut, activityLabel, activityState,
            region,
        )
        if (shot == null) {
            val message = errorOut[0] ?: "screenshot failed"
            audit.log("session", "screenshot", "error: $message")
            return if (ControlManager.isSuspended()) {
                suspendedError(message)
            } else {
                error(500, message)
            }
        }
        val knownHash = knownFrameHash(json)
        val unchanged = ScreenshotLogic.isUnchanged(shot.frameHash, knownHash)
        // Dimensions/timing only — screenshot content and the frame
        // hash of screen content are never audited/stored.
        audit.log(
            "session", "screenshot",
            "ok ${shot.width}x${shot.height} " +
                "screen=${shot.screenWidth}x${shot.screenHeight} " +
                "quality=${shot.quality} bytes=${shot.jpeg.size} " +
                "unchanged=$unchanged ms=${shot.durationMs}" +
                (shot.region?.let {
                    " region=${it.x},${it.y},${it.width}x${it.height}"
                } ?: ""),
        )
        return Response(200, screenshotJson(shot, knownHash))
    }

    private fun parseAction(json: JSONObject): InputAction = InputAction(
        type = json.optString("type", ""),
        x = json.optInt("x", 0),
        y = json.optInt("y", 0),
        x2 = json.optInt("x2", 0),
        y2 = json.optInt("y2", 0),
        button = json.optString("button", ""),
        count = json.optInt("count", 0),
        delta = json.optInt("delta", 0),
        text = json.optString("text", ""),
        combo = json.optString("combo", ""),
        ms = json.optInt("ms", 0),
        label = activityField(json, "label", "activity_label", "task_label"),
        speed = json.optString("speed", ""),
        activityState = activityField(json, "state", "activity_state"),
    )

    private fun handleInput(json: JSONObject): Response {
        val actions = mutableListOf<InputAction>()
        val batch = json.optJSONArray("actions")
        if (batch != null && batch.length() > 0) {
            if (batch.length() > ControlLogic.MAX_BATCH) {
                return error(400, "batch too large (max ${ControlLogic.MAX_BATCH} actions)")
            }
            for (i in 0 until batch.length()) {
                val item = batch.optJSONObject(i)
                    ?: return error(400, "actions[$i] is not an object")
                actions.add(parseAction(item))
            }
        } else {
            val single = json.optJSONObject("action")
                ?: return error(400, "missing action")
            actions.add(parseAction(single))
        }
        val batchLabel =
            activityField(json, "label", "activity_label", "task_label")
        val batchState = activityField(json, "state", "activity_state")
        if (batchState.isNotEmpty() || batchLabel.isNotEmpty()) {
            ActivityLogic.validateUpdate(batchState, batchLabel)?.let {
                return error(400, it)
            }
        }
        // Validate everything before executing anything (Windows parity).
        val (screenW, screenH) = ControlManager.screenSize(ctx)
        for (action in actions) {
            ControlLogic.validateAction(action, screenW, screenH)?.let {
                audit.log(
                    "session", ControlLogic.auditDetail(action),
                    "denied: $it",
                )
                return error(400, it)
            }
        }
        controlGate("input")?.let { return it }
        // Batch in one request (v0.4.0 speed): click+type+Enter+
        // wait with no screenshot between; optional single verify
        // screenshot at the end of the same response.
        val batchStartedNs = System.nanoTime()
        val actionTimings = JSONArray()
        for ((index, action) in actions.withIndex()) {
            val actionStartedNs = System.nanoTime()
            // Re-check per action: expiry/screen-off/lock/pause can
            // land mid-batch; suspended answers retryable, and the
            // remaining actions are NOT executed after resume.
            ControlManager.expireIfDue(ctx)
            ControlManager.gateError(ctx)?.let { gate ->
                audit.log(
                    "session", ControlLogic.auditDetail(action),
                    "denied mid-batch: ${ControlManager.statusWire()}",
                )
                return suspendedError(gate)
            }
            if (action.type != "wait" && action.type != "move") {
                physicalPauseGate("input")?.let { return it }
            }
            val failure = ControlManager.execute(ctx, action, batchLabel, batchState)
            if (failure != null) {
                audit.log(
                    "session", ControlLogic.auditDetail(action),
                    "error: $failure",
                )
                return error(
                    500,
                    if (actions.size > 1) {
                        "input action ${index + 1}/${actions.size} " +
                            "(${action.type}) failed: $failure"
                    } else {
                        failure
                    },
                )
            }
            val actionMs = (System.nanoTime() - actionStartedNs) / 1_000_000
            actionTimings.put(
                JSONObject()
                    .put("index", index)
                    .put("type", action.type)
                    .put("duration_ms", actionMs),
            )
            audit.log(
                "session", ControlLogic.auditDetail(action),
                "ok ms=$actionMs",
            )
        }
        val batchMs = (System.nanoTime() - batchStartedNs) / 1_000_000
        if (actions.size > 1) {
            audit.log(
                "session", "input_batch actions=${actions.size}",
                "ok ms=$batchMs",
            )
        }
        val out = controlFields(
            JSONObject()
                .put("ok", true)
                .put("kind", "input")
                .put("actions", actions.size)
                .put("duration_ms", batchMs)
                .put("action_timings", actionTimings),
        )
        // Verify once at the end, in the same request/response.
        val verify = json.optJSONObject("verify")
        val wantVerify = json.optBoolean("verify_screenshot", false) ||
            verify != null
        if (wantVerify) {
            val verifyJson = verify ?: JSONObject()
            val vQuality = verifyJson.optInt(
                "quality", json.optInt("verify_quality", 0),
            )
            val vMaxWidth = verifyJson.optInt(
                "max_width", json.optInt("verify_max_width", 0),
            )
            val vRegion = parseRegion(verifyJson) ?: parseRegion(json)
            val vKnown = knownFrameHash(verifyJson).ifEmpty {
                knownFrameHash(json)
            }
            val validation = ControlLogic.validateScreenshot(vQuality, vMaxWidth)
            if (validation != null) {
                out.put("verify_error", validation)
            } else {
                val errorOut = arrayOfNulls<String>(1)
                val shot = ControlManager.screenshot(
                    ctx, vQuality, vMaxWidth, errorOut,
                    region = vRegion,
                )
                if (shot == null) {
                    // Actions already ran; a failed verify does not
                    // retroactively fail the batch.
                    out.put(
                        "verify_error",
                        errorOut[0] ?: "verify screenshot failed",
                    )
                    audit.log(
                        "session", "input_verify",
                        "error: ${errorOut[0] ?: "screenshot failed"}",
                    )
                } else {
                    val unchanged = ScreenshotLogic.isUnchanged(
                        shot.frameHash, vKnown,
                    )
                    audit.log(
                        "session", "input_verify",
                        "ok ${shot.width}x${shot.height} " +
                            "unchanged=$unchanged ms=${shot.durationMs}",
                    )
                    out.put("verify_screenshot", screenshotJson(shot, vKnown))
                }
            }
        }
        ControlManager.activityThinking()
        return Response(200, out)
    }

    private fun handleUiTree(json: JSONObject): Response {
        val activityState = activityField(json, "state", "activity_state")
        val activityLabel =
            activityField(json, "label", "activity_label", "task_label")
        if (activityState.isNotEmpty() || activityLabel.isNotEmpty()) {
            ActivityLogic.validateUpdate(activityState, activityLabel)?.let {
                return error(400, it)
            }
        }
        controlGate("ui_tree")?.let { return it }
        // UI-tree read also stays allowed during the pause.
        val a11y = MuseAccessibilityService.instance
            ?: return suspendedError(
                "control session suspended (accessibility_off): " +
                    "re-enable the MuseME accessibility service, then retry",
            )
        ControlManager.setDerivedActivity(
            ActivityLogic.normalizeState(activityState) ?: ActivityState.LOOKING,
            activityLabel.ifEmpty { null },
        )
        val treeStartedNs = System.nanoTime()
        val tree = a11y.uiTree()
        val treeMs = (System.nanoTime() - treeStartedNs) / 1_000_000
        ControlManager.activityThinking()
        if (tree == null) return error(500, "no active window to read")
        val nodes = JSONArray()
        for (node in tree.nodes) {
            val item = JSONObject()
                .put("depth", node.depth)
                .put("text", node.text)
                .put("description", node.description)
                .put("class", node.className)
                .put("view_id", node.viewId)
                .put(
                    "bounds",
                    JSONArray()
                        .put(node.bounds.left).put(node.bounds.top)
                        .put(node.bounds.right).put(node.bounds.bottom),
                )
                .put("clickable", node.clickable)
                .put("editable", node.editable)
                .put("password", node.password)
                .put("focused", node.focused)
                .put("scrollable", node.scrollable)
            node.checked?.let { item.put("checked", it) }
            nodes.put(item)
        }
        val (screenW, screenH) = ControlManager.screenSize(ctx)
        // Node count only — screen text is never audited.
        audit.log(
            "session", "ui_tree package=${tree.packageName}",
            "ok ${tree.nodes.size} nodes truncated=${tree.truncated} ms=$treeMs",
        )
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("kind", "ui_tree")
                .put("package", tree.packageName)
                .put("screen_width", screenW)
                .put("screen_height", screenH)
                .put("truncated", tree.truncated)
                .put("duration_ms", treeMs)
                .put("nodes", nodes),
        )
    }

    // --- Free-form voice inbox (v0.4.0, exact Windows protocol) --
    //   POST /v1/voice/inbox (device) {transcript, language?,
    //        confidence?, source?} -> {ok, id, status:pending,
    //        expires_at}
    //   GET  /v1/voice/inbox (client) -> {ok, pending:[item],
    //        pending_voice}   (polling never acks)
    //   POST /v1/voice/ack (client) {id} -> {ok, id,
    //        status:working, item}   (idempotent claim)
    //   POST /v1/voice/reply (client) {id, text} -> {ok, id,
    //        status:replied}   (transcript deleted immediately)
    //   GET  /v1/voice/replies (device) -> {ok, replies:[item],
    //        pending_voice, voice_working}
    //   POST /v1/voice/delivered (device) {id} -> deletes after
    //        showing
    //   POST /v1/voice/cancel (device) {id}|{all:true} ->
    //        {ok, cancelled}
    // Item {id, transcript, language, confidence, source, status,
    // created_at, expires_at, reply?}; pending->working->replied
    // ->deleted; memory-only, 30-min expiry renewed per state,
    // max 20, transcript/reply <= 2000 chars, audit length+SHA-256
    // only. Same operations as /v1/session kinds voice_inbox
    // (list), voice_ack, voice_reply, voice_replies,
    // voice_delivered, voice_cancel. The utterance is an
    // instruction to interpret naturally in its language/dialect,
    // never consent: sensitive actions go through the normal
    // consent card / remembered rules.

    private fun voiceInboxListResponse(): Response {
        val pending = VoiceInbox.pending(ctx)
        val array = JSONArray()
        for (item in pending) array.put(item.toJson())
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("pending", array)
                .put("pending_voice", pending.size),
        )
    }

    private fun handleVoiceInbox(req: Request): Response {
        return when (req.method) {
            "GET" -> voiceInboxListResponse()
            "POST" -> {
                val json = parseJson(req) ?: return error(400, "bad json")
                val transcript = json.optString("transcript", "")
                if (transcript.isBlank()) {
                    return error(400, "transcript required")
                }
                if (transcript.length > VoiceInbox.MAX_TRANSCRIPT_CHARS) {
                    return error(
                        400,
                        "transcript too long " +
                            "(max ${VoiceInbox.MAX_TRANSCRIPT_CHARS} chars)",
                    )
                }
                val confidence = if (json.has("confidence") &&
                    !json.isNull("confidence")
                ) {
                    json.optDouble("confidence").toFloat()
                } else {
                    null
                }
                // session_id dedupe (v0.4.4): a repeat post for
                // a session that already queued returns the
                // existing item, never a second one. When the
                // session is known, its latency stamps + intent
                // hint ride along.
                val sessionId = json.optString("session_id", "")
                    .ifEmpty { json.optString("voice_session_id", "") }
                val session = sessionId.ifEmpty { null }?.let {
                    VoiceRealtime.get(ctx, it)
                }
                val (item, created) = VoiceInbox.enqueueOnce(
                    ctx,
                    transcript,
                    json.optString("language", ""),
                    confidence,
                    json.optString("source", "android_voice"),
                    sessionId = sessionId.ifEmpty { null },
                    session = session,
                ) ?: return error(400, "transcript required")
                if (session != null) {
                    VoiceRealtime.linkInbox(ctx, session.id, item.id)
                }
                val out = JSONObject()
                    .put("ok", true)
                    .put("id", item.id)
                    .put("status", item.status.wire)
                    .put("deduped", !created)
                    .put("item", item.toJson())
                    .put("expires_at", Proto.rfc3339(item.expiresAtMs()))
                if (item.sessionId != null) {
                    out.put("session_id", item.sessionId)
                }
                Response(200, out)
            }
            else -> error(405, "GET or POST only")
        }
    }

    private fun voiceAckResponse(json: JSONObject): Response {
        val id = json.optString("id", "")
        if (id.isEmpty()) return error(400, "id required")
        val item = VoiceInbox.ack(ctx, id)
            ?: return error(404, "voice item not found (expired or deleted)")
        val out = JSONObject()
            .put("ok", true)
            .put("id", item.id)
            .put("status", item.status.wire)
            .put("item", item.toJson())
        if (item.sessionId != null) out.put("session_id", item.sessionId)
        return Response(200, out)
    }

    private fun handleVoiceAck(req: Request): Response {
        if (req.method != "POST") return error(405, "POST only")
        val json = parseJson(req) ?: return error(400, "bad json")
        return voiceAckResponse(json)
    }

    private fun voiceReplyResponse(json: JSONObject): Response {
        val id = json.optString("id", "")
        if (id.isEmpty()) return error(400, "id required")
        val text = json.optString("text", "")
        if (text.isBlank()) return error(400, "text required")
        if (text.length > VoiceInbox.MAX_REPLY_CHARS) {
            return error(
                400,
                "text too long (max ${VoiceInbox.MAX_REPLY_CHARS} chars)",
            )
        }
        val item = VoiceInbox.reply(ctx, id, text)
            ?: return error(404, "voice item not found (expired or deleted)")
        val out = JSONObject()
            .put("ok", true)
            .put("id", item.id)
            .put("status", item.status.wire)
            .put("item", item.toJson())
        if (item.sessionId != null) out.put("session_id", item.sessionId)
        return Response(200, out)
    }

    private fun handleVoiceReply(req: Request): Response {
        if (req.method != "POST") return error(405, "POST only")
        val json = parseJson(req) ?: return error(400, "bad json")
        return voiceReplyResponse(json)
    }

    private fun voiceRepliesResponse(): Response {
        val replies = VoiceInbox.replies(ctx)
        val array = JSONArray()
        for (item in replies) array.put(item.toJson())
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("replies", array)
                .put("pending_voice", VoiceInbox.pendingCount(ctx))
                .put("voice_working", VoiceInbox.workingCount(ctx)),
        )
    }

    private fun handleVoiceReplies(req: Request): Response {
        if (req.method != "GET" && req.method != "POST") {
            return error(405, "GET only")
        }
        return voiceRepliesResponse()
    }

    private fun voiceDeliveredResponse(json: JSONObject): Response {
        val id = json.optString("id", "")
        if (id.isEmpty()) return error(400, "id required")
        val deleted = VoiceInbox.delivered(ctx, id)
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("id", id)
                .put("deleted", deleted),
        )
    }

    private fun handleVoiceDelivered(req: Request): Response {
        if (req.method != "POST") return error(405, "POST only")
        val json = parseJson(req) ?: return error(400, "bad json")
        return voiceDeliveredResponse(json)
    }

    private fun voiceCancelResponse(json: JSONObject): Response {
        val all = json.optBoolean("all", false)
        val id = json.optString("id", "")
        if (!all && id.isEmpty()) return error(400, "id or all:true required")
        val cancelled = VoiceInbox.cancel(ctx, id.ifEmpty { null }, all)
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("cancelled", cancelled),
        )
    }

    private fun handleVoiceCancel(req: Request): Response {
        if (req.method != "POST") return error(405, "POST only")
        val json = parseJson(req) ?: return error(400, "bad json")
        return voiceCancelResponse(json)
    }


    // --- Realtime voice session (v0.4.1) -------------------------
    //   POST /v1/voice/session/start (device) {id?, language?,
    //        source?} -> {ok, id, state:"speaking",
    //        speaking_alert:true, session}  (409 if already
    //        speaking: one utterance at a time)
    //   POST /v1/voice/session/partial (device) {id, seq?,
    //        transcript|text} -> {ok, id, seq, session}
    //        (stale seq rejected 409; identical text = heartbeat)
    //   POST /v1/voice/session/final (device) {id, seq?,
    //        transcript|text, confidence?, language?} ->
    //        {ok, id, state:"final", inbox_id, session}; the
    //        final ALSO enqueues the existing voice inbox exactly
    //        once (fallback delivery; ack/reply unchanged).
    //   POST /v1/voice/session/cancel (device) {id} ->
    //        {ok, id, state:"cancelled", cancelled:true}
    //   POST /v1/voice/session/heartbeat (device) {id} ->
    //        {ok, id, state:"speaking", heartbeat_at}
    //   GET  /v1/voice/session (client) -> {ok, speaking_alert,
    //        voice_session: session|null, sessions:[session]}
    // Session {id, state, status, speaking_alert, language,
    // source, seq, partial_transcript, transcript, confidence,
    // created_at, updated_at, heartbeat_at, expires_at,
    // inbox_id?, reply?}; speaking->final->replied, or
    // cancelled/error/expired. Memory-only, 30-min expiry,
    // speaking alert dies after 20 s without heartbeat (device
    // heartbeats every 2 s). On-device push-to-talk writes the
    // same store directly; these POSTs are the wire parity path.
    // Audio never leaves the phone; audit length+SHA-256 only.

    private fun voiceSessionGetResponse(): Response {
        val latest = VoiceRealtime.latest(ctx)
        val array = JSONArray()
        for (record in VoiceRealtime.all(ctx)) array.put(record.toJson())
        val out = JSONObject()
            .put("ok", true)
            .put("speaking_alert", latest?.speaking == true)
            .put("voice_speaking", latest?.speaking == true)
            .put("seq", VoiceRealtime.eventCursor(ctx))
            .put("sessions", array)
            .put("pending_voice", VoiceInbox.pendingCount(ctx))
        if (latest != null) {
            val sessionJson = latest.toJson()
            out.put("voice_session", sessionJson)
                .put("session", sessionJson)
                .put("voice_session_id", latest.id)
                .put("voice_latency_ms", sessionJson.opt("latency_ms"))
                .put("voice_intent_hint", sessionJson.opt("intent_hint"))
        } else {
            out.put("voice_session", JSONObject.NULL)
                .put("session", JSONObject.NULL)
        }
        return Response(200, out)
    }

    private fun handleVoiceSessionGet(req: Request): Response {
        if (req.method != "GET" && req.method != "POST") {
            return error(405, "GET only")
        }
        return voiceSessionGetResponse()
    }

    private fun voiceSessionStartResponse(json: JSONObject): Response {
        val requestedId = voiceSessionId(json)
        val record = if (requestedId.isEmpty()) {
            VoiceRealtime.start(
                ctx,
                json.optString("language", ""),
                json.optString("source", "android_voice"),
            )
        } else {
            VoiceRealtime.start(
                ctx,
                json.optString("language", ""),
                json.optString("source", "android_voice"),
                requestedId,
            )
        } ?: return error(409, "a voice session is already speaking")
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("id", record.id)
                .put("session_id", record.id)
                .put("state", record.state.wire)
                .put("status", record.state.wire)
                .put("speaking_alert", true)
                .put("session", record.toJson())
                .put("voice_session", record.toJson()),
        )
    }

    private fun handleVoiceSessionStart(req: Request): Response {
        if (req.method != "POST") return error(405, "POST only")
        val json = parseJson(req) ?: return error(400, "bad json")
        return voiceSessionStartResponse(json)
    }

    /** Session id under either spelling (id | session_id). */
    private fun voiceSessionId(json: JSONObject): String =
        json.optString("id", "")
            .ifEmpty { json.optString("session_id", "") }

    private fun voiceSessionSeq(json: JSONObject): Long? =
        if (json.has("seq") && !json.isNull("seq")) {
            json.optLong("seq")
        } else {
            null
        }

    private fun voiceSessionText(json: JSONObject): String =
        json.optString("transcript", "")
            .ifEmpty { json.optString("text", "") }
            .ifEmpty { json.optString("partial_transcript", "") }

    private fun voiceSessionPartialResponse(json: JSONObject): Response {
        val id = voiceSessionId(json)
        if (id.isEmpty()) return error(400, "id required")
        val text = voiceSessionText(json)
        if (text.length > VoiceInbox.MAX_TRANSCRIPT_CHARS) {
            return error(
                400,
                "transcript too long " +
                    "(max ${VoiceInbox.MAX_TRANSCRIPT_CHARS} chars)",
            )
        }
        val record = VoiceRealtime.partial(ctx, id, voiceSessionSeq(json), text)
            ?: return error(
                409,
                "voice session not speaking (unknown, stale seq, " +
                    "or already final/cancelled)",
            )
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("id", record.id)
                .put("session_id", record.id)
                .put("state", record.state.wire)
                .put("seq", record.seq)
                .put("speaking_alert", record.speaking)
                .put("intent_hint", record.toJson().opt("intent_hint"))
                .put("session", record.toJson()),
        )
    }

    private fun handleVoiceSessionPartial(req: Request): Response {
        if (req.method != "POST") return error(405, "POST only")
        val json = parseJson(req) ?: return error(400, "bad json")
        return voiceSessionPartialResponse(json)
    }

    private fun voiceSessionFinalResponse(json: JSONObject): Response {
        val id = voiceSessionId(json)
        if (id.isEmpty()) return error(400, "id required")
        val text = voiceSessionText(json)
        if (text.length > VoiceInbox.MAX_TRANSCRIPT_CHARS) {
            return error(
                400,
                "transcript too long " +
                    "(max ${VoiceInbox.MAX_TRANSCRIPT_CHARS} chars)",
            )
        }
        val confidence = if (json.has("confidence") &&
            !json.isNull("confidence")
        ) {
            json.optDouble("confidence").toFloat()
        } else {
            null
        }
        val (record, transitioned) = VoiceRealtime.final(
            ctx, id, voiceSessionSeq(json), text, confidence,
        ) ?: return error(
            409,
            "voice session not speaking (unknown or already " +
                "cancelled/error/expired)",
        )
        // Inbox fallback, exactly once per session_id (v0.4.4):
        // queue on the transition, and also on a duplicate
        // final that arrives before the on-device path queued
        // (inbox_id still null) — enqueueOnce dedupes by
        // session_id, so the on-device queue then returns this
        // same item instead of a second one, in either order.
        // A duplicate after reply/delivery (state replied or
        // inbox_id already linked) never re-queues. The queued
        // transcript is the session's final, not whatever a
        // duplicate final carried.
        var inboxId = record.inboxId
        var deduped = !transitioned
        if (record.state == VoiceSessionState.FINAL &&
            record.finalTranscript.isNotBlank() && inboxId == null
        ) {
            val language = json.optString("language", "")
                .ifEmpty { record.language }
            val queued = VoiceInbox.enqueueOnce(
                ctx, record.finalTranscript, language,
                record.confidence ?: confidence,
                json.optString("source", record.source),
                sessionId = record.id, session = record,
            )
            if (queued != null) {
                val (item, created) = queued
                deduped = deduped || !created
                VoiceRealtime.linkInbox(ctx, record.id, item.id)
                inboxId = item.id
            }
        }
        val out = JSONObject()
            .put("ok", true)
            .put("id", record.id)
            .put("session_id", record.id)
            .put("state", record.state.wire)
            .put("status", record.state.wire)
            .put("seq", record.seq)
            .put("speaking_alert", false)
            .put("deduped", deduped)
            .put("local_ack", record.localAckAtMs != null)
            .put("local_ack_text", VoiceRealtime.LOCAL_ACK_TEXT)
            .put("session", record.toJson())
        if (inboxId != null) out.put("inbox_id", inboxId)
        return Response(200, out)
    }

    private fun handleVoiceSessionFinal(req: Request): Response {
        if (req.method != "POST") return error(405, "POST only")
        val json = parseJson(req) ?: return error(400, "bad json")
        return voiceSessionFinalResponse(json)
    }

    private fun voiceSessionCancelResponse(json: JSONObject): Response {
        val id = voiceSessionId(json)
        if (id.isEmpty()) return error(400, "id required")
        val existing = VoiceRealtime.get(ctx, id)
        val record = VoiceRealtime.cancel(ctx, id)
            ?: return error(404, "voice session not found or not cancellable")
        // Cancelling a final also cancels its queued inbox item.
        existing?.inboxId?.let { VoiceInbox.cancel(ctx, it, all = false) }
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("id", record.id)
                .put("session_id", record.id)
                .put("state", record.state.wire)
                .put("status", record.state.wire)
                .put("cancelled", true)
                .put("speaking_alert", false)
                .put("session", record.toJson()),
        )
    }

    private fun handleVoiceSessionCancel(req: Request): Response {
        if (req.method != "POST") return error(405, "POST only")
        val json = parseJson(req) ?: return error(400, "bad json")
        return voiceSessionCancelResponse(json)
    }

    private fun voiceSessionHeartbeatResponse(json: JSONObject): Response {
        val id = voiceSessionId(json)
        if (id.isEmpty()) return error(400, "id required")
        val record = VoiceRealtime.heartbeat(ctx, id)
            ?: return error(409, "voice session not speaking")
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("id", record.id)
                .put("session_id", record.id)
                .put("state", record.state.wire)
                .put("speaking_alert", true)
                .put(
                    "heartbeat_at",
                    Proto.rfc3339(record.heartbeatAtMs),
                )
                .put("session", record.toJson()),
        )
    }

    private fun handleVoiceSessionHeartbeat(req: Request): Response {
        if (req.method != "POST") return error(405, "POST only")
        val json = parseJson(req) ?: return error(400, "bad json")
        return voiceSessionHeartbeatResponse(json)
    }

    /**
     * GET /v1/voice/wait?after=<seq>&timeout=<sec> (v0.4.2):
     * long-poll, Windows handleVoiceWait parity. Blocks this
     * executor thread (pool of 8) up to timeout (default 55,
     * cap 120; client chunks at 55 and reconnects with the
     * seq cursor). Returns instantly on speaking/partial/
     * final/cancelled; timeout = heartbeat, empty events.
     * Signed canonical path excludes the query (client rc3+).
     */
    private fun handleVoiceWait(req: Request): Response {
        if (req.method != "GET") return error(405, "GET only")
        val after = req.query["after"]?.toLongOrNull() ?: 0L
        var secs = req.query["timeout"]?.toIntOrNull() ?: 55
        if (secs < 0) secs = 55
        if (secs > 120) secs = 120
        val result = VoiceRealtime.waitEvents(
            ctx, after, secs * 1000L,
        )
        val array = JSONArray()
        for (event in result.events) array.put(event.toJson())
        val speaking = VoiceRealtime.speaking(ctx) != null
        val out = JSONObject()
            .put("ok", true)
            .put("events", array)
            .put("seq", result.seq)
            .put("timeout", result.timeout)
            .put("speaking", speaking)
            .put("voice_speaking", speaking)
            .put("heartbeat", result.timeout)
            .put("pending_voice", VoiceInbox.pendingCount(ctx))
        // Latest session + latency/hint mirrors (v0.4.4); the
        // events themselves carry per-event latency snapshots.
        VoiceRealtime.latest(ctx)?.let { latest ->
            val sessionJson = latest.toJson()
            out.put("voice_session", sessionJson)
                .put("voice_session_id", latest.id)
                .put("voice_latency_ms", sessionJson.opt("latency_ms"))
                .put("voice_intent_hint", sessionJson.opt("intent_hint"))
        }
        return Response(200, out)
    }

    private fun handleLaunch(json: JSONObject): Response {
        val pkg = json.optString("package", "").ifEmpty { json.optString("path", "") }
        if (!PACKAGE_REGEX.matches(pkg)) {
            audit.log("session", "launch $pkg", "denied: invalid package name")
            return error(400, "invalid package name")
        }
        val launchIntent = ctx.packageManager.getLaunchIntentForPackage(pkg)
        if (launchIntent == null) {
            audit.log("session", "launch $pkg", "denied: not installed or not launchable")
            return error(404, "package not installed or not launchable: $pkg")
        }
        val label = try {
            val info = ctx.packageManager.getApplicationInfo(pkg, 0)
            ctx.packageManager.getApplicationLabel(info).toString()
        } catch (e: Exception) {
            pkg
        }
        audit.log(
            "session_request", "launch $pkg",
            "waiting for on-device confirmation or remembered rule",
        )
        val outcome = ConsentManager.request(
            ctx,
            "Launch app?",
            "Your Muse wants to open:\n\n$label\n$pkg",
            target = RuleTarget.launch(pkg, label),
            approvedAction = {
                // Runs inside ConsentActivity while it is foreground,
                // which is what exempts us from background-launch rules.
                val intent = Intent(launchIntent)
                    .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                ctx.startActivity(intent)
            },
        )
        return when {
            outcome.actionError != null -> {
                audit.log("session", "launch $pkg", "error: ${outcome.actionError}")
                error(500, "launch failed: ${outcome.actionError}")
            }
            outcome.approved -> {
                audit.log(
                    "session", "launch $pkg",
                    "launched ${outcome.resultType}",
                )
                Response(
                    200,
                    consentFields(
                        JSONObject().put("ok", true).put("kind", "launch")
                            .put("package", pkg),
                        outcome,
                    ),
                )
            }
            outcome.timedOut -> {
                audit.log("session", "launch $pkg", "timed out waiting for confirmation (denied)")
                consentError(
                    504, "launch confirmation timed out on the phone", outcome,
                )
            }
            else -> {
                audit.log(
                    "session", "launch $pkg",
                    "denied on the phone ${outcome.resultType}",
                )
                consentError(403, "launch denied on the phone", outcome)
            }
        }
    }

    private fun handleClipboardWrite(json: JSONObject): Response {
        val text = json.optString("text", "")
        if (text.isEmpty() || text.length > 100_000) {
            return error(400, "text must be 1-100000 chars")
        }
        // Audit records length only, never the content.
        audit.log(
            "session_request", "clipboard_write len=${text.length}",
            "waiting for on-device confirmation or remembered rule",
        )
        val preview = if (text.length > 120) text.substring(0, 120) + "…" else text
        val outcome = ConsentManager.request(
            ctx,
            "Set clipboard?",
            "Your Muse wants to put ${text.length} characters on your clipboard:\n\n$preview",
            // Exact-text rule only: the rule stores the SHA-256 of
            // this exact text, never the text itself.
            target = RuleTarget.clipboardWrite(text),
            approvedAction = {
                // Runs inside ConsentActivity while it is foreground:
                // Android 10+ only lets the focused app set clipboard.
                val latch = CountDownLatch(1)
                var failure: String? = null
                Handler(Looper.getMainLooper()).post {
                    try {
                        val clipboard = ctx.getSystemService(ClipboardManager::class.java)
                        clipboard?.setPrimaryClip(ClipData.newPlainText("MuseME", text))
                    } catch (e: Exception) {
                        failure = e.message
                    } finally {
                        latch.countDown()
                    }
                }
                latch.await(5, TimeUnit.SECONDS)
                if (failure != null) throw IllegalStateException(failure)
            },
        )
        if (outcome.actionError != null) {
            audit.log("session", "clipboard_write len=${text.length}", "error: ${outcome.actionError}")
            return error(500, "clipboard write failed: ${outcome.actionError}")
        }
        if (!outcome.approved) {
            val reason = if (outcome.timedOut) {
                "timed out waiting for confirmation (denied)"
            } else {
                "denied on the phone ${outcome.resultType}"
            }
            audit.log("session", "clipboard_write len=${text.length}", reason)
            return if (outcome.timedOut) {
                consentError(
                    504, "clipboard confirmation timed out on the phone",
                    outcome,
                )
            } else {
                consentError(403, "clipboard write denied on the phone", outcome)
            }
        }
        audit.log(
            "session", "clipboard_write len=${text.length}",
            "ok ${outcome.resultType}",
        )
        return Response(
            200,
            consentFields(
                JSONObject()
                    .put("ok", true)
                    .put("kind", "clipboard_write")
                    .put("length", text.length),
                outcome,
            ),
        )
    }

    companion object {
        private const val MAX_BODY_BYTES = 8 * 1024 * 1024
        private const val MAX_FILE_BYTES = 5 * 1024 * 1024
        private val PACKAGE_REGEX = Regex("^[A-Za-z][A-Za-z0-9_]*(\\.[A-Za-z][A-Za-z0-9_]*)+$")
    }
}
