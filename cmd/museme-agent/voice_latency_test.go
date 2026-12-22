package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// v1.2.2 voice latency: final is the single enqueue, idempotent
// by session_id; latency timestamps + intent hint ride the
// event, the inbox item and /v1/status; ack/reply stamp through.
func TestVoiceFinalSingleEnqueueDedupeLatency(t *testing.T) {
	s := gateTestServer(t)
	base := time.Now().UTC().Add(-8 * time.Second)
	ts := func(d time.Duration) string {
		return base.Add(d).Format(time.RFC3339Nano)
	}
	session := func(kind, body string) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		s.handleVoiceSession(kind)(rec,
			httptest.NewRequest("POST", "/v1/voice/session/"+kind, nil),
			[]byte(body))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s HTTP %d: %s", kind, rec.Code, rec.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// Speaking prewarm: no transcript yet, Muse can wake/prepare.
	out := session("speaking", `{"session_id":"lat-test-1","source":"windows-tray","prewarm":true,"speaking_at":"`+ts(0)+`"}`)
	ev, _ := out["event"].(map[string]any)
	if ev["prewarm"] != true || ev["speaking_at"] == nil {
		t.Fatalf("speaking event missing prewarm/speaking_at: %v", ev)
	}
	// Partial intent prepare: launch hint, nothing executed.
	out = session("partial", `{"session_id":"lat-test-1","transcript":"open face","source":"windows-tray","partial_at":"`+ts(2*time.Second)+`"}`)
	ev, _ = out["event"].(map[string]any)
	if ev["intent_hint"] != "launch" || ev["intent_target"] != "face" {
		t.Fatalf("partial intent hint: %v", ev)
	}
	if p, _, _ := s.voiceBox().counts(); p != 0 {
		t.Fatalf("partial enqueued %d items, want 0", p)
	}

	finalBody := `{"session_id":"lat-test-1","transcript":"open facebook app","language":"en","source":"windows-tray","confidence":-1,` +
		`"speaking_at":"` + ts(0) + `","partial_at":"` + ts(2*time.Second) +
		`","final_at":"` + ts(5*time.Second) + `","heard_ack_at":"` + ts(5*time.Second+100*time.Millisecond) + `"}`
	out = session("final", finalBody)
	id, _ := out["id"].(string)
	ev, _ = out["event"].(map[string]any)
	if id == "" || out["deduped"] != false || ev["inbox_id"] != id {
		t.Fatalf("final enqueue: %v", out)
	}
	if out["voice_latency_ms"] != float64(5000) ||
		ev["intent_hint"] != "launch" || ev["intent_target"] != "facebook" ||
		ev["final_to_heard_ack_ms"] != float64(100) {
		t.Fatalf("final latency/hint: %v", out)
	}
	finalSeq := ev["seq"]

	// Repeated final: same id, same event seq, deduped, still one item.
	out = session("final", finalBody)
	ev, _ = out["event"].(map[string]any)
	if out["id"] != id || out["deduped"] != true || ev["seq"] != finalSeq ||
		ev["deduped"] != true {
		t.Fatalf("repeat final not idempotent: %v", out)
	}
	if p, w, r := s.voiceBox().counts(); p != 1 || w+r != 0 {
		t.Fatalf("duplicate enqueue p=%d w=%d r=%d", p, w, r)
	}

	// Tray fallback inbox post with same session_id: same id.
	rec := httptest.NewRecorder()
	s.handleVoiceInboxPost(rec, httptest.NewRequest("POST", "/v1/voice/inbox", nil),
		[]byte(`{"transcript":"open facebook app","language":"en","confidence":-1,"source":"windows-tray","session_id":"lat-test-1"}`))
	var posted map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &posted)
	if rec.Code != http.StatusOK || posted["id"] != id || posted["deduped"] != true {
		t.Fatalf("fallback inbox post: HTTP %d %v", rec.Code, posted)
	}
	if p, _, _ := s.voiceBox().counts(); p != 1 {
		t.Fatalf("fallback double-enqueued p=%d", p)
	}

	// Inbox item carries session + latency + hint.
	pending := s.voiceBox().pending()
	if len(pending) != 1 || pending[0].SessionID != "lat-test-1" ||
		pending[0].SpeakingAt == nil || pending[0].PartialAt == nil ||
		pending[0].FinalAt == nil || pending[0].HeardAckAt == nil ||
		pending[0].VoiceLatencyMs != 5000 ||
		pending[0].IntentHint != "launch" {
		t.Fatalf("inbox item latency: %+v", pending)
	}

	// Status exposes flat + nested latency.
	rec = httptest.NewRecorder()
	s.handleStatus(rec, httptest.NewRequest("GET", "/v1/status", nil), nil)
	var status map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &status)
	if status["voice_latency_ms"] != float64(5000) ||
		status["voice_session_id"] != "lat-test-1" ||
		status["voice_intent_hint"] != "launch" ||
		status["voice_speaking_at"] == nil ||
		status["voice_final_at"] == nil ||
		status["voice_heard_ack_at"] == nil ||
		status["voice_latency"] == nil {
		t.Fatalf("status latency: %v", status)
	}

	// Ack + reply stamp item and status.
	body, _ := json.Marshal(map[string]any{"id": id})
	rec = httptest.NewRecorder()
	s.handleVoiceAck(rec, httptest.NewRequest("POST", "/v1/voice/ack", nil), body)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ack_at") {
		t.Fatalf("ack HTTP %d: %s", rec.Code, rec.Body)
	}
	body, _ = json.Marshal(map[string]any{"id": id, "text": "Opening Facebook."})
	rec = httptest.NewRecorder()
	s.handleVoiceReply(rec, httptest.NewRequest("POST", "/v1/voice/reply", nil), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("reply HTTP %d: %s", rec.Code, rec.Body)
	}
	it := s.voiceBox().get(id)
	if it == nil || it.AckAt == nil || it.ReplyAt == nil ||
		it.FinalToAckMs <= 0 || it.FinalToReplyMs < it.FinalToAckMs {
		t.Fatalf("ack/reply stamps: %+v", it)
	}
	rec = httptest.NewRecorder()
	s.handleStatus(rec, httptest.NewRequest("GET", "/v1/status", nil), nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &status)
	if status["voice_ack_at"] == nil || status["voice_reply_at"] == nil {
		t.Fatalf("status ack/reply latency: %v", status)
	}

	// Repeat final after reply: same id, no resurrection.
	out = session("final", finalBody)
	if out["id"] != id || out["deduped"] != true {
		t.Fatalf("post-reply repeat final: %v", out)
	}
	if p, w, r := s.voiceBox().counts(); p+w != 0 || r != 1 {
		t.Fatalf("post-reply repeat resurrected p=%d w=%d r=%d", p, w, r)
	}
}

// Fast-path and empty finals are terminal events only: they must
// never enqueue for Muse (the tray already executed / heard
// nothing).
func TestVoiceFastPathAndEmptyFinalDoNotEnqueue(t *testing.T) {
	s := gateTestServer(t)
	for _, tc := range []struct{ session, body string }{
		{"lat-fast-1", `{"session_id":"lat-fast-1","transcript":"status","source":"windows-tray","fast_path":true}`},
		{"lat-empty-1", `{"session_id":"lat-empty-1","transcript":"","source":"windows-tray"}`},
	} {
		rec := httptest.NewRecorder()
		s.handleVoiceSession("final")(rec,
			httptest.NewRequest("POST", "/v1/voice/session/final", nil),
			[]byte(tc.body))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s HTTP %d: %s", tc.session, rec.Code, rec.Body)
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if _, hasID := out["id"]; hasID {
			t.Fatalf("%s enqueued: %v", tc.session, out)
		}
	}
	if p, w, r := s.voiceBox().counts(); p+w+r != 0 {
		t.Fatalf("fast-path/empty enqueued p=%d w=%d r=%d", p, w, r)
	}
}
