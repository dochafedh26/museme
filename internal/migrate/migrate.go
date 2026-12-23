// Package migrate removes legacy MuseME voice artifacts left by
// pre-1.3.0 installs. Voice was removed in v1.3.0; Setup (elevated,
// tray stopped) and the tray (on startup, for upgrades that swap the
// executables without Setup) both call this so an upgrade does not
// leave a whisper sidecar/model or dead voice settings behind.
//
// Safety: only files MuseME itself created or downloaded into the
// dedicated <trayDir>/voice folder are removed, by exact known name
// or known pattern, and only regular files. Anything else in that
// folder (and everything outside it: tray.json contents other than
// the voice keys, tray.key, voice.log, screenshots, the workspace)
// is user data and is left untouched. The voice folder itself is
// removed only when it ends up empty.
package migrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// VoiceConfigKeys are the tray.json keys the removed voice feature
// used. They are stripped on migration; every other key is kept
// byte-for-byte at the value level.
var VoiceConfigKeys = []string{
	"voice_hotkey",
	"voice_language",
	"voice_store_transcript",
}

// isVoiceArtifact reports whether name (a base name inside the tray
// voice folder) is a file MuseME's voice feature created or
// downloaded: the whisper.cpp sidecar executable (current and older
// name), its extracted DLLs, the sidecar zip, ggml models, and
// interrupted-download ".part" files for the zip/model.
func isVoiceArtifact(name string) bool {
	n := strings.ToLower(name)
	switch n {
	case "whisper-cli.exe", "main.exe",
		"whisper-bin-x64.zip", "whisper-bin-x64.zip.part":
		return true
	}
	if strings.HasSuffix(n, ".dll") {
		// The download extracted only whisper-cli.exe + its DLLs
		// into this dedicated folder.
		return true
	}
	if strings.HasPrefix(n, "ggml-") &&
		(strings.HasSuffix(n, ".bin") || strings.HasSuffix(n, ".bin.part")) {
		return true
	}
	return false
}

// RemoveVoiceArtifacts deletes the known voice files from
// <trayDir>/voice and removes that folder if it becomes empty. It
// returns the paths removed. A missing tray/voice folder is not an
// error (fresh install, or migration already ran). A voice path
// that is not a real directory (symlink/junction/file) is left
// alone entirely: following it could delete files outside the tray
// folder. Individual removal failures are collected and returned
// after attempting the rest; callers treat this as best-effort and
// never block startup or install on it.
func RemoveVoiceArtifacts(trayDir string) ([]string, error) {
	if strings.TrimSpace(trayDir) == "" {
		return nil, fmt.Errorf("empty tray dir")
	}
	voiceDir := filepath.Join(trayDir, "voice")
	info, err := os.Lstat(voiceDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, nil
	}
	entries, err := os.ReadDir(voiceDir)
	if err != nil {
		return nil, err
	}
	var removed []string
	var errs []error
	for _, e := range entries {
		if e.IsDir() || !isVoiceArtifact(e.Name()) {
			continue
		}
		// Only regular files: never follow a symlink/junction
		// planted inside the folder to somewhere else.
		fi, err := os.Lstat(filepath.Join(voiceDir, e.Name()))
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		path := filepath.Join(voiceDir, e.Name())
		if err := os.Remove(path); err != nil {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, path)
	}
	// Remove the folder only if nothing (user files included)
	// remains in it; os.Remove fails on a non-empty directory.
	if err := os.Remove(voiceDir); err == nil {
		removed = append(removed, voiceDir)
	}
	return removed, errors.Join(errs...)
}

// StripVoiceConfigKeys removes VoiceConfigKeys from a tray.json
// document, preserving every other key and value. It returns the
// original bytes and changed=false when no voice key is present, so
// callers can skip rewriting the file on every startup.
func StripVoiceConfigKeys(data []byte) (out []byte, changed bool, err error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, false, fmt.Errorf("parse tray config: %w", err)
	}
	for _, k := range VoiceConfigKeys {
		if _, ok := doc[k]; ok {
			delete(doc, k)
			changed = true
		}
	}
	if !changed {
		return data, false, nil
	}
	out, err = json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, false, err
	}
	return append(out, '\n'), true, nil
}

// StripVoiceConfigFile strips the voice keys from the tray.json at
// path in place (atomic tmp+rename, 0600). A missing file is not an
// error. It reports whether the file was rewritten.
func StripVoiceConfigFile(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	out, changed, err := StripVoiceConfigKeys(data)
	if err != nil || !changed {
		return false, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, nil
}

// CleanupTrayDir runs the full voice migration for one tray folder:
// strip the voice config keys from tray.json and remove the voice
// artifacts. Best-effort: both halves are attempted even if one
// fails, and the combined error (if any) is returned for logging.
// It never touches tray.key, voice.log or any other file.
func CleanupTrayDir(trayDir string) (removed []string, configStripped bool, err error) {
	configStripped, cfgErr := StripVoiceConfigFile(filepath.Join(trayDir, "tray.json"))
	removed, rmErr := RemoveVoiceArtifacts(trayDir)
	return removed, configStripped, errors.Join(cfgErr, rmErr)
}
