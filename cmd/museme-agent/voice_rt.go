package main

// Realtime voice sessions (speaking/partial/final/cancelled) +
// v1.2.2 latency. The final event is the SINGLE enqueue into the
// voice inbox: the tray no longer also POSTs /v1/voice/inbox
// (that double-enqueued every utterance). Enqueue and the final
// event are both idempotent by session_id, so a repeated final
// returns the same inbox id and the same event with
// deduped=true. Local fast-path finals (status/pause/stop,
// executed on the tray) and empty finals never enqueue.
//
// speaking carries prewarm=true so Muse can wake/prepare before
// any transcript exists; partial/final carry a prepare-only
// intent_hint (e.g. launch/facebook from "open face…") classified
// here — metadata only, never executed, consent gates unchanged.

import (
	"encoding/json"
	"museme/internal/voice"
	"museme/internal/voicert"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

var rtOnce sync.Once
var rtStore *voicert.Store

func voiceRT() *voicert.Store { rtOnce.Do(func() { rtStore = voicert.NewStore() }); return rtStore }

type voiceSessionReq struct {
	SessionID    string     `json:"session_id"`
	Transcript   string     `json:"transcript"`
	Language     string     `json:"language"`
	Source       string     `json:"source"`
	Confidence   *float64   `json:"confidence"`
	FastPath     bool       `json:"fast_path"`
	Prewarm      bool       `json:"prewarm"`
	SpeakingAt   *time.Time `json:"speaking_at"`
	PartialAt    *time.Time `json:"partial_at"`
	FinalAt      *time.Time `json:"final_at"`
	HeardAckAt   *time.Time `json:"heard_ack_at"`
	IntentHint   string     `json:"intent_hint"`
	IntentApp    string     `json:"intent_app"`
	IntentTarget string     `json:"intent_target"`
}

// sanitizeVoiceTime accepts a device-supplied timestamp only when
// it is plausibly from this utterance (tray and agent share a
// machine, so this is a sanity bound, not clock trust): at most
// 10 minutes old, at most 2 minutes in the future. Otherwise the
// agent's own receipt time is used by the caller/store.
func sanitizeVoiceTime(t *time.Time, now time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	if t.Before(now.Add(-10*time.Minute)) || t.After(now.Add(2*time.Minute)) {
		return nil
	}
	cp := t.UTC()
	return &cp
}

// applyIntentHint classifies transcript into timing when the
// classifier finds a hint; a device-supplied hint is kept only
// when classification finds nothing. Hint fields are length-
// capped metadata, never an execution instruction.
func applyIntentHint(transcript string, timing *voiceTiming) {
	if hint := voice.IntentHint(transcript); hint.Kind != "" {
		timing.IntentHint = hint.Kind
		timing.IntentApp = hint.App
		timing.IntentTarget = hint.Target
	}
	if len(timing.IntentHint) > 32 {
		timing.IntentHint = timing.IntentHint[:32]
	}
	if len(timing.IntentApp) > 32 {
		timing.IntentApp = timing.IntentApp[:32]
	}
	if r := []rune(timing.IntentTarget); len(r) > 40 {
		timing.IntentTarget = string(r[:40])
	}
}

func (s *Server) handleVoiceSession(kind string) func(http.ResponseWriter, *http.Request, []byte) {
	return func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req voiceSessionReq
		_ = json.Unmarshal(body, &req)
		req.SessionID = strings.TrimSpace(req.SessionID)
		if req.SessionID == "" || len(req.SessionID) > 128 ||
			strings.ContainsAny(req.SessionID, " \t\r\n") {
			writeErr(w, 400, "session_id required")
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
		if kind == "partial" || kind == "final" {
			applyIntentHint(req.Transcript, &timing)
		}
		ev := voicert.Event{
			Type: kind, SessionID: req.SessionID,
			Transcript: req.Transcript, Language: req.Language,
			Source: req.Source, At: now,
		}
		ev.Prewarm = kind == "speaking" || req.Prewarm
		ev.IntentHint = timing.IntentHint
		ev.IntentApp = timing.IntentApp
		ev.IntentTarget = timing.IntentTarget
		ev.SpeakingAt = timing.SpeakingAt
		ev.PartialAt = timing.PartialAt
		ev.FinalAt = timing.FinalAt
		ev.HeardAckAt = timing.HeardAckAt

		if kind != "final" || req.FastPath || strings.TrimSpace(req.Transcript) == "" {
			ev = voiceRT().Publish(ev)
			writeJSON(w, 200, map[string]any{
				"ok": true, "event": ev, "deduped": ev.Deduped,
				"voice_latency_ms": ev.VoiceLatencyMs,
			})
			return
		}

		// Final with a transcript: single enqueue, idempotent by
		// session_id. A repeat whose original final already bound
		// an inbox id returns that id without touching the inbox
		// again — even if the item was replied/cancelled/delivered,
		// a retry never resurrects the utterance.
		if prev, ok := voiceRT().Final(req.SessionID); ok && prev.InboxID != "" {
			ev.InboxID = prev.InboxID
			ev = voiceRT().Publish(ev) // deduped original event
			status := "deduped"
			if it := s.voiceBox().get(prev.InboxID); it != nil {
				status = it.Status
			}
			writeJSON(w, 200, map[string]any{
				"ok": true, "event": ev, "id": prev.InboxID,
				"status": status, "deduped": true,
				"voice_latency_ms": ev.VoiceLatencyMs,
			})
			return
		}
		// Merge speaking/partial timing the store already saw
		// (device may not repeat it on the final).
		seen := voiceRT().Timing(req.SessionID)
		if timing.SpeakingAt == nil {
			timing.SpeakingAt = seen.SpeakingAt
		}
		if timing.PartialAt == nil {
			timing.PartialAt = seen.PartialAt
		}
		if timing.FinalAt == nil {
			finalAt := now
			timing.FinalAt = &finalAt
		}
		confidence := -1.0
		if req.Confidence != nil {
			confidence = *req.Confidence
		}
		it, deduped, err := s.voiceBox().addWithTiming(
			req.Transcript, req.Language, req.Source, confidence,
			req.SessionID, timing)
		if err != nil {
			// Still publish the final so Muse wakes and sees the
			// transcript; the tray's fallback inbox post (same
			// session_id) can recover the enqueue.
			ev = voiceRT().Publish(ev)
			writeJSON(w, 200, map[string]any{
				"ok": true, "event": ev, "deduped": ev.Deduped,
				"inbox_error":      err.Error(),
				"voice_latency_ms": ev.VoiceLatencyMs,
			})
			return
		}
		ev.InboxID = it.ID
		ev.SpeakingAt = it.SpeakingAt
		ev.PartialAt = it.PartialAt
		ev.FinalAt = it.FinalAt
		ev.HeardAckAt = it.HeardAckAt
		ev = voiceRT().Publish(ev)
		writeJSON(w, 200, map[string]any{
			"ok": true, "event": ev, "id": it.ID, "status": it.Status,
			"deduped":          deduped || ev.Deduped,
			"voice_latency_ms": ev.VoiceLatencyMs,
		})
	}
}

func (s *Server) handleVoiceWait(w http.ResponseWriter, r *http.Request, _ []byte) {
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	secs, _ := strconv.Atoi(r.URL.Query().Get("timeout"))
	if secs < 0 {
		secs = 55
	}
	// timeout=0: immediate snapshot (client -after latest probe:
	// after=+inf returns current seq without replay or waiting).
	// Android handleVoiceWait already behaves this way.
	if secs > 120 {
		secs = 120
	}
	ev, seq, timeout := voiceRT().Wait(after, time.Duration(secs)*time.Second)
	if ev == nil {
		ev = []voicert.Event{}
	}
	out := map[string]any{"ok": true, "events": ev, "seq": seq, "timeout": timeout, "speaking": voiceRT().Speaking(), "heartbeat": timeout}
	addVoiceLatencyStatus(out, s)
	writeJSON(w, 200, out)
}

// itemLatency converts an inbox item to the shared latency shape.
func itemLatency(it *voiceItem) voicert.Latency {
	l := voicert.Latency{
		InboxID: it.ID, Prepare: it.IntentHint, IntentHint: it.IntentHint,
		IntentApp: it.IntentApp, IntentTarget: it.IntentTarget,
		SpeakingAt: it.SpeakingAt, PartialAt: it.PartialAt,
		FinalAt: it.FinalAt, HeardAckAt: it.HeardAckAt,
		AckAt: it.AckAt, ReplyAt: it.ReplyAt,
	}
	voicert.ComputeLatency(&l)
	return l
}

func latencyScore(l voicert.Latency) time.Time {
	latest := time.Time{}
	for _, t := range []*time.Time{
		l.SpeakingAt, l.PartialAt, l.FinalAt,
		l.HeardAckAt, l.AckAt, l.ReplyAt,
	} {
		if t != nil && t.After(latest) {
			latest = *t
		}
	}
	return latest
}

// addVoiceLatencyStatus stamps flat voice_* latency fields plus a
// nested voice_latency object onto a status/wait response. The
// freshest of (realtime session, latest inbox item) wins, so
// speaking prewarm shows before any item exists and ack/reply
// show after Muse answers.
func addVoiceLatencyStatus(out map[string]any, s *Server) {
	sessionID, lat, ok := voiceRT().LastLatency()
	if it := s.voiceBox().latest(); it != nil {
		if itemLat := itemLatency(it); !ok ||
			latencyScore(itemLat).After(latencyScore(lat)) {
			sessionID, lat, ok = it.SessionID, itemLat, true
		}
	}
	if !ok {
		return
	}
	out["voice_latency"] = lat
	out["voice_session_id"] = sessionID
	out["voice_latency_ms"] = lat.VoiceLatencyMs
	out["voice_prewarm"] = lat.Prewarm
	out["voice_prepare"] = lat.Prepare
	out["voice_intent_hint"] = lat.IntentHint
	out["voice_intent_app"] = lat.IntentApp
	out["voice_intent_target"] = lat.IntentTarget
	stamp := func(key string, t *time.Time) {
		if t != nil {
			out[key] = t.UTC().Format(time.RFC3339Nano)
		}
	}
	stamp("voice_speaking_at", lat.SpeakingAt)
	stamp("voice_partial_at", lat.PartialAt)
	stamp("voice_final_at", lat.FinalAt)
	stamp("voice_heard_ack_at", lat.HeardAckAt)
	stamp("voice_ack_at", lat.AckAt)
	stamp("voice_reply_at", lat.ReplyAt)
	out["voice_speaking_to_final_ms"] = lat.SpeakingToFinalMs
	out["voice_partial_to_final_ms"] = lat.PartialToFinalMs
	out["voice_final_to_heard_ack_ms"] = lat.FinalToHeardAckMs
	out["voice_final_to_ack_ms"] = lat.FinalToAckMs
	out["voice_final_to_reply_ms"] = lat.FinalToReplyMs
}
