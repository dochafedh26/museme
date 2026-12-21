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
 *                          screenshot|input|ui_tree (active session only)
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
        val headers: Map<String, String>,
        val body: ByteArray,
        val remote: String,
    )

    private data class Response(val status: Int, val json: JSONObject)

    private fun error(status: Int, message: String): Response =
        Response(status, JSONObject().put("ok", false).put("error", message))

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
        val path = parts[1].substringBefore('?')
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
        return Request(method, path, headers, body, remote)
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
        val outcome = ConsentManager.request(ctx, "Pair a Muse", detail)
        if (!outcome.approved) {
            val reason = if (outcome.timedOut) {
                "confirmation timed out (denied)"
            } else {
                "denied on the phone"
            }
            audit.log("pair", "key_fp=$keyFingerprint", reason)
            return error(
                403,
                if (outcome.timedOut) {
                    "pairing confirmation timed out on the phone"
                } else {
                    "pairing denied on the phone"
                },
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
                .put("client_key_fingerprint", keyFingerprint),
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
            "screenshot" -> handleScreenshot(json)
            "input" -> handleInput(json)
            "ui_tree" -> handleUiTree()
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
            return error(
                409,
                "a control session is already active until " +
                    Proto.rfc3339(ControlManager.state.expiresAtMs) +
                    "; control-stop first",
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
                "Next, Android will ask you to allow screen capture " +
                "for this session.",
            approvedAction = { ProjectionConsentActivity.launch(ctx) },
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
                outcome.timedOut ->
                    error(504, "control confirmation timed out on the phone")
                else -> error(403, "screen control denied on the phone")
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
            JSONObject()
                .put("ok", true)
                .put("kind", "control_start")
                .put("control_active", true)
                .put(
                    "control_expires_at",
                    Proto.rfc3339(ControlManager.state.expiresAtMs),
                )
                .put("minutes", minutes)
                .put("screen_width", screenW)
                .put("screen_height", screenH),
        )
    }

    private fun handleControlStop(): Response {
        // No consent, works while paused: stopping is always allowed.
        ControlManager.stop(ctx, "stopped by Muse (control_stop)")
        audit.log("session", "control_stop", "ok")
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("kind", "control_stop")
                .put("control_active", false),
        )
    }

    /** Shared gate for screenshot/input/ui_tree. Null = proceed. */
    private fun controlGate(kind: String): Response? {
        if (!ControlManager.isActive()) {
            audit.log("session", kind, "denied: no active control session")
            return error(403, "no active control session")
        }
        if (ControlManager.isLocked(ctx)) {
            audit.log("session", kind, "denied: screen locked")
            return error(403, "screen is locked; no control while locked")
        }
        return null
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

    private fun handleScreenshot(json: JSONObject): Response {
        val quality = json.optInt("quality", 0)
        val maxWidth = json.optInt("max_width", 0)
        ControlLogic.validateScreenshot(quality, maxWidth)?.let {
            return error(400, it)
        }
        controlGate("screenshot")?.let { return it }
        // Screenshot stays allowed during physical-input pause
        // (Windows parity: looking is fine, touching is paused).
        val errorOut = arrayOfNulls<String>(1)
        val shot = ControlManager.screenshot(ctx, quality, maxWidth, errorOut)
        if (shot == null) {
            val message = errorOut[0] ?: "screenshot failed"
            audit.log("session", "screenshot", "error: $message")
            return error(500, message)
        }
        // Dimensions only — screenshot content is never audited/stored.
        audit.log(
            "session", "screenshot",
            "ok ${shot.width}x${shot.height} " +
                "screen=${shot.screenWidth}x${shot.screenHeight}",
        )
        val scale = if (shot.screenWidth > 0) {
            shot.width.toDouble() / shot.screenWidth
        } else {
            1.0
        }
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("kind", "screenshot")
                .put("image_base64", Base64.getEncoder().encodeToString(shot.jpeg))
                .put("width", shot.width)
                .put("height", shot.height)
                .put("screen_width", shot.screenWidth)
                .put("screen_height", shot.screenHeight)
                .put("scale", scale),
        )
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
        label = json.optString("label", ""),
        speed = json.optString("speed", ""),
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
        for ((index, action) in actions.withIndex()) {
            // Re-check per action: expiry/lock/pause can land mid-batch.
            if (!ControlManager.isActive()) {
                audit.log(
                    "session", ControlLogic.auditDetail(action),
                    "denied: session ended mid-batch",
                )
                return error(403, "control session ended during input batch")
            }
            if (ControlManager.isLocked(ctx)) {
                audit.log(
                    "session", ControlLogic.auditDetail(action),
                    "denied: screen locked",
                )
                return error(403, "screen is locked; no control while locked")
            }
            if (action.type != "wait" && action.type != "move") {
                physicalPauseGate("input")?.let { return it }
            }
            val failure = ControlManager.execute(ctx, action)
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
            audit.log("session", ControlLogic.auditDetail(action), "ok")
        }
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("kind", "input")
                .put("actions", actions.size),
        )
    }

    private fun handleUiTree(): Response {
        controlGate("ui_tree")?.let { return it }
        // UI-tree read also stays allowed during the pause.
        val a11y = MuseAccessibilityService.instance
            ?: return error(403, "accessibility service not enabled")
        val tree = a11y.uiTree()
            ?: return error(500, "no active window to read")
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
            "ok ${tree.nodes.size} nodes truncated=${tree.truncated}",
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
                .put("nodes", nodes),
        )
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
        audit.log("session_request", "launch $pkg", "waiting for on-device confirmation")
        val outcome = ConsentManager.request(
            ctx,
            "Launch app?",
            "Your Muse wants to open:\n\n$label\n$pkg",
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
                audit.log("session", "launch $pkg", "launched")
                Response(
                    200,
                    JSONObject().put("ok", true).put("kind", "launch").put("package", pkg),
                )
            }
            outcome.timedOut -> {
                audit.log("session", "launch $pkg", "timed out waiting for confirmation (denied)")
                error(504, "launch confirmation timed out on the phone")
            }
            else -> {
                audit.log("session", "launch $pkg", "denied on the phone")
                error(403, "launch denied on the phone")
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
            "waiting for on-device confirmation",
        )
        val preview = if (text.length > 120) text.substring(0, 120) + "…" else text
        val outcome = ConsentManager.request(
            ctx,
            "Set clipboard?",
            "Your Muse wants to put ${text.length} characters on your clipboard:\n\n$preview",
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
                "denied on the phone"
            }
            audit.log("session", "clipboard_write len=${text.length}", reason)
            return if (outcome.timedOut) {
                error(504, "clipboard confirmation timed out on the phone")
            } else {
                error(403, "clipboard write denied on the phone")
            }
        }
        audit.log("session", "clipboard_write len=${text.length}", "ok")
        return Response(
            200,
            JSONObject()
                .put("ok", true)
                .put("kind", "clipboard_write")
                .put("length", text.length),
        )
    }

    companion object {
        private const val MAX_BODY_BYTES = 8 * 1024 * 1024
        private const val MAX_FILE_BYTES = 5 * 1024 * 1024
        private val PACKAGE_REGEX = Regex("^[A-Za-z][A-Za-z0-9_]*(\\.[A-Za-z][A-Za-z0-9_]*)+$")
    }
}
