// museme-client — client for MuseME, run by the user's Muse
// (in the Muse environment or anywhere that can reach the PC's
// tailnet address).
//
// Pairing (once): the user clicks "Pair a Muse..." in the PC tray
// and pastes the pairing code here:
//
//	museme-client pair <code> [-device name] [-config path]
//
// That generates an Ed25519 keypair, exchanges the public key with
// the agent (tray confirmation on the PC), and saves the private
// key (0600) plus a client config JSON — default
// ~/.config/museme/client.json, on Windows
// %APPDATA%\MuseME\client.json. The config holds several paired
// devices: {default_device, devices: {name: {addr, fingerprint,
// key_path}}}. A legacy single-device config {addr, fingerprint,
// key_path} still loads, as device "default". Pairing saves under
// the -device name (global, before the command, or after pair);
// with no -device the name is "default". The first device paired
// becomes default_device; later pairings never change it, and
// never clobber other devices. Each device has its own key file:
// client.key for "default", client-<name>.key otherwise. Commands
// use default_device unless -device <name> precedes the command.
// -config selects another config, and the legacy
// -addr/-key/-fingerprint flags override the selected device.
//
// Connects through the Muse Tailscale proxy when HTTPS_PROXY is set
// (CONNECT to the proxy host on port 3130), pins the agent TLS
// certificate by SHA256 fingerprint, and signs every request with
// the Ed25519 key.
//
// Usage:
//
//	museme-client pair <code> [-device name] [-config path]
//	museme-client version
//	museme-client [-device name] [-config path] status
//	... list 'D:\Workspace'
//	... read 'D:\Workspace\file.txt'
//	... write 'D:\Workspace\file.txt' < localfile
//	... exec [-cwd 'D:\Workspace'] [-timeout 120] 'flutter --version'
//	... exec-elevated [-cwd dir] [-timeout 120] [-reason 'why'] '<command>'
//	... launch [-elevated] 'D:\Workspace\app\setup.exe' [args...]
//	... control-start [minutes] | control-stop
//	... screenshot [-full] [-quality 60] [-max-width 1280]
//	               [-region x,y,w,h] [-if-changed <frame_hash>] /tmp/screen.jpg
//	               (fast default: q60, max width 1280; -full: q85, 1920)
//	... ui-tree   (Android: bounded accessibility node tree, session only)
//	... input-seq [-speed fast|natural] [-verify /tmp/after.jpg]
//	               [-region x,y,w,h] [-if-changed <hash>] '<json actions>'
//	               (one request: batch, then one verify screenshot)
//	... input [-label "Clicking Install"] [-speed fast|natural] move|click|...
//	... voice-list | voice-wait [seconds] [-after <seq>|latest] [-until final,cancelled] [-stream] | voice-ack <id>
//	    voice-wait default arms at latest seq (no replay); -after 0 replays,
//	    -after <seq> resumes a persisted listener cursor (see skill listener loop).
//	    -until final,cancelled keeps one client/keep-alive loop through
//	    speaking/partial; -stream emits each event batch as NDJSON and
//	    flushes immediately (until deadline, or -until match if given).
//	... voice-reply <id> <text...>   (free-form voice inbox, v1.2)
//	... activity -state thinking -label 'Navigate'   (cursor capsule, in-session)
//	... activity clear
//	museme-client keygen -key client.key   (manual/legacy setup)
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"museme/internal/activity"
	"museme/internal/pairing"
	"museme/internal/proto"
	"museme/internal/version"
)

func loadKey(path string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
	if err != nil {
		return nil, fmt.Errorf("key file is not base64: %w", err)
	}
	switch len(raw) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(raw), nil
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(raw), nil
	default:
		return nil, fmt.Errorf("bad key length %d", len(raw))
	}
}

// dialViaProxy opens a TCP connection to addr. When HTTPS_PROXY is
// set (the Muse environment routes tailnet traffic through a proxy
// on port 3130 of the proxy host), it tunnels via HTTP CONNECT to
// that port; otherwise it dials addr directly (e.g. a machine that
// is itself on the tailnet).
func dialViaProxy(addr string) (net.Conn, error) {
	proxyURL := os.Getenv("HTTPS_PROXY")
	if proxyURL == "" {
		proxyURL = os.Getenv("https_proxy")
	}
	if proxyURL == "" {
		return net.DialTimeout("tcp", addr, 20*time.Second)
	}
	parsed, err := url.Parse(proxyURL)
	if err != nil || parsed.Hostname() == "" {
		return nil, fmt.Errorf("cannot parse HTTPS_PROXY")
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(parsed.Hostname(), "3130"), 20*time.Second)
	if err != nil {
		return nil, err
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", addr, addr)
	if parsed.User != nil {
		pass, _ := parsed.User.Password()
		token := base64.StdEncoding.EncodeToString([]byte(parsed.User.Username() + ":" + pass))
		fmt.Fprintf(&sb, "Proxy-Authorization: Basic %s\r\n", token)
	}
	sb.WriteString("\r\n")
	if _, err := conn.Write([]byte(sb.String())); err != nil {
		conn.Close()
		return nil, err
	}
	var head bytes.Buffer
	one := make([]byte, 1)
	for !strings.HasSuffix(head.String(), "\r\n\r\n") {
		if _, err := conn.Read(one); err != nil {
			conn.Close()
			return nil, err
		}
		head.WriteByte(one[0])
		if head.Len() > 65536 {
			conn.Close()
			return nil, fmt.Errorf("proxy response too large")
		}
	}
	status := strings.SplitN(head.String(), "\r\n", 2)[0]
	if !strings.Contains(status, " 200") {
		conn.Close()
		return nil, fmt.Errorf("proxy CONNECT failed: %s", status)
	}
	return conn, nil
}

type client struct {
	addr        string
	key         ed25519.PrivateKey
	fingerprint string
	http        *http.Client
}

func newClient(addr string, key ed25519.PrivateKey, fingerprint string) *client {
	c := &client{addr: addr, key: key, fingerprint: strings.ToLower(strings.TrimSpace(fingerprint))}
	c.http = &http.Client{
		Timeout:   1200 * time.Second, // elevated: card 180s + UAC + exec up to 600s
		Transport: &http.Transport{DialTLSContext: c.dialTLS},
	}
	return c
}

func (c *client) dialTLS(ctx context.Context, network, addr string) (net.Conn, error) {
	raw, err := dialViaProxy(c.addr)
	if err != nil {
		return nil, err
	}
	host, _, _ := net.SplitHostPort(c.addr)
	tlsConn := tls.Client(raw, &tls.Config{
		ServerName:         host,
		InsecureSkipVerify: true, // verified manually by pinned fingerprint
		MinVersion:         tls.VersionTLS12,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if c.fingerprint == "" {
				return fmt.Errorf("no fingerprint pinned; refusing")
			}
			if len(rawCerts) == 0 {
				return fmt.Errorf("server presented no certificate")
			}
			sum := sha256.Sum256(rawCerts[0])
			if hex.EncodeToString(sum[:]) != c.fingerprint {
				return fmt.Errorf("certificate fingerprint mismatch")
			}
			return nil
		},
	})
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	return tlsConn, nil
}

