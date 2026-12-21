package popup

import (
	"strings"
	"testing"
	"time"
)

func TestWrap(t *testing.T) {
	lines := Wrap("Remove-Item D:\\Workspace\\temp.txt -Force", 20)
	for _, l := range lines {
		if len([]rune(l)) > 20 {
			t.Fatalf("line too long: %q", l)
		}
	}
	if got := strings.Join(lines, " "); !strings.Contains(got, "Remove-Item") {
		t.Fatalf("lost content: %q", got)
	}
	long := Wrap(strings.Repeat("a", 55), 20)
	if len(long) != 3 {
		t.Fatalf("hard break: got %d lines %v", len(long), long)
	}
	multi := Wrap("one\n\ntwo", 20)
	if len(multi) != 3 || multi[1] != "" {
		t.Fatalf("newlines not preserved: %v", multi)
	}
	if Wrap("", 20) != nil {
		t.Fatal("empty should yield nil")
	}
}

func TestCapLines(t *testing.T) {
	lines := []string{"a", "b", "c", "d", "e"}
	got := CapLines(lines, 3)
	if len(got) != 3 || !strings.Contains(got[2], "3 more lines") {
		t.Fatalf("cap: %v", got)
	}
	if len(CapLines(lines, 10)) != 5 {
		t.Fatal("under cap should pass through")
	}
}

func TestTruncateRunes(t *testing.T) {
	if TruncateRunes("héllo", 10) != "héllo" {
		t.Fatal("short text changed")
	}
	got := TruncateRunes(strings.Repeat("é", 30), 10)
	if !strings.Contains(got, "30 chars total") {
		t.Fatalf("truncation note missing: %q", got)
	}
}

func TestCountdownAndGuard(t *testing.T) {
	start := time.Unix(1000, 0)
	deadline := start.Add(120 * time.Second)
	if f := RemainingFraction(start, deadline, start); f != 1 {
		t.Fatalf("start fraction %v", f)
	}
	if f := RemainingFraction(start, deadline, start.Add(60*time.Second)); f != 0.5 {
		t.Fatalf("mid fraction %v", f)
	}
	if f := RemainingFraction(start, deadline, deadline.Add(time.Minute)); f != 0 {
		t.Fatalf("past fraction %v", f)
	}
	if ApproveEnabled(start, start.Add(400*time.Millisecond)) {
		t.Fatal("approve enabled during guard")
	}
	if !ApproveEnabled(start, start.Add(GuardDuration)) {
		t.Fatal("approve not enabled after guard")
	}
	if got := CountdownText(deadline, start.Add(61*time.Second)); got != "0:59" {
		t.Fatalf("countdown %q", got)
	}
}
