package com.medev.museme

import android.app.Activity
import android.content.Intent
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.view.Gravity
import android.view.ViewGroup
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView

/**
 * Full-screen consent card. Approve stays disabled for 800 ms so a
 * reflexive tap cannot approve; the 120 s countdown reaching zero is
 * a denial (enforced by ConsentManager's timeout as well). Back
 * press denies. Rotation does not recreate the activity
 * (configChanges in the manifest), so the guard cannot be reset.
 */
class ConsentActivity : Activity() {

    private val handler = Handler(Looper.getMainLooper())
    private var pendingId: String? = null
    private var shownAtMs: Long = 0L
    private var autoApprove: Boolean = false
    private var autoChoice: ConsentChoice = ConsentChoice.APPROVE_ONCE
    private var autoSurface: String = RuleEngine.SURFACE_ACTIVITY
    private var ruleAuto: Boolean = false
    private lateinit var titleView: TextView
    private lateinit var detailView: TextView
    private lateinit var countdownView: TextView
    private lateinit var choicesHost: LinearLayout
    private var choicesView: ConsentChoicesView? = null

    private val tick = object : Runnable {
        override fun run() {
            val id = pendingId ?: return
            val pending = ConsentManager.get(id)
            if (pending == null || pending.decided) {
                finish()
                return
            }
            val now = System.currentTimeMillis()
            val remainingSec = ((pending.deadlineMs - now) / 1000).coerceAtLeast(0)
            countdownView.text = "Auto-deny in ${remainingSec / 60}:${(remainingSec % 60).toString().padStart(2, '0')}"
            val guardDone = ConsentGuard.approveAllowed(
                maxOf(shownAtMs, pending.createdMs), now,
            )
            choicesView?.setGuardDone(guardDone)
            if (ruleAuto) {
                // A remembered rule already approved this exact
                // thing; no card, no guard — just run the action
                // with a foreground window and finish.
                decideChoice(ConsentChoice.APPROVE_ONCE)
                return
            }
            if (autoApprove && guardDone) {
                // User already tapped an approve choice on the
                // overlay card or in the notification shade; this
                // activity exists so the approved action
                // (launch/clipboard) runs with a foreground window.
                // Shade auto-approve is always once-only.
                decideChoice(autoChoice)
                return
            }
            if (remainingSec <= 0) {
                decideChoice(ConsentChoice.DENY_ONCE)
                return
            }
            handler.postDelayed(this, 200)
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        setShowWhenLocked(true)
        setTurnScreenOn(true)
        buildUi()
        load(intent)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        load(intent)
    }

    override fun onDestroy() {
        handler.removeCallbacks(tick)
        super.onDestroy()
    }

    @Deprecated("Framework back handling; deny is the safe default")
    override fun onBackPressed() {
        // Back / Esc equivalent: always deny once, never approve,
        // never create a rule.
        decideChoice(ConsentChoice.DENY_ONCE)
    }

    private fun load(intent: Intent?) {
        val id = intent?.getStringExtra(EXTRA_ID)
        val pending = id?.let { ConsentManager.get(it) }
        if (id == null || pending == null) {
            finish()
            return
        }
        pendingId = id
        autoApprove = intent?.getBooleanExtra(EXTRA_AUTO_APPROVE, false) == true
        ruleAuto = intent?.getBooleanExtra(EXTRA_RULE_AUTO, false) == true
        autoChoice = ConsentChoice.fromWire(
            intent?.getStringExtra(EXTRA_CHOICE),
        )?.takeIf { it.approved } ?: ConsentChoice.APPROVE_ONCE
        autoSurface = intent?.getStringExtra(EXTRA_SURFACE)
            ?: RuleEngine.SURFACE_ACTIVITY
        shownAtMs = System.currentTimeMillis()
        titleView.text = pending.title
        detailView.text = pending.detail
        choicesHost.removeAllViews()
        val choices = ConsentChoicesView(this, pending.rememberable) { choice ->
            if (choice.approved && !ConsentGuard.approveAllowed(
                    maxOf(shownAtMs, pending.createdMs),
                    System.currentTimeMillis(),
                )
            ) {
                return@ConsentChoicesView
            }
            decideChoice(choice)
        }
        choicesView = choices
        choicesHost.addView(choices.root)
        handler.removeCallbacks(tick)
        handler.post(tick)
    }

    private fun decideChoice(choice: ConsentChoice) {
        val id = pendingId ?: run {
            finish()
            return
        }
        val pending = ConsentManager.get(id)
        if (choice.approved && pending != null) {
            // Run while this activity is still the foreground window
            // (background-activity-launch exemption for app launch),
            // exactly once even if surfaces race.
            pending.runApprovedActionOnce()
        }
        // Auto-approve carries the surface the user actually tapped
        // (overlay choice creates its rule as overlay; shade is
        // once-only). A direct tap here is the activity surface.
        val surface = if (autoApprove || ruleAuto) {
            autoSurface
        } else {
            RuleEngine.SURFACE_ACTIVITY
        }
        ConsentManager.decideChoice(this, id, choice, surface)
        finish()
    }

    private fun buildUi() {
        val root = LinearLayout(this)
        root.orientation = LinearLayout.VERTICAL
        root.gravity = Gravity.CENTER
        root.setBackgroundColor(Ui.BG)
        root.fitsSystemWindows = true // targetSdk 35 edge-to-edge insets
        val pad = Ui.dp(this, 20)
        root.setPadding(pad, pad, pad, pad)

        val card = Ui.card(this)
        card.addView(Ui.body(this, "MUSEME  ·  CONSENT REQUIRED", muted = true))
        card.addView(Ui.spacer(this, 8))
        titleView = Ui.title(this, "", 21f)
        card.addView(titleView)
        card.addView(Ui.spacer(this, 12))

        detailView = Ui.body(this)
        detailView.setTextIsSelectable(true)
        val detailScroll = ScrollView(this)
        detailScroll.layoutParams = LinearLayout.LayoutParams(
            ViewGroup.LayoutParams.MATCH_PARENT,
            Ui.dp(this, 180),
        )
        detailScroll.setPadding(Ui.dp(this, 14), Ui.dp(this, 12), Ui.dp(this, 14), Ui.dp(this, 12))
        detailScroll.background = android.graphics.drawable.GradientDrawable().apply {
            cornerRadius = Ui.dp(applicationContext, 14).toFloat()
            setColor(Ui.CODE_BG)
            setStroke(Ui.dp(applicationContext, 1), Ui.CARD_BORDER)
        }
        detailScroll.addView(detailView)
        card.addView(detailScroll)
        card.addView(Ui.spacer(this, 12))

        countdownView = Ui.body(this, "", muted = true)
        card.addView(countdownView)

        choicesHost = LinearLayout(this)
        choicesHost.orientation = LinearLayout.VERTICAL
        card.addView(choicesHost)

        val scroll = ScrollView(this)
        scroll.layoutParams = LinearLayout.LayoutParams(
            ViewGroup.LayoutParams.MATCH_PARENT,
            ViewGroup.LayoutParams.WRAP_CONTENT,
        )
        scroll.addView(card)
        root.addView(scroll)
        setContentView(root)
    }

    companion object {
        const val EXTRA_ID = "consent_id"
        const val EXTRA_AUTO_APPROVE = "consent_auto_approve"
        const val EXTRA_CHOICE = "consent_choice"
        const val EXTRA_SURFACE = "consent_surface"
        const val EXTRA_RULE_AUTO = "consent_rule_auto"
    }
}
