package com.medev.museme

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.os.IBinder
import java.net.Inet4Address
import java.net.InetAddress

/**
 * Foreground service hosting the agent. Fail-closed bind policy:
 * the HTTPS listener binds ONLY to a detected tailnet IPv4
 * (100.64.0.0/10). With no tailnet address the service refuses to
 * listen and surfaces the error in the UI — it never falls back to
 * LAN/all interfaces.
 */
class AgentService : Service() {

    private var server: AgentServer? = null
    private lateinit var audit: AuditLog
    @Volatile private var mediaProjectionFgsActive: Boolean = false

    override fun onCreate() {
        super.onCreate()
        AgentRuntime.ensureForegroundTracking(this)
        audit = AuditLog.get(this)
        ensureChannel()
        instance = this
    }

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        when (intent?.action) {
            ACTION_STOP -> {
                // startForegroundService contract: go foreground first,
                // then stop cleanly.
                startForegroundCompat(buildNotification("Stopping…"))
                stopAgent("stopped from notification")
                stopForeground(STOP_FOREGROUND_REMOVE)
                stopSelf()
                return START_NOT_STICKY
            }
            ACTION_PAUSE_TOGGLE -> {
                startForegroundCompat(buildNotification(statusText()))
                val paused = !Prefs.isPaused(this)
                Prefs.setPaused(this, paused)
                if (paused) {
                    // Pause kills any screen-control session at once.
                    ControlManager.stop(this, "agent paused")
                }
                audit.log("control", "paused=$paused", "set from notification")
                refreshNotification()
                return START_STICKY
            }
            else -> {
                // ACTION_START or a system restart (null intent).
                startForegroundCompat(buildNotification("Starting…"))
                startAgent()
                return START_STICKY
            }
        }
    }

    override fun onDestroy() {
        stopAgent("service destroyed")
        if (instance === this) instance = null
        super.onDestroy()
    }

    private fun startAgent() {
        val ip = detectTailnetIpv4(this)
        if (ip == null) {
            val message = "No Tailscale VPN address found. Start Tailscale (VPN key icon " +
                "in the status bar), then start MuseME again. A 100.x address " +
                "on mobile data is carrier CGNAT, not your tailnet."
            AgentRuntime.running = false
            AgentRuntime.boundAddress = null
            AgentRuntime.lastError = message
            audit.log("start", "listen=tailnet:${Proto.PORT}", "refused: no tailnet address")
            refreshNotification(message)
            stopForeground(STOP_FOREGROUND_REMOVE)
            stopSelf()
            return
        }
        val address = "${ip.hostAddress}:${Proto.PORT}"
        if (AgentRuntime.running && AgentRuntime.boundAddress == address) {
            refreshNotification()
            return
        }
        // Address changed (or first start): rebind.
        server?.stop()
        server = null
        try {
            val identity = TlsIdentity.loadOrCreate(this, ip)
            val newServer = AgentServer(applicationContext, audit)
            newServer.start(ip, identity)
            server = newServer
            AgentRuntime.running = true
            AgentRuntime.boundAddress = address
            AgentRuntime.fingerprint = identity.fingerprint
            AgentRuntime.lastError = null
            AgentRuntime.startedAtMs = System.currentTimeMillis()
            audit.log(
                "start",
                "listen=$address paused=${Prefs.isPaused(this)}",
                "ok fingerprint=${identity.fingerprint}",
            )
            refreshNotification()
        } catch (e: Exception) {
            AgentRuntime.running = false
            AgentRuntime.boundAddress = null
            AgentRuntime.lastError = "Could not start agent: ${e.message}"
            audit.log("start", "listen=$address", "error: ${e.message}")
            refreshNotification(AgentRuntime.lastError)
            stopForeground(STOP_FOREGROUND_REMOVE)
            stopSelf()
        }
    }

    private fun stopAgent(reason: String) {
        if (server != null) {
            audit.log("stop", "listen=${AgentRuntime.boundAddress ?: ""}", reason)
        }
        // Deny any pending consent and remove its card/notification
        // so nothing outlives the agent. Same for screen control:
        // overlay, capture and projection die with the service.
        ConsentManager.cancelAll(this)
        // Session approval rules + snoozes die with the agent.
        ApprovalRuleStore.endSession(this, "agent session ended: $reason")
        VoiceSession.cancel()
        ControlManager.stop(this, reason)
        server?.stop()
        server = null
        AgentRuntime.running = false
        AgentRuntime.boundAddress = null
        AgentRuntime.closePairWindow()
    }

    private fun statusText(): String {
        val address = AgentRuntime.boundAddress
        return when {
            AgentRuntime.running && Prefs.isPaused(this) ->
                "Paused — $address (status only)"
            AgentRuntime.running && ControlManager.isSuspended() ->
                "Control suspended (${ControlManager.state.suspendReason}) — " +
                    "unlock to resume"
            AgentRuntime.running && ControlManager.isActive() ->
                "Screen control active — $address"
            AgentRuntime.running -> "Listening on $address"
            else -> "Not listening"
        }
    }

    /** Control session changed state: refresh the FGS notification. */
    fun refreshControlNotification() {
        refreshNotification()
    }

    private fun ensureChannel() {
        val nm = getSystemService(NotificationManager::class.java) ?: return
        if (nm.getNotificationChannel(CHANNEL_AGENT) == null) {
            nm.createNotificationChannel(
                NotificationChannel(
                    CHANNEL_AGENT, "MuseME agent",
                    NotificationManager.IMPORTANCE_LOW,
                ).apply {
                    description = "Shown while MuseME listens on your tailnet"
                    setShowBadge(false)
                },
            )
        }
    }

    private fun buildNotification(text: String): Notification {
        val openIntent = PendingIntent.getActivity(
            this, 0,
            Intent(this, MainActivity::class.java)
                .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TOP),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        val pauseIntent = PendingIntent.getService(
            this, 1,
            Intent(this, AgentService::class.java).setAction(ACTION_PAUSE_TOGGLE),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        val stopIntent = PendingIntent.getService(
            this, 2,
            Intent(this, AgentService::class.java).setAction(ACTION_STOP),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        // Voice push-to-talk: opens MainActivity straight into
        // listening (on-device only; see VoiceSession). The mic is
        // only ever opened from that foreground activity.
        val voiceIntent = PendingIntent.getActivity(
            this, 3,
            Intent(this, MainActivity::class.java)
                .setAction(MainActivity.ACTION_VOICE)
                .addFlags(
                    Intent.FLAG_ACTIVITY_NEW_TASK or
                        Intent.FLAG_ACTIVITY_CLEAR_TOP or
                        Intent.FLAG_ACTIVITY_SINGLE_TOP,
                ),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        return Notification.Builder(this, CHANNEL_AGENT)
            .setSmallIcon(R.drawable.ic_stat_museme)
            .setContentTitle("MuseME")
            .setContentText(text)
            .setContentIntent(openIntent)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .addAction(
                Notification.Action.Builder(
                    null,
                    if (Prefs.isPaused(this)) "Resume" else "Pause",
                    pauseIntent,
                ).build(),
            )
            .addAction(
                Notification.Action.Builder(null, "Stop", stopIntent).build(),
            )
            .addAction(
                Notification.Action.Builder(null, "Voice", voiceIntent).build(),
            )
            .build()
    }

    private fun startForegroundCompat(notification: Notification) {
        // minSdk 30: the typed overload (API 29+) is always available.
        // Keep the mediaProjection type while a capture session is
        // live so a stray start intent cannot strip it mid-session.
        val type = if (mediaProjectionFgsActive || ControlManager.hasProjection()) {
            ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE or
                ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PROJECTION
        } else {
            ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE
        }
        startForeground(NOTIFICATION_ID, notification, type)
    }

    /**
     * Add/remove the mediaProjection FGS type. Android 14+
     * requires an FGS with that type to be running before
     * getMediaProjection() and for the capture session's lifetime;
     * it is removed again the moment the session ends so the
     * service never holds capture privileges ambiently.
     */
    fun setMediaProjectionFgs(active: Boolean) {
        mediaProjectionFgsActive = active
        try {
            val type = if (active) {
                ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE or
                    ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PROJECTION
            } else {
                ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE
            }
            startForeground(NOTIFICATION_ID, buildNotification(statusText()), type)
        } catch (e: Exception) {
            audit.log(
                "control_fgs", "media_projection=$active",
                "error: ${e.message}",
            )
        }
    }

    private fun refreshNotification(text: String? = null) {
        try {
            val nm = getSystemService(NotificationManager::class.java) ?: return
            nm.notify(NOTIFICATION_ID, buildNotification(text ?: statusText()))
        } catch (e: SecurityException) {
            // POST_NOTIFICATIONS denied; foreground notification is
            // still shown by the system in the task manager.
        }
    }

    companion object {
        /** Live service instance, for FGS-type switching + ticker ctx. */
        @Volatile
        var instance: AgentService? = null
            private set

        const val ACTION_START = "com.medev.museme.action.START"
        const val ACTION_STOP = "com.medev.museme.action.STOP"
        const val ACTION_PAUSE_TOGGLE = "com.medev.museme.action.PAUSE_TOGGLE"
        private const val CHANNEL_AGENT = "agent"
        private const val NOTIFICATION_ID = 1001

        fun start(ctx: Context) {
            val intent = Intent(ctx, AgentService::class.java).setAction(ACTION_START)
            ctx.startForegroundService(intent)
        }

        fun stop(ctx: Context) {
            val intent = Intent(ctx, AgentService::class.java).setAction(ACTION_STOP)
            // The service may already be running as foreground; a plain
            // startService is enough to deliver the action, but use the
            // foreground variant so a stopped service still honours the
            // startForeground contract in onStartCommand.
            ctx.startForegroundService(intent)
        }

        /**
         * Tailnet IPv4 on the active VPN network ONLY.
         *
         * v0.1.0/v0.1.1 scanned every interface for 100.64.0.0/10 and
         * took the first match. That range is also carrier CGNAT, so
         * with Tailscale inactive the agent could bind a carrier
         * address, advertise it in the pairing code, and no tailnet
         * peer could ever reach it. Android allows one VPN at a
         * time, so the
         * TRANSPORT_VPN network is Tailscale's; its link addresses
         * are the only ones that count. No VPN network = no listen,
         * never a CGNAT/LAN fallback.
         */
        fun detectTailnetIpv4(ctx: Context): InetAddress? {
            val cm = ctx.getSystemService(ConnectivityManager::class.java)
                ?: return null
            for (network in cm.allNetworks) {
                val caps = cm.getNetworkCapabilities(network) ?: continue
                if (!caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) continue
                val link = cm.getLinkProperties(network) ?: continue
                for (linkAddress in link.linkAddresses) {
                    val address = linkAddress.address
                    if (address !is Inet4Address) continue
                    val host = address.hostAddress ?: continue
                    if (NetCheck.isTailnetIpv4(host)) return address
                }
            }
            return null
        }
    }
}
