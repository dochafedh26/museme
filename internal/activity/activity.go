// Package activity is the pure logic behind the MuseME activity
// companion: the floating capsule near the cursor that tells the
// user what their Muse is doing during a screen-control session
// (spinner, state, elapsed seconds, short task label).
//
// It is shared by the client (early validation), the agent
// (validation + privacy-preserving audit) and the tray/Android
// overlay (state machine, auto-derivation from input actions,
// capsule layout/easing). No platform code lives here.
//
// Privacy rule, same as the rest of MuseME: a label is shown on the
// user's screen, so it must be short, single-line and free of
// control characters, and it is audited as length + SHA-256 only —
// never in clear, and never with typed text (Derive does not even
// accept the typed text or key combo).
package activity

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// State is one activity state shown in the capsule.
type State string

const (
	Thinking State = "thinking"
	Working  State = "working"
	Looking  State = "looking"
	Typing   State = "typing"
	Clicking State = "clicking"
	Waiting  State = "waiting"
	Paused   State = "paused"
)

// MaxLabelRunes bounds an explicit activity label.
const MaxLabelRunes = 120

// States lists every valid state, in display order.
func States() []State {
	return []State{Thinking, Working, Looking, Typing, Clicking, Waiting, Paused}
}

// ParseState validates a state string (case-insensitive, trimmed).
func ParseState(s string) (State, error) {
	st := State(strings.ToLower(strings.TrimSpace(s)))
	for _, v := range States() {
		if st == v {
			return st, nil
		}
	}
	return "", fmt.Errorf("invalid activity state %q (thinking|working|looking|typing|clicking|waiting|paused)", s)
}

// Title is the human-readable state name ("Thinking").
func (s State) Title() string {
	if s == "" {
		return ""
	}
	return strings.ToUpper(string(s[:1])) + string(s[1:])
}

// DefaultLabel is shown when no label was supplied for a state.
func DefaultLabel(s State) string {
	switch s {
	case Thinking:
		return "Thinking about the next step"
	case Looking:
		return "Looking at the screen"
	case Typing:
		return "Typing"
	case Clicking:
		return "Clicking"
	case Waiting:
		return "Waiting"
	case Paused:
		return "Your input — control paused"
	default:
		return "Working"
	}
}

// NormalizeLabel trims surrounding whitespace. Interior spacing is
// kept as supplied.
func NormalizeLabel(label string) string {
	return strings.TrimSpace(label)
}

// ValidateLabel bounds a screen-shown label: at most max runes, no
// control characters (including tab/newline and DEL), valid UTF-8.
func ValidateLabel(label string, max int) error {
	if !utf8.ValidString(label) {
		return fmt.Errorf("label is not valid UTF-8")
	}
	if utf8.RuneCountInString(label) > max {
		return fmt.Errorf("label too long (max %d chars)", max)
	}
	for _, r := range label {
		if unicode.IsControl(r) {
			return fmt.Errorf("label contains control characters")
		}
	}
	return nil
}

// Validate checks an explicit activity update.
func Validate(state, label string) (State, string, error) {
	st, err := ParseState(state)
	if err != nil {
		return "", "", err
	}
	label = NormalizeLabel(label)
	if err := ValidateLabel(label, MaxLabelRunes); err != nil {
		return "", "", err
	}
	return st, label, nil
}

// DisplayLabel is the label to render (default when empty).
func DisplayLabel(s State, label string) string {
	if label = NormalizeLabel(label); label != "" {
		return label
	}
	return DefaultLabel(s)
}

// LabelAudit renders a label for the audit log: length + hash only.
func LabelAudit(label string) string {
	sum := sha256.Sum256([]byte(label))
	return fmt.Sprintf("label_len=%d label_sha256=%s",
		utf8.RuneCountInString(label), hex.EncodeToString(sum[:]))
}

// AuditDetail describes an activity update without the label text.
func AuditDetail(state State, label string, clear bool) string {
	if clear {
		return "activity clear"
	}
	return fmt.Sprintf("activity state=%s %s", state, LabelAudit(label))
}

// --- Auto-derivation ---------------------------------------------------------

