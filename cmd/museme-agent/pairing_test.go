package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"museme/internal/pairing"
	"museme/internal/proto"
	"museme/internal/version"
)

// testServer builds a Server with a temp config/audit dir, a tray
// key, and no paired client (the fresh-install state).
func testServer(t *testing.T) (*Server, ed25519.PrivateKey) {
	t.Helper()
	dir := t.TempDir()
	trayPub, trayPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.Roots = []string{filepath.Join(dir, "workspace")}
	cfg.TrayPublicKey = base64.StdEncoding.EncodeToString(trayPub)
	cfgPath := filepath.Join(dir, "config.json")
	if err := saveConfig(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	audit, err := openAudit(filepath.Join(dir, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(cfgPath)
	s := &Server{
		cfgPath: cfgPath, dir: dir, exeDir: dir, audit: audit,
		started: time.Now(), addr: "100.64.1.2:8765",
		fingerprint: strings.Repeat("ab", 32),
		cfg:         cfg, cfgMtime: info.ModTime(),
		nonces: map[string]time.Time{}, approvals: newApprovalManager(),
		sessions: newSessionManager(), control: &controlState{},
		pairWait: 5 * time.Second,
	}
	return s, trayPriv
}

func signedRequest(t *testing.T, key ed25519.PrivateKey, method, path string, body []byte) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	nonce := "0123456789abcdef0123456789abcdef"
	ts := time.Now().Unix()
	req.Header.Set(proto.HeaderTimestamp, strconv.FormatInt(ts, 10))
	req.Header.Set(proto.HeaderNonce, nonce)
	req.Header.Set(proto.HeaderSignature, proto.Sign(key, method, path, ts, nonce, body))
	return req
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("bad JSON response %q: %v", rec.Body.String(), err)
	}
	return out
}

// openPairWindow drives the tray endpoint and returns the code.
func openPairWindow(t *testing.T, s *Server) pairing.Code {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handlePairWindow(rec, httptest.NewRequest("POST", "/v1/pair/window", nil), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("pair window status %d body %s", rec.Code, rec.Body.String())
	}
	out := decodeBody(t, rec)
	codeText, _ := out["code"].(string)
	code, err := pairing.Decode(codeText)
	if err != nil {
		t.Fatalf("agent returned undecodable code: %v", err)
	}
	if code.Addr != s.addr || code.Fingerprint != s.fingerprint || len(code.Token) != 32 {
		t.Fatalf("code fields wrong: %+v", code)
	}
	if out["token"] != code.Token || out["addr"] != code.Addr ||
		out["fingerprint"] != code.Fingerprint || out["expires_at"] != code.ExpiresAt {
		t.Fatalf("window response fields mismatch code: %v", out)
	}
	return code
}

func pairAttempt(s *Server, token string, pub ed25519.PublicKey) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]any{
		"token": token, "public_key": base64.StdEncoding.EncodeToString(pub),
	})
	rec := httptest.NewRecorder()
	s.handlePair(rec, httptest.NewRequest("POST", "/v1/pair", bytes.NewReader(body)))
	return rec
}

