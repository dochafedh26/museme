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
        // v0.5.0 migration: delete the legacy voice model/settings
        // (app-private only; pairing, roots and rules untouched).
        Prefs.removeLegacyVoiceData(this)
        buildUi()
        if (Build.VERSION.SDK_INT >= 33 &&
            checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) !=
            PackageManager.PERMISSION_GRANTED
        ) {
            requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), 1)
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
                    "remembered. Notification actions can never " +
                    "create or use a rule to skip consent.",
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
    }
}
