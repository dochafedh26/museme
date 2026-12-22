// Package voice is the shared, platform-independent core of MuseME
// push-to-talk voice control (v1.1): intent parsing (EN/FR/AR),
// confirmation policy, audit redaction and the listening state
// machine. Platform recognizers (Windows whisper.cpp sidecar / SAPI
// fallback, Android on-device SpeechRecognizer) produce a transcript
// + confidence; this package decides what, if anything, may run.
//
// v1.2 redesign: voice is a free-form instruction channel to Muse,
// not a strict command parser. The device transcribes locally and
// forwards the transcript to the agent voice inbox; the paired
// Muse interprets it naturally (EN/FR/AR/dialect, talk like a
// human) and acts through the normal tools, where every sensitive
// action still hits its consent gate. Only obvious local fast-paths
// execute on-device without Muse: stop control, pause, status
// (FastPath). Everything else — including "delete that file",
// "approve", or total gibberish — is forwarded as text, never
// rejected as an unknown command and never executed locally.
//
// Safety invariants, enforced here and covered by tests:
//   - Voice is input only. It can never approve a consent prompt,
//     create/use an approval rule, elevate, or bypass a gate. A
//     transcript saying "approve" is just inbox text for Muse.
//   - Confirmation happens where it belongs: consent cards for
//     sensitive actions Muse attempts, and Muse asking back (via
//     voice reply) when an instruction is destructive/ambiguous.
//   - Audit records intent + result + transcript length/hash only.
//     Raw audio is never stored; raw transcript only behind an
//     explicit local opt-in (default off, see AuditDetail). The
//     inbox copy is memory-only and deleted after ack/reply/expiry.
//
// Parse below is retained for the fast-path phrase tables and
// Android parity tests; platforms must use FastPath, not Parse, to
// decide local execution.
package voice

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode"
)

// IntentKind is the closed set of voice intents. There is
// deliberately no exec/elevate/delete/approve kind.
type IntentKind string

const (
	IntentUnknown      IntentKind = "unknown"
	IntentStatus       IntentKind = "status"
	IntentPause        IntentKind = "pause"
	IntentResume       IntentKind = "resume"
	IntentStopControl  IntentKind = "stop_control"
	IntentStartControl IntentKind = "start_control"
	IntentScreenshot   IntentKind = "screenshot"
	IntentOpenApp      IntentKind = "open_app"
	IntentTypeText     IntentKind = "type_text"
	IntentSetClipboard IntentKind = "set_clipboard"
	IntentForbidden    IntentKind = "forbidden"
)

// Intent is a parsed voice command.
type Intent struct {
	Kind IntentKind
	// App is the allowlisted app key for IntentOpenApp
	// (vscode|notepad|explorer|browser|settings|files|camera|clock|calculator|notes).
	App string
	// Text is the dictated payload for type_text / set_clipboard.
	Text string
	// Minutes for start_control (0 = platform default).
	Minutes int
}

// Result is the outcome of parsing one transcript.
type Result struct {
	Intent     Intent
	Transcript string
	Confidence float64 // recognizer confidence 0..1, -1 = unknown
	// Denied is non-empty when the utterance must not execute:
	// unknown, ambiguous, low confidence or forbidden.
	Denied string
	// NeedsConfirmation: show heard text + intent, wait for a
	// click/tap. True for everything except status/stop_control,
	// which are read-only / safety-stop and execute immediately.
	NeedsConfirmation bool
}

// MinConfidence: below this, deny rather than guess. Recognizers
// that report no confidence pass -1 and rely on exact phrase
// matching + the confirmation card.
const MinConfidence = 0.55

