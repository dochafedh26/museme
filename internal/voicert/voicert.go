// Package voicert: realtime voice events + approval choices + whisper manifest.
//
// v1.2.2 voice latency: every session carries flat latency
// timestamps (speaking/partial/final/heard-ack/ack/reply) plus
// derived *_ms fields, a speaking "prewarm" flag, and an
// intent_hint classified from partial/final transcripts (metadata
// only — never executed here). A repeated final for the same
// session_id is idempotent: Publish returns the original final
// event (same seq, same inbox_id) with deduped=true and appends
// nothing, so a tray retry can never wake Muse twice or enqueue
// a second inbox item for one utterance.
package voicert

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"sync"
	"time"
)

// Latency is the per-session voice timing metadata carried by
// events, /v1/status (voice_latency) and the voice inbox item.
// HeardAckAt is the tray's instant local "Muse heard you" balloon
// (shown before any network/brain round-trip); AckAt is Muse
// acking the inbox item (working); ReplyAt is Muse's reply.
// VoiceLatencyMs is the headline number: speaking->final when
// speaking is known, else partial->final.
type Latency struct {
	InboxID string `json:"inbox_id,omitempty"`
	Deduped bool   `json:"deduped,omitempty"`
	Prewarm bool   `json:"prewarm,omitempty"`
	// Prepare is what Muse may get ready on this event:
	// "prewarm" on speaking, else the intent hint (e.g. "launch"
	// on a partial). Advisory metadata only.
	Prepare    string `json:"prepare,omitempty"`
	IntentHint string `json:"intent_hint,omitempty"`
	IntentApp  string `json:"intent_app,omitempty"`
	// IntentTarget is the spoken launch target for a launch hint
	// (e.g. "facebook" from a partial "open face…"). Hint only:
	// Muse still interprets the transcript and every action
	// still hits its consent gate.
	IntentTarget      string     `json:"intent_target,omitempty"`
	SpeakingAt        *time.Time `json:"speaking_at,omitempty"`
	PartialAt         *time.Time `json:"partial_at,omitempty"`
	FinalAt           *time.Time `json:"final_at,omitempty"`
	HeardAckAt        *time.Time `json:"heard_ack_at,omitempty"`
	AckAt             *time.Time `json:"ack_at,omitempty"`
	ReplyAt           *time.Time `json:"reply_at,omitempty"`
	VoiceLatencyMs    int64      `json:"voice_latency_ms,omitempty"`
	SpeakingToFinalMs int64      `json:"speaking_to_final_ms,omitempty"`
	PartialToFinalMs  int64      `json:"partial_to_final_ms,omitempty"`
	FinalToHeardAckMs int64      `json:"final_to_heard_ack_ms,omitempty"`
	FinalToAckMs      int64      `json:"final_to_ack_ms,omitempty"`
	FinalToReplyMs    int64      `json:"final_to_reply_ms,omitempty"`
	SpeakingToReplyMs int64      `json:"speaking_to_reply_ms,omitempty"`
}

func cloneTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

func cloneLatency(l Latency) Latency {
	l.SpeakingAt = cloneTime(l.SpeakingAt)
	l.PartialAt = cloneTime(l.PartialAt)
	l.FinalAt = cloneTime(l.FinalAt)
	l.HeardAckAt = cloneTime(l.HeardAckAt)
	l.AckAt = cloneTime(l.AckAt)
	l.ReplyAt = cloneTime(l.ReplyAt)
	return l
}

func msBetween(from, to *time.Time) int64 {
	if from == nil || to == nil {
		return 0
	}
	ms := to.Sub(*from).Milliseconds()
	if ms < 0 {
		return 0
	}
	return ms
}

// ComputeLatency (re)derives the *_ms fields from the timestamps.
func ComputeLatency(l *Latency) {
	l.SpeakingToFinalMs = msBetween(l.SpeakingAt, l.FinalAt)
	l.PartialToFinalMs = msBetween(l.PartialAt, l.FinalAt)
	l.FinalToHeardAckMs = msBetween(l.FinalAt, l.HeardAckAt)
	l.FinalToAckMs = msBetween(l.FinalAt, l.AckAt)
	l.FinalToReplyMs = msBetween(l.FinalAt, l.ReplyAt)
	l.SpeakingToReplyMs = msBetween(l.SpeakingAt, l.ReplyAt)
	l.VoiceLatencyMs = l.SpeakingToFinalMs
	if l.VoiceLatencyMs == 0 {
		l.VoiceLatencyMs = l.PartialToFinalMs
	}
}