func (c *client) call(method, path string, payload any) (map[string]any, error) {
	return c.doCall(method, path, payload, true)
}

// callUnsigned is for POST /v1/pair, where the pairing token is the
// credential and the client key is not trusted yet. TLS is still
// pinned to the fingerprint from the pairing code.
func (c *client) callUnsigned(method, path string, payload any) (map[string]any, error) {
	return c.doCall(method, path, payload, false)
}

func (c *client) doCall(method, path string, payload any, sign bool) (map[string]any, error) {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequest(method, "https://"+c.addr+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return nil, err
	}
	nonce := hex.EncodeToString(nonceBytes)
	ts := time.Now().Unix()
	req.Header.Set("Content-Type", "application/json")
	if sign {
		req.Header.Set(proto.HeaderTimestamp, strconv.FormatInt(ts, 10))
		req.Header.Set(proto.HeaderNonce, nonce)
		req.Header.Set(proto.HeaderSignature, proto.Sign(c.key, method, req.URL.Path, ts, nonce, body))
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("bad response (HTTP %d): %s", resp.StatusCode, string(data))
	}
	if resp.StatusCode >= 400 {
		return out, fmt.Errorf("HTTP %d: %v", resp.StatusCode, out["error"])
	}
	return out, nil
}

func isHTTPStatus(err error, status int) bool {
	return err != nil && strings.HasPrefix(err.Error(), fmt.Sprintf("HTTP %d:", status))
}

// looksAccessDenied spots permission failures in normal exec output
// so the client can hint at exec-elevated. Hint only: elevation
// always needs an explicit exec-elevated call + popup + UAC.
func looksAccessDenied(text string) bool {
	lower := strings.ToLower(text)
	for _, pat := range []string{
		"access is denied", "access denied", "permission denied",
		"unauthorized", "requires elevation", "administrator rights",
		"must be run as administrator", "elevation required",
	} {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	return false
}

func printJSON(v any) {
	data, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(data))
}

// decisionLine renders a consent decision for humans/Muse:
// approved_once, approved_by_rule, denied_once, denied_always,
// snoozed. Returns "" when the response carried no decision.
func decisionLine(out map[string]any) string {
	if out == nil {
		return ""
	}
	d, _ := out["decision"].(string)
	switch d {
	case "approved_once":
		return "decision: approved_once (human approved this once)"
	case "approved_by_rule":
		return "decision: approved_by_rule (exact-match rule; no card shown)"
	case "denied_once":
		return "decision: denied_once (do not retry without asking)"
	case "denied_always":
		return "decision: denied_always (blocked by rule; do not re-ask this exact thing)"
	case "snoozed":
		return "decision: snoozed (ask me later; retry later, not now)"
	default:
		return ""
	}
}

func printDecision(out map[string]any) {
	if line := decisionLine(out); line != "" {
		fmt.Fprintln(os.Stderr, line)
	}
}

// parseRegionFlag parses "x,y,w,h" screen-pixel crop regions.
func parseRegionFlag(v string) (map[string]any, error) {
	parts := strings.Split(v, ",")
	if len(parts) != 4 {
		return nil, fmt.Errorf("region must be x,y,w,h")
	}
	nums := make([]int, 4)
	for i, part := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil {
			return nil, fmt.Errorf("region must be x,y,w,h numbers")
		}
		nums[i] = n
	}
	if nums[0] < 0 || nums[1] < 0 || nums[2] <= 0 || nums[3] <= 0 {
		return nil, fmt.Errorf("region x,y >= 0 and w,h > 0 required")
	}
	return map[string]any{"x": nums[0], "y": nums[1], "w": nums[2], "h": nums[3]}, nil
}

// shotFlags are the shared screenshot options (fast defaults).
type shotFlags struct {
	quality   int
	maxWidth  int
	region    map[string]any
	ifChanged string
}

// parseShotFlags consumes leading screenshot flags, returning the
// remaining args. Fast default q60/1280; -full = q85/1920; -fast is
// accepted for compatibility (it is now the default).
func parseShotFlags(rest []string) (shotFlags, []string, error) {
	f := shotFlags{quality: 60, maxWidth: 1280}
	for len(rest) > 0 && strings.HasPrefix(rest[0], "-") {
		switch rest[0] {
		case "-fast":
			f.quality, f.maxWidth = 60, 1280
			rest = rest[1:]
		case "-full":
			f.quality, f.maxWidth = 85, 1920
			rest = rest[1:]
		case "-quality", "-max-width", "-region", "-if-changed":
			if len(rest) < 2 {
				return f, nil, fmt.Errorf("%s needs a value", rest[0])
			}
			name, value := rest[0], rest[1]
			rest = rest[2:]
			switch name {
			case "-quality":
				n, err := strconv.Atoi(value)
				if err != nil || n < 30 || n > 95 {
					return f, nil, fmt.Errorf("-quality must be 30-95")
				}
				f.quality = n
			case "-max-width":
				n, err := strconv.Atoi(value)
				if err != nil || n < 320 || n > 3840 {
					return f, nil, fmt.Errorf("-max-width must be 320-3840")
				}
				f.maxWidth = n
			case "-region":
				region, err := parseRegionFlag(value)
				if err != nil {
					return f, nil, err
				}
				f.region = region
			case "-if-changed":
				f.ifChanged = value
			}
		default:
			return f, rest, nil
		}
	}
	return f, rest, nil
}

func (f shotFlags) apply(payload map[string]any) {
	payload["quality"] = f.quality
	payload["max_width"] = f.maxWidth
	if f.region != nil {
		payload["region"] = f.region
	}
	if f.ifChanged != "" {
		payload["if_changed_hash"] = f.ifChanged
	}
}