// AllowlistedApps maps spoken names (EN/FR/AR, normalized) to app
// keys. Platforms resolve keys to real apps and must refuse keys
// they cannot resolve; never launch arbitrary spoken names.
var AllowlistedApps = map[string]string{
	"vs code": "vscode", "visual studio code": "vscode", "code": "vscode",
	"notepad": "notepad", "bloc notes": "notepad", "bloc-notes": "notepad",
	"المفكرة":  "notepad",
	"explorer": "explorer", "file explorer": "explorer",
	"explorateur": "explorer", "explorateur de fichiers": "explorer",
	"مستكشف الملفات": "explorer",
	"browser":        "browser", "chrome": "browser", "edge": "browser",
	"navigateur": "browser", "المتصفح": "browser",
	"settings": "settings", "parametres": "settings", "الإعدادات": "settings",
	"files": "files", "fichiers": "files", "الملفات": "files",
	"camera": "camera", "appareil photo": "camera", "الكاميرا": "camera",
	"clock": "clock", "horloge": "clock", "الساعة": "clock",
	"calculator": "calculator", "calculatrice": "calculator",
	"الآلة الحاسبة": "calculator",
	"notes":         "notes", "الملاحظات": "notes",
}

// forbidden phrases: voice must never do these, even if a future
// recognizer/intent accidentally maps them. Checked first.
var forbiddenPhrases = []string{
	"approve", "approuve", "approuver", "وافق", "موافقة",
	"delete", "remove file", "supprime", "supprimer", "احذف", "حذف",
	"elevate", "administrator", "admin", "élévation", "administrateur",
	"المسؤول", "git push", "push", "run command", "execute command",
	"exécute la commande", "نفذ الأمر", "shutdown", "éteins", "أطفئ",
	"format", "formate", "move file", "déplace le fichier",
}

// phrase tables: normalized exact phrases per intent.
var phrases = map[IntentKind][]string{
	IntentStatus: {
		"status", "agent status", "what is the status", "show status",
		"statut", "état", "quel est le statut", "الحالة", "ما هي الحالة",
	},
	IntentPause: {
		"pause", "pause agent", "pause the agent",
		"mets en pause", "pause l'agent", "أوقف مؤقتا", "إيقاف مؤقت",
	},
	IntentResume: {
		"resume", "resume agent", "resume the agent", "unpause",
		"reprends", "reprendre", "استأنف", "استئناف",
	},
	IntentStopControl: {
		"stop control", "stop screen control", "stop controlling",
		"arrête le contrôle", "arrêter le contrôle", "أوقف التحكم",
	},
	IntentStartControl: {
		"start control", "start screen control", "control my screen",
		"démarre le contrôle", "contrôle mon écran", "ابدأ التحكم",
		"تحكم في الشاشة",
	},
	IntentScreenshot: {
		"screenshot", "take a screenshot", "take screenshot",
		"capture d'écran", "prends une capture", "لقطة شاشة", "التقط صورة للشاشة",
	},
}

var openPrefixes = []string{"open ", "launch ", "start ", "ouvre ", "ouvrir ", "lance ", "افتح ", "شغل "}
var typePrefixes = []string{"type ", "write ", "dictate ", "écris ", "tape ", "اكتب "}
var clipboardPrefixes = []string{
	"copy to clipboard ", "set clipboard to ", "clipboard ",
	"copie dans le presse-papiers ", "انسخ إلى الحافظة ",
}

// Normalize lowercases, strips punctuation and collapses spaces.
// Arabic letters are preserved; Latin accents are folded for the
// phrase tables that use unaccented forms, but accented table
// entries are matched before folding via a second pass in Parse.
func Normalize(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastSpace := true
	for _, r := range s {
		if unicode.IsPunct(r) && r != '\'' && r != '-' {
			continue
		}
		if unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteRune(' ')
				lastSpace = true
			}
			continue
		}
		b.WriteRune(r)
		lastSpace = false
	}
	return strings.TrimSpace(b.String())
}

func foldAccents(s string) string {
	r := strings.NewReplacer(
		"é", "e", "è", "e", "ê", "e", "à", "a", "â", "a", "î", "i",
		"ô", "o", "û", "u", "ù", "u", "ç", "c", "ï", "i", "ü", "u",
	)
	return r.Replace(s)
}

