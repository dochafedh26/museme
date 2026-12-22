// Voice inbox (v1.2): free-form voice instructions for Muse.
//
// The tray (Windows) or app (Android) records push-to-talk audio,
// transcribes it LOCALLY (whisper sidecar / SAPI / on-device
// recognizer — never cloud), and posts the transcript here. The
// paired Muse polls the inbox, interprets the utterance naturally
// (any language/dialect), acts through the normal MuseME tools —
// every sensitive action still hits its consent gate — and posts a
// reply the device shows as a notification.
//
// Voice is never authorization: a transcript saying "approve" is
// just text in the inbox. It cannot decide a consent card, create
// or use an approval rule, elevate, or bypass pause/readonly/roots.
// Only obvious local fast-paths (stop/pause/status) execute on the
// device without Muse; everything else is forwarded, never
// rejected as "unknown command".
//
// Privacy: transcripts live only in agent memory (never on disk),
// expire after 30 minutes in any state, and are deleted on reply,
// cancel, delivery or expiry. Audit records length + SHA-256 only.
//
// v1.2.2 latency: the tray's final session event is the single
// enqueue (it no longer also POSTs /v1/voice/inbox). Enqueue is
// idempotent by session_id — a repeated final, or a fallback
// inbox post carrying the same session_id, returns the same id
// with deduped=true and creates nothing. Items carry flat
// latency timestamps (speaking/partial/final/heard-ack/ack/
// reply) + voice_latency_ms and the prepare-only intent_hint;
// see internal/voicert.
//
// Protocol (Android parity — same shapes on every platform):
//
//	POST /v1/voice/inbox   (tray)   {transcript, language?, confidence?, source?,
//	                                 session_id?, speaking_at?, partial_at?,
//	                                 final_at?, heard_ack_at?}
//	                                -> {ok, id, status:"pending", deduped, expires_at}
//	GET  /v1/voice/inbox   (client) -> {ok, pending:[item...]}
//	POST /v1/voice/ack     (client) {id} -> {ok, id, status:"working", item}
//	POST /v1/voice/reply   (client) {id, text} -> {ok, id, status:"replied"}
//	GET  /v1/voice/replies (tray)   -> {ok, replies:[item...], pending, working}
//	POST /v1/voice/delivered (tray) {id} -> {ok}   (deletes the item)
//	POST /v1/voice/cancel  (tray)   {id} or {all:true} -> {ok, cancelled}
//	GET  /v1/status gains pending_voice / voice_working / voice_replies.
//
// Item: {id, transcript, language, confidence, source, status,
// created_at, expires_at, reply?}. Polling never acks. Ack is
// idempotent while working. Reply deletes the transcript
// immediately; the reply text is held only until the device
// confirms delivery or it expires.
package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	voiceInboxTTL   = 30 * time.Minute
	voiceInboxMax   = 20
	voiceTextMax    = 2000 // runes, transcript and reply
	voiceStatusPend = "pending"
	voiceStatusWork = "working"
	voiceStatusRepl = "replied"
)

// voiceTiming is the device-side latency metadata accepted at
// enqueue. HeardAckAt is the tray's instant local "Muse heard
// you" balloon, shown before any network round-trip.
type voiceTiming struct {
	SpeakingAt   *time.Time
	PartialAt    *time.Time
	FinalAt      *time.Time
	HeardAckAt   *time.Time
	IntentHint   string
	IntentApp    string
	IntentTarget string
}

