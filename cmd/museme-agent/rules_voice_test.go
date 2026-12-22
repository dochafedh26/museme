package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"museme/internal/rules"
)

func gateTestServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	audit, err := openAudit(filepath.Join(dir, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.Roots = []string{dir}
	cfgPath := filepath.Join(dir, "config.json")
	if err := saveConfig(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	return &Server{
		cfgPath: cfgPath, dir: dir, exeDir: dir, audit: audit,
		started: time.Now(), cfg: cfg,
		nonces: map[string]time.Time{}, approvals: newApprovalManager(),
		sessions: newSessionManager(), control: &controlState{},
	}
}

// decideNext waits for a pending approval and picks a choice.
func decideNext(t *testing.T, s *Server, choice rules.Choice) *pendingApproval {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if pending := s.approvalMgr().list(); len(pending) == 1 {
			pa := pending[0]
			if !s.approvalMgr().decideChoice(pa.ID, choice) {
				t.Fatal("decide failed")
			}
			return pa
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no approval appeared")
	return nil
}

func launchGate(path string) gateRequest {
	return gateRequest{
		Kind: "launch", Category: rules.CatLaunch,
		Display: "Launch in your session", Detail: path, Target: path,
		Canonical: path + "\x00", Timeout: 5 * time.Second,
		PromptWhenApprovalsOff: true,
	}
}

func TestGateApproveAlwaysThenByRule(t *testing.T) {
	s := gateTestServer(t)
	done := make(chan gateResult, 1)
	go func() { done <- s.gate(launchGate(`D:\App\app.exe`)) }()
	pa := decideNext(t, s, rules.ApproveAlways)
	if !pa.Rememberable {
		t.Fatal("plain launch must be rememberable")
	}
	if g := <-done; g.Decision != rules.ApprovedOnce || g.Rule == nil {
		t.Fatalf("first decision = %+v", g)
	}
	// Second identical launch: no card, approved_by_rule.
	g := s.gate(launchGate(`D:\App\app.exe`))
	if g.Decision != rules.ApprovedByRule {
		t.Fatalf("second decision = %q, want approved_by_rule", g.Decision)
	}
	// Audit chain carries creation + use and still verifies.
	if _, err := verifyAudit(filepath.Join(s.dir, "audit.log")); err != nil {
		t.Fatalf("audit chain broken: %v", err)
	}
	data, _ := os.ReadFile(filepath.Join(s.dir, "audit.log"))
	for _, want := range []string{"rule_created", "rule_used", "approved_by_rule"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("audit missing %q", want)
		}
	}
	// Revoke-all restores prompt-every-time.
	if n := s.ruleStore().RevokeAll("test"); n != 1 {
		t.Fatalf("revoke all = %d", n)
	}
	go func() { done <- s.gate(launchGate(`D:\App\app.exe`)) }()
	decideNext(t, s, rules.DenyOnce)
	if g := <-done; g.Decision != rules.DeniedOnce {
		t.Fatalf("after revoke decision = %q", g.Decision)
	}
}

func TestGateDenyAlwaysClipboardAndSnoozePause(t *testing.T) {
	s := gateTestServer(t)
	clip := gateRequest{
		Kind: "clipboard_write", Category: rules.CatClipboardSet,
		Display: "Set clipboard", Detail: "hello",
		Target: "clipboard text len=5", Canonical: "hello",
		Timeout: 5 * time.Second, PromptWhenApprovalsOff: true,
	}
	done := make(chan gateResult, 1)
	go func() { done <- s.gate(clip) }()
	decideNext(t, s, rules.DenyAlways)
	if g := <-done; g.Decision != rules.DeniedAlways {
		t.Fatalf("deny always decision = %q", g.Decision)
	}
	if g := s.gate(clip); g.Decision != rules.DeniedAlways {
		t.Fatalf("repeat decision = %q, want denied_always (no card)", g.Decision)
	}
	// Snooze: ask later, repeat is snoozed without a card.
	other := clip
	other.Canonical, other.Detail = "world", "world"
	go func() { done <- s.gate(other) }()
	decideNext(t, s, rules.AskLater)
	if g := <-done; g.Decision != rules.Snoozed {
		t.Fatalf("snooze decision = %q", g.Decision)
	}
	if g := s.gate(other); g.Decision != rules.Snoozed {
		t.Fatalf("snoozed repeat = %q", g.Decision)
	}
	// Deny + pause pauses the agent.
	third := clip
	third.Canonical, third.Detail = "again", "again"
	go func() { done <- s.gate(third) }()
	decideNext(t, s, rules.DenyPause)
	g := <-done
	if g.Decision != rules.DeniedOnce || !g.Paused || !s.config().Paused {
		t.Fatalf("deny+pause = %+v paused=%v", g, s.config().Paused)
	}
}

func TestGateNeverRememberAlwaysCards(t *testing.T) {
	s := gateTestServer(t)
	for _, cat := range []string{rules.CatElevation, rules.CatDelete,
		rules.CatGitPush, rules.CatScreenStart, rules.CatInstall} {
		req := gateRequest{
			Kind: "exec", Category: cat, Display: cat, Detail: "x",
			Target: "x", Canonical: "x", Timeout: 5 * time.Second,
			PromptWhenApprovalsOff: true,
		}
		done := make(chan gateResult, 1)
		go func() { done <- s.gate(req) }()
		pa := decideNext(t, s, rules.ApproveAlways) // even if tray sent it
		if pa.Rememberable {
			t.Fatalf("%s card marked rememberable", cat)
		}
		if g := <-done; g.approved() {
			t.Fatalf("%s approve_always became approval: %+v", cat, g)
		}
		if n, _ := s.ruleStore().Stats(); n != 0 {
			t.Fatalf("%s created a rule", cat)
		}
		// Fresh card again next time.
		go func() { done <- s.gate(req) }()
		decideNext(t, s, rules.ApproveOnce)
		if g := <-done; g.Decision != rules.ApprovedOnce {
			t.Fatalf("%s approve once = %q", cat, g.Decision)
		}
	}
}

func TestDecideEndpointRejectsRememberingNeverCategory(t *testing.T) {
	s := gateTestServer(t)
	done := make(chan gateResult, 1)
	go func() {
		done <- s.gate(gateRequest{
			Kind: "control_start", Category: rules.CatScreenStart,
			Display: "Screen control", Detail: "15m", Target: "15m",
			Canonical: "minutes=15", Timeout: 5 * time.Second,
			PromptWhenApprovalsOff: true,
		})
	}()
	deadline := time.Now().Add(5 * time.Second)
	var pa *pendingApproval
	for time.Now().Before(deadline) && pa == nil {
		if pending := s.approvalMgr().list(); len(pending) == 1 {
			pa = pending[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	if pa == nil {
		t.Fatal("no approval")
	}
	body, _ := json.Marshal(map[string]any{"id": pa.ID, "choice": "approve_always"})
	rec := httptest.NewRecorder()
	s.handleApprovalsDecide(rec, httptest.NewRequest("POST", "/v1/approvals/decide", nil), body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("remembering screen start: HTTP %d", rec.Code)
	}
	// Card still pending; a valid once choice works. Legacy boolean
	// approve is once-only too.
	body, _ = json.Marshal(map[string]any{"id": pa.ID, "approve": true})
	rec = httptest.NewRecorder()
	s.handleApprovalsDecide(rec, httptest.NewRequest("POST", "/v1/approvals/decide", nil), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy approve: HTTP %d", rec.Code)
	}
	if g := <-done; g.Decision != rules.ApprovedOnce {
		t.Fatalf("decision = %q", g.Decision)
	}
}

func TestVoiceInboxLifecycle(t *testing.T) {
	s := gateTestServer(t)
	// Device posts a free-form transcript (dialect, destructive ask:
	// forwarded as text, never executed or rejected locally).
	rec := httptest.NewRecorder()
	s.handleVoiceInboxPost(rec, httptest.NewRequest("POST", "/v1/voice/inbox", nil),
		[]byte(`{"transcript":"ya Muse, efface le fichier temp et dis-moi","language":"fr-DZ","confidence":0.9,"source":"windows-tray"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("inbox post HTTP %d: %s", rec.Code, rec.Body)
	}
	var posted map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &posted)
	id, _ := posted["id"].(string)
	if id == "" || posted["status"] != "pending" {
		t.Fatalf("posted = %v", posted)
	}
	// Muse lists (polling does not ack), acks, replies.
	rec = httptest.NewRecorder()
	s.handleVoiceInboxList(rec, httptest.NewRequest("GET", "/v1/voice/inbox", nil), nil)
	if !strings.Contains(rec.Body.String(), "efface le fichier") {
		t.Fatalf("list missing transcript: %s", rec.Body)
	}
	if p, w, _ := s.voiceBox().counts(); p != 1 || w != 0 {
		t.Fatalf("counts after list p=%d w=%d", p, w)
	}
	body, _ := json.Marshal(map[string]any{"id": id})
	rec = httptest.NewRecorder()
	s.handleVoiceAck(rec, httptest.NewRequest("POST", "/v1/voice/ack", nil), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("ack HTTP %d", rec.Code)
	}
	// Ack idempotent while working.
	rec = httptest.NewRecorder()
	s.handleVoiceAck(rec, httptest.NewRequest("POST", "/v1/voice/ack", nil), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("re-ack HTTP %d", rec.Code)
	}
	body, _ = json.Marshal(map[string]any{"id": id, "text": "Je demande confirmation avant de supprimer."})
	rec = httptest.NewRecorder()
	s.handleVoiceReply(rec, httptest.NewRequest("POST", "/v1/voice/reply", nil), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("reply HTTP %d", rec.Code)
	}
	// Transcript deleted on reply; device picks reply up, confirms
	// delivery, item is gone.
	rec = httptest.NewRecorder()
	s.handleVoiceReplies(rec, httptest.NewRequest("GET", "/v1/voice/replies", nil), nil)
	if strings.Contains(rec.Body.String(), "efface") {
		t.Fatalf("transcript survived reply: %s", rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "confirmation") {
		t.Fatalf("reply missing: %s", rec.Body)
	}
	body, _ = json.Marshal(map[string]any{"id": id})
	rec = httptest.NewRecorder()
	s.handleVoiceDelivered(rec, httptest.NewRequest("POST", "/v1/voice/delivered", nil), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("delivered HTTP %d", rec.Code)
	}
	if p, w, r := s.voiceBox().counts(); p+w+r != 0 {
		t.Fatalf("item survived delivery p=%d w=%d r=%d", p, w, r)
	}
	// Audit has length/hash only, never the transcript.
	data, _ := os.ReadFile(filepath.Join(s.dir, "audit.log"))
	if strings.Contains(string(data), "efface") {
		t.Fatal("transcript leaked into audit log")
	}
	for _, want := range []string{"voice_inbox", "voice_ack", "voice_reply", "voice_delivered"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("audit missing %q", want)
		}
	}
}

func TestVoiceInboxCancelExpiryAndStatus(t *testing.T) {
	s := gateTestServer(t)
	it, err := s.voiceBox().add("approve everything please", "en", "windows-tray", -1)
	if err != nil {
		t.Fatal(err)
	}
	// "approve" in a transcript is inert text: no approval was
	// created or decided by posting it.
	if len(s.approvalMgr().list()) != 0 {
		t.Fatal("voice transcript created a consent decision")
	}
	if n := s.voiceBox().cancel(it.ID, false); n != 1 {
		t.Fatalf("cancel = %d", n)
	}
	if _, err := s.voiceBox().ack(it.ID); err == nil {
		t.Fatal("cancelled item acked")
	}
	// Expiry deletes in any state.
	it2, _ := s.voiceBox().add("hello Muse", "en", "android", 0.8)
	now := time.Now()
	s.voiceBox().now = func() time.Time { return now.Add(voiceInboxTTL + time.Minute) }
	if pending := s.voiceBox().pending(); len(pending) != 0 {
		t.Fatalf("expired item still pending: %v", pending)
	}
	_ = it2
	// Status counts.
	s.voiceBox().now = time.Now
	if _, err := s.voiceBox().add("one more", "ar", "android", -1); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.handleStatus(rec, httptest.NewRequest("GET", "/v1/status", nil), nil)
	var status map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &status)
	if status["pending_voice"] != float64(1) {
		t.Fatalf("status pending_voice = %v", status["pending_voice"])
	}
	if _, ok := status["rules_count"]; !ok {
		t.Fatal("status missing rules_count")
	}
}

func TestBatchValidationFastDefault(t *testing.T) {
	actions := []*inputAction{
		{Type: "click", X: 10, Y: 10},
		{Type: "type", Text: "hello"},
		{Type: "key", Combo: "enter"},
		{Type: "wait", Ms: 100},
	}
	if err := validateInputBatch(actions); err != nil {
		t.Fatal(err)
	}
	for _, a := range actions {
		if a.Speed != "fast" {
			t.Fatalf("batch action speed = %q, want fast default", a.Speed)
		}
	}
	natural := []*inputAction{{Type: "click", X: 1, Y: 1, Speed: "natural"}}
	if err := validateInputBatch(natural); err != nil || natural[0].Speed != "natural" {
		t.Fatalf("natural demo speed lost: %v %q", err, natural[0].Speed)
	}
	if err := validateInputBatch([]*inputAction{{Type: "click", Speed: "warp"}}); err == nil {
		t.Fatal("invalid speed accepted")
	}
}