// Parse turns a transcript into an Intent or a denial. Confidence
// -1 means the recognizer reported none.
func Parse(transcript string, confidence float64) Result {
	res := Result{Transcript: transcript, Confidence: confidence,
		Intent: Intent{Kind: IntentUnknown}}
	norm := Normalize(transcript)
	if norm == "" {
		res.Denied = "nothing heard"
		return res
	}
	if confidence >= 0 && confidence < MinConfidence {
		res.Denied = fmt.Sprintf("low confidence (%.0f%%) — please repeat", confidence*100)
		return res
	}
	folded := foldAccents(norm)
	for _, f := range forbiddenPhrases {
		if norm == f || folded == foldAccents(f) ||
			strings.HasPrefix(norm, f+" ") || strings.HasPrefix(folded, foldAccents(f)+" ") {
			res.Intent.Kind = IntentForbidden
			res.Denied = "voice cannot approve, elevate, delete or run commands — use the consent card / your Muse"
			return res
		}
	}
	// Exact phrase intents. Collect all matches: >1 distinct kind
	// means ambiguous (should not happen with exact matching, but
	// the guard is the contract).
	var matched []IntentKind
	for kind, table := range phrases {
		for _, p := range table {
			if norm == p || folded == foldAccents(p) {
				matched = append(matched, kind)
				break
			}
		}
	}
	if len(matched) > 1 {
		res.Denied = "ambiguous command — please repeat more specifically"
		return res
	}
	if len(matched) == 1 {
		res.Intent.Kind = matched[0]
		res.NeedsConfirmation = needsConfirmation(matched[0])
		return res
	}
	// Open allowlisted app.
	for _, pre := range openPrefixes {
		if strings.HasPrefix(norm, pre) || strings.HasPrefix(folded, foldAccents(pre)) {
			name := strings.TrimSpace(strings.TrimPrefix(norm, pre))
			if app, ok := AllowlistedApps[name]; ok {
				res.Intent = Intent{Kind: IntentOpenApp, App: app}
				res.NeedsConfirmation = true
				return res
			}
			if app, ok := AllowlistedApps[foldAccents(name)]; ok {
				res.Intent = Intent{Kind: IntentOpenApp, App: app}
				res.NeedsConfirmation = true
				return res
			}
			res.Denied = fmt.Sprintf("%q is not an allowlisted app for voice launch", name)
			return res
		}
	}
	// Dictated text / clipboard: payload is the ORIGINAL transcript
	// after the prefix (case preserved), confirmation mandatory.
	if payload, ok := stripPrefixFolded(transcript, typePrefixes); ok {
		if strings.TrimSpace(payload) == "" {
			res.Denied = "nothing to type"
			return res
		}
		res.Intent = Intent{Kind: IntentTypeText, Text: payload}
		res.NeedsConfirmation = true
		return res
	}
	if payload, ok := stripPrefixFolded(transcript, clipboardPrefixes); ok {
		if strings.TrimSpace(payload) == "" {
			res.Denied = "nothing to copy"
			return res
		}
		res.Intent = Intent{Kind: IntentSetClipboard, Text: payload}
		res.NeedsConfirmation = true
		return res
	}
	res.Denied = "command not recognized — try: status, pause, open VS Code, screenshot, type <text>"
	return res
}

// Hint is a prepare-only intent classification for realtime
// voice events (v1.2.2 latency): the speaking event prewarms
// Muse, a partial like "open face…" already carries
// {launch, target:"face"} so Muse can prepare (e.g. resolve the
// app) while the user finishes speaking. A hint is metadata
// only — it never executes, never approves, and Muse still
// interprets the final transcript naturally; every resulting
// action still hits its consent gate. Forbidden asks
// (approve/delete/elevate/…) deliberately get no hint.
type Hint struct {
	Kind   string // launch|status|pause|stop_control|screenshot|… or ""
	App    string // allowlisted app key when known (vscode|browser|…)
	Target string // spoken launch target, normalized, capped
}

