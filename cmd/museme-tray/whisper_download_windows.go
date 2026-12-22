//go:build windows

package main

import (
	"archive/zip"
	"fmt"
	"io"
	"museme/internal/voice"
	"museme/internal/voicert"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var whisperDownloading bool

func downloadVerified(a voicert.Artifact, dest string) error {
	resp, err := http.Get(a.URL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download %s: %s", a.Name, resp.Status)
	}
	tmp := dest + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, resp.Body)
	f.Close()
	if err != nil {
		os.Remove(tmp)
		return err
	}
	fh, err := os.Open(tmp)
	if err != nil {
		return err
	}
	err = voicert.Verify(fh, a.SHA256)
	fh.Close()
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("%s %w", a.Name, err)
	}
	return os.Rename(tmp, dest)
}
func ensureWhisperDownload() {
	if whisperDownloading {
		return
	}
	whisperDownloading = true
	defer func() { whisperDownloading = false }()
	dir := filepath.Join(trayDir, "voice")
	os.MkdirAll(dir, 0700)
	balloon("Muse", "Downloading whisper (sidecar + tiny model, SHA-256 verified)…")
	zipPath := filepath.Join(dir, voicert.WhisperSidecar.Name)
	if err := downloadVerified(voicert.WhisperSidecar, zipPath); err != nil {
		balloon("Muse", "Whisper sidecar download failed: "+err.Error())
		return
	}
	z, err := zip.OpenReader(zipPath)
	if err != nil {
		balloon("Muse", "Whisper zip invalid")
		return
	}
	defer z.Close()
	for _, f := range z.File {
		base := filepath.Base(f.Name)
		if !(strings.HasSuffix(base, ".exe") || strings.HasSuffix(base, ".dll")) {
			continue
		}
		if base != "whisper-cli.exe" && !strings.HasSuffix(base, ".dll") {
			continue
		}
		rc, _ := f.Open()
		out, _ := os.Create(filepath.Join(dir, base))
		io.Copy(out, rc)
		out.Close()
		rc.Close()
	}
	if err := downloadVerified(voicert.WhisperModel, filepath.Join(dir, voicert.WhisperModel.Name)); err != nil {
		balloon("Muse", "Whisper model download failed: "+err.Error())
		return
	}
	balloon("Muse", "Whisper ready (EN/FR/AR, offline). Push to talk to Muse again.")
	_ = time.Now
}
func deleteWhisper() {
	dir := filepath.Join(trayDir, "voice")
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		os.Remove(filepath.Join(dir, e.Name()))
	}
	balloon("Muse", "Whisper sidecar + model deleted.")
}

// Voice session state (v1.2.2 latency): one session_id per
// utterance plus the local timestamps the agent stamps onto the
// event/inbox item/status. speaking_at is captured before the
// start POST (that event is Muse's prewarm wake), partial_at at
// the first partial, final_at when the transcript is ready and
// heard_ack_at when the instant "Muse heard you" balloon shows —
// all before the final POST, so the perceived ack never waits on
// network or brain. The final POST is the single enqueue; the
// agent dedupes by session_id, so retrying it (or the fallback
// inbox post) with the same id can never double-enqueue.
var voiceSessionMu sync.Mutex
var voiceSessionID string
var voiceSpeakingAt, voicePartialAt, voiceFinalAt, voiceHeardAckAt time.Time

type voiceSessionOpts struct {
	confidence *float64
	fastPath   bool
	finalAt    time.Time
	heardAckAt time.Time
}

func currentVoiceSessionID() string {
	voiceSessionMu.Lock()
	defer voiceSessionMu.Unlock()
	return voiceSessionID
}

// clearVoiceSession ends the session if id is still current
// (terminal: final delivered, fallback attempted, or cancelled).
func clearVoiceSession(id string) {
	voiceSessionMu.Lock()
	defer voiceSessionMu.Unlock()
	if voiceSessionID == id {
		voiceSessionID = ""
		voiceSpeakingAt, voicePartialAt = time.Time{}, time.Time{}
		voiceFinalAt, voiceHeardAckAt = time.Time{}, time.Time{}
	}
}

func voiceSessionEvent(kind, transcript string) (map[string]any, error) {
	return voiceSessionEventOpts(kind, transcript, voiceSessionOpts{})
}

// voiceSessionFinal posts the final transcript (the single
// enqueue for free-form speech; fastPath finals never enqueue).
func voiceSessionFinal(transcript string, confidence float64, fastPath bool, finalAt, heardAckAt time.Time) (map[string]any, error) {
	return voiceSessionEventOpts("final", transcript, voiceSessionOpts{
		confidence: &confidence, fastPath: fastPath,
		finalAt: finalAt, heardAckAt: heardAckAt,
	})
}

func voiceSessionEventOpts(kind, transcript string, opts voiceSessionOpts) (map[string]any, error) {
	now := time.Now().UTC()
	voiceSessionMu.Lock()
	if kind == "start" || voiceSessionID == "" {
		// A fresh press is a fresh utterance, even if a previous
		// final POST failed and left its session behind.
		voiceSessionID = fmt.Sprintf("%d", now.UnixNano())
		voiceSpeakingAt, voicePartialAt = now, time.Time{}
		voiceFinalAt, voiceHeardAckAt = time.Time{}, time.Time{}
	}
	if kind == "partial" && voicePartialAt.IsZero() {
		voicePartialAt = now
	}
	if !opts.finalAt.IsZero() {
		voiceFinalAt = opts.finalAt.UTC()
	}
	if !opts.heardAckAt.IsZero() {
		voiceHeardAckAt = opts.heardAckAt.UTC()
	}
	if kind == "final" && voiceFinalAt.IsZero() {
		voiceFinalAt = now
	}
	sessionID := voiceSessionID
	speakingAt, partialAt := voiceSpeakingAt, voicePartialAt
	finalAt, heardAckAt := voiceFinalAt, voiceHeardAckAt
	voiceSessionMu.Unlock()

	lang := cfg.VoiceLanguage
	if lang == "" {
		lang = "auto"
	}
	payload := map[string]any{
		"session_id": sessionID, "transcript": transcript,
		"language": lang, "source": "windows-tray",
	}
	if kind == "start" {
		payload["prewarm"] = true
	}
	if !speakingAt.IsZero() {
		payload["speaking_at"] = speakingAt
	}
	if !partialAt.IsZero() {
		payload["partial_at"] = partialAt
	}
	if kind == "final" && !finalAt.IsZero() {
		payload["final_at"] = finalAt
	}
	if kind == "final" && !heardAckAt.IsZero() {
		payload["heard_ack_at"] = heardAckAt
	}
	if opts.confidence != nil {
		payload["confidence"] = *opts.confidence
	}
	if opts.fastPath {
		payload["fast_path"] = true
	}
	// Prepare-only intent hint from partial/final (agent also
	// classifies; metadata only, never executed here).
	if (kind == "partial" || kind == "final") && transcript != "" {
		if hint := voice.IntentHint(transcript); hint.Kind != "" {
			payload["intent_hint"] = hint.Kind
			payload["intent_app"] = hint.App
			payload["intent_target"] = hint.Target
		}
	}
	resp, err := apiCall("POST", "/v1/voice/session/"+kind, payload)
	if err == nil && (kind == "final" || kind == "cancel") {
		clearVoiceSession(sessionID)
	}
	// On error the session is kept so the caller can retry the
	// final / fallback inbox post with the SAME session_id; the
	// agent dedupes, so a lost response cannot double-enqueue.
	return resp, err
}
