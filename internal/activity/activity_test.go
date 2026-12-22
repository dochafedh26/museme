package activity

import (
	"strings"
	"testing"
	"time"
)

func TestParseState(t *testing.T) {
	for _, s := range []string{"thinking", "working", "looking", "typing",
		"clicking", "waiting", "paused", " Thinking ", "PAUSED"} {
		if _, err := ParseState(s); err != nil {
			t.Errorf("ParseState(%q): %v", s, err)
		}
	}
	for _, s := range []string{"", "idle", "clear", "think", "thinkingg", "thinking now"} {
		if _, err := ParseState(s); err == nil {
			t.Errorf("ParseState(%q) accepted", s)
		}
	}
}

func TestValidateLabel(t *testing.T) {
	if _, _, err := Validate("thinking", strings.Repeat("a", MaxLabelRunes)); err != nil {
		t.Errorf("120-char label rejected: %v", err)
	}
	if _, _, err := Validate("thinking", strings.Repeat("a", MaxLabelRunes+1)); err == nil {
		t.Error("121-char label accepted")
	}
	// Multibyte runes count as chars, not bytes.
	if _, _, err := Validate("thinking", strings.Repeat("é", MaxLabelRunes)); err != nil {
		t.Errorf("120-rune multibyte label rejected: %v", err)
	}
	for _, bad := range []string{"a\nb", "a\tb", "a\rb", "a\x00b", "a\x7fb", "a\x1b[31mb"} {
		if _, _, err := Validate("working", bad); err == nil {
			t.Errorf("control-char label %q accepted", bad)
		}
	}
	st, label, err := Validate(" Looking ", "  Navigate  ")
	if err != nil || st != Looking || label != "Navigate" {
		t.Errorf("Validate normalize = %v %q %v", st, label, err)
	}
	if _, _, err := Validate("bogus", "x"); err == nil {
		t.Error("bogus state accepted")
	}
}

func TestAuditRedaction(t *testing.T) {
	secret := "Fill search box with hunter2"
	d := AuditDetail(Typing, secret, false)
	if strings.Contains(d, "hunter2") || strings.Contains(d, "Fill") {
		t.Errorf("audit leaks label: %s", d)
	}
	if !strings.Contains(d, "state=typing") || !strings.Contains(d, "label_len=28") ||
		!strings.Contains(d, "label_sha256=") {
		t.Errorf("audit detail = %s", d)
	}
	if got := AuditDetail("", "", true); got != "activity clear" {
		t.Errorf("clear audit = %q", got)
	}
	if strings.Contains(LabelAudit(secret), "hunter2") {
		t.Error("LabelAudit leaks")
	}
}

func TestDerive(t *testing.T) {
	cases := []struct {
		action, label string
		state         State
		wantLabel     string
		ok            bool
	}{
		{"screenshot", "", Looking, "Looking at the screen", true},
		{"ui_tree", "", Looking, "Reading the screen layout", true},
		{"ui-tree", "", Looking, "Reading the screen layout", true},
		{"type", "", Typing, "Typing", true},
		{"type", "Fill search box", Typing, "Fill search box", true},
		{"key", "", Typing, "Pressing keys", true},
		{"click", "", Clicking, "Clicking", true},
		{"click", "Clicking Install", Clicking, "Clicking Install", true},
		{"drag", "", Clicking, "Dragging", true},
		{"move", "", Working, "Moving the cursor", true},
		{"move", "Navigate", Working, "Navigate", true},
		{"scroll", "", Working, "Scrolling", true},
		{"wait", "", Waiting, "Waiting", true},
		{"launch", "", "", "", false},
		{"exec_elevated", "", "", "", false},
		{"", "", "", "", false},
	}
	for _, c := range cases {
		st, label, ok := Derive(c.action, c.label)
		if st != c.state || label != c.wantLabel || ok != c.ok {
			t.Errorf("Derive(%q,%q) = %v %q %v, want %v %q %v",
				c.action, c.label, st, label, ok, c.state, c.wantLabel, c.ok)
		}
	}
}