// parseInputAction builds an input action payload from CLI args:
//
//	move x y | click x y [button] [count] | drag x1 y1 x2 y2
//	scroll x y delta | type text... | key combo | wait ms
func parseInputAction(args []string) (map[string]any, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("input needs an action: move|click|drag|scroll|type|key|wait")
	}
	nums := func(vals []string) ([]int, error) {
		out := make([]int, len(vals))
		for i, v := range vals {
			n, err := strconv.Atoi(v)
			if err != nil {
				return nil, fmt.Errorf("expected number, got %q", v)
			}
			out[i] = n
		}
		return out, nil
	}
	switch args[0] {
	case "move":
		if len(args) != 3 {
			return nil, fmt.Errorf("usage: input move x y")
		}
		n, err := nums(args[1:])
		if err != nil {
			return nil, err
		}
		return map[string]any{"type": "move", "x": n[0], "y": n[1]}, nil
	case "click":
		if len(args) < 3 || len(args) > 5 {
			return nil, fmt.Errorf("usage: input click x y [left|right|middle] [count]")
		}
		n, err := nums(args[1:3])
		if err != nil {
			return nil, err
		}
		action := map[string]any{"type": "click", "x": n[0], "y": n[1], "button": "left", "count": 1}
		if len(args) > 3 {
			action["button"] = args[3]
		}
		if len(args) > 4 {
			count, err := strconv.Atoi(args[4])
			if err != nil {
				return nil, fmt.Errorf("click count must be a number")
			}
			action["count"] = count
		}
		return action, nil
	case "drag":
		if len(args) != 5 {
			return nil, fmt.Errorf("usage: input drag x1 y1 x2 y2")
		}
		n, err := nums(args[1:])
		if err != nil {
			return nil, err
		}
		return map[string]any{"type": "drag", "x": n[0], "y": n[1], "x2": n[2], "y2": n[3]}, nil
	case "scroll":
		if len(args) != 4 {
			return nil, fmt.Errorf("usage: input scroll x y delta (120 = one notch, negative = down)")
		}
		n, err := nums(args[1:])
		if err != nil {
			return nil, err
		}
		return map[string]any{"type": "scroll", "x": n[0], "y": n[1], "delta": n[2]}, nil
	case "type":
		if len(args) < 2 {
			return nil, fmt.Errorf("usage: input type text...")
		}
		return map[string]any{"type": "type", "text": strings.Join(args[1:], " ")}, nil
	case "key":
		if len(args) != 2 {
			return nil, fmt.Errorf("usage: input key ctrl+s")
		}
		return map[string]any{"type": "key", "combo": args[1]}, nil
	case "wait":
		if len(args) != 2 {
			return nil, fmt.Errorf("usage: input wait ms")
		}
		n, err := nums(args[1:])
		if err != nil {
			return nil, err
		}
		return map[string]any{"type": "wait", "ms": n[0]}, nil
	}
	return nil, fmt.Errorf("unknown input action %q", args[0])
}

// parseActivityArgs builds an activity session payload:
//
//	activity clear
//	activity -state thinking|working|looking|typing|clicking|waiting|paused [-label '...']
//	activity -label '...'            (state defaults to working)
//
// The capsule only exists inside a control session; clear is
// always allowed. Validation mirrors the agent (internal/activity)
// so mistakes fail locally with a clear message.
func parseActivityArgs(args []string) (map[string]any, error) {
	if len(args) == 1 && strings.EqualFold(args[0], "clear") {
		return map[string]any{"kind": "activity", "activity_clear": true}, nil
	}
	state, label := "", ""
	rest := args
	for len(rest) > 0 {
		name, value, hasValue := rest[0], "", false
		if i := strings.Index(name, "="); i > 0 && strings.HasPrefix(name, "-") {
			name, value, hasValue = name[:i], name[i+1:], true
		}
		if name != "-state" && name != "-label" {
			return nil, fmt.Errorf("usage: activity -state thinking -label 'Navigate' | activity clear")
		}
		if !hasValue {
			if len(rest) < 2 {
				return nil, fmt.Errorf("activity %s needs a value", name)
			}
			value, rest = rest[1], rest[1:]
		}
		if name == "-state" {
			state = value
		} else {
			label = value
		}
		rest = rest[1:]
	}
	if state == "" && label == "" {
		return nil, fmt.Errorf("usage: activity -state thinking -label 'Navigate' | activity clear")
	}
	if state == "" {
		state = string(activity.Working)
	}
	st, lbl, err := activity.Validate(state, label)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"kind": "activity", "activity_state": string(st), "activity_label": lbl,
	}, nil
}

// --- Client config + pairing -------------------------------------------------

// deviceConfig is one paired device: where its agent is, how to
// pin its TLS cert, and where the private key for it lives.
type deviceConfig struct {
	Addr        string `json:"addr"`
	Fingerprint string `json:"fingerprint"`
	KeyPath     string `json:"key_path"`
}

