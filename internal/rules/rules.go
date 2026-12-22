// Package rules is MuseME's flexible-approval rule engine (v1.2).
//
// A rule remembers ONE exact thing the human approved or denied on
// the consent card: category + exact target (a path, or the SHA-256
// of the exact command / clipboard text / launch path+args). There
// are deliberately no wildcards in v1: a different command, a
// different path, or the same path with different arguments is a
// different target and prompts again.
//
// Hard-coded never-remember categories (elevation, delete, git
// push, screen-control start, pairing, credential access, anything
// outside approved roots, software install) can never create or use
// a rule — allow or deny — so they always get a fresh click. Voice
// can never create or use a rule either: voice is input only.
//
// Rules live only on the agent side (rules.json beside the agent
// config, in the protected install dir), never synced. Session
// rules are memory-only and die on agent restart (the tray also
// asks the agent to clear them when the tray restarts). "Always"
// rules persist with a default 30-day expiry; limited approvals
// persist with a short expiry (1 hour) and/or a max-use count.
// Every creation, use, expiry and revocation is reported to the
// audit callback so it lands in the agent's hash-chained audit log.
//
// Rules are checked only AFTER the agent's hard policy (roots,
// protected paths, command denylist, readonly mode, pause): a rule
// can skip a consent card, never a policy boundary.
package rules

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Decision is the client-visible outcome of a consent gate.
type Decision string

const (
	ApprovedOnce   Decision = "approved_once"
	ApprovedByRule Decision = "approved_by_rule"
	DeniedOnce     Decision = "denied_once"
	DeniedAlways   Decision = "denied_always"
	Snoozed        Decision = "snoozed"
)

// Choice is what the human picked on the consent card (or the
// once-only notification/balloon fallback).
type Choice string

const (
	ApproveOnce        Choice = "approve_once"
	ApproveSession     Choice = "approve_session"
	ApproveAlways      Choice = "approve_always"
	ApproveLimitedHour Choice = "approve_limited_1h"
	ApproveLimitedUses Choice = "approve_limited_uses"
	DenyOnce           Choice = "deny_once"
	DenyAlways         Choice = "deny_always"
	DenyPause          Choice = "deny_pause"
	AskLater           Choice = "ask_later"
)

// LimitedUses is the max-use count behind "Approve next N uses".
const LimitedUses = 5

// DefaultAlwaysTTL is the expiry of an "always" rule when the human
// did not pick a tighter limit. Renewable by approving again after
// expiry (the card comes back, nothing silently extends).
const DefaultAlwaysTTL = 30 * 24 * time.Hour

// SnoozeTTL is how long "Ask me later" suppresses repeat cards for
// the same exact rememberable target (memory-only, not a rule).
const SnoozeTTL = 10 * time.Minute

// Categories. Canonical names; aliases from older call sites are
// folded by CanonicalCategory.
const (
	CatLaunch       = "launch"
	CatClipboardSet = "clipboard_set"
	CatExec         = "exec" // sensitive command, sub-category in display
	CatElevation    = "elevation"
	CatDelete       = "delete"
	CatGitPush      = "git_push"
	CatScreenStart  = "screen_control_start"
	CatPairing      = "pairing"
	CatCredential   = "credential_access"
	CatOutsideRoots = "outside_roots"
	CatInstall      = "install"
)

// neverRemember is the hard-coded list: no rule creation, no rule
// use, no snooze suppression. Always a fresh click.
var neverRemember = map[string]bool{
	CatElevation:    true,
	CatDelete:       true,
	CatGitPush:      true,
	CatScreenStart:  true,
	CatPairing:      true,
	CatCredential:   true,
	CatOutsideRoots: true,
	CatInstall:      true,
}

// CanonicalCategory folds aliases into canonical category names.
func CanonicalCategory(c string) string {
	switch strings.ToLower(strings.TrimSpace(c)) {
	case "exec_elevated", "elevated", "elevated_launch", "uac":
		return CatElevation
	case "control_start", "screen_control", "screen_start":
		return CatScreenStart
	case "pair", "pairing":
		return CatPairing
	case "clipboard_write", "clipboard":
		return CatClipboardSet
	case "delete files", "delete":
		return CatDelete
	case "git push / destructive git", "git_push", "git push":
		return CatGitPush
	case "install software/packages", "install":
		return CatInstall
	default:
		return strings.ToLower(strings.TrimSpace(c))
	}
}

// NeverRemember reports whether a category may never be remembered.
func NeverRemember(category string) bool {
	return neverRemember[CanonicalCategory(category)]
}

// Rememberable is the inverse, for card rendering.
func Rememberable(category string) bool { return !NeverRemember(category) }

