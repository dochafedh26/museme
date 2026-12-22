package com.medev.museme

import android.content.Context
import android.view.ViewGroup
import android.widget.Button
import android.widget.LinearLayout
import android.widget.PopupMenu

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
        ).apply { leftMargin = Ui.dp(ctx, 8) }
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
        row.addView(approveButton)
        row.addView(denyButton)
        root.addView(row)
        root.addView(Ui.spacer(ctx, 4))
        root.addView(
            Ui.body(
                ctx,
                if (rememberable) {
                    "Tap Approve or Deny and pick how long it " +
                        "applies. Remembered choices match this " +
                        "exact thing only (no wildcards), stay on " +
                        "this phone, and can be revoked any time " +
                        "in Approval rules. \"Always\" expires " +
                        "after 30 days; 1-hour / next-5 choices " +
                        "are session-only."
                } else {
                    "Tap Approve or Deny and pick. This kind of " +
                        "request is never remembered — it asks " +
                        "for a fresh tap every time."
                },
                muted = true,
            ),
        )
        setGuardDone(false)
    }

    private fun showMenu(
        ctx: Context,
        anchor: Button,
        choices: List<ConsentChoice>,
    ) {
        val menu = PopupMenu(ctx, anchor)
        for ((index, choice) in choices.withIndex()) {
            menu.menu.add(0, index, index, ConsentMenuLogic.label(choice))
        }
        menu.setOnMenuItemClickListener { item ->
            choices.getOrNull(item.itemId)?.let(onChoice)
            true
        }
        menu.show()
    }

    /** 800 ms anti-reflex guard: Approve (and its menu) stays
     *  disabled until the guard passes; Deny is always live. */
    fun setGuardDone(done: Boolean) {
        approveButton.isEnabled = done
        approveButton.alpha = if (done) 1f else 0.45f
    }
}