// UnmarshalJSON also accepts "key_file" as an alias for "key_path"
// (key_path wins when both are present); saving always writes
// key_path.
func (d *deviceConfig) UnmarshalJSON(data []byte) error {
	var raw struct {
		Addr        string `json:"addr"`
		Fingerprint string `json:"fingerprint"`
		KeyPath     string `json:"key_path"`
		KeyFile     string `json:"key_file"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*d = deviceConfig{Addr: raw.Addr, Fingerprint: raw.Fingerprint, KeyPath: raw.KeyPath}
	if d.KeyPath == "" {
		d.KeyPath = raw.KeyFile
	}
	return nil
}

// clientConfig is the saved pairing state: every paired device by
// name, plus which one commands use when -device is not given.
// On disk:
//
//	{"default_device": "pc",
//	 "devices": {"pc": {addr, fingerprint, key_path}, "phone": {...}}}
//
// A legacy single-device file {addr, fingerprint, key_path} loads
// as device "default" (and default_device "default"); saving always
// writes the multi-device form.
type clientConfig struct {
	DefaultDevice string                  `json:"default_device,omitempty"`
	Devices       map[string]deviceConfig `json:"devices,omitempty"`
}

func (c *clientConfig) UnmarshalJSON(data []byte) error {
	var raw struct {
		DefaultDevice string                  `json:"default_device"`
		Devices       map[string]deviceConfig `json:"devices"`
		// Legacy single-device fields.
		Addr        string `json:"addr"`
		Fingerprint string `json:"fingerprint"`
		KeyPath     string `json:"key_path"`
		KeyFile     string `json:"key_file"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	c.DefaultDevice = raw.DefaultDevice
	c.Devices = raw.Devices
	if raw.Addr != "" || raw.Fingerprint != "" || raw.KeyPath != "" || raw.KeyFile != "" {
		if c.Devices == nil {
			c.Devices = map[string]deviceConfig{}
		}
		// An explicit devices["default"] wins over legacy fields.
		if _, ok := c.Devices["default"]; !ok {
			keyPath := raw.KeyPath
			if keyPath == "" {
				keyPath = raw.KeyFile
			}
			c.Devices["default"] = deviceConfig{
				Addr: raw.Addr, Fingerprint: raw.Fingerprint, KeyPath: keyPath,
			}
		}
		if c.DefaultDevice == "" {
			c.DefaultDevice = "default"
		}
	}
	return nil
}

// deviceNames returns the paired device names, sorted.
func (c clientConfig) deviceNames() []string {
	names := make([]string, 0, len(c.Devices))
	for name := range c.Devices {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// selectDevice picks the device a command talks to: the -device
// name when given, else default_device, else the only paired
// device. An empty config with no name requested returns an empty
// device (the caller then applies legacy flags / reports not
// paired); an unknown name is an error, never a silent fallback.
func selectDevice(cfg clientConfig, name string) (string, deviceConfig, error) {
	if name == "" {
		name = cfg.DefaultDevice
	}
	if name == "" {
		switch len(cfg.Devices) {
		case 0:
			return "", deviceConfig{}, nil
		case 1:
			for only, dev := range cfg.Devices {
				return only, dev, nil
			}
		}
		return "", deviceConfig{}, fmt.Errorf(
			"no default_device in config; pass -device <name> (paired: %s)",
			strings.Join(cfg.deviceNames(), ", "))
	}
	dev, ok := cfg.Devices[name]
	if !ok {
		if len(cfg.Devices) == 0 {
			return "", deviceConfig{}, fmt.Errorf(
				"unknown device %q: no devices paired yet (run `museme-client pair <code> -device %s`)", name, name)
		}
		return "", deviceConfig{}, fmt.Errorf(
			"unknown device %q (paired: %s)", name, strings.Join(cfg.deviceNames(), ", "))
	}
	return name, dev, nil
}

// upsertDevice returns cfg with dev saved under name, preserving
// every other device. The first device paired becomes
// default_device; later pairings leave default_device untouched.
func upsertDevice(cfg clientConfig, name string, dev deviceConfig) clientConfig {
	out := clientConfig{DefaultDevice: cfg.DefaultDevice, Devices: map[string]deviceConfig{}}
	for existing, existingDev := range cfg.Devices {
		out.Devices[existing] = existingDev
	}
	if len(out.Devices) == 0 {
		out.DefaultDevice = name
	}
	out.Devices[name] = dev
	return out
}

// validDeviceName reports whether name is usable as a device name.
// Names end up in key file names, so keep them to a safe alphabet.
func validDeviceName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.' || r == '_' || r == '-':
		default:
			return false
		}
	}
	return true
}

// keyPathForDevice chooses the private key file for pairing name:
// the device's existing key_path when re-pairing (unless another
// device shares it — overwriting would break that device), else
// client.key for "default" and client-<name>.key for other names,
// disambiguated if another device already uses that path.
func keyPathForDevice(configPath, name string, cfg clientConfig) string {
	usedByOther := func(path string) bool {
		for other, dev := range cfg.Devices {
			if other != name && dev.KeyPath == path {
				return true
			}
		}
		return false
	}
	if existing, ok := cfg.Devices[name]; ok && existing.KeyPath != "" && !usedByOther(existing.KeyPath) {
		return existing.KeyPath
	}
	dir := filepath.Dir(configPath)
	candidate := filepath.Join(dir, "client-"+name+".key")
	if name == "default" {
		candidate = filepath.Join(dir, "client.key")
	}
	if !usedByOther(candidate) {
		return candidate
	}
	candidate = filepath.Join(dir, "client-"+name+".key")
	for i := 2; usedByOther(candidate); i++ {
		candidate = filepath.Join(dir, fmt.Sprintf("client-%s-%d.key", name, i))
	}
	return candidate
}

// defaultClientConfigPath: ~/.config/museme/client.json, or
// %APPDATA%\MuseME\client.json on Windows. goos/appData/
// userConfigDir/home are parameters so the logic is unit-testable.
func defaultClientConfigPath(goos, appData, userConfigDir, home string) string {
	if goos == "windows" {
		base := appData
		if base == "" && home != "" {
			base = filepath.Join(home, "AppData", "Roaming")
		}
		if base == "" {
			return filepath.Join("MuseME", "client.json")
		}
		return filepath.Join(base, "MuseME", "client.json")
	}
	base := userConfigDir
	if base == "" && home != "" {
		base = filepath.Join(home, ".config")
	}
	if base == "" {
		return filepath.Join("museme", "client.json")
	}
	return filepath.Join(base, "museme", "client.json")
}

func defaultConfigPath() string {
	userConfigDir, _ := os.UserConfigDir()
	home, _ := os.UserHomeDir()
	return defaultClientConfigPath(runtime.GOOS, os.Getenv("APPDATA"), userConfigDir, home)
}

func loadClientConfig(path string) (clientConfig, error) {
	var cfg clientConfig
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse client config %s: %w", path, err)
	}
	return cfg, nil
}

// saveClientConfig writes the config (0600) and creates its
// directory (0700) if needed.
func saveClientConfig(path string, cfg clientConfig) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// savePrivateKey writes the base64 seed form loadKey understands,
// 0600, via tmp+rename so a crash cannot leave a truncated key.
func savePrivateKey(path string, priv ed25519.PrivateKey) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	seed := base64.StdEncoding.EncodeToString(priv.Seed())
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(seed+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// resolveSettings merges the selected device's config values with
// legacy flag overrides (non-empty flag wins). Pure, for tests.
func resolveSettings(cfg deviceConfig, addrFlag, keyFlag, fingerprintFlag string) deviceConfig {
	out := cfg
	if addrFlag != "" {
		out.Addr = addrFlag
	}
	if keyFlag != "" {
		out.KeyPath = keyFlag
	}
	if fingerprintFlag != "" {
		out.Fingerprint = fingerprintFlag
	}
	return out
}

// parsePairArgs parses the arguments after `pair`: one pairing
// code plus optional -config/-device flags (either "-flag value"
// or "-flag=value", single or double dash) in any position.
// configPath/deviceName carry the global flag values; flags after
// pair override them. Pure, for tests.
func parsePairArgs(rest []string, configPath, deviceName string) (code, config, device string, err error) {
	var codeParts []string
	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		name, value, hasValue := strings.TrimLeft(arg, "-"), "", false
		if eq := strings.IndexByte(name, '='); eq >= 0 {
			name, value, hasValue = name[:eq], name[eq+1:], true
		}
		if strings.HasPrefix(arg, "-") && (name == "config" || name == "device") {
			if !hasValue {
				if i+1 >= len(rest) {
					return "", "", "", fmt.Errorf("-%s needs a value", name)
				}
				i++
				value = rest[i]
			}
			if name == "config" {
				configPath = value
			} else {
				deviceName = value
			}
			continue
		}
		codeParts = append(codeParts, arg)
	}
	if len(codeParts) != 1 {
		return "", "", "", fmt.Errorf("usage: museme-client pair <code> [-device name] [-config path]")
	}
	return codeParts[0], configPath, deviceName, nil
}

