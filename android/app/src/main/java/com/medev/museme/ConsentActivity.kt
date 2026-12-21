package com.medev.museme

import android.app.Activity
import android.content.Intent
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.view.Gravity
import android.view.ViewGroup
import android.widget.Button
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
    private lateinit var titleView: TextView
    private lateinit var detailView: TextView
    private lateinit var countdownView: TextView
    private lateinit var approveButton: Button
    private lateinit var denyButton: Button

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
            countdownView.text = "Auto-deny in ${remainingSec}s"
            val guardDone = ConsentGuard.approveAllowed(
                maxOf(shownAtMs, pending.createdMs), now,
            )
            approveButton.isEnabled = guardDone
            approveButton.alpha = if (guardDone) 1f else 0.45f
            if (autoApprove && guardDone) {
                // User already tapped Approve in the notification
                // shade; this activity exists so the approved action
                // (launch/clipboard) runs with a foreground window.
                decide(true)
                return
            }
            if (remainingSec <= 0) {
                decide(false)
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
        decide(false)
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
        shownAtMs = System.currentTimeMillis()
        titleView.text = pending.title
        detailView.text = pending.detail
        approveButton.isEnabled = false
        approveButton.alpha = 0.45f
        handler.removeCallbacks(tick)
        handler.post(tick)
    }

    private fun decide(approved: Boolean) {
        val id = pendingId ?: run {
            finish()
            return
        }
        val pending = ConsentManager.get(id)
        val action = pending?.approvedAction
        if (approved && pending != null && action != null) {
            // Run while this activity is still the foreground window
            // (background-activity-launch exemption for app launch).
            try {
                action()
            } catch (e: Exception) {
                pending.actionError = e.message ?: e.javaClass.simpleName
            }
        }
        ConsentManager.decide(this, id, approved)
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
        card.addView(Ui.body(this, "MuseME — consent required", muted = true))
        card.addView(Ui.spacer(this, 8))
        titleView = Ui.title(this, "", 24f)
        card.addView(titleView)
        card.addView(Ui.spacer(this, 12))

        detailView = Ui.body(this)
        detailView.setTextIsSelectable(true)
        val detailScroll = ScrollView(this)
        detailScroll.layoutParams = LinearLayout.LayoutParams(
            ViewGroup.LayoutParams.MATCH_PARENT,
            Ui.dp(this, 320),
        )
        detailScroll.addView(detailView)
        card.addView(detailScroll)
        card.addView(Ui.spacer(this, 12))

        countdownView = Ui.body(this, "", muted = true)
        card.addView(countdownView)

        approveButton = Ui.primaryButton(this, "Approve")
        approveButton.setOnClickListener { decide(true) }
        card.addView(approveButton)

        denyButton = Ui.secondaryButton(this, "Deny")
        denyButton.setOnClickListener { decide(false) }
        card.addView(denyButton)

        root.addView(card)
        setContentView(root)
    }

    companion object {
        const val EXTRA_ID = "consent_id"
        const val EXTRA_AUTO_APPROVE = "consent_auto_approve"
    }
}