// Derive maps an existing session/input action to the activity it
// implies, so the capsule stays truthful even when Muse does not
// set activity explicitly. action is a session kind ("screenshot",
// "ui_tree") or an input action type ("click", "type", ...). The
// caller-supplied label wins over the default. Typed text and key
// combos are never inputs here, so they can never leak into the
// capsule or the audit log through this path.
func Derive(action, label string) (State, string, bool) {
	label = NormalizeLabel(label)
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "screenshot":
		return Looking, orDefault(label, "Looking at the screen"), true
	case "ui_tree", "ui-tree":
		return Looking, orDefault(label, "Reading the screen layout"), true
	case "move":
		return Working, orDefault(label, "Moving the cursor"), true
	case "click":
		return Clicking, orDefault(label, "Clicking"), true
	case "drag":
		return Clicking, orDefault(label, "Dragging"), true
	case "scroll":
		return Working, orDefault(label, "Scrolling"), true
	case "type":
		return Typing, orDefault(label, "Typing"), true
	case "key":
		return Typing, orDefault(label, "Pressing keys"), true
	case "wait":
		return Waiting, orDefault(label, "Waiting"), true
	}
	return "", "", false
}

func orDefault(label, def string) string {
	if label != "" {
		return label
	}
	return def
}

// --- State machine -----------------------------------------------------------

type entry struct {
	state State
	label string
	since time.Time
}

// View is what the capsule should show at a moment in time.
type View struct {
	State     State
	Label     string // display label (never empty)
	Elapsed   time.Duration
	Transient bool // auto-derived, will revert to the explicit base
	Paused    bool // physical-input pause override (amber)
}

// Tracker holds the activity state for one control session.
//
// Two layers: an explicit base set by Muse (`activity -state ...
// -label ...`, persists until replaced or cleared) and a transient
// auto-derived layer (screenshot/input actions) that shows while
// the action runs plus a short linger, then reverts to the base.
// Elapsed resets when the displayed state or label changes;
// re-setting the identical state+label does not reset it, and the
// base keeps its original start across a transient interruption
// (so "Thinking (12s)" keeps counting while a click flashes by).
//
// A physical-input pause overrides the display as Paused (amber)
// without destroying the underlying activity. Safe for concurrent
// use; the overlay tick and session handlers run on different
// goroutines.
type Tracker struct {
	mu          sync.Mutex
	base        *entry
	transient   *entry
	transUntil  time.Time
	pausedSince time.Time
}

// Reset starts a fresh session display: a default Working base so
// the capsule is present from control start. Called on
// control_start; Stop is called on every control end.
func (t *Tracker) Reset(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.base = &entry{state: Working, label: "Screen control active", since: now}
	t.transient = nil
	t.pausedSince = time.Time{}
}

// Stop clears everything (control session ended).
func (t *Tracker) Stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.base, t.transient = nil, nil
	t.pausedSince = time.Time{}
}

// Clear hides the capsule until the next explicit or auto-derived
// update (`activity clear`). Always allowed, even with no session.
func (t *Tracker) Clear() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.base, t.transient = nil, nil
}

// SetExplicit applies a Muse-supplied update. It replaces the base
// and drops any transient so it shows immediately.
func (t *Tracker) SetExplicit(state State, label string, now time.Time) {
	label = NormalizeLabel(label)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.transient = nil
	if t.base != nil && t.base.state == state && t.base.label == label {
		return // identical: elapsed keeps running
	}
	t.base = &entry{state: state, label: label, since: now}
}

// SetTransient applies an auto-derived update shown until now+ttl.
// Re-setting the identical transient extends it without resetting
// elapsed (e.g. a batch of clicks with the same label).
func (t *Tracker) SetTransient(state State, label string, now time.Time, ttl time.Duration) {
	label = NormalizeLabel(label)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.transient != nil && t.transient.state == state && t.transient.label == label {
		t.transUntil = now.Add(ttl)
		return
	}
	t.transient = &entry{state: state, label: label, since: now}
	t.transUntil = now.Add(ttl)
}

// LingerTransient shortens the transient to now+d (action finished;
// keep it readable briefly, then revert). No-op if already shorter.
func (t *Tracker) LingerTransient(now time.Time, d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.transient != nil && t.transUntil.After(now.Add(d)) {
		t.transUntil = now.Add(d)
	}
}

// SetPaused records the physical-input pause override.
func (t *Tracker) SetPaused(paused bool, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if paused && t.pausedSince.IsZero() {
		t.pausedSince = now
	} else if !paused {
		t.pausedSince = time.Time{}
	}
}

// Snapshot returns the current view, or ok=false when the capsule
// should be hidden (no session, or cleared and nothing since).
func (t *Tracker) Snapshot(now time.Time) (View, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	cur, transient := t.base, false
	if t.transient != nil {
		if now.Before(t.transUntil) {
			cur, transient = t.transient, true
		} else {
			t.transient = nil
		}
	}
	if cur == nil {
		return View{}, false
	}
	if !t.pausedSince.IsZero() {
		return View{
			State:   Paused,
			Label:   DisplayLabel(Paused, cur.label),
			Elapsed: maxDur(0, now.Sub(t.pausedSince)),
			Paused:  true,
		}, true
	}
	return View{
		State:     cur.state,
		Label:     DisplayLabel(cur.state, cur.label),
		Elapsed:   maxDur(0, now.Sub(cur.since)),
		Transient: transient,
	}, true
}