// runPair executes `pair <code> [-device name] [-config path]`:
// decode the code, generate a fresh keypair, POST /v1/pair (TLS
// pinned to the code's fingerprint, through the proxy when
// configured), and only after the device approves persist key +
// config — so a denied pairing never clobbers a previous working
// pairing on this side. The device is saved under deviceName
// ("default" when empty), merged into any existing config: other
// devices and default_device are preserved (the first device
// paired becomes default_device).
func runPair(code string, configPath string, deviceName string) error {
	if deviceName == "" {
		deviceName = "default"
	}
	if !validDeviceName(deviceName) {
		return fmt.Errorf("invalid device name %q: use letters, digits, '.', '_' or '-'", deviceName)
	}
	decoded, err := pairing.Decode(code)
	if err != nil {
		return err
	}
	if decoded.Expired(time.Now()) {
		return fmt.Errorf("pairing code expired at %s; click Pair a Muse in the tray for a fresh code", decoded.ExpiresAt)
	}
	if configPath == "" {
		configPath = defaultConfigPath()
	}
	absConfig, err := filepath.Abs(configPath)
	if err == nil {
		configPath = absConfig
	}
	// Load any existing config before spending the single-use
	// code, so a corrupt file fails here, not after approval.
	existing, err := loadClientConfig(configPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("existing client config %s cannot be read (%v); fix or remove it before pairing", configPath, err)
	}
	keyPath := keyPathForDevice(configPath, deviceName, existing)

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Pairing device %q with %s — confirm the popup on the device (key fingerprint %s)...\n",
		deviceName, decoded.Addr, pairing.ShortFingerprint(pairing.KeyFingerprint(pub)))
	c := newClient(decoded.Addr, priv, decoded.Fingerprint)
	out, err := c.callUnsigned("POST", "/v1/pair", map[string]any{
		"token":      decoded.Token,
		"public_key": base64.StdEncoding.EncodeToString(pub),
	})
	if err != nil {
		return fmt.Errorf("pairing failed: %w", err)
	}
	if err := savePrivateKey(keyPath, priv); err != nil {
		return fmt.Errorf("paired on the device but could not save the private key (%v); pair again", err)
	}
	cfg := upsertDevice(existing, deviceName, deviceConfig{
		Addr: decoded.Addr, Fingerprint: decoded.Fingerprint, KeyPath: keyPath,
	})
	if err := saveClientConfig(configPath, cfg); err != nil {
		return fmt.Errorf("paired on the device but could not save client config (%v); pair again", err)
	}
	out["device"] = deviceName
	out["default_device"] = cfg.DefaultDevice
	out["config_path"] = configPath
	out["key_path"] = keyPath
	printJSON(out)
	fmt.Fprintf(os.Stderr, "Paired device %q (default_device: %q). Client config saved to %s\n",
		deviceName, cfg.DefaultDevice, configPath)
	return nil
}

type voiceWaitOptions struct {
	seconds     int
	after       int64
	afterLatest bool
	until       map[string]bool
	stream      bool
}

// parseVoiceWaitArgs parses voice-wait arguments:
//
//	voice-wait [seconds] [-after <seq>|latest] [-until final,cancelled] [-stream]
//	voice-wait [seconds] [<seq>]            (positional cursor)
//	voice-wait -after=<seq>|--after <seq> [seconds]
//
// Default (no cursor): afterLatest — arm at the agent's current
// seq, never replay old events. -after 0 explicitly replays from
// the retained log. A persisted seq resumes exactly where the
// last wait returned, so a listener loop can stay armed across
// ack/reply without replaying or missing events in the gap.
// -until keeps this one client process (and its keep-alive HTTP
// connection) looping through non-matching speaking/partial
// batches instead of exiting and forcing a reconnect + TLS +
// signing handshake per stage. -stream writes each event batch
// as one NDJSON line, flushed immediately, for a persistent
// listener; combined with -until it exits on the matching batch.
func parseVoiceWaitArgs(args []string) (voiceWaitOptions, error) {
	opts := voiceWaitOptions{seconds: 55, afterLatest: true}
	seenSeconds := false
	setAfter := func(v string) error {
		if v == "latest" {
			opts.after, opts.afterLatest = 0, true
			return nil
		}
		n, e := strconv.ParseInt(v, 10, 64)
		if e != nil || n < 0 {
			return fmt.Errorf("voice-wait -after must be a seq >= 0 or 'latest'")
		}
		opts.after, opts.afterLatest = n, false
		return nil
	}
	setUntil := func(v string) error {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("voice-wait -until needs event types (speaking,partial,final,cancelled)")
		}
		opts.until = map[string]bool{}
		for _, t := range strings.Split(v, ",") {
			t = strings.ToLower(strings.TrimSpace(t))
			if t == "cancel" {
				t = "cancelled"
			}
			switch t {
			case "speaking", "partial", "final", "cancelled":
				opts.until[t] = true
			default:
				return fmt.Errorf("voice-wait -until unknown event type %q (want speaking,partial,final,cancelled)", t)
			}
		}
		return nil
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-after" || a == "--after":
			if i+1 >= len(args) {
				return opts, fmt.Errorf("voice-wait -after needs a seq or 'latest'")
			}
			i++
			if e := setAfter(args[i]); e != nil {
				return opts, e
			}
		case strings.HasPrefix(a, "-after=") || strings.HasPrefix(a, "--after="):
			if e := setAfter(a[strings.Index(a, "=")+1:]); e != nil {
				return opts, e
			}
		case a == "-until" || a == "--until":
			if i+1 >= len(args) {
				return opts, fmt.Errorf("voice-wait -until needs event types (e.g. final,cancelled)")
			}
			i++
			if e := setUntil(args[i]); e != nil {
				return opts, e
			}
		case strings.HasPrefix(a, "-until=") || strings.HasPrefix(a, "--until="):
			if e := setUntil(a[strings.Index(a, "=")+1:]); e != nil {
				return opts, e
			}
		case a == "-stream" || a == "--stream":
			opts.stream = true
		case a == "latest":
			opts.after, opts.afterLatest = 0, true
		case strings.HasPrefix(a, "-"):
			return opts, fmt.Errorf("voice-wait: unknown flag %q (want [seconds] [-after <seq>|latest] [-until final,cancelled] [-stream])", a)
		case !seenSeconds:
			n, e := strconv.Atoi(a)
			if e != nil || n < 1 || n > 3600 {
				return opts, fmt.Errorf("voice-wait seconds must be 1-3600")
			}
			opts.seconds, seenSeconds = n, true
		default: // positional cursor: voice-wait 600 14
			if e := setAfter(a); e != nil {
				return opts, e
			}
		}
	}
	return opts, nil
}

