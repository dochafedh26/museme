//go:build windows

// Push-to-talk voice (v1.1, free-form inbox in v1.2). Talk like a
// human: the transcript is forwarded to the agent voice inbox and
// the paired Muse interprets it naturally (EN/FR/AR/dialect),
// acting through the normal tools where consent gates apply. Only
// obvious fast-paths (stop/pause/status) execute locally. Voice is
// INPUT only: it can never approve a consent prompt, create/use an
// approval rule, elevate, or bypass a gate — a transcript saying
// "approve" is just inbox text. No wake
// word, no always-listening: recording starts only from the tray
// menu item or the global hotkey (default Ctrl+Alt+M, configurable
// in tray.json "voice_hotkey": "ctrl+alt+m" style), shows a
// listening balloon + tooltip, and stops on second press, Esc, or
// a 10-second timeout.
//
// Recognizer chain, local only, no audio leaves the machine:
//  1. whisper.cpp sidecar, if the user placed whisper-cli.exe +
//     a ggml model in <trayDir>\voice\ (see docs/VOICE.md for the
//     consented, hash-verified model download). Audio is captured
//     via winmm waveIn at device-native format, converted to
//     16 kHz mono WAV, transcribed, then deleted.
//  2. Windows SAPI (System.Speech) via a hidden PowerShell helper,
//     if a recognizer for the configured culture is installed
//     (EN/FR typically; Arabic SAPI recognizers generally do not
//     exist — use whisper for Arabic). Dictation grammar, offline.
//
// If neither is available the tray says so plainly; it never falls
// back to a cloud recognizer.
//
// No parser gate and no confirmation card for the utterance
// itself: confirmation happens at the consent card for whatever
// sensitive action Muse attempts, or Muse asks back via voice
// reply when the instruction is destructive/ambiguous. The tray
// shows an instant local "Muse heard you: …" balloon the moment
// the final transcript exists (before network/brain), a
// waiting/working tooltip, and Muse's
// reply as a balloon. Pending requests can be cancelled from the
// tray menu. Audit goes to <trayDir>\voice.log: result/transcript
// length+hash only; the inbox copy is agent-memory-only, 30-min
// expiry, deleted after reply/cancel/delivery.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"museme/internal/audiocap"
	"museme/internal/voice"
)

const (
	voiceHotkeyID   = 0x4D01 // 'M'
	voiceEscID      = 0x4D02
	wmHotkey        = 0x0312
	modAlt          = 0x0001
	modControl      = 0x0002
	modShift        = 0x0004
	modNoRepeat     = 0x4000
	voiceMaxSeconds = 10
)

var (
	procRegisterHotKey   = user32.NewProc("RegisterHotKey")
	procUnregisterHotKey = user32.NewProc("UnregisterHotKey")
	winmm                = syscall.NewLazyDLL("winmm.dll")
)

var voiceState struct {
	mu      sync.Mutex
	machine voice.Machine
	cancel  context.CancelFunc
	// partialCancel kills an in-flight partial whisper-cli so it
	// never competes for CPU with the final transcription (1.2.3).
	partialCancel context.CancelFunc
	wavPath       string
	using         string // "whisper" | "sapi"
	capture       *micCapture
}

