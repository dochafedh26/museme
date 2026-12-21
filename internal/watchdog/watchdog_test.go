package watchdog

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)

func TestThresholdAndFirstAttempt(t *testing.T) {
	w := &Watchdog{Enabled: true}
	if a := w.Observe(t0, false); a != None {
		t.Fatalf("first down sample: %v", a)
	}
	if a := w.Observe(t0.Add(59*time.Second), false); a != None {
		t.Fatalf("before threshold: %v", a)
	}
	if a := w.Observe(t0.Add(60*time.Second), false); a != Attempt {
		t.Fatalf("at threshold: %v", a)
	}
	if w.Attempts() != 1 {
		t.Fatalf("attempts=%d", w.Attempts())
	}
}

func TestBackoffAndMaxAttempts(t *testing.T) {
	w := &Watchdog{Enabled: true}
	w.Observe(t0, false)
	at := t0.Add(DownThreshold)
	for i := 1; i <= MaxAttempts; i++ {
		if a := w.Observe(at, false); a != Attempt {
			t.Fatalf("attempt %d: %v", i, a)
		}
		// No early retry inside the backoff window.
		if a := w.Observe(at.Add(RetryInterval-time.Second), false); a != None {
			t.Fatalf("early retry after attempt %d: %v", i, a)
		}
		at = at.Add(RetryInterval)
	}
	if a := w.Observe(at, false); a != GaveUp {
		t.Fatalf("after max attempts: %v", a)
	}
	if a := w.Observe(at.Add(time.Hour), false); a != None {
		t.Fatalf("gave up must fire once: %v", a)
	}
}

func TestRecoveryResets(t *testing.T) {
	w := &Watchdog{Enabled: true}
	w.Observe(t0, false)
	w.Observe(t0.Add(DownThreshold), false) // attempt
	if a := w.Observe(t0.Add(90*time.Second), true); a != Recovered {
		t.Fatalf("recovery: %v", a)
	}
	if w.Attempts() != 0 || w.DownDuration(t0.Add(time.Hour)) != 0 {
		t.Fatal("state not reset after recovery")
	}
	// Short blip below threshold: no recovery report.
	w.Observe(t0, false)
	if a := w.Observe(t0.Add(10*time.Second), true); a != None {
		t.Fatalf("short blip recovery: %v", a)
	}
	// A new outage gets a fresh attempt budget.
	w.Observe(t0, false)
	if a := w.Observe(t0.Add(DownThreshold), false); a != Attempt {
		t.Fatalf("new outage attempt: %v", a)
	}
}

func TestToggleOffAndReenable(t *testing.T) {
	w := &Watchdog{Enabled: false}
	w.Observe(t0, false)
	if a := w.Observe(t0.Add(time.Hour), false); a != None {
		t.Fatalf("disabled must not attempt: %v", a)
	}
	if d := w.DownDuration(t0.Add(time.Hour)); d != time.Hour {
		t.Fatalf("down duration while disabled: %v", d)
	}
	// Re-enabling starts a fresh 60s clock.
	now := t0.Add(time.Hour)
	w.SetEnabled(now, true)
	if a := w.Observe(now.Add(30*time.Second), false); a != None {
		t.Fatalf("attempt too soon after re-enable: %v", a)
	}
	if a := w.Observe(now.Add(DownThreshold), false); a != Attempt {
		t.Fatalf("attempt after re-enable threshold: %v", a)
	}
}
