// Package voicert: realtime voice events + approval choices + whisper manifest.
package voicert

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"sync"
	"time"
)

type Event struct {
	Seq        int64     `json:"seq"`
	Type       string    `json:"type"` // speaking|partial|final|cancelled|heartbeat
	SessionID  string    `json:"session_id"`
	Transcript string    `json:"transcript,omitempty"`
	Language   string    `json:"language,omitempty"`
	Source     string    `json:"source,omitempty"`
	At         time.Time `json:"at"`
}

type Store struct {
	mu       sync.Mutex
	cond     chan struct{}
	seq      int64
	events   []Event
	speaking map[string]time.Time // session -> speaking since
}

// SpeakingTimeout bounds a speaking session. Push-to-talk caps at
// ~10 s; if the tray dies or capture fails without publishing
// final/cancelled, the speaking flag must not stick forever
// (live bug VM-MEDEV: mic failure left voice_speaking=true).
const SpeakingTimeout = 30 * time.Second

func NewStore() *Store {
	return &Store{cond: make(chan struct{}), speaking: map[string]time.Time{}}
}

// pruneSpeakingLocked drops stale speaking sessions. Caller holds mu.
func (s *Store) pruneSpeakingLocked(now time.Time) {
	for id, since := range s.speaking {
		if now.Sub(since) > SpeakingTimeout {
			delete(s.speaking, id)
		}
	}
}
func (s *Store) Publish(e Event) Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	e.Seq = s.seq
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	s.pruneSpeakingLocked(e.At)
	if e.Type == "speaking" {
		s.speaking[e.SessionID] = e.At
	}
	if e.Type == "final" || e.Type == "cancelled" {
		delete(s.speaking, e.SessionID)
	}
	s.events = append(s.events, e)
	if len(s.events) > 200 {
		s.events = s.events[len(s.events)-200:]
	}
	close(s.cond)
	s.cond = make(chan struct{})
	return e
}
func (s *Store) Wait(after int64, timeout time.Duration) ([]Event, int64, bool) {
	deadline := time.Now().Add(timeout)
	for {
		s.mu.Lock()
		var out []Event
		for _, e := range s.events {
			if e.Seq > after {
				out = append(out, e)
			}
		}
		ch := s.cond
		seq := s.seq
		s.mu.Unlock()
		if len(out) > 0 {
			return out, seq, false
		}
		remain := time.Until(deadline)
		if remain <= 0 {
			return nil, seq, true
		}
		select {
		case <-ch:
		case <-time.After(remain):
			return nil, seq, true
		}
	}
}
func (s *Store) Speaking() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneSpeakingLocked(time.Now().UTC())
	return len(s.speaking) > 0
}

var ApproveChoices = []string{"approve_once", "approve_session", "approve_always", "approve_limited_1h", "approve_limited_uses"}
var DenyChoices = []string{"deny_once", "deny_always", "deny_pause", "ask_later"}

func ValidChoice(c string, rememberable bool) bool {
	for _, x := range append(append([]string{}, ApproveChoices...), DenyChoices...) {
		if x == c {
			if !rememberable && (c == "approve_session" || c == "approve_always" || c == "approve_limited_1h" || c == "approve_limited_uses" || c == "deny_always") {
				return false
			}
			return true
		}
	}
	return false
}

type Artifact struct {
	Name, URL, SHA256 string
	Size              int64
}

var WhisperSidecar = Artifact{Name: "whisper-bin-x64.zip", URL: "https://github.com/ggml-org/whisper.cpp/releases/download/v1.7.6/whisper-bin-x64.zip", SHA256: "0d2eca299c248f965bd0341bcb219db4b433c7f0c0ce2200d4df85765e8156a9"}
var WhisperModel = Artifact{Name: "ggml-tiny-q5_1.bin", URL: "https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-tiny-q5_1.bin", SHA256: "818710568da3ca15689e31a743197b520007872ff9576237bda97bd1b469c3d7", Size: 32152673}

func Verify(r io.Reader, want string) error {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != want {
		return fmt.Errorf("sha256 mismatch got %s want %s", got, want)
	}
	return nil
}
