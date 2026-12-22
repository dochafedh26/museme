package rules

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type auditRec struct{ event, detail, result string }

func testStore(t *testing.T) (*Store, *[]auditRec, *time.Time) {
	t.Helper()
	var recs []auditRec
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	s := NewStore(filepath.Join(t.TempDir(), "rules.json"),
		func(e, d, r string) { recs = append(recs, auditRec{e, d, r}) })
	s.now = func() time.Time { return now }
	return s, &recs, &now
}

func launchReq(path string) Request {
	return Request{Category: CatLaunch, Target: path,
		TargetHash: HashTarget(CatLaunch, path+"\x00")}
}

func events(recs []auditRec) string {
	var out []string
	for _, r := range recs {
		out = append(out, r.event)
	}
	return strings.Join(out, ",")
}

func TestExactMatchOnly(t *testing.T) {
	s, _, _ := testStore(t)
	if _, err := s.Create(launchReq(`D:\App\app.exe`), Allow, Always, 0, 0, "windows-tray"); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.Check(launchReq(`D:\App\app.exe`), "client"); d != ApprovedByRule {
		t.Fatalf("exact match decision = %q", d)
	}
	// Different path, same folder: no wildcard, must ask.
	if d, _ := s.Check(launchReq(`D:\App\other.exe`), "client"); d != "" {
		t.Fatalf("different path matched rule: %q", d)
	}
	// Same path, different args: different exact target.
	withArgs := Request{Category: CatLaunch, Target: `D:\App\app.exe`,
		TargetHash: HashTarget(CatLaunch, "D:\\App\\app.exe\x00--flag")}
	if d, _ := s.Check(withArgs, "client"); d != "" {
		t.Fatalf("different args matched rule: %q", d)
	}
	// Same target, different category: no match.
	other := launchReq(`D:\App\app.exe`)
	other.Category = CatClipboardSet
	if d, _ := s.Check(other, "client"); d != "" {
		t.Fatalf("different category matched rule: %q", d)
	}
}

func TestDenyAlwaysBlocksAndReplaces(t *testing.T) {
	s, recs, _ := testStore(t)
	req := Request{Category: CatClipboardSet, Target: "clipboard text len=5 sha256=abc",
		TargetHash: HashTarget(CatClipboardSet, "hello")}
	d, rule, err := s.ApplyChoice(req, DenyAlways, "windows-tray")
	if err != nil || d != DeniedAlways || rule == nil {
		t.Fatalf("deny always: %q %v %v", d, rule, err)
	}
	if d, _ := s.Check(req, "client"); d != DeniedAlways {
		t.Fatalf("repeat decision = %q, want denied_always", d)
	}
	// Approving always later replaces the deny rule for that target.
	if _, _, err := s.ApplyChoice(req, ApproveAlways, "windows-tray"); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.Check(req, "client"); d != ApprovedByRule {
		t.Fatalf("after replace decision = %q", d)
	}
	if got := events(*recs); !strings.Contains(got, "rule_created") ||
		!strings.Contains(got, "rule_used") || !strings.Contains(got, "rule_revoke") {
		t.Fatalf("audit events missing lifecycle: %s", got)
	}
}

