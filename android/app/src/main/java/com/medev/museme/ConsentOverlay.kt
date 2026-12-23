package com.medev.museme

import android.content.Context
import android.content.Intent
import android.graphics.PixelFormat
import android.os.Handler
import android.os.Looper
import android.provider.Settings
import android.view.Gravity
import android.view.KeyEvent
import android.view.ViewGroup
import android.view.WindowManager
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.TextView
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

/**
 * Overlay consent card (v0.1.3): a TYPE_APPLICATION_OVERLAY window
 * shown over other apps when MuseME is backgrounded.
 *
 * Why: on the K13 (ColorOS, Android 16) with notifications AND
 * full-screen intent both allowed, an unlocked background consent
 * request still only landed silently in the shade — no heads-up,
 * no full-screen card (FSI only truly takes over on lock screen /
 * screen off; unlocked it should become heads-up, ColorOS demotes
 * it). Shade Approve worked, but the user had to notice the icon.
 * An overlay card is the reliable unlocked-background surface.
 *
 * Coordination: ConsentManager serializes requests FIFO, so at most
 * one overlay exists. The notification is still posted as shade /
 * lock-screen (FSI) fallback; whichever surface the user decides
 * on, ConsentManager.decide() cancels the notification and removes
 * this overlay, so there is exactly one decision. Overlay windows
 * sit below the keyguard, so on lock screen the FSI activity is
 * the surface and this card waits behind it.
 *
 * Approve execution: pairing (no approvedAction) decides directly.
 * Launch/clipboard must run with a foreground window (clipboard:
 * Android 10+ focused-app rule, silently ignored otherwise, so it
 * cannot be detected/retried; launch: background-launch rules).
 * Holding SYSTEM_ALERT_WINDOW is a background-activity-launch
 * exemption, so overlay Approve starts ConsentActivity with
 * EXTRA_AUTO_APPROVE (same proven path as shade Approve) and the
 * action runs there. If that start throws, the action is run
 * directly as a best effort before deciding.
 */
object ConsentOverlay {

    private val mainHandler = Handler(Looper.getMainLooper())

    // Main-thread only state.
    private var windowManager: WindowManager? = null
    private var rootView: LinearLayout? = null
    private var shownId: String? = null
    private var tick: Runnable? = null

    fun canDraw(ctx: Context): Boolean = Settings.canDrawOverlays(ctx)

    /**
     * Show the card for [p]. Blocks the calling (server) thread
     * briefly until the main thread reports success/failure.
     * Returns false on any failure — caller falls back to the
     * notification / direct-activity surfaces.
     */
    fun show(ctx: Context, p: ConsentManager.Pending): Boolean {
        if (!canDraw(ctx)) return false
        val appCtx = ctx.applicationContext
        val latch = CountDownLatch(1)
        var result = false
        mainHandler.post {
            result = try {
                showOnMain(appCtx, p)
            } catch (e: Exception) {
                false
            } finally {
                latch.countDown()
            }
        }
        return try {
            latch.await(3, TimeUnit.SECONDS) && result
        } catch (e: InterruptedException) {
            false
        }
    }

    /** Remove the card if it is showing for [id] (or any, if null). */
    fun dismiss(id: String? = null) {
        mainHandler.post { dismissOnMain(id) }
    }