func TestTrackerElapsedAndReset(t *testing.T) {
	t0 := time.Unix(1000, 0)
	var tr Tracker
	if _, ok := tr.Snapshot(t0); ok {
		t.Fatal("empty tracker shows capsule")
	}
	tr.Reset(t0)
	v, ok := tr.Snapshot(t0.Add(3 * time.Second))
	if !ok || v.State != Working || v.Elapsed != 3*time.Second {
		t.Fatalf("after Reset: %+v ok=%v", v, ok)
	}
	// Explicit update resets elapsed.
	tr.SetExplicit(Thinking, "Navigate", t0.Add(5*time.Second))
	v, _ = tr.Snapshot(t0.Add(17 * time.Second))
	if v.State != Thinking || v.Label != "Navigate" || v.Elapsed != 12*time.Second {
		t.Fatalf("thinking view: %+v", v)
	}
	// Identical re-set does not reset.
	tr.SetExplicit(Thinking, "Navigate", t0.Add(17*time.Second))
	v, _ = tr.Snapshot(t0.Add(20 * time.Second))
	if v.Elapsed != 15*time.Second {
		t.Fatalf("identical re-set reset elapsed: %+v", v)
	}
	// Label change resets.
	tr.SetExplicit(Thinking, "Fill search box", t0.Add(20*time.Second))
	v, _ = tr.Snapshot(t0.Add(22 * time.Second))
	if v.Elapsed != 2*time.Second || v.Label != "Fill search box" {
		t.Fatalf("label change: %+v", v)
	}
	// Clear hides; a later update shows again.
	tr.Clear()
	if _, ok := tr.Snapshot(t0.Add(23 * time.Second)); ok {
		t.Fatal("cleared tracker shows capsule")
	}
	tr.SetExplicit(Waiting, "", t0.Add(24*time.Second))
	v, ok = tr.Snapshot(t0.Add(25 * time.Second))
	if !ok || v.Label != DefaultLabel(Waiting) {
		t.Fatalf("after clear+set: %+v ok=%v", v, ok)
	}
	tr.Stop()
	if _, ok := tr.Snapshot(t0.Add(26 * time.Second)); ok {
		t.Fatal("stopped tracker shows capsule")
	}
}

func TestTrackerTransientRevertsToBase(t *testing.T) {
	t0 := time.Unix(2000, 0)
	var tr Tracker
	tr.SetExplicit(Thinking, "Navigate", t0)
	// Screenshot auto-derives Looking over the explicit base.
	st, label, _ := Derive("screenshot", "")
	tr.SetTransient(st, label, t0.Add(10*time.Second), 30*time.Second)
	v, _ := tr.Snapshot(t0.Add(11 * time.Second))
	if v.State != Looking || !v.Transient || v.Elapsed != time.Second {
		t.Fatalf("transient view: %+v", v)
	}
	// Action done: linger 900ms, then revert; base elapsed kept counting.
	tr.LingerTransient(t0.Add(11*time.Second), 900*time.Millisecond)
	v, _ = tr.Snapshot(t0.Add(11*time.Second + 500*time.Millisecond))
	if v.State != Looking {
		t.Fatalf("linger view: %+v", v)
	}
	v, _ = tr.Snapshot(t0.Add(13 * time.Second))
	if v.State != Thinking || v.Transient || v.Elapsed != 13*time.Second {
		t.Fatalf("reverted view: %+v", v)
	}
	// Identical transient re-set extends without resetting elapsed.
	tr.SetTransient(Clicking, "Clicking Install", t0.Add(20*time.Second), time.Second)
	tr.SetTransient(Clicking, "Clicking Install", t0.Add(20*time.Second+800*time.Millisecond), time.Second)
	v, _ = tr.Snapshot(t0.Add(21 * time.Second))
	if v.State != Clicking || v.Elapsed != time.Second {
		t.Fatalf("extended transient: %+v", v)
	}
	// Explicit update drops the transient immediately.
	tr.SetExplicit(Working, "Next step", t0.Add(21*time.Second))
	v, _ = tr.Snapshot(t0.Add(21 * time.Second))
	if v.State != Working || v.Transient {
		t.Fatalf("explicit over transient: %+v", v)
	}
	// Transient with no base (after clear) shows, then hides.
	tr.Clear()
	tr.SetTransient(Typing, "Typing", t0.Add(30*time.Second), time.Second)
	if v, ok := tr.Snapshot(t0.Add(30 * time.Second)); !ok || v.State != Typing {
		t.Fatalf("transient-only: %+v ok=%v", v, ok)
	}
	if _, ok := tr.Snapshot(t0.Add(32 * time.Second)); ok {
		t.Fatal("expired transient-only still shows")
	}
}

func TestTrackerPausedOverride(t *testing.T) {
	t0 := time.Unix(3000, 0)
	var tr Tracker
	tr.SetExplicit(Working, "Install", t0)
	tr.SetPaused(true, t0.Add(5*time.Second))
	v, ok := tr.Snapshot(t0.Add(8 * time.Second))
	if !ok || v.State != Paused || !v.Paused || v.Elapsed != 3*time.Second || v.Label != "Install" {
		t.Fatalf("paused view: %+v ok=%v", v, ok)
	}
	// Repeated SetPaused(true) does not restart the pause clock.
	tr.SetPaused(true, t0.Add(8*time.Second))
	v, _ = tr.Snapshot(t0.Add(9 * time.Second))
	if v.Elapsed != 4*time.Second {
		t.Fatalf("pause clock restarted: %+v", v)
	}
	tr.SetPaused(false, t0.Add(10*time.Second))
	v, _ = tr.Snapshot(t0.Add(12 * time.Second))
	if v.State != Working || v.Paused || v.Elapsed != 12*time.Second {
		t.Fatalf("resumed view: %+v", v)
	}
}