type Event struct {
	Seq        int64     `json:"seq"`
	Type       string    `json:"type"` // speaking|partial|final|cancelled|heartbeat
	SessionID  string    `json:"session_id"`
	Transcript string    `json:"transcript,omitempty"`
	Language   string    `json:"language,omitempty"`
	Source     string    `json:"source,omitempty"`
	At         time.Time `json:"at"`
	Latency
}

type session struct {
	latency Latency
	final   *Event // original final event, for idempotent repeats
	updated time.Time
}

type Store struct {
	mu       sync.Mutex
	cond     chan struct{}
	seq      int64
	events   []Event
	speaking map[string]time.Time // session -> speaking since
	sessions map[string]*session
	lastID   string // most recently touched session (for status)
}

// SpeakingTimeout bounds a speaking session. Push-to-talk caps at
// ~10 s; if the tray dies or capture fails without publishing
// final/cancelled, the speaking flag must not stick forever
// (live bug VM-MEDEV: mic failure left voice_speaking=true).
const SpeakingTimeout = 30 * time.Second

// sessionRetention bounds dedupe/latency memory: a repeated final
// is idempotent for as long as the inbox item could live (30 min).
const sessionRetention = 30 * time.Minute

func NewStore() *Store {
	return &Store{
		cond: make(chan struct{}), speaking: map[string]time.Time{},
		sessions: map[string]*session{},
	}
}

// pruneSpeakingLocked drops stale speaking sessions. Caller holds mu.
func (s *Store) pruneSpeakingLocked(now time.Time) {
	for id, since := range s.speaking {
		if now.Sub(since) > SpeakingTimeout {
			delete(s.speaking, id)
		}
	}
	for id, sess := range s.sessions {
		if now.Sub(sess.updated) > sessionRetention {
			delete(s.sessions, id)
			if s.lastID == id {
				s.lastID = ""
			}
		}
	}
}

func (s *Store) sessionLocked(id string, now time.Time) *session {
	sess := s.sessions[id]
	if sess == nil {
		sess = &session{}
		s.sessions[id] = sess
	}
	sess.updated = now
	s.lastID = id
	return sess
}

// mergeLatencyLocked folds incoming timing/hint fields into the
// session. First timestamp wins (speaking/partial are the start
// of the utterance, not the latest retry); the freshest non-empty
// intent hint wins so a partial "open face…" refines at final.
func mergeLatencyLocked(sess *session, in Latency) {
	l := &sess.latency
	if in.InboxID != "" {
		l.InboxID = in.InboxID
	}
	if in.Prewarm {
		l.Prewarm = true
	}
	if in.Prepare != "" {
		l.Prepare = in.Prepare
	}
	if in.IntentHint != "" {
		l.IntentHint = in.IntentHint
		l.IntentApp = in.IntentApp
		l.IntentTarget = in.IntentTarget
	}
	if l.SpeakingAt == nil {
		l.SpeakingAt = cloneTime(in.SpeakingAt)
	}
	if l.PartialAt == nil {
		l.PartialAt = cloneTime(in.PartialAt)
	}
	if l.FinalAt == nil {
		l.FinalAt = cloneTime(in.FinalAt)
	}
	if l.HeardAckAt == nil {
		l.HeardAckAt = cloneTime(in.HeardAckAt)
	}
	if l.AckAt == nil {
		l.AckAt = cloneTime(in.AckAt)
	}
	if l.ReplyAt == nil {
		l.ReplyAt = cloneTime(in.ReplyAt)
	}
	ComputeLatency(l)
}

// refreshFinalLocked stamps the stored final event (and its copy
// in the retained log) with the session's current latency, so a
// deduped repeat or a cursor replay shows ack/reply timing too.
func (s *Store) refreshFinalLocked(sess *session) {
	if sess.final == nil {
		return
	}
	sess.final.Latency = cloneLatency(sess.latency)
	for i := range s.events {
		if s.events[i].Seq == sess.final.Seq {
			s.events[i].Latency = cloneLatency(sess.latency)
		}
	}
}

