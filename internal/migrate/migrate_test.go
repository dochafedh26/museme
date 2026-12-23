package migrate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// Legacy install: voice sidecar/model/settings are removed, every
// other tray file and any unknown file inside voice/ survives.
func TestCleanupTrayDirRemovesOnlyVoiceArtifacts(t *testing.T) {
	dir := t.TempDir()
	voiceDir := filepath.Join(dir, "voice")
	for _, name := range []string{
		"whisper-cli.exe", "main.exe", "whisper.dll", "ggml-base.dll",
		"whisper-bin-x64.zip", "ggml-tiny-q5_1.bin",
		"ggml-small.bin.part", "WHISPER-CLI.EXE",
	} {
		write(t, filepath.Join(voiceDir, name), "x")
	}
	// Not MuseME voice artifacts: must survive.
	write(t, filepath.Join(voiceDir, "my-notes.txt"), "user data")
	write(t, filepath.Join(voiceDir, "custom-model.bin"), "user model")
	write(t, filepath.Join(voiceDir, "subdir", "keep.txt"), "nested")
	write(t, filepath.Join(dir, "tray.key"), "seed")
	write(t, filepath.Join(dir, "voice.log"), "audit")
	write(t, filepath.Join(dir, "tray.json"), `{
  "addr": "100.64.0.1:8765",
  "fingerprint": "ab12",
  "allow_screen_control": true,
  "voice_hotkey": "ctrl+alt+m",
  "voice_language": "fr",
  "voice_store_transcript": true,
  "update_repo": "dochafedh26/museme"
}`+"\n")

	removed, stripped, err := CleanupTrayDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !stripped {
		t.Fatal("voice config keys were not stripped")
	}
	if len(removed) == 0 {
		t.Fatal("nothing removed")
	}
	for _, name := range []string{
		"whisper-cli.exe", "main.exe", "whisper.dll", "ggml-base.dll",
		"whisper-bin-x64.zip", "ggml-tiny-q5_1.bin", "ggml-small.bin.part",
	} {
		if exists(filepath.Join(voiceDir, name)) {
			t.Errorf("voice artifact %s survived", name)
		}
	}
	// On a case-insensitive filesystem WHISPER-CLI.EXE is the same
	// file as whisper-cli.exe; on Linux it is a distinct artifact
	// and must also be gone.
	if exists(filepath.Join(voiceDir, "WHISPER-CLI.EXE")) {
		t.Error("uppercase voice artifact survived")
	}
	for _, keep := range []string{
		filepath.Join(voiceDir, "my-notes.txt"),
		filepath.Join(voiceDir, "custom-model.bin"),
		filepath.Join(voiceDir, "subdir", "keep.txt"),
		filepath.Join(dir, "tray.key"),
		filepath.Join(dir, "voice.log"),
	} {
		if !exists(keep) {
			t.Errorf("user file %s was removed", keep)
		}
	}
	// Folder kept because user files remain in it.
	if !exists(voiceDir) {
		t.Error("voice dir removed despite remaining user files")
	}
	data, err := os.ReadFile(filepath.Join(dir, "tray.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	for _, k := range VoiceConfigKeys {
		if _, ok := cfg[k]; ok {
			t.Errorf("voice key %s survived in tray.json", k)
		}
	}
	if cfg["addr"] != "100.64.0.1:8765" || cfg["allow_screen_control"] != true ||
		cfg["update_repo"] != "dochafedh26/museme" {
		t.Errorf("non-voice config changed: %s", data)
	}

	// Idempotent: a second run removes nothing and does not
	// rewrite the config.
	removed, stripped, err = CleanupTrayDir(dir)
	if err != nil || stripped || len(removed) != 0 {
		t.Fatalf("second cleanup = %v %v %v, want no-op", removed, stripped, err)
	}
}

// When only voice artifacts are present the folder goes too; a
// fresh install (no voice folder, no config) is a clean no-op.
func TestCleanupTrayDirEmptyAndFresh(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "voice", "whisper-cli.exe"), "x")
	write(t, filepath.Join(dir, "voice", "ggml-tiny.bin"), "x")
	removed, stripped, err := CleanupTrayDir(dir)
	if err != nil || stripped {
		t.Fatalf("cleanup = stripped %v err %v", stripped, err)
	}
	if exists(filepath.Join(dir, "voice")) {
		t.Fatal("empty voice dir was not removed")
	}
	if len(removed) != 3 { // two files + the folder
		t.Fatalf("removed = %v", removed)
	}

	fresh := t.TempDir()
	removed, stripped, err = CleanupTrayDir(fresh)
	if err != nil || stripped || len(removed) != 0 {
		t.Fatalf("fresh cleanup = %v %v %v, want no-op", removed, stripped, err)
	}
}

// A symlinked voice folder is never followed: its target's files
// are outside the tray folder and not ours to delete.
func TestRemoveVoiceArtifactsSkipsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privilege on Windows")
	}
	dir := t.TempDir()
	elsewhere := t.TempDir()
	write(t, filepath.Join(elsewhere, "whisper-cli.exe"), "not ours")
	if err := os.Symlink(elsewhere, filepath.Join(dir, "voice")); err != nil {
		t.Fatal(err)
	}
	removed, err := RemoveVoiceArtifacts(dir)
	if err != nil || len(removed) != 0 {
		t.Fatalf("symlink cleanup = %v %v, want no-op", removed, err)
	}
	if !exists(filepath.Join(elsewhere, "whisper-cli.exe")) {
		t.Fatal("file outside tray dir was removed through symlink")
	}
}

func TestStripVoiceConfigKeys(t *testing.T) {
	// No voice keys: original bytes back, unchanged.
	in := []byte("{\"addr\":\"x\"}\n")
	out, changed, err := StripVoiceConfigKeys(in)
	if err != nil || changed || string(out) != string(in) {
		t.Fatalf("no-op strip = %q %v %v", out, changed, err)
	}
	// Unknown future keys survive; only the voice keys go.
	out, changed, err = StripVoiceConfigKeys([]byte(
		`{"addr":"x","voice_language":"ar","future_key":{"a":1}}`))
	if err != nil || !changed {
		t.Fatalf("strip = %v %v", changed, err)
	}
	if strings.Contains(string(out), "voice_language") ||
		!strings.Contains(string(out), "future_key") {
		t.Fatalf("strip output wrong: %s", out)
	}
	if _, _, err := StripVoiceConfigKeys([]byte("not json")); err == nil {
		t.Fatal("invalid JSON accepted")
	}
}