func TestFormatElapsed(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "0s", 12 * time.Second: "12s", 59 * time.Second: "59s",
		60 * time.Second: "1m00s", 125 * time.Second: "2m05s",
		-time.Second: "0s",
	} {
		if got := FormatElapsed(d); got != want {
			t.Errorf("FormatElapsed(%v) = %q want %q", d, got, want)
		}
	}
}

func TestPlaceFlipsAndClamps(t *testing.T) {
	const sw, sh, cw, ch = 1920, 1080, 340, CapsuleHeight
	// Middle: southeast of cursor, not covering it.
	x, y := Place(960, 540, sw, sh, cw, ch, nil)
	if x != 990 || y != 574 {
		t.Errorf("middle place = %d,%d", x, y)
	}
	// Right edge: flips west of cursor.
	x, y = Place(1900, 540, sw, sh, cw, ch, nil)
	if x+cw > 1900 || x < 8 {
		t.Errorf("right flip = %d,%d (capsule right %d)", x, y, x+cw)
	}
	// Bottom edge: flips north.
	x, y = Place(960, 1060, sw, sh, cw, ch, nil)
	if y+ch > 1060 || y < 8 {
		t.Errorf("bottom flip = %d,%d (capsule bottom %d)", x, y, y+ch)
	}
	// Bottom-right corner: flips both, stays on screen.
	x, y = Place(1919, 1079, sw, sh, cw, ch, nil)
	if x < 8 || y < 8 || x+cw > sw-8 || y+ch > sh-8 {
		t.Errorf("corner place = %d,%d", x, y)
	}
	// Top-left corner stays on screen.
	x, y = Place(0, 0, sw, sh, cw, ch, nil)
	if x < 8 || y < 8 {
		t.Errorf("top-left place = %d,%d", x, y)
	}
	// Avoid the top pill: cursor under the pill pushes capsule below it.
	pill := &Rect{X: (sw - 620) / 2, Y: 14, W: 620, H: 66}
	x, y = Place(960, 30, sw, sh, cw, ch, pill)
	if pill.intersects(x, y, cw, ch) {
		t.Errorf("capsule overlaps pill at %d,%d", x, y)
	}
	// Small screen: still clamped, no negative origin.
	x, y = Place(100, 100, 320, 200, cw, ch, nil)
	if x < 0 || y < 0 {
		t.Errorf("small screen place = %d,%d", x, y)
	}
}

func TestCapsuleWidthAndTruncate(t *testing.T) {
	if w := CapsuleWidth(""); w != capsuleMinW {
		t.Errorf("empty width %d", w)
	}
	if w := CapsuleWidth(strings.Repeat("a", 200)); w != capsuleMaxW {
		t.Errorf("long width %d", w)
	}
	if w := CapsuleWidth("Navigate to the settings page"); w <= capsuleMinW || w >= capsuleMaxW {
		t.Errorf("mid width %d", w)
	}
	if got := TruncateLabel("Fill search box", 20); got != "Fill search box" {
		t.Errorf("truncate short = %q", got)
	}
	if got := TruncateLabel("Fill the search box now", 10); got != "Fill the …" {
		t.Errorf("truncate = %q", got)
	}
	if got := TruncateLabel("abc", 0); got != "" {
		t.Errorf("truncate 0 = %q", got)
	}
}

func TestEase(t *testing.T) {
	if got := Ease(0, 100, 0); got != 0 {
		t.Errorf("dt=0 ease = %v", got)
	}
	one := Ease(0, 100, 50*time.Millisecond)
	if one <= 0 || one >= 100 {
		t.Errorf("one step = %v, want lagging between", one)
	}
	// Converges over repeated steps.
	pos := 0.0
	for i := 0; i < 40; i++ {
		pos = Ease(pos, 100, 50*time.Millisecond)
	}
	if pos < 99.9 {
		t.Errorf("did not converge: %v", pos)
	}
	// Teleport snaps.
	if got := Ease(0, 1500, 50*time.Millisecond); got != 1500 {
		t.Errorf("teleport = %v", got)
	}
}

func TestSpinnerDot(t *testing.T) {
	now := time.UnixMilli(123456)
	_, head := SpinnerDot(0, now)
	_, tail := SpinnerDot(SpinnerDots-1, now)
	if head != 1 || tail >= head || tail <= 0 {
		t.Errorf("spinner alphas head=%v tail=%v", head, tail)
	}
	a1, _ := SpinnerDot(0, now)
	a2, _ := SpinnerDot(0, now.Add(450*time.Millisecond))
	if a1 == a2 {
		t.Error("spinner does not rotate")
	}
}