func (s *Store) Publish(e Event) Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	s.pruneSpeakingLocked(e.At)
	sess := s.sessionLocked(e.SessionID, e.At)
	// Stamp the phase timestamp from the event itself when the
	// device did not supply a more precise local time.
	at := e.At
	switch e.Type {
	case "speaking":
		e.Prewarm = true // Muse can prewarm before any transcript
		e.Prepare = "prewarm"
		if e.SpeakingAt == nil {
			e.SpeakingAt = &at
		}
		s.speaking[e.SessionID] = *e.SpeakingAt
	case "partial":
		if e.PartialAt == nil {
			e.PartialAt = &at
		}
	case "final":
		if e.FinalAt == nil {
			e.FinalAt = &at
		}
		delete(s.speaking, e.SessionID)
	case "cancelled":
		delete(s.speaking, e.SessionID)
	}
	if e.IntentHint != "" {
		e.Prepare = e.IntentHint
	}
	mergeLatencyLocked(sess, e.Latency)

	// Idempotent final: same session_id, same event, same inbox
	// id, deduped=true, nothing appended, nobody re-woken. A
	// repeat that finally carries an inbox_id (first attempt's
	// enqueue failed) binds it onto the original event.
	if e.Type == "final" && sess.final != nil {
		s.refreshFinalLocked(sess)
		dup := *sess.final
		dup.Latency = cloneLatency(sess.latency)
		dup.Deduped = true
		return dup
	}

	s.seq++
	e.Seq = s.seq
	e.Latency = cloneLatency(sess.latency)
	s.events = append(s.events, e)
	if len(s.events) > 200 {
		s.events = s.events[len(s.events)-200:]
	}
	if e.Type == "final" {
		cp := e
		sess.final = &cp
	}
	close(s.cond)
	s.cond = make(chan struct{})
	return e
}

// Final returns the original final event for a session, if any.
// The agent uses it to skip re-enqueueing on a repeated final
// even after the inbox item was replied to / cancelled /
// delivered (a retry must never resurrect an utterance).
func (s *Store) Final(sessionID string) (Event, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneSpeakingLocked(time.Now().UTC())
	sess := s.sessions[sessionID]
	if sess == nil || sess.final == nil {
		return Event{}, false
	}
	ev := *sess.final
	ev.Latency = cloneLatency(sess.latency)
	return ev, true
}

// Timing returns the session's current latency snapshot.
func (s *Store) Timing(sessionID string) Latency {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess := s.sessions[sessionID]; sess != nil {
		return cloneLatency(sess.latency)
	}
	return Latency{}
}

// LastLatency returns the most recently touched session's latency
// (for /v1/status and /v1/voice/wait).
func (s *Store) LastLatency() (sessionID string, l Latency, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneSpeakingLocked(time.Now().UTC())
	sess := s.sessions[s.lastID]
	if sess == nil {
		return "", Latency{}, false
	}
	return s.lastID, cloneLatency(sess.latency), true
}

// MarkInbox binds an inbox id onto a session (direct inbox post
// racing the final event, or a recovered enqueue).
func (s *Store) MarkInbox(sessionID, inboxID string) {
	if sessionID == "" || inboxID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessionLocked(sessionID, time.Now().UTC())
	sess.latency.InboxID = inboxID
	ComputeLatency(&sess.latency)
	s.refreshFinalLocked(sess)
}

// MarkAck stamps Muse's ack (working) time on the session.
func (s *Store) MarkAck(sessionID string, at time.Time) {
	s.mark(sessionID, at, true)
}

// MarkReply stamps Muse's reply time on the session.
func (s *Store) MarkReply(sessionID string, at time.Time) {
	s.mark(sessionID, at, false)
}

func (s *Store) mark(sessionID string, at time.Time, ack bool) {
	if sessionID == "" {
		return
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessionLocked(sessionID, at)
	if ack {
		if sess.latency.AckAt == nil {
			sess.latency.AckAt = &at
		}
	} else if sess.latency.ReplyAt == nil {
		sess.latency.ReplyAt = &at
	}
	ComputeLatency(&sess.latency)
	s.refreshFinalLocked(sess)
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
