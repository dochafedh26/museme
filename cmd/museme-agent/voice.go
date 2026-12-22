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
// Protocol (Android parity — same shapes on every platform):
//
//	POST /v1/voice/inbox   (tray)   {transcript, language?, confidence?, source?}
//	                                -> {ok, id, status:"pending", expires_at}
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

type voiceItem struct {
	ID         string    `json:"id"`
	Transcript string    `json:"transcript,omitempty"`
	Language   string    `json:"language,omitempty"`
	Confidence float64   `json:"confidence"`
	Source     string    `json:"source"`
	Status     string    `json:"status"`
	Reply      string    `json:"reply,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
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
	return fmt.Sprintf("id=%s source=%s lang=%s transcript_len=%d transcript_sha256=%s",
		it.ID, it.Source, it.Language, utf8.RuneCountInString(it.Transcript),
		hex.EncodeToString(sum[:])[:12])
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
	transcript = strings.TrimSpace(transcript)
	if transcript == "" || utf8.RuneCountInString(transcript) > voiceTextMax {
		return nil, fmt.Errorf("transcript must be 1-%d chars", voiceTextMax)
	}
	if len(language) > 16 {
		return nil, fmt.Errorf("language too long")
	}
	if confidence < -1 || confidence > 1 {
		return nil, fmt.Errorf("confidence must be -1..1")
	}
	if source == "" {
		source = "device"
	}
	if len(source) > 32 {
		return nil, fmt.Errorf("source too long")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sweepLocked()
	if len(v.items) >= voiceInboxMax {
		return nil, fmt.Errorf("voice inbox full (%d); cancel or wait for expiry", voiceInboxMax)
	}
	idBytes := make([]byte, 8)
	_, _ = rand.Read(idBytes)
	now := v.now()
	it := &voiceItem{
		ID: hex.EncodeToString(idBytes), Transcript: transcript,
		Language: language, Confidence: confidence, Source: source,
		Status: voiceStatusPend, CreatedAt: now,
		ExpiresAt: now.Add(voiceInboxTTL),
	}
	v.items[it.ID] = it
	v.order = append(v.order, it.ID)
	v.log("voice_inbox", it, "pending for Muse")
	cp := *it
	return &cp, nil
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
		it.ExpiresAt = v.now().Add(voiceInboxTTL)
		v.log("voice_ack", it, "Muse is working on it")
	}
	cp := *it
	return &cp, nil
}

func (v *voiceInbox) reply(id, text string) error {
	text = strings.TrimSpace(text)
	if text == "" || utf8.RuneCountInString(text) > voiceTextMax {
		return fmt.Errorf("reply must be 1-%d chars", voiceTextMax)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sweepLocked()
	it := v.items[id]
	if it == nil {
		return fmt.Errorf("no such voice request (expired or cancelled)")
	}
	if it.Status == voiceStatusRepl {
		return fmt.Errorf("voice request already answered")
	}
	// Transcript is deleted the moment Muse answers; only the
	// reply is held, until device delivery or expiry.
	detail := voiceAuditDetail(it)
	it.Transcript = ""
	it.Reply = text
	it.Status = voiceStatusRepl
	it.ExpiresAt = v.now().Add(voiceInboxTTL)
	if v.audit != nil {
		sum := sha256.Sum256([]byte(text))
		v.audit("voice_reply", detail+fmt.Sprintf(" reply_len=%d reply_sha256=%s",
			utf8.RuneCountInString(text), hex.EncodeToString(sum[:])[:12]),
			"reply waiting for device")
	}
	return nil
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
	Transcript string  `json:"transcript"`
	Language   string  `json:"language"`
	Confidence float64 `json:"confidence"`
	Source     string  `json:"source"`
}

// handleVoiceInboxPost is tray-role only: the device that recorded
// the utterance. The paired client can never inject voice requests.
func (s *Server) handleVoiceInboxPost(w http.ResponseWriter, r *http.Request, body []byte) {
	var req voiceInboxReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	it, err := s.voiceBox().add(req.Transcript, req.Language, req.Source, req.Confidence)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "id": it.ID, "status": it.Status,
		"expires_at": it.ExpiresAt.UTC().Format(time.RFC3339),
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
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "id": it.ID, "status": it.Status, "item": it,
	})
}

func (s *Server) handleVoiceReply(w http.ResponseWriter, r *http.Request, body []byte) {
	var req voiceIDReq
	if err := json.Unmarshal(body, &req); err != nil || req.ID == "" {
		writeErr(w, http.StatusBadRequest, "bad json: id and text required")
		return
	}
	if err := s.voiceBox().reply(req.ID, req.Text); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "id": req.ID, "status": voiceStatusRepl,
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