// IntentHint classifies a partial or final transcript for
// prepare-only metadata. Unlike Parse it never denies: unknown
// free-form speech simply has no hint and is forwarded as-is.
func IntentHint(transcript string) Hint {
	norm := Normalize(transcript)
	if norm == "" {
		return Hint{}
	}
	res := Parse(transcript, -1)
	switch res.Intent.Kind {
	case IntentForbidden:
		return Hint{}
	case IntentOpenApp:
		return Hint{Kind: "launch", App: res.Intent.App, Target: res.Intent.App}
	case IntentStatus, IntentPause, IntentResume, IntentStopControl,
		IntentStartControl, IntentScreenshot, IntentTypeText,
		IntentSetClipboard:
		return Hint{Kind: string(res.Intent.Kind)}
	}
	if norm == "open" || norm == "launch" || norm == "ouvre" ||
		norm == "lance" || norm == "افتح" || norm == "شغل" {
		return Hint{Kind: "launch"}
	}
	if strings.HasPrefix(norm, "start control") ||
		strings.HasPrefix(norm, "start screen control") {
		return Hint{Kind: string(IntentStartControl)}
	}
	// Generic launch, allowlisted or not ("open facebook app",
	// partial "open face"): prepare-only, target capped to the
	// first few words, articles and a trailing "app" stripped.
	folded := foldAccents(norm)
	for _, pre := range openPrefixes {
		rest := ""
		if strings.HasPrefix(norm, pre) {
			rest = strings.TrimSpace(strings.TrimPrefix(norm, pre))
		} else if strings.HasPrefix(folded, foldAccents(pre)) {
			rest = strings.TrimSpace(strings.TrimPrefix(folded, foldAccents(pre)))
		} else {
			continue
		}
		// "open vs code and run the tests": allowlisted prefix wins.
		for name, app := range AllowlistedApps {
			if rest == name || strings.HasPrefix(rest, name+" ") ||
				rest == foldAccents(name) ||
				strings.HasPrefix(rest, foldAccents(name)+" ") {
				return Hint{Kind: "launch", App: app, Target: app}
			}
		}
		words := strings.Fields(rest)
		for len(words) > 0 {
			switch words[0] {
			case "the", "le", "la", "les", "l'", "app", "application":
				words = words[1:]
			default:
				goto trimmed
			}
		}
	trimmed:
		for i, w := range words {
			if w == "and" || w == "et" || w == "then" {
				words = words[:i]
				break
			}
		}
		for len(words) > 0 {
			last := words[len(words)-1]
			if last == "app" || last == "application" {
				words = words[:len(words)-1]
				continue
			}
			break
		}
		if len(words) > 3 {
			words = words[:3]
		}
		target := strings.Join(words, " ")
		if r := []rune(target); len(r) > 40 {
			target = string(r[:40])
		}
		return Hint{Kind: "launch", Target: target}
	}
	return Hint{}
}

// FastPath reports whether a transcript is an obvious local
// fast-path that executes on-device without Muse: stop control,
// pause, or status — exact phrases only (EN/FR/AR), confidence
// gated. Everything else returns ok=false and must be forwarded
// to the voice inbox for Muse to interpret. In particular resume,
// open/type/clipboard/screenshot/start-control, forbidden words
// and unknown speech are all forwarded, never denied locally.
func FastPath(transcript string, confidence float64) (Intent, bool) {
	if confidence >= 0 && confidence < MinConfidence {
		return Intent{}, false
	}
	norm := Normalize(transcript)
	if norm == "" {
		return Intent{}, false
	}
	folded := foldAccents(norm)
	for _, kind := range []IntentKind{IntentStopControl, IntentPause, IntentStatus} {
		for _, p := range phrases[kind] {
			if norm == p || folded == foldAccents(p) {
				return Intent{Kind: kind}, true
			}
		}
	}
	return Intent{}, false
}

