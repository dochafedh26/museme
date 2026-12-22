package com.medev.museme

import android.Manifest
import android.app.Activity
import android.app.AlertDialog
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.os.PowerManager
import android.provider.DocumentsContract
import android.provider.Settings
import android.view.MotionEvent
import android.view.View
import android.view.ViewGroup
import android.widget.Button
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.Switch
import android.widget.TextView
import android.widget.Toast
import org.json.JSONObject
import java.security.SecureRandom

/**
 * MuseME home screen: agent status, start/stop, pairing, revoke,
 * pause, shared-folder picker, battery exemption and the audit log.
 * Programmatic Views only (no Compose, no layouts).
 */
class MainActivity : Activity() {

    private val handler = Handler(Looper.getMainLooper())
    private lateinit var statusView: TextView
    private lateinit var detailView: TextView
    private lateinit var startStopButton: Button
    private lateinit var pairCodeView: TextView
    private lateinit var copyCodeButton: Button
    private lateinit var pauseSwitch: Switch
    private lateinit var folderView: TextView
    private lateinit var auditView: TextView
    private lateinit var consentPermView: TextView
    private lateinit var rulesSummaryView: TextView
    private lateinit var rulesHost: LinearLayout
    private var rulesSignature: String = ""
    private lateinit var controlSwitch: Switch
    private lateinit var controlStatusView: TextView
    private lateinit var voiceButton: Button
    private lateinit var voiceCancelButton: Button
    private lateinit var voiceStatusView: TextView
    private lateinit var voiceAvailView: TextView
    private lateinit var voiceModelView: TextView
    private lateinit var voiceDownloadButton: Button
    private lateinit var voiceCancelDownloadButton: Button
    private lateinit var voiceDeleteModelButton: Button
    private lateinit var voiceInboxHost: LinearLayout
    private lateinit var voiceTtsSwitch: Switch
    private var voiceInboxSignature: String = ""
    private val voiceLanguageButtons = mutableMapOf<String, Button>()
    private var pendingVoiceStart = false
    private var voiceTouchDownMs = 0L
    private var voiceStartedOnTouch = false
    private var lastPairCode: String? = null
    private var refreshing = false