func maxDur(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

// FormatElapsed renders capsule elapsed time: "12s", "1m05s".
func FormatElapsed(d time.Duration) string {
	sec := int(d.Seconds())
	if sec < 0 {
		sec = 0
	}
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	return fmt.Sprintf("%dm%02ds", sec/60, sec%60)
}

// --- Capsule layout ----------------------------------------------------------

const (
	CapsuleHeight  = 58
	capsuleMinW    = 260
	capsuleMaxW    = 480
	capsuleMargin  = 8  // keep-off from screen edges
	capsuleOffsetX = 30 // from cursor: clear of the halo/target
	capsuleOffsetY = 34
)

// CapsuleWidth sizes the capsule to its label (physical pixels;
// the tray is DPI-aware and the overlay uses physical px, so on a
// scaled display the capsule is proportionally smaller — same as
// the existing pill/frame).
func CapsuleWidth(label string) int {
	w := 118 + 7*utf8.RuneCountInString(label)
	if w < capsuleMinW {
		w = capsuleMinW
	}
	if w > capsuleMaxW {
		w = capsuleMaxW
	}
	return w
}

// TruncateLabel ellipsizes a label to maxRunes for rendering.
func TruncateLabel(label string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(label)
	if len(r) <= maxRunes {
		return label
	}
	if maxRunes == 1 {
		return "…"
	}
	return string(r[:maxRunes-1]) + "…"
}

// Rect is a screen rectangle the capsule should avoid (the top pill).
type Rect struct{ X, Y, W, H int }

func (r Rect) intersects(x, y, w, h int) bool {
	return x < r.X+r.W && x+w > r.X && y < r.Y+r.H && y+h > r.Y
}

// Place positions the capsule near the cursor without covering it:
// southeast by default, flipping to the other side near the right
// or bottom edge, clamped inside the (primary) screen, and shifted
// below the avoid rect (top pill) when it would overlap it.
func Place(cursorX, cursorY, screenW, screenH, capW, capH int, avoid *Rect) (int, int) {
	x := cursorX + capsuleOffsetX
	if x+capW > screenW-capsuleMargin {
		x = cursorX - capsuleOffsetX - capW
	}
	y := cursorY + capsuleOffsetY
	if y+capH > screenH-capsuleMargin {
		y = cursorY - capsuleOffsetY - capH
	}
	x = clamp(x, capsuleMargin, screenW-capW-capsuleMargin)
	y = clamp(y, capsuleMargin, screenH-capH-capsuleMargin)
	if avoid != nil && avoid.intersects(x, y, capW, capH) {
		below := avoid.Y + avoid.H + 10
		if below+capH <= screenH-capsuleMargin {
			y = below
		} else {
			y = clamp(avoid.Y-capH-10, capsuleMargin, screenH-capH-capsuleMargin)
		}
	}
	return x, y
}

func clamp(v, lo, hi int) int {
	if hi < lo {
		return lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// EaseTau is the capsule follow time constant: a smooth lag behind
// the cursor instead of a rigid attach.
const EaseTau = 90 * time.Millisecond

// Ease moves cur toward target with exponential easing over dt.
// Large jumps (cursor teleported by a click/move action) snap, so
// the capsule never sweeps across the screen.
func Ease(cur, target float64, dt time.Duration) float64 {
	if dt <= 0 {
		return cur
	}
	if math.Abs(target-cur) > 500 {
		return target
	}
	f := 1 - math.Exp(-float64(dt)/float64(EaseTau))
	return cur + (target-cur)*f
}

// --- Spinner -----------------------------------------------------------------

// SpinnerDots is the number of dots in the capsule spinner.
const SpinnerDots = 8

// SpinnerDot returns the angle (radians, 0 = east, clockwise in
// screen coords) and alpha (0..1) of spinner dot i at time now.
// The bright head rotates once per 900ms with a fading trail.
func SpinnerDot(i int, now time.Time) (angle, alpha float64) {
	const period = 900 * time.Millisecond
	phase := float64(now.UnixMilli()%int64(period/time.Millisecond)) /
		float64(period/time.Millisecond)
	angle = 2*math.Pi*(phase+float64(i)/SpinnerDots) - math.Pi/2
	// Dot 0 is the head; alpha fades around the trail.
	alpha = 1 - float64(i)/SpinnerDots*0.85
	return angle, alpha
}
