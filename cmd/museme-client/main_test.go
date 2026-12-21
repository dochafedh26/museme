package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDefaultClientConfigPath(t *testing.T) {
	win := defaultClientConfigPath("windows", `C:\Users\alice\AppData\Roaming`, "", `C:\Users\alice`)
	wantWin := filepath.Join(`C:\Users\alice\AppData\Roaming`, "MuseME", "client.json")
	if win != wantWin {
		t.Fatalf("windows default = %q want %q", win, wantWin)
	}
	winFallback := defaultClientConfigPath("windows", "", "", `C:\Users\alice`)
	if !strings.HasSuffix(winFallback, filepath.Join("AppData", "Roaming", "MuseME", "client.json")) {
		t.Fatalf("windows fallback = %q", winFallback)
	}
	linux := defaultClientConfigPath("linux", "", "/home/alice/.config", "/home/alice")
	if linux != "/home/alice/.config/museme/client.json" {
		t.Fatalf("linux default = %q", linux)
	}
	linuxFallback := defaultClientConfigPath("linux", "", "", "/home/alice")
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
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("key file perm = %o, want 600", perm)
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