// decideNextApproval waits for a pending approval and decides it.
func decideNextApproval(t *testing.T, s *Server, approve bool) *pendingApproval {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pending := s.approvals.list(); len(pending) == 1 {
			if !s.approvals.decide(pending[0].ID, approve) {
				t.Fatal("decide failed")
			}
			return pending[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no approval appeared")
	return nil
}

func TestDefaultConfigUnpairedNoRoots(t *testing.T) {
	cfg := defaultConfig()
	if len(cfg.Roots) != 0 {
		t.Fatalf("default roots = %v, want none", cfg.Roots)
	}
	if cfg.ClientPublicKey != "" {
		t.Fatal("default config must be unpaired")
	}
	// Missing config file loads defaults.
	loaded, err := loadConfig(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Roots == nil || len(loaded.Roots) != 0 {
		t.Fatalf("loaded roots = %v, want empty non-nil", loaded.Roots)
	}
}

func TestProtectedDefaults(t *testing.T) {
	s, _ := testServer(t)
	protected := s.effectiveProtected(Config{Protected: []string{`D:\Workspace\secret`}})
	joined := strings.Join(protected, "|")
	for _, want := range []string{
		`C:\ProgramData\MuseME`, `C:\ProgramData\MuseMETray`,
		s.dir, `D:\Workspace\secret`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("protected %v missing %q", protected, want)
		}
	}
}

func TestNoRootsDenial(t *testing.T) {
	s, _ := testServer(t)
	s.cfg.Roots = []string{}
	if _, err := s.checkPath(filepath.Join(filepath.Dir(s.dir), "elsewhere", "file.txt")); err == nil ||
		!strings.Contains(err.Error(), "no approved roots configured") {
		t.Fatalf("checkPath with no roots err = %v", err)
	}
	// Exec with no cwd and no roots: clear 403, not "empty path".
	body := []byte(`{"command":"hostname"}`)
	rec := httptest.NewRecorder()
	s.handleExec(rec, httptest.NewRequest("POST", "/v1/exec", bytes.NewReader(body)), body)
	if rec.Code != http.StatusForbidden ||
		!strings.Contains(rec.Body.String(), "no approved roots configured") {
		t.Fatalf("exec no-roots = %d %s", rec.Code, rec.Body.String())
	}
	// Status still works with no roots / unpaired.
	rec = httptest.NewRecorder()
	s.handleStatus(rec, httptest.NewRequest("GET", "/v1/status", nil), nil)
	out := decodeBody(t, rec)
	if rec.Code != http.StatusOK || out["version"] != version.Version ||
		out["paired"] != false || out["audit_path"] == "" {
		t.Fatalf("status = %d %v", rec.Code, out)
	}
	if roots, ok := out["roots"].([]any); !ok || len(roots) != 0 {
		t.Fatalf("status roots = %v", out["roots"])
	}
}

func TestUnpairedClientEndpointsDenied(t *testing.T) {
	s, trayPriv := testServer(t)
	// Client-only endpoint, unsigned: 403 not paired (not 401).
	handler := s.auth(false, "client", s.handleFsList)
	body := []byte(`{"path":"D:\\Workspace"}`)
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest("POST", "/v1/fs/list", bytes.NewReader(body)))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "not paired") {
		t.Fatalf("unpaired fs/list = %d %s", rec.Code, rec.Body.String())
	}
	// Tray can still read status while unpaired.
	statusHandler := s.auth(true, "client tray", s.handleStatus)
	rec = httptest.NewRecorder()
	statusHandler(rec, signedRequest(t, trayPriv, "GET", "/v1/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("tray status while unpaired = %d %s", rec.Code, rec.Body.String())
	}
	// Pairing endpoints are tray-only: unsigned window request denied.
	windowHandler := s.auth(true, "tray", s.handlePairWindow)
	rec = httptest.NewRecorder()
	windowHandler(rec, httptest.NewRequest("POST", "/v1/pair/window", bytes.NewReader([]byte(`{}`))))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned pair window = %d", rec.Code)
	}
}

func TestPairFlowApprove(t *testing.T) {
	s, _ := testServer(t)
	code := openPairWindow(t, s)
	clientPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- pairAttempt(s, code.Token, clientPub) }()
	pending := decideNextApproval(t, s, true)
	if pending.Kind != "pair" {
		t.Fatalf("approval kind = %q", pending.Kind)
	}
	if !strings.Contains(pending.Detail, pairing.KeyFingerprint(clientPub)) {
		t.Fatalf("approval detail missing key fingerprint: %q", pending.Detail)
	}
	rec := <-done
	out := decodeBody(t, rec)
	if rec.Code != http.StatusOK || out["ok"] != true || out["paired"] != true {
		t.Fatalf("pair = %d %v", rec.Code, out)
	}
	if out["hostname"] == "" || out["roots"] == nil {
		t.Fatalf("pair response missing hostname/roots: %v", out)
	}
	// Persisted to config and live.
	if !s.paired() {
		t.Fatal("server not paired after approve")
	}
	onDisk, err := loadConfig(s.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if onDisk.ClientPublicKey != base64.StdEncoding.EncodeToString(clientPub) {
		t.Fatal("client key not persisted")
	}
	// Single-use: the same token cannot pair again.
	otherPub, _, _ := ed25519.GenerateKey(rand.Reader)
	rec = pairAttempt(s, code.Token, otherPub)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("token reuse = %d %s", rec.Code, rec.Body.String())
	}
	// Audit contains the fingerprint, never the token.
	auditData, _ := os.ReadFile(filepath.Join(s.dir, "audit.log"))
	if strings.Contains(string(auditData), code.Token) {
		t.Fatal("audit log contains pairing token")
	}
	if !strings.Contains(string(auditData), pairing.KeyFingerprint(clientPub)) {
		t.Fatal("audit log missing key fingerprint")
	}
}

