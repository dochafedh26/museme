// Package watchdog is the pure state machine behind the tray's agent
// watchdog: if the agent stays unreachable, the tray tries to
// restart its scheduled task with bounded backoff. No I/O here; the
// tray performs the actions this returns.
package watchdog

import "time"

const (
	// DownThreshold is how long the agent must be continuously
	// unreachable before the first restart attempt.
	DownThreshold = 60 * time.Second
	// RetryInterval is the gap between restart attempts.
	RetryInterval = 2 * time.Minute
	// MaxAttempts bounds attempts per outage; never restart-loop.
	MaxAttempts = 5
)

type Action int

const (
	None Action = iota
	// Attempt: try to restart the agent task now.
	Attempt
	// Recovered: agent reachable again after an outage worth reporting
	// (an attempt was made or the outage passed DownThreshold).
	Recovered
	// GaveUp: MaxAttempts exhausted and still down; report once.
	GaveUp
)

type Watchdog struct {
	Enabled     bool
	downSince   time.Time
	lastAttempt time.Time
	attempts    int
	gaveUp      bool
	reported    bool // outage passed threshold / attempt made
}

// Observe feeds one reachability sample and returns the action to take.
func (w *Watchdog) Observe(now time.Time, reachable bool) Action {
	if reachable {
		wasReported := w.reported
		w.downSince = time.Time{}
		w.lastAttempt = time.Time{}
		w.attempts = 0
		w.gaveUp = false
		w.reported = false
		if wasReported {
			return Recovered
		}
		return None
	}
	if w.downSince.IsZero() {
		w.downSince = now
	}
	down := now.Sub(w.downSince)
	if down >= DownThreshold {
		w.reported = true
	}
	if !w.Enabled {
		return None
	}
	if down < DownThreshold {
		return None
	}
	if w.attempts >= MaxAttempts {
		if !w.gaveUp && now.Sub(w.lastAttempt) >= RetryInterval {
			w.gaveUp = true
			return GaveUp
		}
		return None
	}
	if w.attempts > 0 && now.Sub(w.lastAttempt) < RetryInterval {
		return None
	}
	w.attempts++
	w.lastAttempt = now
	w.reported = true
	return Attempt
}

// SetEnabled flips the toggle. Re-enabling starts a fresh outage clock
// so a long-down agent gets a full DownThreshold before an attempt.
func (w *Watchdog) SetEnabled(now time.Time, enabled bool) {
	w.Enabled = enabled
	if enabled && !w.downSince.IsZero() {
		w.downSince = now
		w.lastAttempt = time.Time{}
		w.attempts = 0
		w.gaveUp = false
	}
}

// DownDuration is how long the agent has been continuously unreachable
// (0 when reachable/unknown).
func (w *Watchdog) DownDuration(now time.Time) time.Duration {
	if w.downSince.IsZero() {
		return 0
	}
	if d := now.Sub(w.downSince); d > 0 {
		return d
	}
	return 0
}

func (w *Watchdog) Attempts() int { return w.attempts }