func needsConfirmation(k IntentKind) bool {
	// Read-only status and the safety stop execute immediately;
	// everything else shows heard text + intent first.
	return k != IntentStatus && k != IntentStopControl
}

// stripPrefixFolded removes a spoken prefix from the original
// transcript, matching case/accent-insensitively on the normalized
// form but returning the original-cased remainder. Approximation:
// word-count based — prefixes are whole words.
func stripPrefixFolded(transcript string, prefixes []string) (string, bool) {
	norm := foldAccents(Normalize(transcript))
	for _, pre := range prefixes {
		p := foldAccents(Normalize(pre))
		if norm == p || strings.HasPrefix(norm, p+" ") {
			words := strings.Fields(transcript)
			n := len(strings.Fields(p))
			if len(words) <= n {
				return "", true
			}
			return strings.Join(words[n:], " "), true
		}
	}
	return "", false
}

// Describe renders the parsed intent for the confirmation card.
func (in Intent) Describe() string {
	switch in.Kind {
	case IntentStatus:
		return "Show agent status"
	case IntentPause:
		return "Pause the agent"
	case IntentResume:
		return "Resume the agent"
	case IntentStopControl:
		return "Stop screen control"
	case IntentStartControl:
		return "Start screen control (consent popup will still ask)"
	case IntentScreenshot:
		return "Take a screenshot (needs an active control session)"
	case IntentOpenApp:
		return "Open " + in.App
	case IntentTypeText:
		return "Type this exact text into the focused app"
	case IntentSetClipboard:
		return "Copy this exact text to the clipboard"
	default:
		return string(in.Kind)
	}
}

// AuditDetail is the redacted audit record for one voice command.
// Raw transcript is included ONLY when storeTranscript is explicitly
// enabled locally (default off). Raw audio is never stored.
func AuditDetail(res Result, outcome string, storeTranscript bool) string {
	sum := sha256.Sum256([]byte(res.Transcript))
	detail := fmt.Sprintf("intent=%s app=%s transcript_len=%d transcript_sha256=%s confidence=%.2f outcome=%s",
		res.Intent.Kind, res.Intent.App, len([]rune(res.Transcript)),
		hex.EncodeToString(sum[:])[:16], res.Confidence, outcome)
	if storeTranscript {
		detail += fmt.Sprintf(" transcript=%q", res.Transcript)
	}
	return detail
}

// --- Listening state machine (pure logic, platform drives timers) ---

type State int

const (
	StateIdle State = iota
	StateListening
	StateTranscribing
	StateConfirming
)

func (s State) String() string {
	switch s {
	case StateListening:
		return "listening"
	case StateTranscribing:
		return "transcribing"
	case StateConfirming:
		return "confirming"
	default:
		return "idle"
	}
}

// Machine enforces push-to-talk transitions: start only from idle,
// stop/cancel/timeout always return to idle, no always-listening.
type Machine struct{ State State }

// Press is the push-to-talk button/hotkey: idle→listening,
// listening→transcribing (stop & process). Other states ignore.
func (m *Machine) Press() (started, stopped bool) {
	switch m.State {
	case StateIdle:
		m.State = StateListening
		return true, false
	case StateListening:
		m.State = StateTranscribing
		return false, true
	}
	return false, false
}

// Cancel (Esc / notification action / timeout) from any state.
func (m *Machine) Cancel() { m.State = StateIdle }

// TranscriptReady moves transcribing→confirming (or idle when the
// result executes immediately / is denied).
func (m *Machine) TranscriptReady(needsConfirmation bool) {
	if m.State != StateTranscribing {
		m.State = StateIdle
		return
	}
	if needsConfirmation {
		m.State = StateConfirming
	} else {
		m.State = StateIdle
	}
}

// ConfirmDone ends a confirmation either way.
func (m *Machine) ConfirmDone() { m.State = StateIdle }