// cancelPartialWhisper stops any in-flight partial transcription.
func cancelPartialWhisper() {
	voiceState.mu.Lock()
	cancel := voiceState.partialCancel
	voiceState.partialCancel = nil
	voiceState.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// voiceConfig reads optional tray.json voice fields without
// disturbing the main config struct round-trip: fields are added
// to trayConfig in main_windows.go.
func voiceHotkeySpec() (mods uint32, vk uint32, label string) {
	spec := strings.ToLower(strings.TrimSpace(cfg.VoiceHotkey))
	if spec == "" {
		spec = "ctrl+alt+m"
	}
	label = spec
	for _, part := range strings.Split(spec, "+") {
		switch strings.TrimSpace(part) {
		case "ctrl", "control":
			mods |= modControl
		case "alt":
			mods |= modAlt
		case "shift":
			mods |= modShift
		default:
			if len(part) == 1 {
				vk = uint32(strings.ToUpper(part)[0])
			}
		}
	}
	if vk == 0 || mods == 0 {
		return modControl | modAlt, 'M', "ctrl+alt+m"
	}
	return mods, vk, label
}

// registerVoiceHotkey is called once the tray window exists.
// Conflict (another app owns the combo) is reported, not fatal:
// the menu item still works.
func registerVoiceHotkey() {
	mods, vk, label := voiceHotkeySpec()
	ret, _, _ := procRegisterHotKey.Call(hwnd, voiceHotkeyID,
		uintptr(mods|modNoRepeat), uintptr(vk))
	if ret == 0 {
		balloon("Muse",
			"Hotkey "+label+" is taken by another app; use tray menu Push to talk, or set voice_hotkey in tray.json.")
	}
}

func voiceListening() bool {
	voiceState.mu.Lock()
	defer voiceState.mu.Unlock()
	return voiceState.machine.State == voice.StateListening
}

// voicePress is the push-to-talk toggle (menu + hotkey).
func voicePress() {
	voiceState.mu.Lock()
	started, stopped := voiceState.machine.Press()
	voiceState.mu.Unlock()
	switch {
	case started:
		go voiceStart()
	case stopped:
		voiceStopAndTranscribe()
	}
}

// voiceCancel is Esc while listening / timeout.
func voiceCancel(reason string) {
	voiceState.mu.Lock()
	was := voiceState.machine.State
	voiceState.machine.Cancel()
	cancel := voiceState.cancel
	voiceState.cancel = nil
	wav := voiceState.wavPath
	voiceState.wavPath = ""
	cap := voiceState.capture
	voiceState.capture = nil
	voiceState.mu.Unlock()
	cancelPartialWhisper()
	if cancel != nil {
		cancel()
	}
	procUnregisterHotKey.Call(hwnd, voiceEscID)
	if cap != nil {
		cap.Abort()
	}
	if wav != "" {
		_ = os.Remove(wav)
	}
	if was == voice.StateListening {
		voiceSessionEvent("cancel", "")
		balloon("Muse", "Talking to Muse cancelled ("+reason+").")
		updateTooltip()
	}
}

func whisperPaths() (exe, model string, ok bool) {
	dir := filepath.Join(trayDir, "voice")
	exe = filepath.Join(dir, "whisper-cli.exe")
	if _, err := os.Stat(exe); err != nil {
		exe = filepath.Join(dir, "main.exe") // older whisper.cpp name
		if _, err := os.Stat(exe); err != nil {
			return "", "", false
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		n := strings.ToLower(e.Name())
		if strings.HasPrefix(n, "ggml-") && strings.HasSuffix(n, ".bin") {
			return exe, filepath.Join(dir, e.Name()), true
		}
	}
	return "", "", false
}

func voiceStart() {
	voiceSessionEvent("start", "") // speaking alert, instantly
	// Esc cancels only while listening (registered/unregistered
	// around the session so we never steal Esc globally).
	procRegisterHotKey.Call(hwnd, voiceEscID, modNoRepeat, 0x1B) // VK_ESCAPE
	ctx, cancel := context.WithTimeout(context.Background(),
		(voiceMaxSeconds+3)*time.Second)
	voiceState.mu.Lock()
	voiceState.cancel = cancel
	voiceState.mu.Unlock()
	go func() {
		<-ctx.Done()
		if voiceListening() {
			// Timeout = stop and transcribe what we have, same
			// as second press; SAPI helper is killed by ctx.
			voicePress()
		}
	}()

	if _, model, ok := whisperPaths(); ok {
		// waveIn capture at device-native format, converted to
		// 16 kHz mono in software. Enumerates devices and
		// negotiates; clear error when no mic exists (VM
		// without passthrough) vs format/driver failure.
		cap, err := startMicCapture()
		if err != nil {
			voiceFail(err.Error())
			return
		}
		voiceState.mu.Lock()
		voiceState.capture = cap
		voiceState.using = "whisper:" + filepath.Base(model)
		voiceState.mu.Unlock()
		f := cap.Format()
		balloon("Muse 🎙", fmt.Sprintf(
			"Muse is listening (whisper, local, %s %d Hz/%dch)… press hotkey again to stop, Esc to cancel.",
			cap.Device(), f.Rate, f.Channels))
		go voicePartialLoop()
		updateTooltip()
		return
	}
	if cfg.VoiceLanguage == "ar" || true {
		// Pro path: in-app whisper, no Windows language pack.
		voiceState.mu.Lock()
		voiceState.machine.Cancel()
		voiceState.mu.Unlock()
		voiceSessionEvent("cancel", "")
		go ensureWhisperDownload()
		return
	}
	// SAPI fallback: helper blocks until speech or timeout; it
	// owns capture+recognition, so "stop" = wait for its result,
	// Esc/timeout kills it.
	voiceState.mu.Lock()
	voiceState.using = "sapi"
	voiceState.mu.Unlock()
	balloon("Muse 🎙", "Muse is listening (Windows speech, local)… speak now, Esc to cancel.")
	updateTooltip()
	go voiceSAPI(ctx)
}

// voiceFail is a terminal path: ALWAYS publish cancel so the
// agent speaking state clears and Muse's voice-wait wakes with
// cancelled instead of hanging (live bug: MCI failure left
// voice_speaking stuck true, no partial/final/inbox).
func voiceFail(msg string) {
	voiceState.mu.Lock()
	voiceState.machine.Cancel()
	cap := voiceState.capture
	voiceState.capture = nil
	voiceState.mu.Unlock()
	cancelPartialWhisper()
	if cap != nil {
		cap.Abort()
	}
	procUnregisterHotKey.Call(hwnd, voiceEscID)
	if currentVoiceSessionID() != "" {
		voiceSessionEvent("cancel", "")
	}
	balloon("Muse", msg)
	updateTooltip()
	voiceAudit(voice.Result{}, "error: "+msg)
}

func voiceStopAndTranscribe() {
	// Kill any in-flight partial whisper-cli immediately: the
	// final pass gets the CPU, not a stale partial (1.2.3).
	cancelPartialWhisper()
	procUnregisterHotKey.Call(hwnd, voiceEscID)
	voiceState.mu.Lock()
	using := voiceState.using
	cap := voiceState.capture
	voiceState.capture = nil
	voiceState.mu.Unlock()
	updateTooltip()
	if !strings.HasPrefix(using, "whisper") {
		return
	}
	if cap == nil {
		voiceFail("microphone capture was not running")
		return
	}
	samples := cap.Stop() // 16 kHz mono, converted in software
	if len(samples) == 0 {
		// Terminal final-empty clears speaking; Muse wakes.
		voiceSessionEvent("final", "")
		balloon("Muse", "I didn't hear anything — no audio captured. Check the microphone device.")
		voiceAudit(voice.Result{}, "empty capture")
		return
	}
	wav := filepath.Join(os.TempDir(),
		fmt.Sprintf("museme-voice-%d.wav", time.Now().UnixNano()))
	if err := os.WriteFile(wav, audiocap.WAV(samples), 0o600); err != nil {
		voiceFail("save recording failed: " + err.Error())
		return
	}
	go func() {
		defer os.Remove(wav) // raw audio never kept
		exe, model, ok := whisperPaths()
		if !ok {
			voiceFail("whisper sidecar disappeared")
			return
		}
		lang := cfg.VoiceLanguage
		if lang == "" {
			lang = "auto"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, exe,
			"-m", model, "-f", wav, "-l", lang,
			"--no-timestamps", "--no-prints").Output()
		if err != nil {
			voiceFail("whisper transcription failed: " + err.Error())
			return
		}
		voiceHandleTranscript(strings.TrimSpace(string(out)), -1)
	}()
}

// voiceSAPI runs the System.Speech dictation helper. Culture from
// tray.json voice_language (e.g. "fr-FR", "en-US"); empty = the
// default installed recognizer. No recognizer = honest error.
func voiceSAPI(ctx context.Context) {
	culture := cfg.VoiceLanguage
	script := `
$ErrorActionPreference='Stop'
Add-Type -AssemblyName System.Speech
$culture = '` + strings.ReplaceAll(culture, "'", "") + `'
if ($culture -and $culture -ne 'auto') {
  $rec = New-Object System.Speech.Recognition.SpeechRecognitionEngine(
    [System.Globalization.CultureInfo]::new($culture))
} else {
  $rec = New-Object System.Speech.Recognition.SpeechRecognitionEngine
}
$rec.LoadGrammar((New-Object System.Speech.Recognition.DictationGrammar))
$rec.SetInputToDefaultAudioDevice()
$r = $rec.Recognize([TimeSpan]::FromSeconds(` + strconv.Itoa(voiceMaxSeconds) + `))
if ($null -eq $r) { Write-Output '{"text":"","confidence":0}'; exit 0 }
@{text=$r.Text; confidence=$r.Confidence} | ConvertTo-Json -Compress
`
	cmd := exec.CommandContext(ctx, "powershell.exe",
		"-NoProfile", "-NonInteractive", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	if ctx.Err() != nil && !voiceListening() {
		return // cancelled
	}
	if err != nil {
		voiceFail("Windows speech recognition unavailable (no recognizer installed for this language?). " +
			"Install a speech language pack, or add the whisper sidecar — see docs/VOICE.md. Detail: " +
			strings.TrimSpace(string(out)))
		return
	}
	var parsed struct {
		Text       string  `json:"text"`
		Confidence float64 `json:"confidence"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		voiceFail("speech helper returned unreadable output")
		return
	}
	// Move listening→transcribing so the state machine contract
	// holds for the SAPI path too.
	voiceState.mu.Lock()
	if voiceState.machine.State == voice.StateListening {
		voiceState.machine.State = voice.StateTranscribing
	}
	voiceState.mu.Unlock()
	procUnregisterHotKey.Call(hwnd, voiceEscID)
	voiceHandleTranscript(parsed.Text, parsed.Confidence)
}

// voiceHandleTranscript: instant local ack first, then fast-path
// locally or forward everything else to Muse. Never "unknown
// command". v1.2.2: the "Muse heard you" balloon shows the
// moment the final transcript exists — before any network call
// or Muse round-trip — and the final session event is the
// single enqueue (no second POST /v1/voice/inbox; that fallback
// only runs, with the same session_id, if the final response is
// lost, and the agent dedupes it to the same inbox id).
func voiceHandleTranscript(transcript string, confidence float64) {
	transcript = strings.TrimSpace(transcript)
	finalAt := time.Now().UTC()
	voiceState.mu.Lock()
	voiceState.machine.TranscriptReady(false)
	voiceState.mu.Unlock()
	updateTooltip()
	res := voice.Result{Transcript: transcript, Confidence: confidence}
	if transcript == "" {
		voiceSessionEvent("final", "") // terminal: clears speaking
		balloon("Muse", "I didn't hear anything — try again.")
		voiceAudit(res, "empty transcript")
		return
	}
	// Instant local ack: before fast-path, network, or brain.
	balloon("Muse 🎙", "Muse heard you: "+truncate(transcript, 160))
	heardAckAt := time.Now().UTC()
	sessionID := currentVoiceSessionID()
	if intent, ok := voice.FastPath(transcript, confidence); ok {
		// Terminal event, marked fast-path so the agent does not
		// also enqueue it for Muse.
		_, _ = voiceSessionFinal(transcript, confidence, true, finalAt, heardAckAt)
		clearVoiceSession(sessionID)
		res.Intent = intent
		outcome := voiceExecute(intent)
		voiceAudit(res, "fast-path "+outcome)
		return
	}
	// Free-form instruction for Muse. Language is the configured
	// recognizer language (whisper auto-detects; Muse interprets
	// the transcript itself, dialect included). Capture timing
	// before the final POST clears the session on success.
	voiceSessionMu.Lock()
	speakingAt, partialAt := voiceSpeakingAt, voicePartialAt
	voiceSessionMu.Unlock()
	resp, err := voiceSessionFinal(transcript, confidence, false, finalAt, heardAckAt)
	id, _ := resp["id"].(string)
	if sessionID == "" {
		if ev, ok := resp["event"].(map[string]any); ok {
			sessionID, _ = ev["session_id"].(string)
		}
	}
	if err != nil || id == "" {
		// Final response lost or enqueue failed agent-side:
		// fallback inbox post with the SAME session_id and
		// timestamps. If the final actually landed, the agent
		// returns the same id with deduped=true.
		lang := cfg.VoiceLanguage
		if lang == "" {
			lang = "auto"
		}
		payload := map[string]any{
			"transcript": transcript, "language": lang,
			"confidence": confidence, "source": "windows-tray",
			"session_id": sessionID,
			"final_at":   finalAt, "heard_ack_at": heardAckAt,
		}
		if !speakingAt.IsZero() {
			payload["speaking_at"] = speakingAt
		}
		if !partialAt.IsZero() {
			payload["partial_at"] = partialAt
		}
		resp, err = apiCall("POST", "/v1/voice/inbox", payload)
		clearVoiceSession(sessionID)
		if err != nil {
			balloon("Muse",
				"Could not send to Muse (agent unreachable?): "+err.Error())
			voiceAudit(res, "final+inbox post failed: "+err.Error())
			return
		}
		id, _ = resp["id"].(string)
	}
	deduped, _ := resp["deduped"].(bool)
	// No second "Sent" balloon: the heard-you ack already showed;
	// waiting/working state is in the tooltip, reply balloons next.
	voiceAudit(res, fmt.Sprintf("sent to Muse inbox id=%s deduped=%v", id, deduped))
	go pollVoiceReplies()
}

// pollVoiceReplies fetches Muse replies + queue counts, shows
// replies as balloons, confirms delivery (agent deletes the item),
// and maintains the waiting/working indicator. Called from the
// poll loop (every 500ms while pending/working, else ~2s) and
// right after sending.
func pollVoiceReplies() {
	var resp struct {
		Replies []struct {
			ID    string `json:"id"`
			Reply string `json:"reply"`
		} `json:"replies"`
		Pending int `json:"pending_voice"`
		Working int `json:"voice_working"`
	}
	if err := apiCallJSON("GET", "/v1/voice/replies", nil, &resp); err != nil {
		return
	}
	st.mu.Lock()
	wasWorking := st.voiceWorking
	st.voicePending, st.voiceWorking = resp.Pending, resp.Working
	st.mu.Unlock()
	if resp.Working > 0 && wasWorking == 0 {
		balloon("Muse 🎙", "Muse is working on your voice request…")
	}
	for _, r := range resp.Replies {
		balloon("Muse 💬", truncate(r.Reply, 240))
		st.mu.Lock()
		st.lastVoiceReply = r.Reply
		st.mu.Unlock()
		_, _ = apiCall("POST", "/v1/voice/delivered", map[string]any{"id": r.ID})
	}
	updateTooltip()
}

// cancelVoiceRequests deletes pending/working voice requests.
func cancelVoiceRequests() {
	resp, err := apiCall("POST", "/v1/voice/cancel", map[string]any{"all": true})
	if err != nil {
		balloon("Muse", "Cancel failed: "+err.Error())
		return
	}
	balloon("Muse",
		fmt.Sprintf("Cancelled %v voice request(s).", resp["cancelled"]))
	go pollVoiceReplies()
}

// voiceExecute runs ONLY the local fast-paths. Anything else is
// forwarded to Muse; this guard is the second line so a future
// caller cannot resurrect parser-executed voice actions.
func voiceExecute(in voice.Intent) string {
	switch in.Kind {
	case voice.IntentStatus:
		st.mu.Lock()
		msg := fmt.Sprintf("Agent: connected=%v mode=%s paused=%v paired=%v version=%s",
			st.connected, st.mode, st.paused, st.paired, st.version)
		st.mu.Unlock()
		if active, until := controlActive(); active {
			msg += fmt.Sprintf("; screen control until %s", until.Format("15:04"))
		}
		balloon("MuseME status", msg)
		return "ok: " + msg
	case voice.IntentPause:
		_, err := apiCall("POST", "/v1/control", map[string]any{"paused": true})
		return resultOf(err, "paused")
	case voice.IntentStopControl:
		clearControl()
		overlayNotify()
		updateTrayIcon()
		notifyAgentControlStop()
		balloon("MuseME", "Screen control stopped (voice).")
		return "ok: control stopped"
	}
	return "forwarded to Muse (not a local fast-path)"
}

func resultOf(err error, ok string) string {
	if err != nil {
		balloon("Muse", "Failed: "+err.Error())
		return "error: " + err.Error()
	}
	balloon("Muse", ok)
	return "ok: " + ok
}

func voiceAudit(res voice.Result, outcome string) {
	line := time.Now().UTC().Format(time.RFC3339) + " " +
		voice.AuditDetail(res, outcome, cfg.VoiceStoreTranscript) + "\n"
	f, err := os.OpenFile(filepath.Join(trayDir, "voice.log"),
		os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// voicePartialLoop snapshots captured audio every 1.8s, converts
// to 16 kHz mono WAV, transcribes window, streams partial
// transcript. Best-effort: final is authoritative. Snapshot
// comes from the in-memory waveIn buffer, no MCI save.
func voicePartialLoop() {
	for voiceListening() {
		time.Sleep(1800 * time.Millisecond)
		if !voiceListening() {
			return
		}
		voiceState.mu.Lock()
		cap := voiceState.capture
		voiceState.mu.Unlock()
		if cap == nil {
			return
		}
		samples := cap.Snapshot()
		if len(samples) < audiocap.TargetRate/2 {
			continue // <0.5s, nothing useful yet
		}
		snap := filepath.Join(os.TempDir(),
			fmt.Sprintf("museme-voice-partial-%d.wav", time.Now().UnixNano()))
		if err := os.WriteFile(snap, audiocap.WAV(samples), 0o600); err != nil {
			continue
		}
		exe, model, ok := whisperPaths()
		if !ok {
			os.Remove(snap)
			continue
		}
		lang := cfg.VoiceLanguage
		if lang == "" {
			lang = "auto"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		voiceState.mu.Lock()
		voiceState.partialCancel = cancel
		voiceState.mu.Unlock()
		out, err := exec.CommandContext(ctx, exe, "-m", model, "-f", snap, "-l", lang, "--no-timestamps", "--no-prints").Output()
		voiceState.mu.Lock()
		voiceState.partialCancel = nil
		voiceState.mu.Unlock()
		cancel()
		os.Remove(snap)
		if err == nil && voiceListening() && strings.TrimSpace(string(out)) != "" {
			voiceSessionEvent("partial", strings.TrimSpace(string(out)))
		}
	}
}
