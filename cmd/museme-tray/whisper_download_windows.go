//go:build windows

package main

import (
	"archive/zip"
	"fmt"
	"io"
	"museme/internal/voicert"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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

var voiceSessionID string

func voiceSessionEvent(kind, transcript string) {
	if voiceSessionID == "" {
		voiceSessionID = fmt.Sprintf("%d", time.Now().UnixNano())
	}
	lang := cfg.VoiceLanguage
	if lang == "" {
		lang = "auto"
	}
	_, _ = apiCall("POST", "/v1/voice/session/"+kind, map[string]any{"session_id": voiceSessionID, "transcript": transcript, "language": lang, "source": "windows-tray"})
	if kind == "final" || kind == "cancel" {
		voiceSessionID = ""
	}
}