func voiceWaitEventTypes(out map[string]any) []string {
	ev, _ := out["events"].([]any)
	types := make([]string, 0, len(ev))
	for _, e := range ev {
		if m, ok := e.(map[string]any); ok {
			if t, ok := m["type"].(string); ok && t != "" {
				types = append(types, t)
			}
		}
	}
	return types
}

func voiceWaitMatches(out map[string]any, until map[string]bool) bool {
	if len(until) == 0 {
		return len(voiceWaitEventTypes(out)) > 0
	}
	for _, t := range voiceWaitEventTypes(out) {
		if until[t] {
			return true
		}
	}
	return false
}

// runVoiceWait is the long-poll loop on ONE client (keep-alive
// connection reused across reconnects of the held request).
// Non-stream: returns the first batch, or with -until the first
// matching batch (speaking/partial are consumed internally, seq
// cursor advanced, optionally logged to stderr). Stream: every
// non-empty batch is one NDJSON line flushed immediately; exits
// on -until match or deadline (final line is the timeout batch).
func runVoiceWait(call func(after int64, wait int) (map[string]any, error),
	opts voiceWaitOptions, after int64, w io.Writer, logw io.Writer) (map[string]any, error) {
	deadline := time.Now().Add(time.Duration(opts.seconds) * time.Second)
	enc := json.NewEncoder(w)
	flush := func() {
		if f, ok := w.(interface{ Flush() error }); ok {
			_ = f.Flush()
		}
	}
	for {
		remain := int(time.Until(deadline).Seconds())
		if remain < 1 {
			out := map[string]any{"ok": true, "timeout": true, "events": []any{}, "seq": after}
			if opts.stream {
				_ = enc.Encode(out)
				flush()
			}
			return out, nil
		}
		wait := remain
		if wait > 55 {
			wait = 55
		}
		out, err := call(after, wait)
		if err != nil {
			return out, err
		}
		if seq, ok := out["seq"].(float64); ok {
			after = int64(seq)
		}
		if len(voiceWaitEventTypes(out)) == 0 {
			continue // heartbeat/timeout batch: reconnect, same client
		}
		if opts.stream {
			if err := enc.Encode(out); err != nil {
				return out, err
			}
			flush()
			if len(opts.until) > 0 && voiceWaitMatches(out, opts.until) {
				return out, nil
			}
			continue
		}
		if voiceWaitMatches(out, opts.until) {
			return out, nil
		}
		if logw != nil {
			fmt.Fprintf(logw, "voice-wait: %s (seq %d), waiting for %v\n",
				strings.Join(voiceWaitEventTypes(out), ","), after, opts.until)
		}
	}
}

