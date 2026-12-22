package voice

import (
	"strings"
	"testing"
)

func TestParseENFRAR(t *testing.T) {
	cases := []struct {
		say  string
		kind IntentKind
		app  string
	}{
		{"status", IntentStatus, ""},
		{"What is the status?", IntentStatus, ""},
		{"quel est le statut", IntentStatus, ""},
		{"ما هي الحالة", IntentStatus, ""},
		{"pause the agent", IntentPause, ""},
		{"mets en pause", IntentPause, ""},
		{"إيقاف مؤقت", IntentPause, ""},
		{"resume", IntentResume, ""},
		{"reprendre", IntentResume, ""},
		{"استأنف", IntentResume, ""},
		{"stop screen control", IntentStopControl, ""},
		{"arrête le contrôle", IntentStopControl, ""},
		{"أوقف التحكم", IntentStopControl, ""},
		{"start screen control", IntentStartControl, ""},
		{"ابدأ التحكم", IntentStartControl, ""},
		{"take a screenshot", IntentScreenshot, ""},
		{"capture d'écran", IntentScreenshot, ""},
		{"لقطة شاشة", IntentScreenshot, ""},
		{"open VS Code", IntentOpenApp, "vscode"},
		{"ouvre le navigateur", IntentUnknown, ""}, // "le navigateur" not allowlisted name
		{"ouvre navigateur", IntentOpenApp, "browser"},
		{"افتح الإعدادات", IntentOpenApp, "settings"},
		{"open notepad", IntentOpenApp, "notepad"},
	}
	for _, c := range cases {
		r := Parse(c.say, 0.9)
		if c.kind == IntentUnknown {
			if r.Denied == "" {
				t.Errorf("%q: expected denial, got %+v", c.say, r.Intent)
			}
			continue
		}
		if r.Denied != "" || r.Intent.Kind != c.kind || r.Intent.App != c.app {
			t.Errorf("%q: got kind=%s app=%s denied=%q, want %s/%s",
				c.say, r.Intent.Kind, r.Intent.App, r.Denied, c.kind, c.app)
		}
	}
}

func TestConfirmationPolicy(t *testing.T) {
	if Parse("status", 0.9).NeedsConfirmation {
		t.Error("status must execute immediately")
	}
	if Parse("stop control", 0.9).NeedsConfirmation {
		t.Error("stop control is a safety stop, no confirmation")
	}
	for _, say := range []string{"pause", "resume", "start control",
		"screenshot", "open notepad", "type hello", "clipboard hello"} {
		if !Parse(say, 0.9).NeedsConfirmation {
			t.Errorf("%q must need confirmation", say)
		}
	}
}

func TestForbiddenNeverExecutes(t *testing.T) {
	for _, say := range []string{"approve", "approve this", "delete the file",
		"elevate", "run command dir", "git push", "shutdown", "وافق",
		"احذف الملف", "supprime tout"} {
		r := Parse(say, 0.99)
		if r.Denied == "" || r.Intent.Kind != IntentForbidden {
			t.Errorf("%q: got %+v denied=%q, want forbidden denial", say, r.Intent, r.Denied)
		}
	}
}

func TestLowConfidenceAndUnknownDenied(t *testing.T) {
	if r := Parse("pause", 0.3); r.Denied == "" {
		t.Error("low confidence must deny")
	}
	if r := Parse("pause", -1); r.Denied != "" {
		t.Error("unknown confidence (-1) relies on exact match + confirmation")
	}
	if r := Parse("do something vague please", 0.95); r.Denied == "" {
		t.Error("unknown command must deny, never guess")
	}
	if r := Parse("", 0.9); r.Denied == "" {
		t.Error("empty must deny")
	}
	if r := Parse("open some random program", 0.95); r.Denied == "" {
		t.Error("non-allowlisted app must deny")
	}
}

func TestDictatedTextPreservesPayload(t *testing.T) {
	r := Parse("type Hello Hafedh, meeting at 5", 0.9)
	if r.Intent.Kind != IntentTypeText || r.Intent.Text != "Hello Hafedh, meeting at 5" {
		t.Errorf("got %+v", r.Intent)
	}
	r = Parse("copy to clipboard secret note", 0.9)
	if r.Intent.Kind != IntentSetClipboard || r.Intent.Text != "secret note" {
		t.Errorf("got %+v", r.Intent)
	}
	if r := Parse("type", 0.9); r.Denied == "" {
		t.Error("empty dictation must deny")
	}
}