func TestNeverRemember(t *testing.T) {
	s, _, _ := testStore(t)
	for _, cat := range []string{CatElevation, CatDelete, CatGitPush,
		CatScreenStart, CatPairing, CatCredential, CatOutsideRoots, CatInstall,
		"exec_elevated", "control_start", "pair", "delete files",
		"git push / destructive git", "install software/packages"} {
		req := Request{Category: cat, Target: "x", TargetHash: HashTarget(cat, "x")}
		if Rememberable(cat) {
			t.Fatalf("%q must be never-remember", cat)
		}
		if _, err := s.Create(req, Allow, Always, 0, 0, "windows-tray"); err == nil {
			t.Fatalf("created allow rule for never category %q", cat)
		}
		if _, err := s.Create(req, Deny, Always, 0, 0, "windows-tray"); err == nil {
			t.Fatalf("created deny rule for never category %q", cat)
		}
		for _, ch := range []Choice{ApproveSession, ApproveAlways,
			ApproveLimitedHour, ApproveLimitedUses, DenyAlways} {
			if ValidChoice(cat, ch) {
				t.Fatalf("choice %q valid for never category %q", ch, cat)
			}
		}
		// Even a hand-planted rule must not be used.
		s.rules = append(s.rules, Rule{ID: "planted", Category: CanonicalCategory(cat),
			TargetHash: req.TargetHash, Effect: Allow, Scope: Always})
		if d, _ := s.Check(req, "client"); d != "" {
			t.Fatalf("never category %q used planted rule: %q", cat, d)
		}
		s.rules = nil
		// Snooze must not suppress the next fresh prompt either.
		s.Snooze(req, "windows-tray")
		if d, _ := s.Check(req, "client"); d != "" {
			t.Fatalf("never category %q snooze-suppressed: %q", cat, d)
		}
	}
}

