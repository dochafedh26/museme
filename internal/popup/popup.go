// Package popup holds the pure (no I/O, no Win32) layout helpers
// behind MuseME's modern approval popup: text wrapping for
// the code block, display truncation, and the countdown /
// anti-click-through guard fractions the tray renders.
package popup

import (
	"fmt"
	"strings"
	"time"
)

// GuardDuration is how long the Approve button stays disabled after
// the popup appears, so a habit click aimed at the old MessageBox
// "Yes" position cannot approve before the human has read anything.
const GuardDuration = 800 * time.Millisecond

// Wrap breaks text into lines of at most maxChars runes, preserving
// explicit newlines and breaking long tokens (paths, hashes) hard.
// Empty input yields no lines.
func Wrap(text string, maxChars int) []string {
	if maxChars < 8 {
		maxChars = 8
	}
	if text == "" {
		return nil
	}
	var lines []string
	for _, para := range strings.Split(text, "\n") {
		if para == "" {
			lines = append(lines, "")
			continue
		}
		line := ""
		flush := func() {
			lines = append(lines, line)
			line = ""
		}
		for _, word := range strings.Fields(para) {
			for len([]rune(word)) > maxChars {
				if line != "" {
					flush()
				}
				r := []rune(word)
				lines = append(lines, string(r[:maxChars]))
				word = string(r[maxChars:])
			}
			switch {
			case line == "":
				line = word
			case len([]rune(line))+1+len([]rune(word)) <= maxChars:
				line += " " + word
			default:
				flush()
				line = word
			}
		}
		if line != "" {
			flush()
		}
	}
	return lines
}

// CapLines limits lines to max, replacing the overflow with an
// ellipsis note line so the human knows content was hidden.
func CapLines(lines []string, max int) []string {
	if max < 1 {
		max = 1
	}
	if len(lines) <= max {
		return lines
	}
	out := append([]string{}, lines[:max-1]...)
	return append(out, fmt.Sprintf("… [%d more lines]", len(lines)-(max-1)))
}

// TruncateRunes bounds display text, noting the full length.
func TruncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + fmt.Sprintf("\n… [truncated, %d chars total]", len(r))
}

// RemainingFraction is the countdown-bar fill: 1 at start, 0 at the
// auto-deny deadline, clamped.
func RemainingFraction(start, deadline, now time.Time) float64 {
	total := deadline.Sub(start)
	if total <= 0 {
		return 0
	}
	f := float64(deadline.Sub(now)) / float64(total)
	if f < 0 {
		return 0
	}
	if f > 1 {
		return 1
	}
	return f
}

// GuardFraction is the Approve-button enable progress: 0 when the
// popup appears, 1 once GuardDuration has elapsed.
func GuardFraction(start, now time.Time) float64 {
	f := float64(now.Sub(start)) / float64(GuardDuration)
	if f < 0 {
		return 0
	}
	if f > 1 {
		return 1
	}
	return f
}

// ApproveEnabled reports whether the anti-click-through guard has
// elapsed.
func ApproveEnabled(start, now time.Time) bool {
	return GuardFraction(start, now) >= 1
}

// CountdownText formats remaining time as m:ss for the popup header.
func CountdownText(deadline, now time.Time) string {
	d := deadline.Sub(now)
	if d < 0 {
		d = 0
	}
	sec := int(d.Round(time.Second).Seconds())
	return fmt.Sprintf("%d:%02d", sec/60, sec%60)
}

// CharBudget estimates how many characters fit a text column of
// widthPx at fontPx, budgeting emFactor em per character. Callers
// pass conservative factors (code 0.68, body 0.56) because font
// substitution/hinting can render wider than the nominal advance;
// an optimistic budget clips text at the card edge instead of
// wrapping it.
func CharBudget(widthPx, fontPx, scale, emFactor float64) int {
	if fontPx <= 0 || scale <= 0 || emFactor <= 0 {
		return 20
	}
	n := int(widthPx / (fontPx * scale * emFactor))
	if n < 16 {
		return 16
	}
	return n
}
