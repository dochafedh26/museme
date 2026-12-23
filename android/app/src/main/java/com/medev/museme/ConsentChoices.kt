package com.medev.museme

import android.content.Context
import android.graphics.Color
import android.graphics.drawable.GradientDrawable
import android.graphics.drawable.StateListDrawable
import android.util.TypedValue
import android.view.Gravity
import android.view.ViewGroup
import android.widget.Button
import android.widget.LinearLayout
import android.widget.PopupWindow
import android.widget.TextView

/**
 * Pure menu model for the consent card (v0.4.1), unit-tested.
 *
 * The card has EXACTLY two buttons — Approve and Deny — and each
 * opens a dropdown menu; there are no other choice buttons:
 *
 *   Approve ▾                Deny ▾
 *     Approve once             Deny once
 *     Approve for this session Deny always this exact thing
 *     Always allow this exact… Deny + pause Muse
 *     Approve for 1 hour       Ask me later
 *     Approve next 5 times
 *
 * Remembered choices appear only for rememberable exact targets;
 * never-remember requests (pairing, screen-control start, …)
 * offer approve-once only and deny without "always". Every
 * approve variant honours the 800 ms anti-reflex guard (the
 * Approve button itself stays disabled during the guard, so its
 * menu cannot even open); deny variants are immediate (denying
 * is the safe direction). Back always means deny once.
 * Notification-shade actions never use this UI: once-only.
 */
object ConsentMenuLogic {
    const val APPROVE_BUTTON_LABEL = "Approve ▾"
    const val DENY_BUTTON_LABEL = "Deny ▾"

    /** The two — and only two — buttons on the card, in order. */
    val BUTTON_LABELS: List<String> =
        listOf(APPROVE_BUTTON_LABEL, DENY_BUTTON_LABEL)

    fun approveChoices(rememberable: Boolean): List<ConsentChoice> =
        if (rememberable) {
            listOf(
                ConsentChoice.APPROVE_ONCE,
                ConsentChoice.APPROVE_SESSION,
                ConsentChoice.APPROVE_ALWAYS,
                ConsentChoice.APPROVE_1H,
                ConsentChoice.APPROVE_NEXT5,
            )
        } else {
            listOf(ConsentChoice.APPROVE_ONCE)
        }

    fun denyChoices(rememberable: Boolean): List<ConsentChoice> =
        if (rememberable) {
            listOf(
                ConsentChoice.DENY_ONCE,
                ConsentChoice.DENY_ALWAYS,
                ConsentChoice.DENY_PAUSE,
                ConsentChoice.SNOOZE,
            )
        } else {
            listOf(
                ConsentChoice.DENY_ONCE,
                ConsentChoice.DENY_PAUSE,
                ConsentChoice.SNOOZE,
            )
        }

    fun label(choice: ConsentChoice): String = when (choice) {
        ConsentChoice.APPROVE_ONCE -> "Approve once"
        ConsentChoice.APPROVE_SESSION -> "Approve for this session"
        ConsentChoice.APPROVE_ALWAYS -> "Always allow this exact thing"
        ConsentChoice.APPROVE_1H -> "Approve for 1 hour"
        ConsentChoice.APPROVE_NEXT5 -> "Approve next 5 times"
        // Legacy combined limit; not offered in the v0.4.1 menu.
        ConsentChoice.APPROVE_LIMITED ->
            "Approve with limits (1 hour, max 5 uses)"
        ConsentChoice.DENY_ONCE -> "Deny once"
        ConsentChoice.DENY_ALWAYS -> "Deny always this exact thing"
        ConsentChoice.DENY_PAUSE -> "Deny + pause Muse"
        ConsentChoice.SNOOZE -> "Ask me later"
    }

    /** Back / Esc on either consent surface: deny once, never a
     *  remembered choice, never an approval. */
    val backChoice: ConsentChoice = ConsentChoice.DENY_ONCE
}

/**
 * Two-button consent choices, shared by the overlay card and the
 * full-screen activity so both surfaces offer exactly the same
 * decisions. [root] contains the Approve/Deny button row plus a
 * muted explanation line — no other buttons.
 */