// HashTarget hashes an exact target under its category. The
// canonical target string (exact command, exact clipboard text,
// launch path + args) is never stored; only this hash is.
func HashTarget(category, canonical string) string {
	sum := sha256.Sum256([]byte(CanonicalCategory(category) + "\x00" + canonical))
	return hex.EncodeToString(sum[:])
}

// Request is one exact thing asking for consent.
type Request struct {
	Category string
	// Target is the human display form stored on the rule and shown
	// in the rules manager. Callers must redact secrets here (exec
	// and clipboard pass a hash/length form, never the content).
	Target string
	// TargetHash is HashTarget(category, canonical exact target).
	TargetHash string
}

func (r Request) canonical() Request {
	r.Category = CanonicalCategory(r.Category)
	return r
}

// Effect is allow or deny.
type Effect string

const (
	Allow Effect = "allow"
	Deny  Effect = "deny"
)

// Scope is session (memory-only) or always (persisted, with expiry).
type Scope string

const (
	Session Scope = "session"
	Always  Scope = "always"
)

// Rule is one remembered exact decision.
type Rule struct {
	ID         string     `json:"id"`
	Category   string     `json:"category"`
	Target     string     `json:"target"`
	TargetHash string     `json:"target_hash"`
	Effect     Effect     `json:"effect"`
	Scope      Scope      `json:"scope"`
	CreatedAt  time.Time  `json:"created_at"`
	CreatedBy  string     `json:"created_by"` // surface, e.g. "windows-tray"; never "voice"
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	MaxUses    int        `json:"max_uses,omitempty"` // 0 = unlimited (until expiry/restart)
	Uses       int        `json:"uses"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

// AuditFunc receives rule lifecycle events for the hash-chained
// audit log: (event, detail, result).
type AuditFunc func(event, detail, result string)

type snooze struct {
	until time.Time
	req   Request
}

// Store is the agent-side rule store. Safe for concurrent use.
type Store struct {
	mu      sync.Mutex
	path    string // rules.json; "" = memory-only (tests)
	rules   []Rule
	snoozes map[string]snooze
	audit   AuditFunc
	now     func() time.Time
}

// NewStore creates an empty store persisting "always" rules to path.
func NewStore(path string, audit AuditFunc) *Store {
	return &Store{
		path: path, snoozes: map[string]snooze{},
		audit: audit, now: time.Now,
	}
}

func (s *Store) log(event, detail, result string) {
	if s.audit != nil {
		s.audit(event, detail, result)
	}
}

func ruleDetail(r Rule) string {
	exp := "none"
	if r.ExpiresAt != nil {
		exp = r.ExpiresAt.UTC().Format(time.RFC3339)
	}
	hash := r.TargetHash
	if len(hash) > 12 {
		hash = hash[:12]
	}
	return fmt.Sprintf("rule=%s effect=%s scope=%s category=%s target=%q target_sha256=%s expires=%s max_uses=%d uses=%d created_by=%s",
		r.ID, r.Effect, r.Scope, r.Category, r.Target, hash, exp, r.MaxUses, r.Uses, r.CreatedBy)
}

type diskFile struct {
	Rules []Rule `json:"rules"`
}

// Load reads persisted "always" rules. Session rules are never
// persisted, so a restart (agent or, via ClearSession, tray) kills
// them by construction. Expired rules are dropped and audited.
func (s *Store) Load() error {
	if s.path == "" {
		return nil
	}
	data, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var f diskFile
	if err := json.Unmarshal(data, &f); err != nil {
		return fmt.Errorf("parse rules file: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	kept := []Rule{}
	changed := false
	for _, r := range f.Rules {
		r.Category = CanonicalCategory(r.Category)
		if r.Scope != Always || NeverRemember(r.Category) || r.CreatedBy == "voice" {
			// Defensive: a hand-edited file cannot smuggle in a
			// session rule, a never-remember rule, or a voice rule.
			changed = true
			s.log("rule_revoke", ruleDetail(r), "dropped on load: not a persistable rule")
			continue
		}
		if r.ExpiresAt != nil && !now.Before(*r.ExpiresAt) {
			changed = true
			s.log("rule_expired", ruleDetail(r), "expired before load")
			continue
		}
		if r.MaxUses > 0 && r.Uses >= r.MaxUses {
			changed = true
			s.log("rule_expired", ruleDetail(r), "max uses exhausted before load")
			continue
		}
		kept = append(kept, r)
	}
	s.rules = kept
	if changed {
		return s.saveLocked()
	}
	return nil
}

// saveLocked persists only "always" rules, atomically, 0600.
func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	out := diskFile{Rules: []Rule{}}
	for _, r := range s.rules {
		if r.Scope == Always {
			out.Rules = append(out.Rules, r)
		}
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Create remembers an exact decision. It refuses never-remember
// categories and voice as the creating surface. Creating a rule for
// a target replaces any existing rule for that exact target (allow
// replaces deny and vice versa; the replacement is audited).
func (s *Store) Create(req Request, effect Effect, scope Scope, ttl time.Duration, maxUses int, createdBy string) (Rule, error) {
	req = req.canonical()
	if NeverRemember(req.Category) {
		return Rule{}, fmt.Errorf("category %q can never be remembered", req.Category)
	}
	if createdBy == "voice" {
		return Rule{}, fmt.Errorf("voice can never create approval rules")
	}
	if req.TargetHash == "" {
		return Rule{}, fmt.Errorf("rule needs an exact target hash")
	}
	if effect != Allow && effect != Deny {
		return Rule{}, fmt.Errorf("invalid effect %q", effect)
	}
	if scope != Session && scope != Always {
		return Rule{}, fmt.Errorf("invalid scope %q", scope)
	}
	if maxUses < 0 || maxUses > 1000 {
		return Rule{}, fmt.Errorf("max uses out of bounds")
	}
	now := s.now()
	r := Rule{
		ID: newID(), Category: req.Category, Target: req.Target,
		TargetHash: req.TargetHash, Effect: effect, Scope: scope,
		CreatedAt: now, CreatedBy: createdBy, MaxUses: maxUses,
	}
	switch {
	case ttl > 0:
		if ttl > DefaultAlwaysTTL {
			ttl = DefaultAlwaysTTL
		}
		exp := now.Add(ttl)
		r.ExpiresAt = &exp
	case scope == Always:
		exp := now.Add(DefaultAlwaysTTL)
		r.ExpiresAt = &exp
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.rules[:0]
	for _, old := range s.rules {
		if old.Category == r.Category && old.TargetHash == r.TargetHash {
			s.log("rule_revoke", ruleDetail(old), "replaced by new rule "+r.ID)
			continue
		}
		kept = append(kept, old)
	}
	s.rules = append(kept, r)
	// A fresh explicit decision also clears any snooze for it.
	delete(s.snoozes, r.Category+"\x00"+r.TargetHash)
	if err := s.saveLocked(); err != nil {
		return Rule{}, err
	}
	s.log("rule_created", ruleDetail(r), "created")
	return r, nil
}

// Check looks up an exact request. It returns the decision a rule
// (or snooze) dictates, or "" when the human must be asked. A match
// counts as a use: Uses/LastUsedAt update, the use is audited, and
// a rule that hits its max-use limit expires immediately after.
// source "voice" never uses rules or snoozes.
func (s *Store) Check(req Request, source string) (Decision, *Rule) {
	req = req.canonical()
	if source == "voice" || NeverRemember(req.Category) {
		return "", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	key := req.Category + "\x00" + req.TargetHash
	if sn, ok := s.snoozes[key]; ok {
		if now.Before(sn.until) {
			s.log("approval_snoozed", fmt.Sprintf("category=%s target=%q until=%s",
				req.Category, req.Target, sn.until.UTC().Format(time.RFC3339)),
				"snooze still active; not asking again yet")
			return Snoozed, nil
		}
		delete(s.snoozes, key)
		s.log("approval_snooze_expired", fmt.Sprintf("category=%s target=%q",
			req.Category, req.Target), "snooze expired; asking again")
	}
	for i := range s.rules {
		r := &s.rules[i]
		if r.Category != req.Category || r.TargetHash != req.TargetHash {
			continue // exact match only, no wildcards
		}
		if r.ExpiresAt != nil && !now.Before(*r.ExpiresAt) {
			expired := *r
			s.rules = append(s.rules[:i], s.rules[i+1:]...)
			_ = s.saveLocked()
			s.log("rule_expired", ruleDetail(expired), "expired; asking again")
			return "", nil
		}
		if r.MaxUses > 0 && r.Uses >= r.MaxUses {
			expired := *r
			s.rules = append(s.rules[:i], s.rules[i+1:]...)
			_ = s.saveLocked()
			s.log("rule_expired", ruleDetail(expired), "max uses exhausted; asking again")
			return "", nil
		}
		r.Uses++
		usedAt := now
		r.LastUsedAt = &usedAt
		used := *r
		decision := ApprovedByRule
		if r.Effect == Deny {
			decision = DeniedAlways
		}
		s.log("rule_used", ruleDetail(used), string(decision))
		if r.MaxUses > 0 && r.Uses >= r.MaxUses {
			s.rules = append(s.rules[:i], s.rules[i+1:]...)
			s.log("rule_expired", ruleDetail(used), "max uses reached; rule removed")
		}
		_ = s.saveLocked()
		return decision, &used
	}
	return "", nil
}

// Snooze records "ask me later" for a rememberable exact target.
// Never-remember categories are not snooze-suppressed: the current
// request is denied as snoozed, the next one prompts fresh.
func (s *Store) Snooze(req Request, source string) {
	req = req.canonical()
	if source == "voice" || NeverRemember(req.Category) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	until := s.now().Add(SnoozeTTL)
	s.snoozes[req.Category+"\x00"+req.TargetHash] = snooze{until: until, req: req}
	s.log("approval_snoozed", fmt.Sprintf("category=%s target=%q until=%s",
		req.Category, req.Target, until.UTC().Format(time.RFC3339)),
		"human chose ask later")
}

// ApplyChoice turns a card choice into a rule/snooze side effect
// plus the decision for the current request. Approve choices return
// ApprovedOnce (the human just clicked; later repeats return
// ApprovedByRule). Invalid remembering choices for never-remember
// categories are an error and create nothing.
func (s *Store) ApplyChoice(req Request, choice Choice, createdBy string) (Decision, *Rule, error) {
	switch choice {
	case ApproveOnce:
		return ApprovedOnce, nil, nil
	case ApproveSession:
		r, err := s.Create(req, Allow, Session, 0, 0, createdBy)
		return ApprovedOnce, &r, err
	case ApproveAlways:
		r, err := s.Create(req, Allow, Always, 0, 0, createdBy)
		return ApprovedOnce, &r, err
	case ApproveLimitedHour:
		r, err := s.Create(req, Allow, Always, time.Hour, 0, createdBy)
		return ApprovedOnce, &r, err
	case ApproveLimitedUses:
		r, err := s.Create(req, Allow, Always, 0, LimitedUses, createdBy)
		return ApprovedOnce, &r, err
	case DenyOnce:
		return DeniedOnce, nil, nil
	case DenyAlways:
		// Deny-always persists (30-day default expiry like allow):
		// a session-only deny would silently re-ask after restart,
		// which is not what "always" promised. Revocable in tray.
		r, err := s.Create(req, Deny, Always, 0, 0, createdBy)
		if err != nil {
			return DeniedOnce, nil, err
		}
		return DeniedAlways, &r, nil
	case DenyPause:
		// Pausing is the caller's job (agent config); no rule.
		return DeniedOnce, nil, nil
	case AskLater:
		s.Snooze(req, createdBy)
		return Snoozed, nil, nil
	default:
		return DeniedOnce, nil, fmt.Errorf("unknown approval choice %q", choice)
	}
}

// ValidChoice reports whether a choice may be offered/applied for a
// category. Remembering choices are invalid for never-remember
// categories; once/pause/later are always valid.
func ValidChoice(category string, choice Choice) bool {
	switch choice {
	case ApproveOnce, DenyOnce, DenyPause, AskLater:
		return true
	case ApproveSession, ApproveAlways, ApproveLimitedHour,
		ApproveLimitedUses, DenyAlways:
		return Rememberable(category)
	default:
		return false
	}
}

// List returns rules sorted by creation time (copies).
func (s *Store) List() []Rule {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]Rule{}, s.rules...)
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// Stats returns rule count and the most recent rule use.
func (s *Store) Stats() (int, *time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var last *time.Time
	for _, r := range s.rules {
		if r.LastUsedAt != nil && (last == nil || r.LastUsedAt.After(*last)) {
			t := *r.LastUsedAt
			last = &t
		}
	}
	return len(s.rules), last
}

// Revoke removes one rule by ID. Returns false if unknown.
func (s *Store) Revoke(id, by string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, r := range s.rules {
		if r.ID == id {
			s.rules = append(s.rules[:i], s.rules[i+1:]...)
			_ = s.saveLocked()
			s.log("rule_revoke", ruleDetail(r), "revoked by "+by)
			return true
		}
	}
	return false
}

// RevokeAll removes every rule and snooze: prompt-every-time again.
func (s *Store) RevokeAll(by string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.rules)
	for _, r := range s.rules {
		s.log("rule_revoke", ruleDetail(r), "revoked (all) by "+by)
	}
	s.rules = nil
	s.snoozes = map[string]snooze{}
	_ = s.saveLocked()
	return n
}

// ClearSession drops session rules and snoozes (tray restart).
// Persisted "always" rules are untouched.
func (s *Store) ClearSession(by string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.rules[:0]
	n := 0
	for _, r := range s.rules {
		if r.Scope == Session {
			n++
			s.log("rule_revoke", ruleDetail(r), "session rule cleared: "+by)
			continue
		}
		kept = append(kept, r)
	}
	s.rules = kept
	s.snoozes = map[string]snooze{}
	return n
}