func TestAuditRedaction(t *testing.T) {
	r := Parse("type my private dictated sentence", 0.9)
	d := AuditDetail(r, "confirmed", false)
	if strings.Contains(d, "private dictated") {
		t.Errorf("audit leaked transcript: %s", d)
	}
	if !strings.Contains(d, "transcript_len=") || !strings.Contains(d, "transcript_sha256=") {
		t.Errorf("audit missing len/hash: %s", d)
	}
	d2 := AuditDetail(r, "confirmed", true)
	if !strings.Contains(d2, "private dictated") {
		t.Error("explicit opt-in should include transcript")
	}
}

func TestStateMachine(t *testing.T) {
	m := &Machine{}
	if started, _ := m.Press(); !started || m.State != StateListening {
		t.Fatal("idle press must start listening")
	}
	if _, stopped := m.Press(); !stopped || m.State != StateTranscribing {
		t.Fatal("second press must stop and transcribe")
	}
	if started, stopped := m.Press(); started || stopped {
		t.Fatal("press during transcribing must be ignored")
	}
	m.TranscriptReady(true)
	if m.State != StateConfirming {
		t.Fatal("needs-confirmation must enter confirming")
	}
	m.ConfirmDone()
	if m.State != StateIdle {
		t.Fatal("confirm done must return idle")
	}
	m.Press()
	m.Cancel()
	if m.State != StateIdle {
		t.Fatal("cancel/timeout must return idle")
	}
}

func TestFastPathOnlyStopPauseStatus(t *testing.T) {
	for say, kind := range map[string]IntentKind{
		"stop control": IntentStopControl, "arrête le contrôle": IntentStopControl,
		"pause": IntentPause, "mets en pause": IntentPause, "إيقاف مؤقت": IntentPause,
		"status": IntentStatus, "quel est le statut": IntentStatus,
	} {
		in, ok := FastPath(say, -1)
		if !ok || in.Kind != kind {
			t.Errorf("FastPath(%q) = %v %v, want %s", say, in, ok, kind)
		}
	}
	// Everything else is forwarded to Muse, never denied locally:
	// free-form, dialect, destructive, approve, unknown, resume.
	for _, say := range []string{
		"open VS Code and run the tests", "efface le fichier temp",
		"approve", "yes do it", "resume", "screenshot",
		"ya Muse chouf el ecran w golili wach kayen", "blorp zqx",
		"type hello world", "start screen control",
		"delete everything in downloads", "",
	} {
		if in, ok := FastPath(say, -1); ok {
			t.Errorf("FastPath(%q) = %v, want forwarded", say, in)
		}
	}
	// Low confidence: not a fast-path; forwarded with confidence so
	// Muse can ask for clarification instead of guessing.
	if _, ok := FastPath("pause", 0.2); ok {
		t.Error("low-confidence pause took fast-path")
	}
}

// v1.2.2 prepare-only intent hints: partial launch classification
// without executing anything; forbidden/free-form get no hint.
func TestIntentHintPrepareOnly(t *testing.T) {
	cases := []struct {
		say, kind, app, target string
	}{
		{"open face", "launch", "", "face"},
		{"open facebook app", "launch", "", "facebook"},
		{"open the facebook app", "launch", "", "facebook"},
		{"open VS Code and run the tests", "launch", "vscode", "vscode"},
		{"ouvre navigateur", "launch", "browser", "browser"},
		{"افتح الإعدادات", "launch", "settings", "settings"},
		{"open", "launch", "", ""},
		{"status", "status", "", ""},
		{"pause", "pause", "", ""},
		{"start screen control", "start_control", "", ""},
		{"approve this", "", "", ""},
		{"delete the file", "", "", ""},
		{"ya Muse chouf el ecran", "", "", ""},
		{"", "", "", ""},
	}
	for _, c := range cases {
		h := IntentHint(c.say)
		if h.Kind != c.kind || h.App != c.app || h.Target != c.target {
			t.Errorf("IntentHint(%q) = %+v, want kind=%q app=%q target=%q",
				c.say, h, c.kind, c.app, c.target)
		}
	}
}
