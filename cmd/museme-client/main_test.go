package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// slashPath normalizes separators so path-shape assertions hold on
// any host OS: filepath.Join uses the host separator, so building a
// "windows" path on Linux (or a "linux" path on Windows) mixes
// separators. The component sequence is what these tests pin down.
func slashPath(p string) string { return strings.ReplaceAll(p, `\`, "/") }

func TestDefaultClientConfigPath(t *testing.T) {
	win := slashPath(defaultClientConfigPath("windows", `C:\Users\alice\AppData\Roaming`, "", `C:\Users\alice`))
	if want := "C:/Users/alice/AppData/Roaming/MuseME/client.json"; win != want {
		t.Fatalf("windows default = %q want %q", win, want)
	}
	winFallback := slashPath(defaultClientConfigPath("windows", "", "", `C:\Users\alice`))
	if want := "C:/Users/alice/AppData/Roaming/MuseME/client.json"; winFallback != want {
		t.Fatalf("windows fallback = %q want %q", winFallback, want)
	}
	linux := slashPath(defaultClientConfigPath("linux", "", "/home/alice/.config", "/home/alice"))
	if linux != "/home/alice/.config/museme/client.json" {
		t.Fatalf("linux default = %q", linux)
	}
	linuxFallback := slashPath(defaultClientConfigPath("linux", "", "", "/home/alice"))
	if linuxFallback != "/home/alice/.config/museme/client.json" {
		t.Fatalf("linux fallback = %q", linuxFallback)
	}
}

func TestResolveSettingsFlagsOverrideConfig(t *testing.T) {
	cfg := deviceConfig{Addr: "100.64.1.2:8765", Fingerprint: "aa", KeyPath: "/cfg/client.key"}
	got := resolveSettings(cfg, "", "", "")
	if got != cfg {
		t.Fatalf("no flags changed config: %+v", got)
	}
	got = resolveSettings(cfg, "100.64.9.9:8765", "", "bb")
	if got.Addr != "100.64.9.9:8765" || got.Fingerprint != "bb" || got.KeyPath != cfg.KeyPath {
		t.Fatalf("flag override wrong: %+v", got)
	}
	got = resolveSettings(deviceConfig{}, "100.64.1.2:8765", "/k.key", "cc")
	if got.Addr == "" || got.KeyPath == "" || got.Fingerprint == "" {
		t.Fatalf("legacy flags alone must suffice: %+v", got)
	}
}

func TestClientConfigAndKeyRoundtrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "museme")
	configPath := filepath.Join(dir, "client.json")
	keyPath := filepath.Join(dir, "client.key")
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := savePrivateKey(keyPath, priv); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	// Windows has no POSIX perm bits: Go reports 0666 there (chmod
	// only toggles the read-only bit; ACLs govern access), so the
	// 0600 assertion only applies off Windows.
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("key file perm = %o, want 600", perm)
		}
	}
	loadedKey, err := loadKey(keyPath)
	if err != nil || !loadedKey.Equal(priv) {
		t.Fatalf("key roundtrip failed: %v", err)
	}
	cfg := clientConfig{
		DefaultDevice: "default",
		Devices: map[string]deviceConfig{
			"default": {Addr: "100.64.1.2:8765", Fingerprint: strings.Repeat("ab", 32), KeyPath: keyPath},
		},
	}
	if err := saveClientConfig(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadClientConfig(configPath)
	if err != nil || !reflect.DeepEqual(loaded, cfg) {
		t.Fatalf("config roundtrip: %+v %v", loaded, err)
	}
}

func writeConfigFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "client.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadLegacyConfigAsDefaultDevice(t *testing.T) {
	for _, keyField := range []string{"key_path", "key_file"} {
		path := writeConfigFile(t, `{"addr":"100.64.1.2:8765","fingerprint":"aa","`+keyField+`":"/cfg/client.key"}`)
		cfg, err := loadClientConfig(path)
		if err != nil {
			t.Fatalf("%s: %v", keyField, err)
		}
		want := deviceConfig{Addr: "100.64.1.2:8765", Fingerprint: "aa", KeyPath: "/cfg/client.key"}
		if cfg.DefaultDevice != "default" || cfg.Devices["default"] != want || len(cfg.Devices) != 1 {
			t.Fatalf("%s: legacy config loaded as %+v", keyField, cfg)
		}
		name, dev, err := selectDevice(cfg, "")
		if err != nil || name != "default" || dev != want {
			t.Fatalf("%s: selectDevice = %q %+v %v", keyField, name, dev, err)
		}
	}
}

func TestLoadMultiDeviceConfigAndSelect(t *testing.T) {
	path := writeConfigFile(t, `{
		"default_device": "pc",
		"devices": {
			"pc":    {"addr":"100.64.1.2:8765","fingerprint":"aa","key_path":"/cfg/client-pc.key"},
			"phone": {"addr":"100.64.1.3:8765","fingerprint":"bb","key_path":"/cfg/client-phone.key"}
		}
	}`)
	cfg, err := loadClientConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Devices) != 2 || cfg.DefaultDevice != "pc" {
		t.Fatalf("multi config loaded as %+v", cfg)
	}
	name, dev, err := selectDevice(cfg, "")
	if err != nil || name != "pc" || dev.Addr != "100.64.1.2:8765" {
		t.Fatalf("default selection = %q %+v %v", name, dev, err)
	}
	name, dev, err = selectDevice(cfg, "phone")
	if err != nil || name != "phone" || dev.KeyPath != "/cfg/client-phone.key" {
		t.Fatalf("phone selection = %q %+v %v", name, dev, err)
	}
	if _, _, err := selectDevice(cfg, "tablet"); err == nil ||
		!strings.Contains(err.Error(), "pc") || !strings.Contains(err.Error(), "phone") {
		t.Fatalf("unknown device error should list paired devices, got %v", err)
	}
}

func TestSelectDeviceNoDefault(t *testing.T) {
	one := clientConfig{Devices: map[string]deviceConfig{"phone": {Addr: "a:1"}}}
	if name, _, err := selectDevice(one, ""); err != nil || name != "phone" {
		t.Fatalf("single device without default_device = %q %v", name, err)
	}
	many := clientConfig{Devices: map[string]deviceConfig{"pc": {Addr: "a:1"}, "phone": {Addr: "b:2"}}}
	if _, _, err := selectDevice(many, ""); err == nil {
		t.Fatal("multiple devices without default_device must require -device")
	}
	if name, dev, err := selectDevice(clientConfig{}, ""); err != nil || name != "" || dev != (deviceConfig{}) {
		t.Fatalf("empty config = %q %+v %v", name, dev, err)
	}
	if _, _, err := selectDevice(clientConfig{}, "phone"); err == nil {
		t.Fatal("named device with empty config must error")
	}
}

func TestUpsertDevicePreservesOthersAndDefault(t *testing.T) {
	pc := deviceConfig{Addr: "100.64.1.2:8765", Fingerprint: "aa", KeyPath: "/cfg/client-pc.key"}
	phone := deviceConfig{Addr: "100.64.1.3:8765", Fingerprint: "bb", KeyPath: "/cfg/client-phone.key"}

	// First device paired becomes the default, even when named.
	cfg := upsertDevice(clientConfig{}, "pc", pc)
	if cfg.DefaultDevice != "pc" || cfg.Devices["pc"] != pc {
		t.Fatalf("first upsert = %+v", cfg)
	}
	// Pairing a second device preserves the first and the default.
	cfg = upsertDevice(cfg, "phone", phone)
	if cfg.DefaultDevice != "pc" || cfg.Devices["pc"] != pc || cfg.Devices["phone"] != phone {
		t.Fatalf("second upsert = %+v", cfg)
	}
	// Re-pairing replaces only that device.
	pc2 := deviceConfig{Addr: "100.64.9.9:8765", Fingerprint: "cc", KeyPath: pc.KeyPath}
	cfg = upsertDevice(cfg, "pc", pc2)
	if cfg.Devices["pc"] != pc2 || cfg.Devices["phone"] != phone || cfg.DefaultDevice != "pc" {
		t.Fatalf("re-pair upsert = %+v", cfg)
	}
	// Pairing into a legacy-loaded config keeps "default" as default.
	legacy := clientConfig{
		DefaultDevice: "default",
		Devices:       map[string]deviceConfig{"default": pc},
	}
	cfg = upsertDevice(legacy, "phone", phone)
	if cfg.DefaultDevice != "default" || cfg.Devices["default"] != pc || cfg.Devices["phone"] != phone {
		t.Fatalf("legacy upsert = %+v", cfg)
	}
}

func TestSaveMultiDeviceConfigShape(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "museme", "client.json")
	cfg := upsertDevice(clientConfig{}, "pc",
		deviceConfig{Addr: "100.64.1.2:8765", Fingerprint: "aa", KeyPath: "/cfg/client-pc.key"})
	cfg = upsertDevice(cfg, "phone",
		deviceConfig{Addr: "100.64.1.3:8765", Fingerprint: "bb", KeyPath: "/cfg/client-phone.key"})
	if err := saveClientConfig(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if raw["default_device"] != "pc" {
		t.Fatalf("saved default_device = %v", raw["default_device"])
	}
	devices, ok := raw["devices"].(map[string]any)
	if !ok || len(devices) != 2 {
		t.Fatalf("saved devices = %v", raw["devices"])
	}
	if _, hasLegacyAddr := raw["addr"]; hasLegacyAddr {
		t.Fatalf("saved config must not carry legacy top-level addr: %s", data)
	}
	loaded, err := loadClientConfig(configPath)
	if err != nil || !reflect.DeepEqual(loaded, cfg) {
		t.Fatalf("multi roundtrip: %+v %v", loaded, err)
	}
}

func TestParsePairArgs(t *testing.T) {
	code, config, device, err := parsePairArgs([]string{"CODE"}, "", "")
	if err != nil || code != "CODE" || config != "" || device != "" {
		t.Fatalf("plain pair = %q %q %q %v", code, config, device, err)
	}
	// -device after pair, global -config before it.
	code, config, device, err = parsePairArgs([]string{"CODE", "-device", "phone"}, "/cfg/client.json", "")
	if err != nil || code != "CODE" || config != "/cfg/client.json" || device != "phone" {
		t.Fatalf("pair -device = %q %q %q %v", code, config, device, err)
	}
	// Global -device before pair, = form after pair wins.
	_, _, device, err = parsePairArgs([]string{"-device=tablet", "CODE"}, "", "phone")
	if err != nil || device != "tablet" {
		t.Fatalf("pair -device= override = %q %v", device, err)
	}
	if _, _, _, err := parsePairArgs([]string{"CODE", "-device"}, "", ""); err == nil {
		t.Fatal("missing -device value must error")
	}
	if _, _, _, err := parsePairArgs([]string{"CODE", "EXTRA"}, "", ""); err == nil {
		t.Fatal("two codes must error")
	}
	if _, _, _, err := parsePairArgs(nil, "", ""); err == nil {
		t.Fatal("missing code must error")
	}
}

func TestKeyPathForDevice(t *testing.T) {
	configPath := filepath.Join("/cfg", "museme", "client.json")
	if got := keyPathForDevice(configPath, "default", clientConfig{}); got != filepath.Join("/cfg", "museme", "client.key") {
		t.Fatalf("default key path = %q", got)
	}
	if got := keyPathForDevice(configPath, "phone", clientConfig{}); got != filepath.Join("/cfg", "museme", "client-phone.key") {
		t.Fatalf("phone key path = %q", got)
	}
	// Re-pairing reuses the device's existing key path.
	cfg := clientConfig{Devices: map[string]deviceConfig{
		"phone": {KeyPath: "/elsewhere/phone.key"},
	}}
	if got := keyPathForDevice(configPath, "phone", cfg); got != "/elsewhere/phone.key" {
		t.Fatalf("re-pair key path = %q", got)
	}
	// A key path shared with another device is never reused:
	// overwriting it would break that other device.
	shared := clientConfig{Devices: map[string]deviceConfig{
		"default": {KeyPath: filepath.Join("/cfg", "museme", "client.key")},
		"phone":   {KeyPath: filepath.Join("/cfg", "museme", "client.key")},
	}}
	if got := keyPathForDevice(configPath, "phone", shared); got != filepath.Join("/cfg", "museme", "client-phone.key") {
		t.Fatalf("shared key path = %q", got)
	}
	if got := keyPathForDevice(configPath, "default", shared); got != filepath.Join("/cfg", "museme", "client-default.key") {
		t.Fatalf("shared default key path = %q", got)
	}
}

func TestValidDeviceName(t *testing.T) {
	for _, name := range []string{"default", "pc", "phone", "clinic-pc_2", "a.b"} {
		if !validDeviceName(name) {
			t.Fatalf("validDeviceName(%q) = false", name)
		}
	}
	for _, name := range []string{"", "a/b", `a\b`, "a b", "../x", "a:b"} {
		if validDeviceName(name) {
			t.Fatalf("validDeviceName(%q) = true", name)
		}
	}
}

func TestParseActivityArgs(t *testing.T) {
	clear, err := parseActivityArgs([]string{"clear"})
	if err != nil || clear["kind"] != "activity" || clear["activity_clear"] != true {
		t.Fatalf("clear = %v %v", clear, err)
	}
	got, err := parseActivityArgs([]string{"-state", "thinking", "-label", "Navigate"})
	if err != nil || got["activity_state"] != "thinking" || got["activity_label"] != "Navigate" {
		t.Fatalf("thinking = %v %v", got, err)
	}
	got, err = parseActivityArgs([]string{"-label=Fill search box"})
	if err != nil || got["activity_state"] != "working" || got["activity_label"] != "Fill search box" {
		t.Fatalf("label-only = %v %v", got, err)
	}
	got, err = parseActivityArgs([]string{"-state=paused"})
	if err != nil || got["activity_state"] != "paused" {
		t.Fatalf("state-only = %v %v", got, err)
	}
	for _, bad := range [][]string{
		{}, {"clear", "extra"}, {"thinking"}, {"-state"}, {"-state", "idle"},
		{"-state", "thinking", "-label", "bad\nlabel"},
		{"-label", strings.Repeat("x", 121)}, {"-bogus", "x"},
	} {
		if _, err := parseActivityArgs(bad); err == nil {
			t.Errorf("parseActivityArgs(%v) accepted", bad)
		}
	}
}

func TestParseShotFlagsFastDefault(t *testing.T) {
	f, rest, err := parseShotFlags([]string{"/tmp/s.jpg"})
	if err != nil || f.quality != 60 || f.maxWidth != 1280 || len(rest) != 1 {
		t.Fatalf("default = %+v %v %v", f, rest, err)
	}
	f, rest, err = parseShotFlags([]string{"-full", "-region", "10,20,300,200",
		"-if-changed", "abc", "/tmp/s.jpg"})
	if err != nil || f.quality != 85 || f.maxWidth != 1920 ||
		f.region["w"] != 300 || f.ifChanged != "abc" || rest[0] != "/tmp/s.jpg" {
		t.Fatalf("full/crop = %+v %v %v", f, rest, err)
	}
	f, _, err = parseShotFlags([]string{"-quality", "70", "-max-width", "800", "x.jpg"})
	if err != nil || f.quality != 70 || f.maxWidth != 800 {
		t.Fatalf("explicit = %+v %v", f, err)
	}
	for _, bad := range [][]string{
		{"-quality", "10", "x"}, {"-region", "1,2,3", "x"},
		{"-region", "0,0,0,5", "x"}, {"-max-width"},
	} {
		if _, _, err := parseShotFlags(bad); err == nil {
			t.Errorf("parseShotFlags(%v) accepted", bad)
		}
	}
}

func TestDecisionLine(t *testing.T) {
	for decision, want := range map[string]string{
		"approved_once":    "approved_once",
		"approved_by_rule": "approved_by_rule",
		"denied_once":      "denied_once",
		"denied_always":    "denied_always",
		"snoozed":          "snoozed",
	} {
		line := decisionLine(map[string]any{"decision": decision})
		if !strings.Contains(line, want) {
			t.Errorf("decisionLine(%q) = %q", decision, line)
		}
	}
	if decisionLine(map[string]any{}) != "" || decisionLine(nil) != "" {
		t.Error("empty decision rendered")
	}
}

func TestVoiceWaitFallbackOnly404(t *testing.T) {
	if !isHTTPStatus(errString("HTTP 404: not found"), 404) {
		t.Fatal("404 fallback")
	}
	if isHTTPStatus(errString("HTTP 401: bad signature"), 404) {
		t.Fatal("auth must not fallback")
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestParseVoiceWaitArgs(t *testing.T) {
	// Default: arm at latest, never replay old events.
	opts, err := parseVoiceWaitArgs(nil)
	if err != nil || opts.seconds != 55 || opts.after != 0 || !opts.afterLatest || opts.stream || len(opts.until) != 0 {
		t.Fatalf("default = %+v %v", opts, err)
	}
	for _, tc := range []struct {
		args    []string
		sec     int
		after   int64
		latest  bool
		until   string // comma list, "" = none
		stream  bool
		wantErr bool
	}{
		{[]string{"600"}, 600, 0, true, "", false, false},
		{[]string{"600", "14"}, 600, 14, false, "", false, false}, // positional cursor
		{[]string{"600", "-after", "14"}, 600, 14, false, "", false, false},
		{[]string{"-after", "14", "600"}, 600, 14, false, "", false, false},
		{[]string{"--after=14"}, 55, 14, false, "", false, false},
		{[]string{"-after=0"}, 55, 0, false, "", false, false}, // explicit replay
		{[]string{"600", "-after", "latest"}, 600, 0, true, "", false, false},
		{[]string{"latest"}, 55, 0, true, "", false, false},
		{[]string{"60", "-after", "7", "-until", "final,cancelled"}, 60, 7, false, "final,cancelled", false, false},
		{[]string{"-until=final"}, 55, 0, true, "final", false, false},
		{[]string{"--until", "speaking, partial"}, 55, 0, true, "speaking,partial", false, false},
		{[]string{"600", "-stream"}, 600, 0, true, "", true, false},
		{[]string{"600", "--stream", "-until", "final,cancel"}, 600, 0, true, "final,cancelled", true, false},
		{[]string{"0"}, 0, 0, false, "", false, true},
		{[]string{"3601"}, 0, 0, false, "", false, true},
		{[]string{"-after", "-1"}, 0, 0, false, "", false, true},
		{[]string{"-after"}, 0, 0, false, "", false, true},
		{[]string{"-until"}, 0, 0, false, "", false, true},
		{[]string{"-until", "bogus"}, 0, 0, false, "", false, true},
		{[]string{"-until="}, 0, 0, false, "", false, true},
		{[]string{"-bogus"}, 0, 0, false, "", false, true},
		{[]string{"abc"}, 0, 0, false, "", false, true},
	} {
		opts, err := parseVoiceWaitArgs(tc.args)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseVoiceWaitArgs(%v) accepted", tc.args)
			}
			continue
		}
		if err != nil || opts.seconds != tc.sec || opts.after != tc.after || opts.afterLatest != tc.latest || opts.stream != tc.stream {
			t.Errorf("parseVoiceWaitArgs(%v) = %+v %v, want sec=%d after=%d latest=%v stream=%v",
				tc.args, opts, err, tc.sec, tc.after, tc.latest, tc.stream)
			continue
		}
		for _, u := range strings.Split(tc.until, ",") {
			if u != "" && !opts.until[u] {
				t.Errorf("parseVoiceWaitArgs(%v) until missing %q: %v", tc.args, u, opts.until)
			}
		}
		if tc.until == "" && len(opts.until) != 0 {
			t.Errorf("parseVoiceWaitArgs(%v) until=%v, want none", tc.args, opts.until)
		}
	}
}

func voiceBatch(seq float64, types ...string) map[string]any {
	ev := []any{}
	for _, t := range types {
		ev = append(ev, map[string]any{"type": t})
	}
	return map[string]any{"ok": true, "seq": seq, "events": ev}
}

// -until rides through speaking/partial on the same loop (one
// client, keep-alive) and returns only the final batch, with the
// cursor advanced past every consumed batch.
func TestRunVoiceWaitUntilFinal(t *testing.T) {
	batches := []map[string]any{
		voiceBatch(1, "speaking"), voiceBatch(2, "partial"),
		voiceBatch(2), // heartbeat, no events
		voiceBatch(3, "final"),
	}
	calls := 0
	var afters []int64
	call := func(after int64, wait int) (map[string]any, error) {
		afters = append(afters, after)
		b := batches[calls]
		calls++
		return b, nil
	}
	opts, _ := parseVoiceWaitArgs([]string{"60", "-after", "0", "-until", "final,cancelled"})
	out, err := runVoiceWait(call, opts, 0, io.Discard, io.Discard)
	if err != nil || calls != 4 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	if got := voiceWaitEventTypes(out); len(got) != 1 || got[0] != "final" {
		t.Fatalf("out types=%v", got)
	}
	if fmt.Sprint(afters) != "[0 1 2 2]" {
		t.Fatalf("cursor afters=%v, want [0 1 2 2]", afters)
	}
}

// Without -until the first event batch returns (legacy wake).
func TestRunVoiceWaitFirstBatch(t *testing.T) {
	call := func(after int64, wait int) (map[string]any, error) {
		return voiceBatch(5, "speaking"), nil
	}
	opts, _ := parseVoiceWaitArgs([]string{"60", "-after", "4"})
	out, err := runVoiceWait(call, opts, 4, io.Discard, io.Discard)
	if err != nil || voiceWaitEventTypes(out)[0] != "speaking" {
		t.Fatalf("out=%v err=%v", out, err)
	}
}

// -stream emits one NDJSON line per batch, flushed, and exits on
// the -until match without consuming further batches.
func TestRunVoiceWaitStreamNDJSON(t *testing.T) {
	batches := []map[string]any{
		voiceBatch(1, "speaking"), voiceBatch(2, "partial"),
		voiceBatch(3, "cancelled"), voiceBatch(4, "final"),
	}
	calls := 0
	call := func(after int64, wait int) (map[string]any, error) {
		b := batches[calls]
		calls++
		return b, nil
	}
	var buf bytes.Buffer
	opts, _ := parseVoiceWaitArgs([]string{"60", "-after", "0", "-stream", "-until", "final,cancelled"})
	out, err := runVoiceWait(call, opts, 0, &buf, io.Discard)
	if err != nil || calls != 3 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	if voiceWaitEventTypes(out)[0] != "cancelled" {
		t.Fatalf("out=%v", out)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("ndjson lines=%d: %q", len(lines), buf.String())
	}
	for i, line := range lines {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil {
			t.Fatalf("line %d not JSON: %q", i, line)
		}
	}
	if !strings.Contains(lines[0], `"speaking"`) || !strings.Contains(lines[2], `"cancelled"`) {
		t.Fatalf("ndjson content: %q", buf.String())
	}
}