    private val refreshTick = object : Runnable {
        override fun run() {
            refresh()
            handler.postDelayed(this, 2000)
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        AgentRuntime.ensureForegroundTracking(this)
        buildUi()
        // Resolve the whisper model state early (background SHA-256
        // on first check only; cached stamp afterwards).
        VoiceSession.whisperModel(this).refresh()
        if (Build.VERSION.SDK_INT >= 33 &&
            checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) !=
            PackageManager.PERMISSION_GRANTED
        ) {
            requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), 1)
        }
        handleVoiceIntent(intent)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        handleVoiceIntent(intent)
    }

    override fun onDestroy() {
        VoiceSession.detach(voiceListener)
        super.onDestroy()
    }

    /** Notification "Voice" action: open straight into push-to-talk. */
    private fun handleVoiceIntent(intent: Intent?) {
        if (intent?.action == ACTION_VOICE) {
            handler.postDelayed({ startVoice() }, 300)
        }
    }

    override fun onResume() {
        super.onResume()
        handler.post(refreshTick)
    }

    override fun onPause() {
        handler.removeCallbacks(refreshTick)
        super.onPause()
    }

    // --- UI construction ---------------------------------------------

    private fun buildUi() {
        val root = LinearLayout(this)
        root.orientation = LinearLayout.VERTICAL
        root.setBackgroundColor(Ui.BG)
        val pad = Ui.dp(this, 16)
        root.setPadding(pad, pad, pad, pad)

        root.addView(Ui.title(this, "MuseME", 28f))
        root.addView(
            Ui.body(
                this,
                "Let your Muse work on this phone — over your private " +
                    "tailnet, with your consent. Version ${Proto.VERSION}.",
                muted = true,
            ),
        )
        root.addView(Ui.spacer(this, 16))

        // Status card
        val statusCard = Ui.card(this)
        statusView = Ui.title(this, "Agent stopped", 18f)
        statusCard.addView(statusView)
        statusCard.addView(Ui.spacer(this, 8))
        detailView = Ui.mono(this)
        statusCard.addView(detailView)
        startStopButton = Ui.primaryButton(this, "Start agent")
        startStopButton.setOnClickListener { toggleAgent() }
        statusCard.addView(startStopButton)

        val pauseRow = Ui.row(this)
        val pauseLabel = Ui.body(this, "Paused (status only, everything else blocked)")
        pauseLabel.layoutParams = LinearLayout.LayoutParams(
            0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f,
        )
        pauseSwitch = Switch(this)
        pauseSwitch.setOnCheckedChangeListener { _, checked ->
            if (!refreshing) {
                Prefs.setPaused(this, checked)
                if (checked) {
                    ControlManager.stop(this, "agent paused from app")
                }
                AuditLog.get(this).log("control", "paused=$checked", "set from app")
                refresh()
            }
        }
        pauseRow.addView(pauseLabel)
        pauseRow.addView(pauseSwitch)
        statusCard.addView(Ui.spacer(this, 8))
        statusCard.addView(pauseRow)
        root.addView(statusCard)

        // Voice push-to-talk card. On-device recognition only
        // (bundled whisper when its model is downloaded, else the
        // system on-device recognizer); voice is input only and
        // never approves consent cards.
        val voiceCard = Ui.card(this)
        voiceCard.addView(Ui.title(this, "Voice (push-to-talk)", 18f))
        voiceCard.addView(Ui.spacer(this, 4))
        voiceCard.addView(
            Ui.body(
                this,
                "Hold the button (or tap, speak, tap again) and talk " +
                    "naturally, like to a human. Muse is alerted the " +
                    "moment you start speaking and sees partial " +
                    "transcript chunks while you talk; the final " +
                    "transcript goes to your paired Muse through the " +
                    "voice inbox and its reply appears here and as a " +
                    "notification. Recognition is on-device only — " +
                    "bundled whisper when its model is downloaded, " +
                    "otherwise the system offline recognizer; voice " +
                    "refuses instead of using the cloud, and audio " +
                    "never leaves this phone. Voice can never approve " +
                    "a request or consent card.",
                muted = true,
            ),
        )
        voiceAvailView = Ui.body(this, "", muted = true)
        voiceCard.addView(Ui.spacer(this, 8))
        voiceCard.addView(voiceAvailView)
        // Pinned voice language selector (EN / FR / AR).
        val languageRow = Ui.row(this)
        for (code in VoiceLanguage.SUPPORTED) {
            val button = Ui.secondaryButton(
                this, VoiceLanguage.shortLabel(code),
            )
            button.layoutParams = LinearLayout.LayoutParams(
                0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f,
            ).apply { topMargin = Ui.dp(this@MainActivity, 8) }
            button.contentDescription =
                "Voice language ${VoiceLanguage.displayName(code)}"
            button.setOnClickListener {
                Prefs.setVoiceLanguage(this, code)
                voiceStatusView.text =
                    "Voice language pinned to " +
                        "${VoiceLanguage.displayName(code)}."
                updateVoiceCard()
            }
            voiceLanguageButtons[code] = button
            languageRow.addView(button)
        }
        voiceCard.addView(languageRow)
        // Bundled whisper model state + download/delete.
        voiceModelView = Ui.body(this, "", muted = true)
        voiceCard.addView(Ui.spacer(this, 8))
        voiceCard.addView(voiceModelView)
        voiceDownloadButton = Ui.secondaryButton(
            this,
            "Download voice model (${WhisperModelLogic.MODEL_SIZE_LABEL})",
        )
        voiceDownloadButton.setOnClickListener { downloadVoiceModel() }
        voiceCard.addView(voiceDownloadButton)
        voiceCancelDownloadButton =
            Ui.secondaryButton(this, "Cancel download")
        voiceCancelDownloadButton.visibility = View.GONE
        voiceCancelDownloadButton.setOnClickListener {
            VoiceSession.whisperModel(this).cancelDownload()
            voiceStatusView.text = "Cancelling model download…"
        }
        voiceCard.addView(voiceCancelDownloadButton)
        voiceDeleteModelButton =
            Ui.secondaryButton(this, "Delete voice model")
        voiceDeleteModelButton.visibility = View.GONE
        voiceDeleteModelButton.setOnClickListener { confirmDeleteVoiceModel() }
        voiceCard.addView(voiceDeleteModelButton)
        voiceButton = Ui.primaryButton(this, "🎙 Push to talk to Muse")
        voiceButton.setOnClickListener { toggleVoice() }
        voiceButton.setOnTouchListener { _, event ->
            when (event.actionMasked) {
                MotionEvent.ACTION_DOWN -> {
                    voiceTouchDownMs = System.currentTimeMillis()
                    voiceStartedOnTouch = !VoiceSession.busy
                    when {
                        VoiceSession.listening -> {
                            VoiceSession.finish()
                            updateVoiceCard()
                        }
                        VoiceSession.transcribing -> {
                            // Whisper is computing the transcript;
                            // Cancel listening discards it.
                        }
                        else -> startVoice()
                    }
                    true
                }
                MotionEvent.ACTION_UP, MotionEvent.ACTION_CANCEL -> {
                    val heldMs = System.currentTimeMillis() - voiceTouchDownMs
                    if (voiceStartedOnTouch && heldMs >= 800 &&
                        VoiceSession.listening
                    ) {
                        VoiceSession.finish()
                        updateVoiceCard()
                    }
                    voiceStartedOnTouch = false
                    true
                }
                else -> false
            }
        }
        voiceCard.addView(voiceButton)
        voiceCancelButton = Ui.secondaryButton(this, "Cancel listening")
        voiceCancelButton.visibility = View.GONE
        voiceCancelButton.setOnClickListener { VoiceSession.cancel() }
        voiceCard.addView(voiceCancelButton)
        voiceStatusView = Ui.body(this, "Not listening.", muted = true)
        voiceCard.addView(Ui.spacer(this, 8))
        voiceCard.addView(voiceStatusView)
        // Optional local TTS for Muse's replies (v0.4.1, off by
        // default; phone's own engine, reply never leaves device).
        val ttsRow = Ui.row(this)
        val ttsLabel = Ui.body(
            this, "Speak Muse's replies aloud (local text-to-speech)",
        )
        ttsLabel.layoutParams = LinearLayout.LayoutParams(
            0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f,
        )
        voiceTtsSwitch = Switch(this)
        voiceTtsSwitch.isChecked = Prefs.isVoiceTtsReplyEnabled(this)
        voiceTtsSwitch.setOnCheckedChangeListener { _, checked ->
            if (!refreshing) {
                Prefs.setVoiceTtsReplyEnabled(this, checked)
                if (!checked) VoiceReplySpeaker.stop()
                AuditLog.get(this).log(
                    "voice_tts", "reply_tts=$checked", "set from app",
                )
            }
        }
        ttsRow.addView(ttsLabel)
        ttsRow.addView(voiceTtsSwitch)
        voiceCard.addView(Ui.spacer(this, 8))
        voiceCard.addView(ttsRow)
        voiceInboxHost = LinearLayout(this)
        voiceInboxHost.orientation = LinearLayout.VERTICAL
        voiceCard.addView(voiceInboxHost)
        root.addView(voiceCard)

        // Pairing card
        val pairCard = Ui.card(this)
        pairCard.addView(Ui.title(this, "Pairing", 18f))
        pairCard.addView(Ui.spacer(this, 4))
        pairCard.addView(
            Ui.body(
                this,
                "Generate a single-use code (valid 10 minutes), paste it " +
                    "to your Muse, then approve the confirmation here.",
                muted = true,
            ),
        )
        val pairButton = Ui.primaryButton(this, "Pair a Muse")
        pairButton.setOnClickListener { openPairingWindow() }
        pairCard.addView(pairButton)
        pairCodeView = Ui.mono(this)
        pairCodeView.visibility = android.view.View.GONE
        pairCard.addView(Ui.spacer(this, 8))
        pairCard.addView(pairCodeView)
        copyCodeButton = Ui.secondaryButton(this, "Copy pairing code")
        copyCodeButton.visibility = android.view.View.GONE
        copyCodeButton.setOnClickListener { copyPairCode() }
        pairCard.addView(copyCodeButton)
        val revokeButton = Ui.secondaryButton(this, "Revoke paired Muse")
        revokeButton.setOnClickListener { confirmRevoke() }
        pairCard.addView(revokeButton)
        root.addView(pairCard)

        // Shared folder card
        val folderCard = Ui.card(this)
        folderCard.addView(Ui.title(this, "Shared folder", 18f))
        folderCard.addView(Ui.spacer(this, 4))
        folderView = Ui.body(this, "No folder chosen", muted = true)
        folderCard.addView(folderView)
        val folderButton = Ui.secondaryButton(this, "Choose shared folder")
        folderButton.setOnClickListener { pickFolder() }
        folderCard.addView(folderButton)
        root.addView(folderCard)

        // Consent-surfacing card: background approve requests need
        // notifications, (Android 14+) the full-screen intent grant
        // for lock screen, and display-over-other-apps for the
        // overlay card when unlocked (ColorOS demotes heads-up).
        val consentCard = Ui.card(this)
        consentCard.addView(Ui.title(this, "Approval requests", 18f))
        consentCard.addView(Ui.spacer(this, 4))
        consentPermView = Ui.body(this, "", muted = true)
        consentCard.addView(consentPermView)
        consentCard.addView(Ui.spacer(this, 8))
        val notifButton = Ui.secondaryButton(this, "Allow notifications")
        notifButton.setOnClickListener { requestNotificationPermission() }
        consentCard.addView(notifButton)
        val fsiButton = Ui.secondaryButton(this, "Allow full-screen approvals")
        fsiButton.setOnClickListener { openFullScreenIntentSettings() }
        consentCard.addView(fsiButton)
        val overlayButton = Ui.secondaryButton(this, "Allow display over other apps")
        overlayButton.setOnClickListener { openOverlaySettings() }
        consentCard.addView(overlayButton)
        root.addView(consentCard)

        // Approval rules manager (v0.4.0): every remembered
        // decision, exact-match only, revocable one by one or all.
        val rulesCard = Ui.card(this)
        rulesCard.addView(Ui.title(this, "Approval rules", 18f))
        rulesCard.addView(Ui.spacer(this, 4))
        rulesCard.addView(
            Ui.body(
                this,
                "Choices you remembered on a consent card (session / " +
                    "always / limited / deny always). Each rule matches " +
                    "one exact thing only — no wildcards — lives only " +
                    "on this phone, and always-rules expire after 30 " +
                    "days. Pairing and screen-control start are never " +
                    "remembered. Voice and notification actions can " +
                    "never create or use a rule to skip consent.",
                muted = true,
            ),
        )
        rulesSummaryView = Ui.body(this, "", muted = true)
        rulesCard.addView(Ui.spacer(this, 8))
        rulesCard.addView(rulesSummaryView)
        rulesHost = LinearLayout(this)
        rulesHost.orientation = LinearLayout.VERTICAL
        rulesCard.addView(rulesHost)
        val revokeAllRulesButton =
            Ui.secondaryButton(this, "Revoke all approval rules")
        revokeAllRulesButton.setOnClickListener { confirmRevokeAllRules() }
        rulesCard.addView(revokeAllRulesButton)
        root.addView(rulesCard)

        // Screen control (Tier 2) card: three locks — master
        // toggle here, accessibility service in Settings, overlay
        // grant above — plus consent card + Android screen-capture
        // dialog for every session.
        val controlCard = Ui.card(this)
        controlCard.addView(Ui.title(this, "Screen control", 18f))
        controlCard.addView(Ui.spacer(this, 4))
        controlCard.addView(
            Ui.body(
                this,
                "Lets your Muse see and control this phone's screen " +
                    "for a few minutes at a time — only after you " +
                    "approve the consent card AND Android's " +
                    "screen-capture dialog, with a red frame, Stop " +
                    "button, virtual cursor and activity capsule " +
                    "(Thinking/Working/…) on screen throughout. " +
                    "Touching the screen pauses Muse's input. The " +
                    "screen stays on during a session, which uses " +
                    "battery until Stop/expiry. If you turn the " +
                    "screen off or lock the phone, the session " +
                    "suspends (no control while locked) and resumes " +
                    "after you unlock and approve screen capture " +
                    "again.",
                muted = true,
            ),
        )
        val controlRow = Ui.row(this)
        val controlLabel = Ui.body(this, "Allow screen control (master switch)")
        controlLabel.layoutParams = LinearLayout.LayoutParams(
            0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f,
        )
        controlSwitch = Switch(this)
        controlSwitch.setOnCheckedChangeListener { _, checked ->
            if (!refreshing) {
                Prefs.setControlEnabled(this, checked)
                if (!checked) {
                    ControlManager.stop(this, "master switch turned off")
                }
                AuditLog.get(this).log(
                    "control_master", "enabled=$checked", "set from app",
                )
                refresh()
            }
        }
        controlRow.addView(controlLabel)
        controlRow.addView(controlSwitch)
        controlCard.addView(Ui.spacer(this, 8))
        controlCard.addView(controlRow)
        controlCard.addView(Ui.spacer(this, 8))
        controlStatusView = Ui.body(this, "", muted = true)
        controlCard.addView(controlStatusView)
        val a11yButton = Ui.secondaryButton(this, "Accessibility settings")
        a11yButton.setOnClickListener { openAccessibilitySettings() }
        controlCard.addView(a11yButton)
        val appInfoButton = Ui.secondaryButton(this, "App info (restricted settings)")
        appInfoButton.setOnClickListener { openAppInfo() }
        controlCard.addView(appInfoButton)
        val resumeControlButton =
            Ui.secondaryButton(this, "Resume suspended session")
        resumeControlButton.setOnClickListener {
            val failure = ControlManager.requestResume(this, "app")
            toast(
                failure
                    ?: "Resuming — approve Android's screen-capture dialog.",
            )
            refresh()
        }
        controlCard.addView(resumeControlButton)
        val stopControlButton = Ui.secondaryButton(this, "Stop control session")
        stopControlButton.setOnClickListener {
            if (ControlManager.isActive()) {
                ControlManager.stop(this, "stopped from app")
                toast("Control session stopped.")
            } else {
                toast("No control session is active.")
            }
            refresh()
        }
        controlCard.addView(stopControlButton)
        root.addView(controlCard)
        root.addView(Ui.spacer(this, 16))

        // Reliability card
        val reliabilityCard = Ui.card(this)
        reliabilityCard.addView(Ui.title(this, "Keep it reachable", 18f))
        reliabilityCard.addView(Ui.spacer(this, 4))
        reliabilityCard.addView(
            Ui.body(
                this,
                "Android and OEM battery managers may kill the agent. " +
                    "Allow unrestricted battery for MuseME (and for " +
                    "Tailscale), and on ColorOS/MIUI also enable " +
                    "auto-launch / background activity and lock MuseME " +
                    "in Recents. After a reboot, open MuseME once and " +
                    "start the agent again.",
                muted = true,
            ),
        )
        val batteryButton = Ui.secondaryButton(this, "Battery optimization settings")
        batteryButton.setOnClickListener { openBatterySettings() }
        reliabilityCard.addView(batteryButton)
        reliabilityCard.addView(Ui.spacer(this, 8))
        reliabilityCard.addView(
            Ui.body(
                this,
                "Note: because MuseME is sideloaded, Android greys " +
                    "out the accessibility switch until you allow " +
                    "restricted settings: App info → ⋮ → “Allow " +
                    "restricted settings” (confirm with your screen " +
                    "lock), then enable “MuseME screen control” in " +
                    "Accessibility settings.",
                muted = true,
            ),
        )
        root.addView(reliabilityCard)

        // Audit card
        val auditCard = Ui.card(this)
        auditCard.addView(Ui.title(this, "Audit log", 18f))
        auditCard.addView(Ui.spacer(this, 4))
        auditCard.addView(
            Ui.body(
                this,
                "Hash-chained, on-device only. Tokens and clipboard/file " +
                    "contents are never recorded.",
                muted = true,
            ),
        )
        auditView = Ui.mono(this)
        val auditScroll = ScrollView(this)
        auditScroll.layoutParams = LinearLayout.LayoutParams(
            ViewGroup.LayoutParams.MATCH_PARENT, Ui.dp(this, 300),
        )
        auditScroll.addView(auditView)
        auditCard.addView(Ui.spacer(this, 8))
        auditCard.addView(auditScroll)
        val verifyButton = Ui.secondaryButton(this, "Verify audit chain")
        verifyButton.setOnClickListener { verifyAudit() }
        auditCard.addView(verifyButton)
        root.addView(auditCard)

        val scroll = ScrollView(this)
        scroll.fitsSystemWindows = true // targetSdk 35 edge-to-edge insets
        scroll.setBackgroundColor(Ui.BG)
        scroll.addView(root)
        setContentView(scroll)
    }

    // --- Refresh ------------------------------------------------------

    private fun refresh() {
        refreshing = true
        try {
            val running = AgentRuntime.running
            val paused = Prefs.isPaused(this)
            statusView.text = when {
                running && paused -> "Agent paused"
                running -> "Agent listening"
                else -> "Agent stopped"
            }
            statusView.setTextColor(
                when {
                    running && paused -> Ui.AMBER
                    running -> Ui.GREEN
                    else -> Ui.TEXT
                },
            )
            startStopButton.text = if (running) "Stop agent" else "Start agent"
            pauseSwitch.isChecked = paused

            val tailnet = AgentService.detectTailnetIpv4(this)?.hostAddress
            val lines = mutableListOf<String>()
            lines.add("tailnet: ${tailnet ?: "not connected (start Tailscale)"}")
            lines.add("address: ${AgentRuntime.boundAddress ?: "—"}")
            lines.add("tls fingerprint:\n${AgentRuntime.fingerprint ?: "— (start the agent)"}")
            val pairedFp = Prefs.clientKeyFingerprint(this)
            lines.add(
                if (pairedFp != null) "paired Muse:\n$pairedFp" else "paired Muse: none",
            )
            AgentRuntime.lastError?.let { lines.add("error: $it") }
            detailView.text = lines.joinToString("\n")

            val folderName = SafFiles(this).rootName()
            folderView.text = if (folderName.isNullOrEmpty()) {
                "No folder chosen — file access is disabled until you pick one."
            } else {
                "Shared with your Muse: $folderName"
            }
            val notif = ConsentManager.notificationsEnabled(this)
            val fsi = ConsentManager.canUseFullScreenIntent(this)
            val overlay = ConsentOverlay.canDraw(this)
            consentPermView.text =
                "When MuseME is in the background, approval requests " +
                "arrive as a card over the current app (overlay), a " +
                "full-screen card on the lock screen, or a " +
                "notification with Approve/Deny in the shade.\n" +
                "Notifications: ${if (notif) "allowed" else "NOT allowed — requests cannot surface"}\n" +
                "Full-screen approvals: ${if (fsi) "allowed" else "not allowed — shade actions only on lock screen"}\n" +
                "Display over other apps: ${if (overlay) "allowed" else "not allowed — no card over other apps, shade only when unlocked"}"
            controlSwitch.isChecked = Prefs.isControlEnabled(this)
            val a11yEnabled = MuseAccessibilityService.isEnabled(this)
            val a11yInSettings = MuseAccessibilityService.isEnabledInSettings(this)
            val caps = ControlManager.capabilities(this)
            val sessionLine = if (ControlManager.isActive()) {
                val remaining = ControlLogic.formatCountdown(
                    ControlManager.state.remainingMs(System.currentTimeMillis()),
                )
                if (ControlManager.isSuspended()) {
                    "Session SUSPENDED (${ControlManager.statusWire()}) — " +
                        "$remaining left. Unlock and approve screen " +
                        "capture to resume, or stop it here."
                } else {
                    "Session ACTIVE — $remaining left, screen kept " +
                        "on. Stop it from the red pill, here, or by " +
                        "pausing the agent."
                }
            } else {
                "No control session active."
            }
            controlStatusView.text =
                "Master switch: ${if (Prefs.isControlEnabled(this)) "on" else "off (default)"}\n" +
                "Accessibility service: " + when {
                    a11yEnabled -> "enabled"
                    a11yInSettings -> "enabled in Settings but not connected yet"
                    else -> "NOT enabled — if the switch is greyed out, " +
                        "first App info → ⋮ → “Allow restricted " +
                        "settings”, then enable “MuseME screen " +
                        "control” in Accessibility settings"
                } + "\n" +
                "Display over other apps (red frame): ${if (overlay) "allowed" else "NOT allowed — required"}\n" +
                "Ready for control sessions: ${if (caps.control) "yes" else "no"}\n" +
                sessionLine
            updateVoiceCard()
            refreshVoiceInbox()
            refreshRules()
            refreshAudit()
        } finally {
            refreshing = false
        }
    }

    /**
     * Rules list, rebuilt only when something changed (the 2 s
     * refresh must not yank a Revoke button from under a finger).
     */
    /**
     * Voice inbox list in the voice card: waiting/working/reply
     * per item, cancel pending, dismiss (delivered) replies.
     * Rebuilt only on change (2 s refresh must not yank buttons).
     * Replied items no longer carry the transcript (deleted on
     * reply, exact protocol) — only Muse's reply shows.
     */
    private fun refreshVoiceInbox() {
        val items = VoiceInbox.list(this)
        val signature = items.joinToString("|") {
            "${it.id}:${it.status.wire}:${it.reply.length}"
        }
        if (signature == voiceInboxSignature) return
        voiceInboxSignature = signature
        voiceInboxHost.removeAllViews()
        for (item in items) {
            voiceInboxHost.addView(Ui.spacer(this, 8))
            val text = when (item.status) {
                VoiceItemState.PENDING ->
                    "You said: \"${item.transcript}\"\n" +
                        "Waiting for Muse…"
                VoiceItemState.WORKING ->
                    "You said: \"${item.transcript}\"\n" +
                        "Muse is working on it…"
                VoiceItemState.REPLIED ->
                    "Muse replied: ${item.reply}"
            }
            voiceInboxHost.addView(Ui.body(this, text))
            if (item.status == VoiceItemState.REPLIED) {
                val dismiss = Ui.secondaryButton(this, "Dismiss reply")
                dismiss.setOnClickListener {
                    VoiceInbox.delivered(this, item.id)
                    voiceInboxSignature = ""
                    refresh()
                }
                voiceInboxHost.addView(dismiss)
            } else {
                val cancel = Ui.secondaryButton(
                    this, "Cancel / delete request",
                )
                cancel.setOnClickListener {
                    VoiceInbox.cancel(this, item.id, all = false)
                    voiceInboxSignature = ""
                    refresh()
                }
                voiceInboxHost.addView(cancel)
            }
        }
    }

    private fun refreshRules() {
        val rules = ApprovalRuleStore.list(this)
        val summary = ApprovalRuleStore.summary(this)
        val signature = rules.joinToString("|") {
            "${it.id}:${it.useCount}:${it.lastUsedAtMs}"
        } + "#${summary.snoozedCount}"
        val lastUsed = if (summary.lastUsedAtMs > 0) {
            Proto.rfc3339(summary.lastUsedAtMs)
        } else {
            "never"
        }
        rulesSummaryView.text =
            "${summary.count} rule(s): ${summary.alwaysCount} always, " +
                "${summary.sessionCount} session, " +
                "${summary.denyCount} deny, " +
                "${summary.snoozedCount} snoozed. Last used: $lastUsed."
        if (signature == rulesSignature) return
        rulesSignature = signature
        rulesHost.removeAllViews()
        if (rules.isEmpty()) {
            rulesHost.addView(Ui.spacer(this, 4))
            rulesHost.addView(
                Ui.body(
                    this,
                    "No remembered rules — MuseME asks every time.",
                    muted = true,
                ),
            )
            return
        }
        for (rule in rules) {
            rulesHost.addView(Ui.spacer(this, 8))
            val decision = if (rule.decision == RuleDecision.ALLOW) {
                "Allow"
            } else {
                "Deny"
            }
            val scope = if (rule.scope == RuleScope.ALWAYS) {
                "always"
            } else {
                "this session"
            }
            val expiry = if (rule.expiresAtMs > 0) {
                "expires ${Proto.rfc3339(rule.expiresAtMs)}"
            } else {
                "ends with the agent session"
            }
            val uses = if (rule.maxUses > 0) {
                "${rule.useCount}/${rule.maxUses} uses"
            } else {
                "${rule.useCount} use(s)"
            }
            val last = if (rule.lastUsedAtMs > 0) {
                "last used ${Proto.rfc3339(rule.lastUsedAtMs)}"
            } else {
                "never used"
            }
            rulesHost.addView(
                Ui.body(
                    this,
                    "$decision · $scope — ${rule.display}\n" +
                        "Created ${Proto.rfc3339(rule.createdAtMs)} " +
                        "via ${rule.createdBySurface}; $expiry; " +
                        "$uses; $last.",
                ),
            )
            val revoke = Ui.secondaryButton(this, "Revoke this rule")
            revoke.setOnClickListener {
                if (ApprovalRuleStore.revoke(this, rule.id)) {
                    toast("Rule revoked — MuseME will ask again.")
                }
                rulesSignature = ""
                refresh()
            }
            rulesHost.addView(revoke)
        }
    }

    private fun confirmRevokeAllRules() {
        val count = ApprovalRuleStore.summary(this).count
        if (count == 0) {
            toast("No approval rules to revoke.")
            return
        }
        AlertDialog.Builder(this)
            .setTitle("Revoke all approval rules?")
            .setMessage(
                "All $count remembered rule(s) are deleted and " +
                    "MuseME goes back to asking every time.",
            )
            .setPositiveButton("Revoke all") { _, _ ->
                val removed = ApprovalRuleStore.revokeAll(this)
                toast("Revoked $removed rule(s). Asking every time again.")
                rulesSignature = ""
                refresh()
            }
            .setNegativeButton("Cancel", null)
            .show()
    }

    private fun refreshAudit() {
        val lines = AuditLog.get(this).tail(100).asReversed()
        auditView.text = if (lines.isEmpty()) {
            "(empty)"
        } else {
            lines.joinToString("\n") { line ->
                try {
                    val e = JSONObject(line)
                    "${e.optString("ts")}  ${e.optString("event")}  " +
                        "${e.optString("detail")}  → ${e.optString("result")}"
                } catch (ex: Exception) {
                    line
                }
            }
        }
    }

    // --- Actions ------------------------------------------------------

    // --- Voice push-to-talk ------------------------------------------

    /**
     * Voice card state lines + buttons. Cheap (model state is a
     * cached stamp check, never a re-hash); called from the 2 s
     * refresh, download progress and voice callbacks.
     */
    private fun updateVoiceCard() {
        val micGranted = checkSelfPermission(
            Manifest.permission.RECORD_AUDIO,
        ) == PackageManager.PERMISSION_GRANTED
        val language = Prefs.effectiveVoiceLanguage(this)
        voiceAvailView.text =
            "Microphone: " +
                if (micGranted) {
                    "allowed"
                } else {
                    "not allowed yet — asked when you push to talk"
                } + "\n" +
                "Engine: ${VoiceSession.engineLabel(this)}\n" +
                "Language: ${VoiceLanguage.displayName(language)} " +
                "(pinned — tap EN / FR / AR to change)\n" +
                "Audio never leaves this phone."
        for ((code, button) in voiceLanguageButtons) {
            val selected = code == language
            button.text =
                (if (selected) "✓ " else "") + VoiceLanguage.shortLabel(code)
            button.setTextColor(if (selected) Ui.ACCENT else Ui.TEXT)
        }
        val modelState = VoiceSession.whisperModel(this).refresh()
        voiceModelView.text = when (modelState) {
            is WhisperModelState.Missing ->
                "Voice model: not downloaded. The bundled whisper " +
                    "model (${WhisperModelLogic.MODEL_SIZE_LABEL}, " +
                    "one-time) makes voice work offline on phones " +
                    "without a system recognizer."
            is WhisperModelState.Downloading ->
                "Voice model: downloading… ${modelState.percent}% " +
                    "(${WhisperModelLogic.formatMb(modelState.bytesDownloaded)}" +
                    " of ${WhisperModelLogic.formatMb(WhisperModelLogic.MODEL_SIZE_BYTES)})"
            is WhisperModelState.Verifying ->
                "Voice model: checking SHA-256…"
            is WhisperModelState.Ready ->
                "Voice model: ready " +
                    "(${WhisperModelLogic.formatMb(WhisperModelLogic.MODEL_SIZE_BYTES)}, " +
                    "SHA-256 verified, stored in this app only)."
            is WhisperModelState.Failed ->
                "Voice model: ${modelState.message}"
        }
        voiceDownloadButton.visibility =
            if (WhisperModelLogic.canDownload(modelState)) {
                View.VISIBLE
            } else {
                View.GONE
            }
        voiceDownloadButton.text =
            if (modelState is WhisperModelState.Failed) {
                "Download voice model again (${WhisperModelLogic.MODEL_SIZE_LABEL})"
            } else {
                "Download voice model (${WhisperModelLogic.MODEL_SIZE_LABEL})"
            }
        voiceCancelDownloadButton.visibility =
            if (modelState is WhisperModelState.Downloading) {
                View.VISIBLE
            } else {
                View.GONE
            }
        voiceDeleteModelButton.visibility =
            if (WhisperModelLogic.canDelete(modelState)) {
                View.VISIBLE
            } else {
                View.GONE
            }
        voiceButton.text = when {
            VoiceSession.transcribing -> "Transcribing on-device…"
            VoiceSession.listening -> "● Muse is listening… tap to finish"
            else -> "🎙 Push to talk to Muse"
        }
        voiceCancelButton.visibility =
            if (VoiceSession.busy) View.VISIBLE else View.GONE
        val ttsEnabled = Prefs.isVoiceTtsReplyEnabled(this)
        if (voiceTtsSwitch.isChecked != ttsEnabled) {
            voiceTtsSwitch.isChecked = ttsEnabled
        }
    }

    private fun downloadVoiceModel() {
        AuditLog.get(this).log("voice_model", "download", "started from app")
        voiceStatusView.text =
            "Downloading the whisper voice model " +
                "(${WhisperModelLogic.MODEL_SIZE_LABEL})…"
        val started = VoiceSession.whisperModel(this).download { state ->
            runOnUiThread {
                if (isFinishing || isDestroyed) return@runOnUiThread
                updateVoiceCard()
                when (state) {
                    is WhisperModelState.Ready -> {
                        AuditLog.get(this).log(
                            "voice_model", "download",
                            "ready, SHA-256 verified",
                        )
                        voiceStatusView.text =
                            "Voice model ready. Push to talk to Muse — " +
                                "recognition now runs on this phone."
                        toast("Voice model ready (offline whisper).")
                    }
                    is WhisperModelState.Failed -> {
                        AuditLog.get(this).log(
                            "voice_model", "download", state.message,
                        )
                        voiceStatusView.text = state.message
                        toast(state.message)
                    }
                    is WhisperModelState.Missing -> {
                        AuditLog.get(this).log(
                            "voice_model", "download", "cancelled by user",
                        )
                        voiceStatusView.text =
                            "Model download cancelled. Nothing was kept."
                    }
                    else -> {}
                }
            }
        }
        if (!started) {
            voiceStatusView.text =
                "Model download is already running or the model is ready."
        }
        updateVoiceCard()
    }

    private fun confirmDeleteVoiceModel() {
        AlertDialog.Builder(this)
            .setTitle("Delete voice model?")
            .setMessage(
                "The bundled whisper model " +
                    "(${WhisperModelLogic.MODEL_SIZE_LABEL}) will be " +
                    "deleted from this app. Voice then needs the " +
                    "system on-device recognizer, or a new download.",
            )
            .setPositiveButton("Delete model") { _, _ ->
                VoiceSession.whisperModel(this).deleteModel()
                AuditLog.get(this).log(
                    "voice_model", "delete", "deleted from app",
                )
                voiceStatusView.text = "Voice model deleted."
                updateVoiceCard()
                refresh()
            }
            .setNegativeButton("Keep it", null)
            .show()
    }

    private val voiceListener = object : VoiceSession.Listener {
        override fun onListening() {
            val engineName = when (VoiceSession.activeEngine) {
                VoiceEngine.WHISPER -> "bundled whisper"
                else -> "system on-device recognizer"
            }
            voiceStatusView.text =
                "Muse is listening ($engineName)… Muse was alerted you " +
                    "are speaking (auto-stops in 10s)."
            updateVoiceCard()
        }

        override fun onPartial(text: String) {
            voiceStatusView.text = "Muse is listening… $text"
        }

        override fun onFinal(text: String, confidence: Float?) {
            // Instant local ack (v0.4.4), before routing/queueing
            // and long before Muse acks/replies over the
            // network: the user sees "Muse heard you" now.
            // VoiceController posts the same ack as a
            // notification for the backgrounded case.
            voiceStatusView.text = "Muse heard you…"
            toast(VoiceRealtime.LOCAL_ACK_TEXT)
            updateVoiceCard()
            if (isFinishing || isDestroyed) return
            // Free-form voice (v0.4.0): only obvious status/pause/
            // stop run locally; every other utterance — however
            // phrased — goes to the paired Muse via the voice
            // inbox. No more "I don't know this command".
            when (val route = VoiceRouter.route(text, confidence)) {
                VoiceRouter.Route.Empty -> {
                    voiceStatusView.text = "I didn't hear anything."
                }
                is VoiceRouter.Route.FastPath -> {
                    voiceStatusView.text =
                        "Muse heard you: \"$text\"\n" +
                            route.intent.description
                    runVoiceIntent(route.intent, text)
                }
                is VoiceRouter.Route.Forward -> {
                    val language = Prefs.effectiveVoiceLanguage(
                        this@MainActivity,
                    )
                    // Exactly once per session_id (v0.4.4): if an
                    // HTTP final already queued this utterance,
                    // enqueueOnce returns that item instead of a
                    // duplicate; latency stamps + intent hint are
                    // copied from the realtime session.
                    val realtimeId = VoiceSession.currentRealtimeId
                    val session = realtimeId?.let {
                        VoiceRealtime.get(this@MainActivity, it)
                    }
                    val queued = VoiceInbox.enqueueOnce(
                        this@MainActivity, route.transcript, language,
                        confidence, "android_voice",
                        sessionId = realtimeId, session = session,
                    )
                    val item = queued?.first
                    val created = queued?.second == true
                    // Link final -> inbox so reply/cancel update
                    // the realtime session too (v0.4.1).
                    if (item != null && realtimeId != null) {
                        VoiceRealtime.linkInbox(
                            this@MainActivity, realtimeId, item.id,
                        )
                    }
                    VoiceExecutor.audit(
                        this@MainActivity, "forwarded_to_muse", text,
                        when {
                            item == null -> "queue refused"
                            created -> "queued id=${item.id} " +
                                "session_id=${realtimeId ?: ""}"
                            else -> "duplicate final suppressed " +
                                "id=${item.id} " +
                                "session_id=${realtimeId ?: ""}"
                        },
                    )
                    val caveat = when {
                        item == null -> "Could not queue it — try again."
                        item.status == VoiceItemState.WORKING ->
                            "Muse is working on it…"
                        item.status == VoiceItemState.REPLIED ->
                            "Muse already replied — see below."
                        !Prefs.isPaired(this@MainActivity) ->
                            "No Muse is paired yet; it will wait here " +
                                "for 30 minutes."
                        Prefs.isPaused(this@MainActivity) ->
                            "Agent is paused; Muse will get it after " +
                                "you resume (expires in 30 minutes)."
                        !AgentRuntime.running ->
                            "Agent is stopped; start it and Muse will " +
                                "get it (expires in 30 minutes)."
                        else ->
                            "Waiting for Muse… its reply will appear " +
                                "here and as a notification."
                    }
                    voiceStatusView.text =
                        "Muse heard you: \"${route.transcript}\"\n$caveat"
                    voiceInboxSignature = ""
                }
            }
            refresh()
        }

        override fun onError(message: String) {
            updateVoiceCard()
            VoiceExecutor.audit(this@MainActivity, "error", "", message)
            voiceStatusView.text = message
            toast(message)
        }

        override fun onCancelled() {
            updateVoiceCard()
            VoiceExecutor.audit(
                this@MainActivity, "cancelled", "", "cancelled by user",
            )
            voiceStatusView.text = "Talking to Muse cancelled. Nothing was done."
        }
    }

    private fun toggleVoice() {
        when {
            VoiceSession.listening -> {
                VoiceSession.finish()
                updateVoiceCard()
            }
            VoiceSession.transcribing -> {
                // Whisper transcript still computing; Cancel
                // listening discards it.
            }
            else -> startVoice()
        }
    }

    private fun startVoice() {
        // Refuse honestly before asking for the microphone: no
        // ready offline engine (bundled whisper model or system
        // on-device recognizer) means no voice, never cloud.
        VoiceSession.unavailableReason(this)?.let { reason ->
            VoiceExecutor.audit(this, "unavailable", "", reason)
            voiceStatusView.text = reason
            toast(reason)
            return
        }
        if (checkSelfPermission(Manifest.permission.RECORD_AUDIO) !=
            PackageManager.PERMISSION_GRANTED
        ) {
            pendingVoiceStart = true
            requestPermissions(
                arrayOf(Manifest.permission.RECORD_AUDIO), REQUEST_MIC,
            )
            return
        }
        VoiceSession.start(this, voiceListener)?.let { error ->
            voiceStatusView.text = error
            toast(error)
        }
    }

    override fun onRequestPermissionsResult(
        requestCode: Int,
        permissions: Array<out String>,
        grantResults: IntArray,
    ) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults)
        if (requestCode != REQUEST_MIC) return
        val granted = grantResults.firstOrNull() ==
            PackageManager.PERMISSION_GRANTED
        if (granted && pendingVoiceStart) {
            pendingVoiceStart = false
            startVoice()
        } else {
            pendingVoiceStart = false
            val message = "Microphone permission denied, so voice is off. " +
                "Allow it in Settings → Apps → MuseME → Permissions " +
                "to use push-to-talk."
            VoiceExecutor.audit(this, "permission_denied", "", "RECORD_AUDIO denied")
            voiceStatusView.text = message
            toast(message)
        }
        refresh()
    }

    private fun runVoiceIntent(intent: VoiceIntent, transcript: String) {
        when (intent) {
            is VoiceIntent.TypeText -> {
                voiceStatusView.text =
                    "Typing into the focused field of the previous app…"
                VoiceExecutor.typeText(this, intent.text, transcript)
            }
            is VoiceIntent.ClipboardSet -> {
                val result = VoiceExecutor.copyToClipboard(
                    this, intent.text, transcript, intent.auditName,
                )
                voiceStatusView.text = result
                toast(result)
            }
            else -> {
                val result = VoiceExecutor.execute(this, intent, transcript) { msg ->
                    voiceStatusView.text = msg
                    toast(msg)
                    refresh()
                }
                voiceStatusView.text = result
                toast(result)
            }
        }
        refresh()
    }

    private fun toggleAgent() {
        if (AgentRuntime.running) {
            AgentService.stop(this)
            toast("Stopping agent…")
        } else {
            if (AgentService.detectTailnetIpv4(this) == null) {
                val message = "No Tailscale VPN address found. Start Tailscale first " +
                    "(VPN key icon in the status bar) — MuseME refuses " +
                    "to listen on carrier CGNAT, LAN or internet."
                AgentRuntime.lastError = message
                toast(message)
                refresh()
                return
            }
            AgentRuntime.lastError = null
            AgentService.start(this)
            toast("Starting agent…")
        }
        handler.postDelayed({ refresh() }, 600)
    }

    private fun openPairingWindow() {
        val address = AgentRuntime.boundAddress
        val fingerprint = AgentRuntime.fingerprint
        if (!AgentRuntime.running || address == null || fingerprint == null) {
            toast("Start the agent first, then pair.")
            return
        }
        val tokenBytes = ByteArray(16) // 128-bit token
        SecureRandom().nextBytes(tokenBytes)
        val token = Proto.hex(tokenBytes)
        val now = System.currentTimeMillis()
        val window = PairingWindow(token, now + PairingWindow.TTL_MS)
        synchronized(AgentRuntime.pairLock) {
            AgentRuntime.pairWindow?.close() // a new window replaces any previous one
            AgentRuntime.pairWindow = window
        }
        val expiresAt = Proto.rfc3339(window.expiresAtMs)
        val code = PairingCode.encode(address, fingerprint, token, expiresAt)
        lastPairCode = code
        pairCodeView.text = code
        pairCodeView.visibility = android.view.View.VISIBLE
        copyCodeButton.visibility = android.view.View.VISIBLE
        // Never audit the token or the code (it embeds the token).
        AuditLog.get(this).log("pair_window", "expires=$expiresAt", "opened from app")
        toast("Pairing code ready — valid 10 minutes, single use.")
    }

    private fun copyPairCode() {
        val code = lastPairCode ?: return
        val clipboard = getSystemService(ClipboardManager::class.java)
        clipboard?.setPrimaryClip(ClipData.newPlainText("MuseME pairing code", code))
        toast("Pairing code copied. Paste it to your Muse.")
    }

    private fun confirmRevoke() {
        if (!Prefs.isPaired(this)) {
            toast("No Muse is paired.")
            return
        }
        AlertDialog.Builder(this)
            .setTitle("Revoke paired Muse?")
            .setMessage(
                "The paired key stops working immediately. " +
                    "You can pair again with a fresh code.",
            )
            .setPositiveButton("Revoke") { _, _ ->
                val fp = Prefs.clientKeyFingerprint(this) ?: ""
                ControlManager.stop(this, "paired Muse revoked")
                ApprovalRuleStore.revokeAll(this)
                AgentRuntime.closePairWindow()
                Prefs.setClientPublicKey(this, null)
                AuditLog.get(this).log("pair_revoke", "key_fp=$fp", "revoked from app")
                toast("Paired Muse revoked.")
                refresh()
            }
            .setNegativeButton("Cancel", null)
            .show()
    }

    private fun pickFolder() {
        val intent = Intent(Intent.ACTION_OPEN_DOCUMENT_TREE).apply {
            addFlags(
                Intent.FLAG_GRANT_READ_URI_PERMISSION or
                    Intent.FLAG_GRANT_WRITE_URI_PERMISSION or
                    Intent.FLAG_GRANT_PERSISTABLE_URI_PERMISSION or
                    Intent.FLAG_GRANT_PREFIX_URI_PERMISSION,
            )
        }
        startActivityForResult(intent, REQUEST_TREE)
    }

    @Deprecated("Framework result API; no androidx ActivityResult in v0.1")
    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        super.onActivityResult(requestCode, resultCode, data)
        if (requestCode != REQUEST_TREE || resultCode != RESULT_OK) return
        val uri = data?.data ?: return
        try {
            contentResolver.takePersistableUriPermission(
                uri,
                Intent.FLAG_GRANT_READ_URI_PERMISSION or
                    Intent.FLAG_GRANT_WRITE_URI_PERMISSION,
            )
        } catch (e: SecurityException) {
            toast("Could not keep access to that folder: ${e.message}")
            return
        }
        val name = queryTreeName(uri)
        Prefs.setSafTree(this, uri.toString(), name)
        AuditLog.get(this).log("shared_folder", "name=${name ?: ""}", "chosen in app")
        toast("Shared folder set: ${name ?: uri}")
        refresh()
    }

    private fun queryTreeName(treeUri: Uri): String? {
        return try {
            val docUri = DocumentsContract.buildDocumentUriUsingTree(
                treeUri, DocumentsContract.getTreeDocumentId(treeUri),
            )
            contentResolver.query(
                docUri,
                arrayOf(DocumentsContract.Document.COLUMN_DISPLAY_NAME),
                null, null, null,
            )?.use { cursor ->
                if (cursor.moveToFirst()) cursor.getString(0) else null
            }
        } catch (e: Exception) {
            null
        }
    }

    private fun requestNotificationPermission() {
        if (Build.VERSION.SDK_INT >= 33 &&
            checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) !=
            PackageManager.PERMISSION_GRANTED
        ) {
            requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), 1)
        } else if (!ConsentManager.notificationsEnabled(this)) {
            try {
                startActivity(
                    Intent(Settings.ACTION_APP_NOTIFICATION_SETTINGS)
                        .putExtra(Settings.EXTRA_APP_PACKAGE, packageName),
                )
            } catch (e: Exception) {
                toast("Open Settings → Apps → MuseME → Notifications and allow them.")
            }
        } else {
            toast("Notifications are already allowed.")
        }
    }

    private fun openFullScreenIntentSettings() {
        if (ConsentManager.canUseFullScreenIntent(this)) {
            toast("Full-screen approvals are already allowed.")
            return
        }
        try {
            // Android 14+ per-app full-screen intent grant screen.
            startActivity(
                Intent(Settings.ACTION_MANAGE_APP_USE_FULL_SCREEN_INTENT)
                    .setData(Uri.parse("package:$packageName")),
            )
        } catch (e: Exception) {
            toast(
                "Open Settings → Apps → MuseME → Notifications → " +
                    "Full-screen notifications and allow it.",
            )
        }
    }

    private fun openOverlaySettings() {
        if (ConsentOverlay.canDraw(this)) {
            toast("Display over other apps is already allowed.")
            return
        }
        try {
            // Special app access grant screen for this package.
            startActivity(
                Intent(Settings.ACTION_MANAGE_OVERLAY_PERMISSION)
                    .setData(Uri.parse("package:$packageName")),
            )
        } catch (e: Exception) {
            toast(
                "Open Settings → Apps → MuseME → Display over other " +
                    "apps and allow it.",
            )
        }
    }

    private fun openAccessibilitySettings() {
        if (MuseAccessibilityService.isEnabled(this)) {
            toast("“MuseME screen control” accessibility is already enabled.")
        }
        try {
            startActivity(Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS))
            toast(
                "Find “MuseME screen control” (Installed apps) and " +
                    "turn it on. Greyed out? App info → ⋮ → “Allow " +
                    "restricted settings” first.",
            )
        } catch (e: Exception) {
            toast(
                "Open Settings → Accessibility → Installed apps → " +
                    "MuseME screen control and turn it on.",
            )
        }
    }

    private fun openAppInfo() {
        try {
            startActivity(
                Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS)
                    .setData(Uri.parse("package:$packageName")),
            )
            toast(
                "Tap ⋮ (top right) → “Allow restricted settings”, " +
                    "confirm with your screen lock, then enable the " +
                    "accessibility service.",
            )
        } catch (e: Exception) {
            toast("Open Settings → Apps → MuseME, then ⋮ → “Allow restricted settings”.")
        }
    }

    private fun openBatterySettings() {
        val power = getSystemService(PowerManager::class.java)
        if (power != null && power.isIgnoringBatteryOptimizations(packageName)) {
            toast("MuseME is already exempt from battery optimization.")
            return
        }
        try {
            startActivity(
                Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS)
                    .setData(Uri.parse("package:$packageName")),
            )
        } catch (e: Exception) {
            try {
                startActivity(Intent(Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS))
            } catch (ignored: Exception) {
                toast("Open Settings → Apps → MuseME → Battery and choose Unrestricted.")
            }
        }
    }

    private fun verifyAudit() {
        val (count, error) = AuditLog.get(this).verify()
        toast(
            if (error == null) {
                "Audit chain OK ($count entries)."
            } else {
                "Audit chain broken: $error"
            },
        )
    }

    private fun toast(message: String) {
        Toast.makeText(this, message, Toast.LENGTH_LONG).show()
    }

    companion object {
        private const val REQUEST_TREE = 42
        private const val REQUEST_MIC = 43

        /** Agent notification "Voice" action opens push-to-talk. */
        const val ACTION_VOICE = "com.medev.museme.action.VOICE"
    }
}
