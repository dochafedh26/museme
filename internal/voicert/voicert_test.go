package voicert

import (
	"strings"
	"testing"
	"time"
)

func TestWaitAlertPartialFinal(t *testing.T) {
	s := NewStore()
	go func() { time.Sleep(10 * time.Millisecond); s.Publish(Event{Type: "speaking", SessionID: "1"}) }()
	ev, seq, to := s.Wait(0, time.Second)
	if to || len(ev) != 1 || ev[0].Type != "speaking" {
		t.Fatal(ev, to)
	}
	s.Publish(Event{Type: "partial", SessionID: "1", Transcript: "hel"})
	s.Publish(Event{Type: "final", SessionID: "1", Transcript: "hello"})
	ev, _, _ = s.Wait(seq, time.Second)
	if len(ev) != 2 || ev[1].Transcript != "hello" {
		t.Fatal(ev)
	}
}
func TestWaitTimeout(t *testing.T) {
	s := NewStore()
	_, _, to := s.Wait(0, 20*time.Millisecond)
	if !to {
		t.Fatal("timeout")
	}
}
func TestChoices(t *testing.T) {
	if len(ApproveChoices) != 5 || len(DenyChoices) != 4 {
		t.Fatal("choices")
	}
	if ValidChoice("approve_always", false) {
		t.Fatal("never remember")
	}
	if !ValidChoice("deny_pause", false) {
		t.Fatal("deny pause")
	}
}
func TestVerify(t *testing.T) {
	if Verify(strings.NewReader("x"), "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881") != nil {
		t.Fatal("hash")
	}
}

// Simulated live sequence: speaking -> capture failure ->
// cancelled must clear speaking; and even without the cancelled
// (tray crash), speaking expires instead of sticking true.
func TestSpeakingCancelAndExpiryCleanup(t *testing.T) {
	s := NewStore()
	s.Publish(Event{Type: "speaking", SessionID: "vm1"})
	if !s.Speaking() {
		t.Fatal("speaking expected")
	}
	s.Publish(Event{Type: "cancelled", SessionID: "vm1"})
	if s.Speaking() {
		t.Fatal("cancel must clear speaking")
	}
	// No terminal event at all: stale speaking pruned.
	s.Publish(Event{Type: "speaking", SessionID: "vm2",
		At: time.Now().UTC().Add(-SpeakingTimeout - time.Second)})
	if s.Speaking() {
		t.Fatal("stale speaking must expire")
	}
	// Final with empty transcript also clears.
	s.Publish(Event{Type: "speaking", SessionID: "vm3"})
	s.Publish(Event{Type: "final", SessionID: "vm3", Transcript: ""})
	if s.Speaking() {
		t.Fatal("final-empty must clear speaking")
	}
}

// Regression: listener re-arm must not replay. after=<last seq>
// holds for new events only; after=+inf timeout=0 is the
// client's -after latest probe returning current seq instantly.
func TestWaitCursorNoReplayAndLatestProbe(t *testing.T) {
	s := NewStore()
	for i := 0; i < 3; i++ {
		s.Publish(Event{Type: "partial", SessionID: "1"})
	}
	s.Publish(Event{Type: "final", SessionID: "1", Transcript: "done"})
	ev, seq, to := s.Wait(9223372036854775807, 0)
	if !to || len(ev) != 0 || seq != 4 {
		t.Fatalf("latest probe ev=%v seq=%d timeout=%v", ev, seq, to)
	}
	// Re-arm at persisted seq: old final must not replay.
	ev, seq, to = s.Wait(seq, 20*time.Millisecond)
	if !to || len(ev) != 0 || seq != 4 {
		t.Fatalf("re-arm replayed ev=%v seq=%d timeout=%v", ev, seq, to)
	}
	s.Publish(Event{Type: "speaking", SessionID: "2"})
	ev, seq, to = s.Wait(4, time.Second)
	if to || len(ev) != 1 || ev[0].Type != "speaking" || seq != 5 {
		t.Fatalf("resume ev=%v seq=%d timeout=%v", ev, seq, to)
	}
}