    private fun showOnMain(ctx: Context, p: ConsentManager.Pending): Boolean {
        dismissOnMain(null) // FIFO serialization: never stack cards
        val wm = ctx.getSystemService(WindowManager::class.java) ?: return false

        val card = Ui.card(ctx)
        card.addView(Ui.body(ctx, "MUSEME  ·  CONSENT REQUIRED", muted = true))
        card.addView(Ui.spacer(ctx, 8))
        card.addView(Ui.title(ctx, p.title, 21f))
        card.addView(Ui.spacer(ctx, 12))

        val detailView = Ui.body(ctx, p.detail)
        val detailScroll = ScrollView(ctx)
        detailScroll.layoutParams = LinearLayout.LayoutParams(
            ViewGroup.LayoutParams.MATCH_PARENT,
            Ui.dp(ctx, 180),
        )
        detailScroll.setPadding(Ui.dp(ctx, 14), Ui.dp(ctx, 12), Ui.dp(ctx, 14), Ui.dp(ctx, 12))
        detailScroll.background = android.graphics.drawable.GradientDrawable().apply {
            cornerRadius = Ui.dp(ctx.applicationContext, 14).toFloat()
            setColor(Ui.CODE_BG)
            setStroke(Ui.dp(ctx.applicationContext, 1), Ui.CARD_BORDER)
        }
        detailScroll.addView(detailView)
        card.addView(detailScroll)
        card.addView(Ui.spacer(ctx, 12))

        val countdownView = Ui.body(ctx, "", muted = true)
        card.addView(countdownView)

        val shownAtMs = System.currentTimeMillis()
        val choices = ConsentChoicesView(ctx, p.rememberable) { choice ->
            if (choice.approved) {
                if (!ConsentGuard.approveAllowed(
                        maxOf(shownAtMs, p.createdMs),
                        System.currentTimeMillis(),
                    )
                ) {
                    return@ConsentChoicesView
                }
                onApprove(ctx, p, choice)
            } else {
                dismissOnMain(p.id)
                ConsentManager.decideChoice(
                    ctx, p.id, choice, RuleEngine.SURFACE_OVERLAY,
                )
            }
        }
        // v0.4.1: exactly two buttons (Approve/Deny dropdowns),
        // so the card stays short; the cap is just a backstop.
        val choicesScroll = MaxHeightScrollView(ctx, Ui.dp(ctx, 420))
        choicesScroll.layoutParams = LinearLayout.LayoutParams(
            ViewGroup.LayoutParams.MATCH_PARENT,
            ViewGroup.LayoutParams.WRAP_CONTENT,
        )
        choicesScroll.addView(choices.root)
        card.addView(choicesScroll)

        // Back = deny once (v0.4.1), same as the activity. The
        // overlay window is focusable (below) so it receives the
        // key; the listener sits on the card, the choices root
        // and both buttons because key events land on whichever
        // view holds focus. An open dropdown menu consumes the
        // first Back to dismiss itself; the next Back denies.
        val backDeny = android.view.View.OnKeyListener { _, keyCode, event ->
            if (keyCode == KeyEvent.KEYCODE_BACK &&
                event.action == KeyEvent.ACTION_UP
            ) {
                dismissOnMain(p.id)
                ConsentManager.decideChoice(
                    ctx, p.id, ConsentMenuLogic.backChoice,
                    RuleEngine.SURFACE_OVERLAY,
                )
                true
            } else {
                false
            }
        }
        card.isFocusable = true
        card.isFocusableInTouchMode = true
        card.setOnKeyListener(backDeny)
        choices.root.setOnKeyListener(backDeny)
        for (button in choices.buttons) button.setOnKeyListener(backDeny)

        val displayWidth = wm.currentWindowMetrics.bounds.width()
        val width = minOf((displayWidth * 0.92).toInt(), Ui.dp(ctx, 480))
        val params = WindowManager.LayoutParams(
            width,
            WindowManager.LayoutParams.WRAP_CONTENT,
            WindowManager.LayoutParams.TYPE_APPLICATION_OVERLAY,
            // Not touch-modal: touches outside the card pass through
            // to the app behind, so an ignored request never holds
            // the phone hostage. Focusable since v0.4.1 so Back
            // reaches the card (deny once) and the Approve/Deny
            // dropdown menus can take focus; the app behind loses
            // key focus only while the card is up (bounded by the
            // consent countdown).
            WindowManager.LayoutParams.FLAG_NOT_TOUCH_MODAL or
                WindowManager.LayoutParams.FLAG_LAYOUT_IN_SCREEN,
            PixelFormat.TRANSLUCENT,
        ).apply {
            gravity = Gravity.CENTER
        }

        // Ui.card() sets MATCH_PARENT + bottom margin for in-activity
        // use; the window itself sizes the card here.
        card.layoutParams = LinearLayout.LayoutParams(
            ViewGroup.LayoutParams.MATCH_PARENT,
            ViewGroup.LayoutParams.WRAP_CONTENT,
        )
        try {
            wm.addView(card, params)
        } catch (e: Exception) {
            // Permission revoked between check and add, bad token,
            // OEM refusal: fall back to notification surfaces.
            return false
        }
        windowManager = wm
        rootView = card
        shownId = p.id
        card.requestFocus()

        val ticker = object : Runnable {
            override fun run() {
                if (shownId != p.id) return
                val pending = ConsentManager.get(p.id)
                if (pending == null || pending.decided) {
                    dismissOnMain(p.id)
                    return
                }
                val now = System.currentTimeMillis()
                val remainingSec = ((p.deadlineMs - now) / 1000).coerceAtLeast(0)
                countdownView.text = "Auto-deny in ${remainingSec / 60}:${(remainingSec % 60).toString().padStart(2, '0')}"
                val guardDone = ConsentGuard.approveAllowed(
                    maxOf(shownAtMs, p.createdMs), now,
                )
                choices.setGuardDone(guardDone)
                if (remainingSec <= 0) {
                    // ConsentManager's timeout also denies; deciding
                    // here just removes the card promptly.
                    dismissOnMain(p.id)
                    ConsentManager.decideChoice(
                        ctx, p.id, ConsentChoice.DENY_ONCE,
                        RuleEngine.SURFACE_OVERLAY,
                    )
                    return
                }
                mainHandler.postDelayed(this, 200)
            }
        }
        tick = ticker
        mainHandler.post(ticker)
        return true
    }