func TestPairFlowDenyConsumesToken(t *testing.T) {
	s, _ := testServer(t)
	code := openPairWindow(t, s)
	clientPub, _, _ := ed25519.GenerateKey(rand.Reader)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- pairAttempt(s, code.Token, clientPub) }()
	decideNextApproval(t, s, false)
	rec := <-done
	if rec.Code != http.StatusForbidden || s.paired() {
		t.Fatalf("denied pair = %d paired=%v", rec.Code, s.paired())
	}
	// Token consumed by the denied attempt: retry needs a new code.
	rec = pairAttempt(s, code.Token, clientPub)
	if rec.Code != http.StatusForbidden ||
		!strings.Contains(rec.Body.String(), "no pairing window open") {
		t.Fatalf("retry after deny = %d %s", rec.Code, rec.Body.String())
	}
}

func TestPairWrongTokenAttemptLimit(t *testing.T) {
	s, _ := testServer(t)
	code := openPairWindow(t, s)
	clientPub, _, _ := ed25519.GenerateKey(rand.Reader)
	for i := 0; i < pairing.MaxAttempts; i++ {
		rec := pairAttempt(s, strings.Repeat("ff", 16), clientPub)
		if rec.Code != http.StatusForbidden ||
			!strings.Contains(rec.Body.String(), "invalid pairing token") {
			t.Fatalf("wrong attempt %d = %d %s", i, rec.Code, rec.Body.String())
		}
	}
	// Window closed by the limit: correct token now refused.
	rec := pairAttempt(s, code.Token, clientPub)
	if rec.Code != http.StatusForbidden ||
		!strings.Contains(rec.Body.String(), "no pairing window open") {
		t.Fatalf("correct after limit = %d %s", rec.Code, rec.Body.String())
	}
	if s.paired() {
		t.Fatal("paired despite attempt limit")
	}
}

func TestPairExpiredWindow(t *testing.T) {
	s, _ := testServer(t)
	now := time.Now()
	s.pairNow = func() time.Time { return now }
	code := openPairWindow(t, s)
	s.pairNow = func() time.Time { return now.Add(pairing.WindowTTL + time.Second) }
	clientPub, _, _ := ed25519.GenerateKey(rand.Reader)
	rec := pairAttempt(s, code.Token, clientPub)
	if rec.Code != http.StatusForbidden ||
		!strings.Contains(rec.Body.String(), "expired") {
		t.Fatalf("expired pair = %d %s", rec.Code, rec.Body.String())
	}
}

func TestPairBadKeyDoesNotConsumeToken(t *testing.T) {
	s, _ := testServer(t)
	code := openPairWindow(t, s)
	body, _ := json.Marshal(map[string]any{"token": code.Token, "public_key": "aGVsbG8="})
	rec := httptest.NewRecorder()
	s.handlePair(rec, httptest.NewRequest("POST", "/v1/pair", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad key = %d %s", rec.Code, rec.Body.String())
	}
	// Token still usable.
	clientPub, _, _ := ed25519.GenerateKey(rand.Reader)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- pairAttempt(s, code.Token, clientPub) }()
	decideNextApproval(t, s, true)
	if rec := <-done; rec.Code != http.StatusOK {
		t.Fatalf("pair after bad-key attempt = %d %s", rec.Code, rec.Body.String())
	}
}

func TestRePairReplacesAndRevoke(t *testing.T) {
	s, _ := testServer(t)
	pairOnce := func() ed25519.PublicKey {
		code := openPairWindow(t, s)
		pub, _, _ := ed25519.GenerateKey(rand.Reader)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- pairAttempt(s, code.Token, pub) }()
		pending := decideNextApproval(t, s, true)
		_ = pending
		if rec := <-done; rec.Code != http.StatusOK {
			t.Fatalf("pair = %d %s", rec.Code, rec.Body.String())
		}
		return pub
	}
	first := pairOnce()
	second := pairOnce() // re-pair replaces after confirmation
	if s.clientKeyFingerprint() != pairing.KeyFingerprint(second) {
		t.Fatal("re-pair did not replace key")
	}
	if s.clientKeyFingerprint() == pairing.KeyFingerprint(first) {
		t.Fatal("old key still active after re-pair")
	}

	// An open window is cancelled by revoke.
	code := openPairWindow(t, s)
	rec := httptest.NewRecorder()
	s.handlePairRevoke(rec, httptest.NewRequest("POST", "/v1/pair/revoke", nil), nil)
	out := decodeBody(t, rec)
	if rec.Code != http.StatusOK || out["was_paired"] != true || s.paired() {
		t.Fatalf("revoke = %d %v paired=%v", rec.Code, out, s.paired())
	}
	onDisk, _ := loadConfig(s.cfgPath)
	if onDisk.ClientPublicKey != "" {
		t.Fatal("revoke did not clear persisted key")
	}
	thirdPub, _, _ := ed25519.GenerateKey(rand.Reader)
	rec = pairAttempt(s, code.Token, thirdPub)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("pair with pre-revoke code = %d", rec.Code)
	}
}