type voiceItem struct {
	ID         string    `json:"id"`
	SessionID  string    `json:"session_id,omitempty"`
	Transcript string    `json:"transcript,omitempty"`
	Language   string    `json:"language,omitempty"`
	Confidence float64   `json:"confidence"`
	Source     string    `json:"source"`
	Status     string    `json:"status"`
	Reply      string    `json:"reply,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	// Latency timestamps + derived ms (v1.2.2). AckAt = Muse
	// acked (working); ReplyAt = Muse replied.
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
	IntentHint        string     `json:"intent_hint,omitempty"`
	IntentApp         string     `json:"intent_app,omitempty"`
	IntentTarget      string     `json:"intent_target,omitempty"`
	// Deduped is set only on the copy returned for an idempotent
	// repeat enqueue (same session_id); never stored true.
	Deduped bool `json:"deduped,omitempty"`
}

func cloneVoiceTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

func voiceMsBetween(from, to *time.Time) int64 {
	if from == nil || to == nil {
		return 0
	}
	if ms := to.Sub(*from).Milliseconds(); ms > 0 {
		return ms
	}
	return 0
}

// computeVoiceLatency derives the *_ms fields. VoiceLatencyMs is
// speaking->final, else partial->final.
func computeVoiceLatency(it *voiceItem) {
	it.SpeakingToFinalMs = voiceMsBetween(it.SpeakingAt, it.FinalAt)
	it.PartialToFinalMs = voiceMsBetween(it.PartialAt, it.FinalAt)
	it.FinalToHeardAckMs = voiceMsBetween(it.FinalAt, it.HeardAckAt)
	it.FinalToAckMs = voiceMsBetween(it.FinalAt, it.AckAt)
	it.FinalToReplyMs = voiceMsBetween(it.FinalAt, it.ReplyAt)
	it.SpeakingToReplyMs = voiceMsBetween(it.SpeakingAt, it.ReplyAt)
	it.VoiceLatencyMs = it.SpeakingToFinalMs
	if it.VoiceLatencyMs == 0 {
		it.VoiceLatencyMs = it.PartialToFinalMs
	}
}

type voiceInbox struct {
	mu    sync.Mutex
	items map[string]*voiceItem
	order []string
	now   func() time.Time
	audit func(event, detail, result string)
}

func newVoiceInbox(audit func(event, detail, result string)) *voiceInbox {
	return &voiceInbox{
		items: map[string]*voiceItem{}, now: time.Now, audit: audit,
	}
}

func voiceAuditDetail(it *voiceItem) string {
	sum := sha256.Sum256([]byte(it.Transcript))
	return fmt.Sprintf("id=%s session_id=%s source=%s lang=%s transcript_len=%d transcript_sha256=%s voice_latency_ms=%d intent_hint=%s",
		it.ID, it.SessionID, it.Source, it.Language, utf8.RuneCountInString(it.Transcript),
		hex.EncodeToString(sum[:])[:12], it.VoiceLatencyMs, it.IntentHint)
}

func (v *voiceInbox) log(event string, it *voiceItem, result string) {
	if v.audit != nil {
		v.audit(event, voiceAuditDetail(it), result)
	}
}

// sweepLocked deletes expired items in any state, audited.
func (v *voiceInbox) sweepLocked() {
	now := v.now()
	kept := v.order[:0]
	for _, id := range v.order {
		it := v.items[id]
		if it == nil {
			continue
		}
		if !now.Before(it.ExpiresAt) {
			v.log("voice_expired", it, "expired in state "+it.Status+"; deleted")
			delete(v.items, id)
			continue
		}
		kept = append(kept, id)
	}
	v.order = kept
}

func (v *voiceInbox) add(transcript, language, source string, confidence float64) (*voiceItem, error) {
	it, _, err := v.addWithTiming(transcript, language, source, confidence, "", voiceTiming{})
	return it, err
}

// addWithTiming enqueues once per session_id: a repeat (tray
// final retry, or the tray's fallback inbox post after a lost
// final response) returns the existing item with deduped=true —
// same id, no second item, no second audit line — in any state,
// including replied. An empty session_id never dedupes (legacy
// direct posts). The dedupe check runs before the full check so
// a repeat still succeeds when the inbox is full.
func (v *voiceInbox) addWithTiming(transcript, language, source string, confidence float64, sessionID string, timing voiceTiming) (*voiceItem, bool, error) {
	transcript = strings.TrimSpace(transcript)
	if transcript == "" || utf8.RuneCountInString(transcript) > voiceTextMax {
		return nil, false, fmt.Errorf("transcript must be 1-%d chars", voiceTextMax)
	}
	if len(language) > 16 {
		return nil, false, fmt.Errorf("language too long")
	}
	if confidence < -1 || confidence > 1 {
		return nil, false, fmt.Errorf("confidence must be -1..1")
	}
	if source == "" {
		source = "device"
	}
	if len(source) > 32 {
		return nil, false, fmt.Errorf("source too long")
	}
	sessionID = strings.TrimSpace(sessionID)
	if len(sessionID) > 128 || strings.ContainsAny(sessionID, " \t\r\n") {
		return nil, false, fmt.Errorf("session_id too long or invalid")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sweepLocked()
	if sessionID != "" {
		for _, id := range v.order {
			if it := v.items[id]; it != nil && it.SessionID == sessionID {
				cp := *it
				cp.Deduped = true
				return &cp, true, nil
			}
		}
	}
	if len(v.items) >= voiceInboxMax {
		return nil, false, fmt.Errorf("voice inbox full (%d); cancel or wait for expiry", voiceInboxMax)
	}
	idBytes := make([]byte, 8)
	_, _ = rand.Read(idBytes)
	now := v.now()
	it := &voiceItem{
		ID: hex.EncodeToString(idBytes), SessionID: sessionID,
		Transcript: transcript,
		Language:   language, Confidence: confidence, Source: source,
		Status: voiceStatusPend, CreatedAt: now,
		ExpiresAt:    now.Add(voiceInboxTTL),
		SpeakingAt:   cloneVoiceTime(timing.SpeakingAt),
		PartialAt:    cloneVoiceTime(timing.PartialAt),
		FinalAt:      cloneVoiceTime(timing.FinalAt),
		HeardAckAt:   cloneVoiceTime(timing.HeardAckAt),
		IntentHint:   timing.IntentHint,
		IntentApp:    timing.IntentApp,
		IntentTarget: timing.IntentTarget,
	}
	if it.FinalAt == nil {
		finalAt := now
		it.FinalAt = &finalAt
	}
	computeVoiceLatency(it)
	v.items[it.ID] = it
	v.order = append(v.order, it.ID)
	v.log("voice_inbox", it, "pending for Muse")
	cp := *it
	return &cp, false, nil
}

// get returns a snapshot of one item, or nil.
func (v *voiceInbox) get(id string) *voiceItem {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sweepLocked()
	it := v.items[id]
	if it == nil {
		return nil
	}
	cp := *it
	return &cp
}

// latest returns the most recently enqueued item, or nil (status
// latency fallback for direct inbox posts with no session events).
func (v *voiceInbox) latest() *voiceItem {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sweepLocked()
	for i := len(v.order) - 1; i >= 0; i-- {
		if it := v.items[v.order[i]]; it != nil {
			cp := *it
			return &cp
		}
	}
	return nil
}

// pending returns items awaiting Muse (pending + working, so a
// restarted Muse can recover an acked-but-unanswered request).
func (v *voiceInbox) pending() []voiceItem {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sweepLocked()
	out := []voiceItem{}
	for _, id := range v.order {
		if it := v.items[id]; it != nil && it.Status != voiceStatusRepl {
			out = append(out, *it)
		}
	}
	return out
}

func (v *voiceInbox) ack(id string) (*voiceItem, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sweepLocked()
	it := v.items[id]
	if it == nil {
		return nil, fmt.Errorf("no such voice request (expired, cancelled or already answered)")
	}
	if it.Status == voiceStatusRepl {
		return nil, fmt.Errorf("voice request already answered")
	}
	if it.Status == voiceStatusPend {
		it.Status = voiceStatusWork
		now := v.now()
		it.ExpiresAt = now.Add(voiceInboxTTL)
		if it.AckAt == nil {
			it.AckAt = &now
			computeVoiceLatency(it)
		}
		v.log("voice_ack", it, "Muse is working on it")
	}
	cp := *it
	return &cp, nil
}

func (v *voiceInbox) reply(id, text string) error {
	_, err := v.replyWithItem(id, text)
	return err
}

// replyWithItem is reply plus the stamped item snapshot (session
// id + reply latency) for the handler/status.
func (v *voiceInbox) replyWithItem(id, text string) (*voiceItem, error) {
	text = strings.TrimSpace(text)
	if text == "" || utf8.RuneCountInString(text) > voiceTextMax {
		return nil, fmt.Errorf("reply must be 1-%d chars", voiceTextMax)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sweepLocked()
	it := v.items[id]
	if it == nil {
		return nil, fmt.Errorf("no such voice request (expired or cancelled)")
	}
	if it.Status == voiceStatusRepl {
		return nil, fmt.Errorf("voice request already answered")
	}
	// Transcript is deleted the moment Muse answers; only the
	// reply is held, until device delivery or expiry.
	detail := voiceAuditDetail(it)
	it.Transcript = ""
	it.Reply = text
	it.Status = voiceStatusRepl
	now := v.now()
	it.ExpiresAt = now.Add(voiceInboxTTL)
	if it.ReplyAt == nil {
		it.ReplyAt = &now
		computeVoiceLatency(it)
	}
	if v.audit != nil {
		sum := sha256.Sum256([]byte(text))
		v.audit("voice_reply", detail+fmt.Sprintf(" reply_len=%d reply_sha256=%s final_to_reply_ms=%d",
			utf8.RuneCountInString(text), hex.EncodeToString(sum[:])[:12],
			it.FinalToReplyMs),
			"reply waiting for device")
	}
	cp := *it
	return &cp, nil
}

// replies returns undelivered replies plus queue counts for the
// device's waiting/working indicator.
func (v *voiceInbox) replies() (replies []voiceItem, pending, working int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sweepLocked()
	replies = []voiceItem{}
	for _, id := range v.order {
		it := v.items[id]
		if it == nil {
			continue
		}
		switch it.Status {
		case voiceStatusPend:
			pending++
		case voiceStatusWork:
			working++
		case voiceStatusRepl:
			cp := *it
			cp.Transcript = ""
			replies = append(replies, cp)
		}
	}
	return replies, pending, working
}

func (v *voiceInbox) delivered(id string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sweepLocked()
	it := v.items[id]
	if it == nil || it.Status != voiceStatusRepl {
		return false
	}
	v.log("voice_delivered", it, "reply shown on device; deleted")
	delete(v.items, id)
	return true
}

func (v *voiceInbox) cancel(id string, all bool) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sweepLocked()
	n := 0
	for _, itemID := range append([]string{}, v.order...) {
		it := v.items[itemID]
		if it == nil || it.Status == voiceStatusRepl {
			continue
		}
		if all || itemID == id {
			v.log("voice_cancelled", it, "cancelled on device; deleted")
			delete(v.items, itemID)
			n++
		}
	}
	return n
}

func (v *voiceInbox) counts() (pending, working, replies int) {
	_, pending, working = v.replies()
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, it := range v.items {
		if it.Status == voiceStatusRepl {
			replies++
		}
	}
	return pending, working, replies
}

// --- HTTP handlers ------------------------------------------------------------

func (s *Server) voiceBox() *voiceInbox {
	s.voiceOnce.Do(func() { s.voiceStore = newVoiceInbox(s.auditLog) })
	return s.voiceStore
}

type voiceInboxReq struct {
	Transcript   string     `json:"transcript"`
	Language     string     `json:"language"`
	Confidence   float64    `json:"confidence"`
	Source       string     `json:"source"`
	SessionID    string     `json:"session_id"`
	SpeakingAt   *time.Time `json:"speaking_at"`
	PartialAt    *time.Time `json:"partial_at"`
	FinalAt      *time.Time `json:"final_at"`
	HeardAckAt   *time.Time `json:"heard_ack_at"`
	IntentHint   string     `json:"intent_hint"`
	IntentApp    string     `json:"intent_app"`
	IntentTarget string     `json:"intent_target"`
}

// handleVoiceInboxPost is tray-role only: the device that recorded
// the utterance. The paired client can never inject voice requests.
// With a session_id this is idempotent with the final session
// event's enqueue (same id, deduped=true) — the tray only uses it
// as a fallback when the final response was lost.
func (s *Server) handleVoiceInboxPost(w http.ResponseWriter, r *http.Request, body []byte) {
	var req voiceInboxReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	now := time.Now().UTC()
	timing := voiceTiming{
		SpeakingAt:   sanitizeVoiceTime(req.SpeakingAt, now),
		PartialAt:    sanitizeVoiceTime(req.PartialAt, now),
		FinalAt:      sanitizeVoiceTime(req.FinalAt, now),
		HeardAckAt:   sanitizeVoiceTime(req.HeardAckAt, now),
		IntentHint:   req.IntentHint,
		IntentApp:    req.IntentApp,
		IntentTarget: req.IntentTarget,
	}
	applyIntentHint(req.Transcript, &timing)
	it, deduped, err := s.voiceBox().addWithTiming(
		req.Transcript, req.Language, req.Source, req.Confidence,
		req.SessionID, timing)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if it.SessionID != "" {
		voiceRT().MarkInbox(it.SessionID, it.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "id": it.ID, "status": it.Status,
		"session_id": it.SessionID, "deduped": deduped,
		"voice_latency_ms": it.VoiceLatencyMs,
		"expires_at":       it.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleVoiceInboxList(w http.ResponseWriter, r *http.Request, _ []byte) {
	pending := s.voiceBox().pending()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "pending": pending, "pending_voice": len(pending),
	})
}

type voiceIDReq struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	All  bool   `json:"all"`
}

func (s *Server) handleVoiceAck(w http.ResponseWriter, r *http.Request, body []byte) {
	var req voiceIDReq
	if err := json.Unmarshal(body, &req); err != nil || req.ID == "" {
		writeErr(w, http.StatusBadRequest, "bad json: id required")
		return
	}
	it, err := s.voiceBox().ack(req.ID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if it.AckAt != nil {
		voiceRT().MarkAck(it.SessionID, *it.AckAt)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "id": it.ID, "status": it.Status, "item": it,
		"voice_latency_ms": it.VoiceLatencyMs,
		"final_to_ack_ms":  it.FinalToAckMs,
	})
}

func (s *Server) handleVoiceReply(w http.ResponseWriter, r *http.Request, body []byte) {
	var req voiceIDReq
	if err := json.Unmarshal(body, &req); err != nil || req.ID == "" {
		writeErr(w, http.StatusBadRequest, "bad json: id and text required")
		return
	}
	it, err := s.voiceBox().replyWithItem(req.ID, req.Text)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if it.ReplyAt != nil {
		voiceRT().MarkReply(it.SessionID, *it.ReplyAt)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "id": req.ID, "status": voiceStatusRepl,
		"session_id":        it.SessionID,
		"voice_latency_ms":  it.VoiceLatencyMs,
		"final_to_reply_ms": it.FinalToReplyMs,
	})
}

func (s *Server) handleVoiceReplies(w http.ResponseWriter, r *http.Request, _ []byte) {
	replies, pending, working := s.voiceBox().replies()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "replies": replies,
		"pending_voice": pending, "voice_working": working,
	})
}

func (s *Server) handleVoiceDelivered(w http.ResponseWriter, r *http.Request, body []byte) {
	var req voiceIDReq
	if err := json.Unmarshal(body, &req); err != nil || req.ID == "" {
		writeErr(w, http.StatusBadRequest, "bad json: id required")
		return
	}
	if !s.voiceBox().delivered(req.ID) {
		writeErr(w, http.StatusNotFound, "no such undelivered reply")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": req.ID})
}

func (s *Server) handleVoiceCancel(w http.ResponseWriter, r *http.Request, body []byte) {
	var req voiceIDReq
	if err := json.Unmarshal(body, &req); err != nil || (!req.All && req.ID == "") {
		writeErr(w, http.StatusBadRequest, "bad json: id or all required")
		return
	}
	n := s.voiceBox().cancel(req.ID, req.All)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cancelled": n})
}