    private fun onApprove(
        ctx: Context,
        p: ConsentManager.Pending,
        choice: ConsentChoice,
    ) {
        if (p.approvedAction == null) {
            dismissOnMain(p.id)
            ConsentManager.decideChoice(
                ctx, p.id, choice, RuleEngine.SURFACE_OVERLAY,
            )
            return
        }
        // Launch/clipboard: hand off to ConsentActivity (foreground
        // window) with auto-approve, exactly like shade Approve.
        // SYSTEM_ALERT_WINDOW exempts this start from background-
        // activity-launch rules. Remove the card first so it does
        // not cover the activity; the activity's decide() cancels
        // the notification.
        dismissOnMain(p.id)
        try {
            ctx.startActivity(
                Intent(ctx, ConsentActivity::class.java)
                    .putExtra(ConsentActivity.EXTRA_ID, p.id)
                    .putExtra(ConsentActivity.EXTRA_AUTO_APPROVE, true)
                    .putExtra(ConsentActivity.EXTRA_CHOICE, choice.wire)
                    .putExtra(
                        ConsentActivity.EXTRA_SURFACE,
                        RuleEngine.SURFACE_OVERLAY,
                    )
                    .addFlags(
                        Intent.FLAG_ACTIVITY_NEW_TASK or
                            Intent.FLAG_ACTIVITY_CLEAR_TOP,
                    ),
            )
        } catch (e: Exception) {
            // Activity start refused despite the exemption: run the
            // action directly as a best effort, then decide.
            p.runApprovedActionOnce()
            ConsentManager.decideChoice(
                ctx, p.id, choice, RuleEngine.SURFACE_OVERLAY,
            )
        }
    }

    private fun dismissOnMain(id: String?) {
        if (id != null && shownId != id) return
        tick?.let { mainHandler.removeCallbacks(it) }
        tick = null
        val view = rootView
        if (view != null) {
            try {
                windowManager?.removeView(view)
            } catch (e: Exception) {
                // Already removed by the system (e.g. permission
                // revoked mid-request): nothing to clean up.
            }
        }
        rootView = null
        shownId = null
        windowManager = null
    }
}

/**
 * Pure surface-selection policy, unit-tested. The notification is
 * always posted (shade Approve/Deny + lock-screen FSI fallback);
 * this decides the primary card surface.
 */
object ConsentSurfacePolicy {
    enum class Primary { ACTIVITY, OVERLAY, NOTIFICATION_ONLY }

    fun primary(overlayGranted: Boolean, uiForeground: Boolean): Primary = when {
        // Our own UI is foreground: the activity card is reliable
        // and an overlay over our own app would be redundant.
        uiForeground -> Primary.ACTIVITY
        overlayGranted -> Primary.OVERLAY
        else -> Primary.NOTIFICATION_ONLY
    }
}


/** ScrollView that wraps content up to a maximum height. */
class MaxHeightScrollView(
    ctx: Context,
    private val maxHeightPx: Int,
) : ScrollView(ctx) {
    override fun onMeasure(widthMeasureSpec: Int, heightMeasureSpec: Int) {
        val capped = MeasureSpec.makeMeasureSpec(
            maxHeightPx, MeasureSpec.AT_MOST,
        )
        super.onMeasure(widthMeasureSpec, capped)
    }
}