class ConsentChoicesView(
    ctx: Context,
    rememberable: Boolean,
    private val onChoice: (ConsentChoice) -> Unit,
) {
    val root: LinearLayout = LinearLayout(ctx).apply {
        orientation = LinearLayout.VERTICAL
    }

    /** Exactly two buttons: [approveButton], [denyButton]. */
    val approveButton: Button =
        Ui.primaryButton(ctx, ConsentMenuLogic.APPROVE_BUTTON_LABEL)
    val denyButton: Button =
        Ui.secondaryButton(ctx, ConsentMenuLogic.DENY_BUTTON_LABEL)

    val buttons: List<Button> get() = listOf(approveButton, denyButton)

    init {
        val row = LinearLayout(ctx).apply {
            orientation = LinearLayout.HORIZONTAL
        }
        approveButton.layoutParams = LinearLayout.LayoutParams(
            0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f,
        )
        denyButton.layoutParams = LinearLayout.LayoutParams(
            0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f,
        ).apply { rightMargin = Ui.dp(ctx, 12) }
        approveButton.contentDescription =
            "Approve — opens a menu: once, this session, always, " +
                "1 hour, or next 5 times"
        denyButton.contentDescription =
            "Deny — opens a menu: once, always, pause Muse, or later"
        approveButton.setOnClickListener {
            showMenu(ctx, approveButton, ConsentMenuLogic.approveChoices(rememberable))
        }
        denyButton.setOnClickListener {
            showMenu(ctx, denyButton, ConsentMenuLogic.denyChoices(rememberable))
        }
        row.addView(denyButton)
        row.addView(approveButton)
        root.addView(row)
        root.addView(Ui.spacer(ctx, 4))
        root.addView(
            Ui.body(
                ctx,
                if (rememberable) {
                    "Remembered choices match this exact thing " +
                        "only and can be revoked in Approval rules."
                } else {
                    "Never remembered — asks every time."
                },
                muted = true,
            ),
        )
        setGuardDone(false)
    }

    /**
     * Theme A dropdown (navy/cyan, rounded) — NOT the stock white
     * PopupMenu, which clashed with the card. Mirrors the Windows
     * consent dropdown: panel #0D2742, item #102A44, pressed
     * #0B2138, off-white text, overlays upward from the button.
     */
    private fun showMenu(
        ctx: Context,
        anchor: Button,
        choices: List<ConsentChoice>,
    ) {
        val panel = LinearLayout(ctx).apply {
            orientation = LinearLayout.VERTICAL
            background = GradientDrawable().apply {
                shape = GradientDrawable.RECTANGLE
                cornerRadius = Ui.dp(ctx, 14).toFloat()
                setColor(Color.parseColor("#0D2742"))
                setStroke(Ui.dp(ctx, 1), Ui.CARD_BORDER)
            }
            val pad = Ui.dp(ctx, 6)
            setPadding(pad, pad, pad, pad)
        }
        val popup = PopupWindow(
            panel,
            maxOf(anchor.width, Ui.dp(ctx, 288)),
            ViewGroup.LayoutParams.WRAP_CONTENT,
            true,
        ).apply {
            elevation = Ui.dp(ctx, 12).toFloat()
            isOutsideTouchable = true
            setBackgroundDrawable(
                GradientDrawable().apply {
                    setColor(Color.TRANSPARENT)
                },
            )
        }
        for (choice in choices) {
            val item = TextView(ctx).apply {
                text = ConsentMenuLogic.label(choice)
                setTextColor(Ui.TEXT)
                setTextSize(TypedValue.COMPLEX_UNIT_SP, 15f)
                gravity = Gravity.CENTER_VERTICAL
                minHeight = Ui.dp(ctx, 48)
                setPadding(Ui.dp(ctx, 14), 0, Ui.dp(ctx, 14), 0)
                isClickable = true
                isFocusable = true
                background = StateListDrawable().apply {
                    fun itemShape(color: Int) = GradientDrawable().apply {
                        shape = GradientDrawable.RECTANGLE
                        cornerRadius = Ui.dp(ctx, 10).toFloat()
                        setColor(color)
                    }
                    addState(
                        intArrayOf(android.R.attr.state_pressed),
                        itemShape(Color.parseColor("#173A5C")),
                    )
                    addState(intArrayOf(), itemShape(Color.parseColor("#102A44")))
                }
                setOnClickListener {
                    popup.dismiss()
                    onChoice(choice)
                }
            }
            panel.addView(
                item,
                LinearLayout.LayoutParams(
                    ViewGroup.LayoutParams.MATCH_PARENT,
                    ViewGroup.LayoutParams.WRAP_CONTENT,
                ).apply { bottomMargin = Ui.dp(ctx, 2) },
            )
        }
        // Overlay upward like Windows; clamp so it stays on screen.
        panel.measure(
            android.view.View.MeasureSpec.makeMeasureSpec(
                popup.width, android.view.View.MeasureSpec.EXACTLY,
            ),
            android.view.View.MeasureSpec.makeMeasureSpec(
                0, android.view.View.MeasureSpec.UNSPECIFIED,
            ),
        )
        val loc = IntArray(2)
        anchor.getLocationOnScreen(loc)
        val xOff = if (anchor === approveButton) {
            anchor.width - popup.width
        } else {
            0
        }
        val up = panel.measuredHeight + Ui.dp(ctx, 8)
        if (loc[1] - up >= 0) {
            popup.showAsDropDown(anchor, xOff, -anchor.height - up)
        } else {
            popup.showAsDropDown(anchor, xOff, Ui.dp(ctx, 8))
        }
    }

    /** 800 ms anti-reflex guard: Approve (and its menu) stays
     *  disabled until the guard passes; Deny is always live. */
    fun setGuardDone(done: Boolean) {
        approveButton.isEnabled = done
        approveButton.alpha = if (done) 1f else 0.45f
    }
}
