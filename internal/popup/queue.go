package popup

import (
	"sync"
	"time"
)

// Queue is a strictly-FIFO prompt queue. Consent prompts must never
// stack: one popup at a time, in arrival order, however many
// goroutines ask concurrently (approvals, session requests).
type Queue[T any] struct {
	mu    sync.Mutex
	items []T
}

// Push appends v at the tail.
func (q *Queue[T]) Push(v T) {
	q.mu.Lock()
	q.items = append(q.items, v)
	q.mu.Unlock()
}

// Pop removes and returns the head, or ok=false when empty.
func (q *Queue[T]) Pop() (v T, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return v, false
	}
	v = q.items[0]
	q.items[0] = *new(T) // drop reference
	q.items = q.items[1:]
	return v, true
}

// Len reports queued items.
func (q *Queue[T]) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// StallThreshold is how long the popup message loop may go without a
// heartbeat before the watchdog force-denies. A healthy loop beats
// every timer tick (100ms); 5s of silence means input is dead.
const StallThreshold = 5 * time.Second

// Stalled reports whether an active prompt's message loop has
// stopped beating. Idle (no active prompt) is never stalled, and a
// prompt younger than the threshold gets its startup grace.
func Stalled(active bool, promptStart, lastBeat, now time.Time) bool {
	if !active || promptStart.IsZero() {
		return false
	}
	if now.Sub(promptStart) <= StallThreshold {
		return false
	}
	return now.Sub(lastBeat) > StallThreshold
}
