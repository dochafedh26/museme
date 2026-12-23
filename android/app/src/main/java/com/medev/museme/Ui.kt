package com.medev.museme

import android.content.Context
import android.graphics.Color
import android.graphics.Typeface
import android.graphics.drawable.GradientDrawable
import android.graphics.drawable.StateListDrawable
import android.util.TypedValue
import android.view.Gravity
import android.view.View
import android.view.ViewGroup
import android.widget.Button
import android.widget.LinearLayout
import android.widget.TextView

/** Shared programmatic warm-neutral dark UI (no Compose, no
 *  layouts): cream text on warm charcoal, sand primary, red
 *  reserved for danger semantics — same design language as the
 *  Windows consent card. */
object Ui {
    val BG: Int = Color.parseColor("#1A1714")
    val CARD: Int = Color.parseColor("#26221D")
    val CARD_BORDER: Int = Color.parseColor("#453C32")
    val TEXT: Int = Color.parseColor("#F4EDE3")
    val MUTED: Int = Color.parseColor("#C4B5A1")
    val ACCENT: Int = Color.parseColor("#E5484D") // danger only
    val PRIMARY: Int = Color.parseColor("#EDE3D3")
    val ON_PRIMARY: Int = Color.parseColor("#26221D")
    val CODE_BG: Int = Color.parseColor("#1E1A16")
    val GREEN: Int = Color.parseColor("#8FB573")
    val AMBER: Int = Color.parseColor("#E0A458")

    fun dp(ctx: Context, value: Int): Int = TypedValue.applyDimension(
        TypedValue.COMPLEX_UNIT_DIP, value.toFloat(), ctx.resources.displayMetrics,
    ).toInt()

    fun card(ctx: Context): LinearLayout {
        val layout = LinearLayout(ctx)
        layout.orientation = LinearLayout.VERTICAL
        val bg = GradientDrawable()
        bg.shape = GradientDrawable.RECTANGLE
        bg.cornerRadius = dp(ctx, 24).toFloat()
        bg.setColor(CARD)
        bg.setStroke(dp(ctx, 1), CARD_BORDER)
        layout.background = bg
        val pad = dp(ctx, 24)
        layout.setPadding(pad, pad, pad, pad)
        val params = LinearLayout.LayoutParams(
            ViewGroup.LayoutParams.MATCH_PARENT,
            ViewGroup.LayoutParams.WRAP_CONTENT,
        )
        params.bottomMargin = dp(ctx, 12)
        layout.layoutParams = params
        return layout
    }

    fun title(ctx: Context, text: String, sizeSp: Float = 22f): TextView {
        val view = TextView(ctx)
        view.text = text
        view.setTextColor(TEXT)
        view.setTextSize(TypedValue.COMPLEX_UNIT_SP, sizeSp)
        view.typeface = Typeface.create(Typeface.DEFAULT, Typeface.BOLD)
        return view
    }

    fun body(ctx: Context, text: String = "", muted: Boolean = false): TextView {
        val view = TextView(ctx)
        view.text = text
        view.setTextColor(if (muted) MUTED else TEXT)
        view.setTextSize(TypedValue.COMPLEX_UNIT_SP, 14f)
        view.setLineSpacing(0f, 1.25f)
        return view
    }

    fun mono(ctx: Context, text: String = ""): TextView {
        val view = body(ctx, text)
        view.typeface = Typeface.MONOSPACE
        view.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12f)
        view.setTextIsSelectable(true)
        return view
    }

    fun spacer(ctx: Context, heightDp: Int): View {
        val view = View(ctx)
        view.layoutParams = LinearLayout.LayoutParams(
            ViewGroup.LayoutParams.MATCH_PARENT, dp(ctx, heightDp),
        )
        return view
    }

    private fun buttonBackground(ctx: Context, fill: Int, stroke: Int?): StateListDrawable {
        fun shape(color: Int): GradientDrawable {
            val drawable = GradientDrawable()
            drawable.shape = GradientDrawable.RECTANGLE
            drawable.cornerRadius = dp(ctx, 12).toFloat()
            drawable.setColor(color)
            if (stroke != null) drawable.setStroke(dp(ctx, 1), stroke)
            return drawable
        }
        val states = StateListDrawable()
        states.addState(
            intArrayOf(-android.R.attr.state_enabled),
            shape(Color.parseColor("#453C32")),
        )
        states.addState(intArrayOf(android.R.attr.state_pressed), shape(fill))
        states.addState(intArrayOf(), shape(fill))
        return states
    }

    fun primaryButton(ctx: Context, text: String): Button {
        val button = Button(ctx)
        button.text = text
        button.setTextColor(ON_PRIMARY)
        button.setTextSize(TypedValue.COMPLEX_UNIT_SP, 15f)
        button.typeface = Typeface.create(Typeface.DEFAULT, Typeface.BOLD)
        button.background = buttonBackground(ctx, PRIMARY, null)
        button.isAllCaps = false
        button.minHeight = dp(ctx, 54)
        val params = LinearLayout.LayoutParams(
            ViewGroup.LayoutParams.MATCH_PARENT,
            ViewGroup.LayoutParams.WRAP_CONTENT,
        )
        params.topMargin = dp(ctx, 8)
        button.layoutParams = params
        return button
    }

    fun secondaryButton(ctx: Context, text: String): Button {
        val button = Button(ctx)
        button.text = text
        button.setTextColor(TEXT)
        button.setTextSize(TypedValue.COMPLEX_UNIT_SP, 15f)
        button.background = buttonBackground(ctx, Color.parseColor("#3A342C"), CARD_BORDER)
        button.isAllCaps = false
        button.minHeight = dp(ctx, 54)
        val params = LinearLayout.LayoutParams(
            ViewGroup.LayoutParams.MATCH_PARENT,
            ViewGroup.LayoutParams.WRAP_CONTENT,
        )
        params.topMargin = dp(ctx, 8)
        button.layoutParams = params
        return button
    }

    fun row(ctx: Context): LinearLayout {
        val layout = LinearLayout(ctx)
        layout.orientation = LinearLayout.HORIZONTAL
        layout.gravity = Gravity.CENTER_VERTICAL
        layout.layoutParams = LinearLayout.LayoutParams(
            ViewGroup.LayoutParams.MATCH_PARENT,
            ViewGroup.LayoutParams.WRAP_CONTENT,
        )
        return layout
    }
}