func main() {
	addr := flag.String("addr", "", "agent tailnet address host:port (overrides config)")
	keyPath := flag.String("key", "", "client private key file (base64 seed; overrides config)")
	fingerprint := flag.String("fingerprint", "", "agent TLS cert SHA256 fingerprint (hex; overrides config)")
	configFlag := flag.String("config", "", "client config path (default ~/.config/museme/client.json)")
	deviceFlag := flag.String("device", "", "paired device name (default: config default_device; legacy config loads as 'default')")
	flag.Parse()
	args := flag.Args()
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: museme-client [-device name] [-config path] [-addr host:port] [-key file] [-fingerprint hex] <pair|version|keygen|status|list|read|write|exec|exec-elevated|launch|clipboard|control-start|control-stop|activity|screenshot|ui-tree|input|input-seq|voice-list|voice-wait|voice-ack|voice-reply> ...")
		os.Exit(2)
	}
	if args[0] == "version" {
		fmt.Println("museme-client", version.Version)
		return
	}
	if args[0] == "pair" {
		// pair <code> [-device name] [-config path]; -device and
		// -config may also precede pair (after-pair flags win).
		// With no -device anywhere the device name is "default".
		code, pairConfig, pairDevice, err := parsePairArgs(args[1:], *configFlag, *deviceFlag)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(2)
		}
		if err := runPair(code, pairConfig, pairDevice); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	if args[0] == "keygen" {
		// Accept `keygen -key file` as well as `-key file keygen`.
		for i := 1; i+1 < len(args); i++ {
			if args[i] == "-key" {
				*keyPath = args[i+1]
			}
		}
		if *keyPath == "" {
			fmt.Fprintln(os.Stderr, "keygen needs -key file")
			os.Exit(2)
		}
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		seed := base64.StdEncoding.EncodeToString(priv.Seed())
		if err := os.WriteFile(*keyPath, []byte(seed+"\n"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		fmt.Println("public_key:", base64.StdEncoding.EncodeToString(pub))
		return
	}
	// Settings: client config (explicit -config must exist; the
	// default path is used when present), -device selects a paired
	// device (else default_device), legacy flags override it.
	var fileCfg clientConfig
	if *configFlag != "" {
		loaded, err := loadClientConfig(*configFlag)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		fileCfg = loaded
	} else if loaded, err := loadClientConfig(defaultConfigPath()); err == nil {
		fileCfg = loaded
	} else if !os.IsNotExist(err) {
		// A present-but-unreadable default config is an error,
		// not "not paired".
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	_, selected, err := selectDevice(fileCfg, *deviceFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(2)
	}
	settings := resolveSettings(selected, *addr, *keyPath, *fingerprint)
	if settings.Addr == "" || settings.KeyPath == "" || settings.Fingerprint == "" {
		fmt.Fprintln(os.Stderr, "not paired: run `museme-client pair <code> [-device name]` with a code from the device tray, or pass -addr, -key and -fingerprint")
		os.Exit(2)
	}
	key, err := loadKey(settings.KeyPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	c := newClient(settings.Addr, key, settings.Fingerprint)

	var out map[string]any
	switch args[0] {
	case "status":
		out, err = c.call("GET", "/v1/status", nil)
	case "list":
		if len(args) < 2 {
			err = fmt.Errorf("list needs a path")
			break
		}
		out, err = c.call("POST", "/v1/fs/list", map[string]any{"path": args[1]})
	case "read":
		if len(args) < 2 {
			err = fmt.Errorf("read needs a path")
			break
		}
		out, err = c.call("POST", "/v1/fs/read", map[string]any{"path": args[1]})
		if err == nil {
			if encoded, ok := out["content_base64"].(string); ok {
				decoded, derr := base64.StdEncoding.DecodeString(encoded)
				if derr == nil {
					fmt.Print(string(decoded))
					return
				}
			}
		}
	case "write":
		if len(args) < 2 {
			err = fmt.Errorf("write needs a path (content from stdin)")
			break
		}
		var data []byte
		data, err = io.ReadAll(os.Stdin)
		if err == nil {
			out, err = c.call("POST", "/v1/fs/write", map[string]any{
				"path": args[1], "create_dirs": true,
				"content_base64": base64.StdEncoding.EncodeToString(data),
			})
		}
	case "exec":
		rest := args[1:]
		cwd := ""
		timeout := 60
		for len(rest) > 0 && strings.HasPrefix(rest[0], "-") {
			switch rest[0] {
			case "-cwd":
				cwd = rest[1]
				rest = rest[2:]
			case "-timeout":
				timeout, _ = strconv.Atoi(rest[1])
				rest = rest[2:]
			default:
				err = fmt.Errorf("unknown exec flag %s", rest[0])
				rest = nil
			}
		}
		if err == nil {
			if len(rest) == 0 {
				err = fmt.Errorf("exec needs a command")
				break
			}
			out, err = c.call("POST", "/v1/exec", map[string]any{
				"command": strings.Join(rest, " "), "cwd": cwd, "timeout_sec": timeout,
			})
			if err == nil && out != nil {
				// Hint only, never auto-retry elevated.
				combined, _ := out["stdout"].(string)
				stderrText, _ := out["stderr"].(string)
				if looksAccessDenied(combined + stderrText) {
					fmt.Fprintln(os.Stderr, "hint: this looks like a permissions failure; "+
						"consider exec-elevated (tray popup + UAC approval required)")
				}
			}
			printDecision(out)
			if err != nil {
				if out != nil {
					printJSON(out)
				}
				fmt.Fprintln(os.Stderr, "error:", err)
				os.Exit(1)
			}
			if out != nil {
				if s, ok := out["stdout"].(string); ok && s != "" {
					fmt.Print(s)
				}
				if s, ok := out["stderr"].(string); ok && s != "" {
					fmt.Fprint(os.Stderr, s)
				}
				if code, ok := out["exit_code"].(float64); ok && code != 0 {
					fmt.Fprintf(os.Stderr, "[exit %d]\n", int(code))
					os.Exit(int(code))
				}
				return
			}
		}
	case "exec-elevated":
		rest := args[1:]
		cwd, reason := "", ""
		timeout := 120
		for len(rest) >= 2 && strings.HasPrefix(rest[0], "-") {
			switch rest[0] {
			case "-cwd":
				cwd = rest[1]
			case "-timeout":
				timeout, _ = strconv.Atoi(rest[1])
			case "-reason":
				reason = rest[1]
			default:
				err = fmt.Errorf("unknown exec-elevated flag %s", rest[0])
			}
			if err != nil {
				break
			}
			rest = rest[2:]
		}
		if err == nil {
			if len(rest) == 0 {
				err = fmt.Errorf("exec-elevated needs a command")
				break
			}
			out, err = c.call("POST", "/v1/session", map[string]any{
				"kind": "exec_elevated", "command": strings.Join(rest, " "),
				"cwd": cwd, "timeout_sec": timeout, "reason": reason,
			})
			if err != nil {
				if out != nil {
					printJSON(out)
				}
				fmt.Fprintln(os.Stderr, "error:", err)
				os.Exit(1)
			}
			if out != nil {
				if s, ok := out["stdout"].(string); ok && s != "" {
					fmt.Print(s)
				}
				if s, ok := out["stderr"].(string); ok && s != "" {
					fmt.Fprint(os.Stderr, s)
				}
				if timedOut, _ := out["timed_out"].(bool); timedOut {
					fmt.Fprintln(os.Stderr, "[timed out]")
				}
				if code, ok := out["exit_code"].(float64); ok && code != 0 {
					fmt.Fprintf(os.Stderr, "[exit %d]\n", int(code))
					os.Exit(int(code))
				}
				return
			}
		}
	case "launch":
		rest := args[1:]
		elevated := false
		if len(rest) > 0 && rest[0] == "-elevated" {
			elevated = true
			rest = rest[1:]
		}
		if len(rest) == 0 {
			err = fmt.Errorf("launch needs a path: launch [-elevated] <path> [args...]")
			break
		}
		out, err = c.call("POST", "/v1/session", map[string]any{
			"kind": "launch", "path": rest[0], "args": rest[1:], "elevated": elevated,
		})
	case "clipboard":
		if len(args) < 2 {
			err = fmt.Errorf("clipboard needs text: clipboard <text...>")
			break
		}
		out, err = c.call("POST", "/v1/session", map[string]any{
			"kind": "clipboard_write", "text": strings.Join(args[1:], " "),
		})
	case "control-start":
		minutes := 15
		if len(args) > 1 {
			minutes, err = strconv.Atoi(args[1])
			if err != nil {
				err = fmt.Errorf("control-start minutes must be a number")
				break
			}
		}
		out, err = c.call("POST", "/v1/session", map[string]any{
			"kind": "control_start", "minutes": minutes,
		})
	case "control-stop":
		out, err = c.call("POST", "/v1/session", map[string]any{"kind": "control_stop"})
	case "activity":
		payload, aerr := parseActivityArgs(args[1:])
		if aerr != nil {
			err = aerr
			break
		}
		out, err = c.call("POST", "/v1/session", payload)
	case "ui-tree":
		// Android Tier 2: bounded accessibility node tree of the
		// active window (password text redacted agent-side).
		// Requires an active control session, like screenshot/input.
		out, err = c.call("POST", "/v1/session", map[string]any{"kind": "ui_tree"})
	case "screenshot":
		flags, rest, ferr := parseShotFlags(args[1:])
		if ferr != nil {
			err = ferr
			break
		}
		if len(rest) < 1 {
			err = fmt.Errorf("screenshot needs an output file: screenshot [-full] [-region x,y,w,h] [-if-changed hash] <outfile.jpg>")
			break
		}
		payload := map[string]any{"kind": "screenshot"}
		flags.apply(payload)
		out, err = c.call("POST", "/v1/session", payload)
		if err == nil {
			if unchanged, _ := out["unchanged"].(bool); unchanged {
				// Frame identical to -if-changed hash: keep the
				// previous file, do not re-read the screen.
				out["file"] = rest[0]
				fmt.Fprintln(os.Stderr, "unchanged frame (hash match); previous screenshot kept")
				break
			}
			encoded, _ := out["image_base64"].(string)
			data, derr := base64.StdEncoding.DecodeString(encoded)
			if derr != nil || len(data) == 0 {
				err = fmt.Errorf("screenshot response had no image")
				break
			}
			if werr := os.WriteFile(rest[0], data, 0o644); werr != nil {
				err = werr
				break
			}
			delete(out, "image_base64")
			out["file"] = rest[0]
			out["bytes"] = len(data)
		} else if out != nil {
			delete(out, "image_base64")
		}
	case "input":
		rest := args[1:]
		label, speed := "", ""
		for len(rest) >= 2 && (rest[0] == "-label" || rest[0] == "-speed") {
			if rest[0] == "-label" {
				label = rest[1]
			} else {
				speed = rest[1]
			}
			rest = rest[2:]
		}
		action, aerr := parseInputAction(rest)
		if aerr == nil && label != "" {
			action["label"] = label
		}
		if aerr == nil && speed != "" {
			action["speed"] = speed
		}
		if aerr != nil {
			err = aerr
			break
		}
		out, err = c.call("POST", "/v1/session", map[string]any{
			"kind": "input", "action": action,
		})
	case "input-seq":
		// One request: batch actions (fast motion default), then an
		// optional verify screenshot in the same request.
		rest := args[1:]
		speed, verifyFile := "", ""
		var shot shotFlags
		shot.quality, shot.maxWidth = 60, 1280
		for len(rest) > 0 && strings.HasPrefix(rest[0], "-") {
			name := rest[0]
			if name == "-speed" || name == "-verify" {
				if len(rest) < 2 {
					err = fmt.Errorf("%s needs a value", name)
					break
				}
				if name == "-speed" {
					speed = rest[1]
				} else {
					verifyFile = rest[1]
				}
				rest = rest[2:]
				continue
			}
			var ferr error
			shot, rest, ferr = parseShotFlags(rest)
			if ferr != nil {
				err = ferr
			}
			break
		}
		if err != nil {
			break
		}
		if speed != "" && speed != "fast" && speed != "natural" {
			err = fmt.Errorf("-speed must be fast or natural")
			break
		}
		if len(rest) < 1 {
			err = fmt.Errorf("input-seq needs a JSON array of actions")
			break
		}
		var actions []map[string]any
		if jerr := json.Unmarshal([]byte(rest[0]), &actions); jerr != nil {
			err = fmt.Errorf("input-seq bad JSON: %v", jerr)
			break
		}
		if speed != "" {
			for _, a := range actions {
				if _, ok := a["speed"]; !ok {
					a["speed"] = speed
				}
			}
		}
		payload := map[string]any{"kind": "input", "actions": actions}
		if verifyFile != "" {
			payload["verify_screenshot"] = true
			shot.apply(payload)
		}
		out, err = c.call("POST", "/v1/session", payload)
		if err == nil && verifyFile != "" {
			if unchanged, _ := out["unchanged"].(bool); unchanged {
				out["verify_file"] = verifyFile
				fmt.Fprintln(os.Stderr, "verify frame unchanged (hash match)")
			} else if encoded, _ := out["image_base64"].(string); encoded != "" {
				data, derr := base64.StdEncoding.DecodeString(encoded)
				if derr != nil || len(data) == 0 {
					err = fmt.Errorf("verify screenshot had no image")
					break
				}
				if werr := os.WriteFile(verifyFile, data, 0o644); werr != nil {
					err = werr
					break
				}
				out["verify_file"] = verifyFile
				out["verify_bytes"] = len(data)
			}
			delete(out, "image_base64")
		} else if out != nil {
			delete(out, "image_base64")
		}
	case "voice-list":
		out, err = c.call("GET", "/v1/voice/inbox", nil)
	case "voice-wait":
		opts, perr := parseVoiceWaitArgs(args[1:])
		if perr != nil {
			err = perr
			break
		}
		after := opts.after
		if opts.afterLatest {
			// Arm at the agent's current seq so old events never
			// replay (live bug: every re-arm returned seq 1..N and
			// exited on the old final, listener could not stay
			// armed). timeout=0 probe: after=+inf matches nothing,
			// returns current seq instantly (rc5 agent / Android
			// v0.4.2+). Events published after the snapshot have
			// seq > snapshot, so nothing new is skipped. Already-
			// pending finals stay in the inbox: check voice-list
			// before first arm.
			probe, perr := c.call("GET", "/v1/voice/wait?after=9223372036854775807&timeout=0", nil)
			if perr != nil {
				if isHTTPStatus(perr, 404) {
					out, err = c.call("GET", "/v1/voice/inbox", nil)
				} else {
					err = perr
				}
				break
			}
			if seq, ok := probe["seq"].(float64); ok {
				after = int64(seq)
			}
		}
		// Long-poll on this one client: keep-alive connection is
		// reused across held-request reconnects, and -until
		// final,cancelled rides through speaking/partial without
		// exiting (no respawn/re-handshake per stage). -stream
		// emits NDJSON batches as they arrive. Output seq is the
		// cursor to persist and pass back as -after on next arm.
		call := func(after int64, wait int) (map[string]any, error) {
			o, e := c.call("GET", fmt.Sprintf("/v1/voice/wait?after=%d&timeout=%d", after, wait), nil)
			if e != nil && isHTTPStatus(e, 404) {
				// Only an older agent without /wait may fall back
				// to inbox. Auth/other errors must surface: silent
				// fallback masked the rc2 signing bug.
				return c.call("GET", "/v1/voice/inbox", nil)
			}
			return o, e
		}
		if opts.stream {
			out, err = runVoiceWait(call, opts, after, os.Stdout, os.Stderr)
			out = nil // already streamed; don't re-print as one JSON
		} else {
			out, err = runVoiceWait(call, opts, after, io.Discard, os.Stderr)
		}
	case "voice-ack":
		if len(args) < 2 {
			err = fmt.Errorf("voice-ack needs an id from voice-list")
			break
		}
		out, err = c.call("POST", "/v1/voice/ack", map[string]any{"id": args[1]})
	case "voice-reply":
		if len(args) < 3 {
			err = fmt.Errorf("voice-reply needs an id and text: voice-reply <id> <text...>")
			break
		}
		out, err = c.call("POST", "/v1/voice/reply", map[string]any{
			"id": args[1], "text": strings.Join(args[2:], " "),
		})
	default:
		err = fmt.Errorf("unknown command %q", args[0])
	}
	printDecision(out)
	if out != nil {
		printJSON(out)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