func TestExpiryAndMaxUses(t *testing.T) {
	s, recs, now := testStore(t)
	req := launchReq(`D:\App\app.exe`)
	r, err := s.Create(req, Allow, Always, 0, 0, "windows-tray")
	if err != nil {
		t.Fatal(err)
	}
	if r.ExpiresAt == nil || !r.ExpiresAt.Equal(now.Add(DefaultAlwaysTTL)) {
		t.Fatalf("default expiry = %v, want +30d", r.ExpiresAt)
	}
	*now = now.Add(DefaultAlwaysTTL + time.Second)
	if d, _ := s.Check(req, "client"); d != "" {
		t.Fatalf("expired rule still used: %q", d)
	}
	if !strings.Contains(events(*recs), "rule_expired") {
		t.Fatalf("expiry not audited: %s", events(*recs))
	}
	// Limited 1h.
	*now = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	if _, _, err := s.ApplyChoice(req, ApproveLimitedHour, "windows-tray"); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(61 * time.Minute)
	if d, _ := s.Check(req, "client"); d != "" {
		t.Fatalf("1h rule used after 61m: %q", d)
	}
	// Max uses.
	if _, _, err := s.ApplyChoice(req, ApproveLimitedUses, "windows-tray"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < LimitedUses; i++ {
		if d, _ := s.Check(req, "client"); d != ApprovedByRule {
			t.Fatalf("use %d decision = %q", i+1, d)
		}
	}
	if d, _ := s.Check(req, "client"); d != "" {
		t.Fatalf("exhausted rule still used: %q", d)
	}
	if n, _ := s.Stats(); n != 0 {
		t.Fatalf("exhausted rule not removed, count=%d", n)
	}
}

func TestSessionScopeDiesOnRestartAndClear(t *testing.T) {
	s, _, _ := testStore(t)
	req := launchReq(`D:\App\app.exe`)
	if _, _, err := s.ApplyChoice(req, ApproveSession, "windows-tray"); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.Check(req, "client"); d != ApprovedByRule {
		t.Fatalf("session rule decision = %q", d)
	}
	// Session rules are never persisted: a fresh store over the same
	// file (agent restart) has no rule.
	s2 := NewStore(s.path, nil)
	if err := s2.Load(); err != nil {
		t.Fatal(err)
	}
	if d, _ := s2.Check(req, "client"); d != "" {
		t.Fatalf("session rule survived restart: %q", d)
	}
	// Tray restart clears session rules in the live store too, but
	// keeps always rules.
	always := launchReq(`D:\App\other.exe`)
	if _, err := s.Create(always, Allow, Always, 0, 0, "windows-tray"); err != nil {
		t.Fatal(err)
	}
	if n := s.ClearSession("tray restart"); n != 1 {
		t.Fatalf("cleared %d session rules, want 1", n)
	}
	if d, _ := s.Check(req, "client"); d != "" {
		t.Fatalf("session rule survived tray restart: %q", d)
	}
	if d, _ := s.Check(always, "client"); d != ApprovedByRule {
		t.Fatalf("always rule lost on session clear: %q", d)
	}
	// Always rules DO persist across agent restart.
	s3 := NewStore(s.path, nil)
	if err := s3.Load(); err != nil {
		t.Fatal(err)
	}
	if d, _ := s3.Check(always, "client"); d != ApprovedByRule {
		t.Fatalf("always rule did not persist: %q", d)
	}
}

func TestVoiceCannotCreateOrUse(t *testing.T) {
	s, _, _ := testStore(t)
	req := launchReq(`D:\App\app.exe`)
	if _, err := s.Create(req, Allow, Always, 0, 0, "voice"); err == nil {
		t.Fatal("voice created a rule")
	}
	if _, err := s.Create(req, Allow, Always, 0, 0, "windows-tray"); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.Check(req, "voice"); d != "" {
		t.Fatalf("voice used a rule: %q", d)
	}
	s.Snooze(req, "voice")
	if d, _ := s.Check(req, "voice"); d != "" {
		t.Fatalf("voice used snooze/rule: %q", d)
	}
}

func TestSnoozeAndRevokeAll(t *testing.T) {
	s, recs, now := testStore(t)
	req := launchReq(`D:\App\app.exe`)
	d, _, err := s.ApplyChoice(req, AskLater, "windows-tray")
	if err != nil || d != Snoozed {
		t.Fatalf("ask later: %q %v", d, err)
	}
	if d, _ := s.Check(req, "client"); d != Snoozed {
		t.Fatalf("snoozed repeat = %q", d)
	}
	*now = now.Add(SnoozeTTL + time.Second)
	if d, _ := s.Check(req, "client"); d != "" {
		t.Fatalf("snooze did not expire: %q", d)
	}
	if _, err := s.Create(req, Allow, Always, 0, 0, "windows-tray"); err != nil {
		t.Fatal(err)
	}
	if n := s.RevokeAll("windows-tray"); n != 1 {
		t.Fatalf("revoke all = %d", n)
	}
	if d, _ := s.Check(req, "client"); d != "" {
		t.Fatalf("rule survived revoke-all: %q", d)
	}
	// Revoke one by id.
	r, _ := s.Create(req, Allow, Session, 0, 0, "windows-tray")
	if !s.Revoke(r.ID, "windows-tray") || s.Revoke(r.ID, "windows-tray") {
		t.Fatal("revoke one semantics wrong")
	}
	if !strings.Contains(events(*recs), "rule_revoke") {
		t.Fatalf("revoke not audited: %s", events(*recs))
	}
}

func TestLoadDropsSmuggledRulesAndStats(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rules.json")
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	exp := now.Add(24 * time.Hour)
	planted := diskFile{Rules: []Rule{
		{ID: "a", Category: CatElevation, TargetHash: "x", Effect: Allow, Scope: Always, ExpiresAt: &exp},
		{ID: "b", Category: CatLaunch, TargetHash: "y", Effect: Allow, Scope: Session},
		{ID: "c", Category: CatLaunch, TargetHash: "z", Effect: Allow, Scope: Always, CreatedBy: "voice", ExpiresAt: &exp},
		{ID: "d", Category: CatLaunch, Target: `D:\a.exe`, TargetHash: HashTarget(CatLaunch, "D:\\a.exe\x00"),
			Effect: Allow, Scope: Always, CreatedBy: "windows-tray", ExpiresAt: &exp, Uses: 2},
	}}
	data, _ := json.Marshal(planted)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewStore(path, nil)
	s.now = func() time.Time { return now }
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	if n, last := s.Stats(); n != 1 || last != nil {
		t.Fatalf("stats after load: n=%d last=%v", n, last)
	}
	req := launchReq(`D:\a.exe`)
	if d, _ := s.Check(req, "client"); d != ApprovedByRule {
		t.Fatalf("legit rule decision = %q", d)
	}
	if n, last := s.Stats(); n != 1 || last == nil || !last.Equal(now) {
		t.Fatalf("stats after use: n=%d last=%v", n, last)
	}
}
