package main

import (
	"encoding/json"
	"museme/internal/voicert"
	"net/http"
	"strconv"
	"sync"
	"time"
)

var rtOnce sync.Once
var rtStore *voicert.Store

func voiceRT() *voicert.Store { rtOnce.Do(func() { rtStore = voicert.NewStore() }); return rtStore }

type voiceSessionReq struct {
	SessionID  string `json:"session_id"`
	Transcript string `json:"transcript"`
	Language   string `json:"language"`
	Source     string `json:"source"`
}

func (s *Server) handleVoiceSession(kind string) func(http.ResponseWriter, *http.Request, []byte) {
	return func(w http.ResponseWriter, r *http.Request, body []byte) {
		var req voiceSessionReq
		_ = json.Unmarshal(body, &req)
		if req.SessionID == "" {
			writeErr(w, 400, "session_id required")
			return
		}
		ev := voiceRT().Publish(voicert.Event{Type: kind, SessionID: req.SessionID, Transcript: req.Transcript, Language: req.Language, Source: req.Source})
		// final also lands in inbox fallback (existing ack/reply flow)
		if kind == "final" && req.Transcript != "" {
			if it, err := s.voiceBox().add(req.Transcript, req.Language, req.Source, -1); err == nil {
				writeJSON(w, 200, map[string]any{"ok": true, "event": ev, "id": it.ID, "status": it.Status})
				return
			}
		}
		writeJSON(w, 200, map[string]any{"ok": true, "event": ev})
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
	writeJSON(w, 200, map[string]any{"ok": true, "events": ev, "seq": seq, "timeout": timeout, "speaking": voiceRT().Speaking(), "heartbeat": timeout})
}
