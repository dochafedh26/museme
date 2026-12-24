package main

import (
	"encoding/base64"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"museme/internal/version"
)

func TestGeneratePassword(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		pw, err := GeneratePassword(PasswordLength)
		if err != nil {
			t.Fatal(err)
		}
		if len(pw) != PasswordLength {
			t.Fatalf("len = %d, want %d", len(pw), PasswordLength)
		}
		var lo, up, di, sy bool
		for _, c := range pw {
			switch {
			case strings.ContainsRune(pwLower, c):
				lo = true
			case strings.ContainsRune(pwUpper, c):
				up = true
			case strings.ContainsRune(pwDigit, c):
				di = true
			case strings.ContainsRune(pwSymbol, c):
				sy = true
			default:
				t.Fatalf("password contains unsafe char %q", c)
			}
		}
		if !(lo && up && di && sy) {
			t.Fatalf("password missing a class: lo=%v up=%v di=%v sy=%v", lo, up, di, sy)
		}
		if strings.ContainsAny(pw, "\"'\\ <>$`") {
			t.Fatalf("password contains shell/XML-hostile char")
		}
		if seen[pw] {
			t.Fatal("duplicate password generated")
		}
		seen[pw] = true
	}
	if pw, _ := GeneratePassword(4); len(pw) < 16 {
		t.Fatalf("short request not clamped: %d", len(pw))
	}
}

func TestFreshConfigs(t *testing.T) {
	seed, pub, err := GenerateTrayKey()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(seed)
	if err != nil || len(raw) != 32 {
		t.Fatalf("tray seed not 32-byte base64: %v len=%d", err, len(raw))
	}
	pub2, err := TrayPublicFromSeed(seed)
	if err != nil || pub2 != pub {
		t.Fatalf("public derivation mismatch: %v", err)
	}

	agent := NewAgentConfig(`C:\Users\me\MuseMEWorkspace`, `C:\ProgramData\MuseME`, `C:\ProgramData\MuseMETray`, pub)
	if agent.Listen != "tailnet:8765" || agent.Mode != "dev" || agent.Paused {
		t.Fatalf("bad agent defaults: %+v", agent)
	}
	if agent.ClientPublicKey != "" {
		t.Fatal("fresh install must be unpaired")
	}
	if agent.ApprovalsEnabled == nil || !*agent.ApprovalsEnabled {
		t.Fatal("approvals must default ON")
	}
	if len(agent.Roots) != 1 || len(agent.Protected) != 2 {
		t.Fatalf("roots/protected wrong: %+v", agent)
	}
	data, err := MarshalConfigJSON(agent)
	if err != nil {
		t.Fatal(err)
	}
	var round map[string]any
	if err := json.Unmarshal(data, &round); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"listen", "mode", "roots", "protected", "client_public_key", "tray_public_key", "paused", "approvals_enabled"} {
		if _, ok := round[k]; !ok {
			t.Fatalf("agent config JSON missing %q: %s", k, data)
		}
	}

	tray := NewTrayConfig("100.101.2.3", strings.Repeat("AB", 32))
	if tray.Addr != "100.101.2.3:8765" {
		t.Fatalf("tray addr = %q", tray.Addr)
	}
	if tray.AllowScreenControl {
		t.Fatal("screen control must default OFF")
	}
	if tray.WatchdogEnabled == nil || !*tray.WatchdogEnabled {
		t.Fatal("watchdog must default ON")
	}
	if tray.Fingerprint != strings.ToLower(tray.Fingerprint) {
		t.Fatal("fingerprint must be lowercase hex")
	}
}

func TestMergeConfigsPreserveUserChoices(t *testing.T) {
	off := false
	existingAgent := &AgentConfig{
		Mode: "readonly", ClientPublicKey: "paired-key", Paused: true,
		ApprovalsEnabled: &off,
	}
	merged := MergeAgentConfig(existingAgent, `D:\ws`, `C:\ProgramData\MuseME`, `C:\ProgramData\MuseMETray`, "traypub")
	if merged.ClientPublicKey != "paired-key" || merged.Mode != "readonly" || !merged.Paused {
		t.Fatalf("upgrade must preserve pairing/mode/paused: %+v", merged)
	}
	if merged.ApprovalsEnabled == nil || *merged.ApprovalsEnabled {
		t.Fatal("upgrade must preserve approvals choice")
	}
	if merged.TrayPublicKey != "traypub" || merged.Roots[0] != `D:\ws` {
		t.Fatalf("upgrade must reassert roots/tray key: %+v", merged)
	}

	existingTray := &TrayConfig{AllowScreenControl: true, WatchdogEnabled: &off}
	mt := MergeTrayConfig(existingTray, "100.64.0.9", "ff")
	if !mt.AllowScreenControl || mt.WatchdogEnabled == nil || *mt.WatchdogEnabled {
		t.Fatalf("upgrade must preserve tray toggles: %+v", mt)
	}
	if mt.Addr != "100.64.0.9:8765" || mt.Fingerprint != "ff" {
		t.Fatalf("upgrade must refresh addr/fingerprint: %+v", mt)
	}
}

func TestCertGeneration(t *testing.T) {
	certPEM, keyPEM, fp, err := GenerateCert(net.ParseIP("100.101.2.3"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(certPEM), "BEGIN CERTIFICATE") {
		t.Fatal("cert.pem format wrong")
	}
	if !strings.Contains(string(keyPEM), "BEGIN EC PRIVATE KEY") {
		t.Fatal("key.pem must be EC PRIVATE KEY (agent format)")
	}
	if len(fp) != 64 {
		t.Fatalf("fingerprint len %d", len(fp))
	}
	fp2, err := CertFingerprint(certPEM)
	if err != nil || fp2 != fp {
		t.Fatalf("fingerprint round-trip: %v %q vs %q", err, fp2, fp)
	}
	if _, err := CertFingerprint([]byte("junk")); err == nil {
		t.Fatal("junk cert must error")
	}
}

func TestAppendTaskGrantACE(t *testing.T) {
	sid := "S-1-5-21-111-222-333-1001"
	base := "O:BAG:SYD:(A;;FA;;;BA)(A;;FA;;;SY)S:(AU;FA;GA;;;WD)"
	out, added := AppendTaskGrantACE(base, TaskGrantRights, sid)
	if !added {
		t.Fatal("ACE not added")
	}
	want := "O:BAG:SYD:(A;;FA;;;BA)(A;;FA;;;SY)(A;;GRGX;;;" + sid + ")S:(AU;FA;GA;;;WD)"
	if out != want {
		t.Fatalf("got  %s\nwant %s", out, want)
	}
	// Idempotent: second append is a no-op.
	out2, added2 := AppendTaskGrantACE(out, TaskGrantRights, sid)
	if added2 || out2 != out {
		t.Fatal("append must be idempotent")
	}
	// No DACL at all.
	out3, added3 := AppendTaskGrantACE("O:BA", TaskGrantRights, sid)
	if !added3 || out3 != "O:BAD:(A;;GRGX;;;"+sid+")" {
		t.Fatalf("no-DACL case: %s", out3)
	}
	// SID present only in SACL must not count as granted.
	saclOnly := "D:(A;;FA;;;BA)S:(AU;FA;GA;;;" + sid + ")"
	out4, added4 := AppendTaskGrantACE(saclOnly, TaskGrantRights, sid)
	if !added4 || !strings.Contains(out4, "D:(A;;FA;;;BA)(A;;GRGX;;;"+sid+")S:") {
		t.Fatalf("SACL-only case: %s", out4)
	}
}

func TestDirAndFileSDDL(t *testing.T) {
	d := DirSDDL([2]string{SDDLFull, SIDSystem}, [2]string{SDDLModify, "S-1-5-21-1-2-3-1002"})
	if d != "D:P(A;OICI;FA;;;S-1-5-18)(A;OICI;0x1301bf;;;S-1-5-21-1-2-3-1002)" {
		t.Fatalf("dir SDDL: %s", d)
	}
	f := FileSDDL([2]string{SDDLFull, SIDAdmins})
	if f != "D:P(A;;FA;;;S-1-5-32-544)" {
		t.Fatalf("file SDDL: %s", f)
	}
}

func TestEditSeceditRights(t *testing.T) {
	sid := "S-1-5-21-1-2-3-1002"
	inf := "[Unicode]\r\nUnicode=yes\r\n[Privilege Rights]\r\nSeBatchLogonRight = *S-1-5-32-544,*S-1-5-32-551\r\nSeServiceLogonRight = *S-1-5-20\r\n[Version]\r\nsignature=\"$CHICAGO$\"\r\n"
	out := EditSeceditRights(inf, sid, "SeBatchLogonRight", "SeDenyInteractiveLogonRight")
	if !strings.Contains(out, "SeBatchLogonRight = *S-1-5-32-544,*S-1-5-32-551,*"+sid) {
		t.Fatalf("batch right not extended:\n%s", out)
	}
	if !strings.Contains(out, "SeDenyInteractiveLogonRight = *"+sid) {
		t.Fatalf("missing right not created:\n%s", out)
	}
	if !strings.Contains(out, "SeServiceLogonRight = *S-1-5-20") {
		t.Fatal("unrelated rights must be preserved")
	}
	// Idempotent.
	out2 := EditSeceditRights(out, sid, "SeBatchLogonRight", "SeDenyInteractiveLogonRight")
	if strings.Count(out2, "*"+sid) != 2 {
		t.Fatalf("SID duplicated:\n%s", out2)
	}
	// No section at all.
	out3 := EditSeceditRights("[Unicode]\nUnicode=yes\n", sid, "SeBatchLogonRight")
	if !strings.Contains(out3, "[Privilege Rights]") || !strings.Contains(out3, "SeBatchLogonRight = *"+sid) {
		t.Fatalf("section creation failed:\n%s", out3)
	}
}

func TestValidateWorkspace(t *testing.T) {
	forbidden := []string{`C:\ProgramData\MuseME`, `C:\ProgramData\MuseMETray`, `C:\Windows`, `C:\Program Files`}
	ok := map[string]string{
		`C:\Users\me\MuseMEWorkspace`: `C:\Users\me\MuseMEWorkspace`,
		`c:/users/me/ws/`:             `C:\users\me\ws`,
		`D:\dev\..\ws`:                `D:\ws`,
		`"C:\Users\me\My Folder"`:     `C:\Users\me\My Folder`,
	}
	for in, want := range ok {
		got, err := ValidateWorkspace(in, forbidden)
		if err != nil || got != want {
			t.Errorf("ValidateWorkspace(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{
		"", `relative\path`, `C:\`, `\\server\share\ws`,
		`C:\ProgramData\MuseME`, `C:\ProgramData\MuseME\sub`,
		`c:\programdata\musemetray`, `C:\Windows\Temp\ws`,
		`C:\Program Files\ws`, `C:\ws|bad`,
	}
	for _, in := range bad {
		if _, err := ValidateWorkspace(in, forbidden); err == nil {
			t.Errorf("ValidateWorkspace(%q) must fail", in)
		}
	}
	// Sibling with common prefix is fine.
	if _, err := ValidateWorkspace(`C:\ProgramData\MuseMEWorkspace`, forbidden); err != nil {
		t.Errorf("prefix sibling wrongly rejected: %v", err)
	}
}

func TestWinPathParents(t *testing.T) {
	got := WinPathParents(`C:\Users\me\MuseMEWorkspace`)
	want := []string{`C:\Users\me`, `C:\Users`}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("parents = %v, want %v", got, want)
	}
	if p := WinPathParents(`D:\ws`); len(p) != 0 {
		t.Fatalf("drive-root child parents = %v, want none", p)
	}
}

func TestTailnetAndHealth(t *testing.T) {
	ip, err := ParseTailnetIP("100.101.2.3\nfd7a:115c:a1e0::1\n")
	if err != nil || ip != "100.101.2.3" {
		t.Fatalf("parse: %q %v", ip, err)
	}
	if _, err := ParseTailnetIP("192.168.1.5\n"); err == nil {
		t.Fatal("LAN address must not parse as tailnet")
	}
	if IsTailnetIP(net.ParseIP("100.128.0.1")) || !IsTailnetIP(net.ParseIP("100.127.255.254")) {
		t.Fatal("100.64.0.0/10 bounds wrong")
	}
	h, err := ParseHealth([]byte(`{"ok":true,"version":"1.0.0-rc1"}`))
	if err != nil || h.Version != "1.0.0-rc1" {
		t.Fatalf("health: %+v %v", h, err)
	}
	if _, err := ParseHealth([]byte(`{"ok":false}`)); err == nil {
		t.Fatal("not-ok health must error")
	}
}

func TestVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0-rc1", "1.0.0-rc1", 0},
		{"1.0.0", "1.0.0-rc1", 1},
		{"1.0.0-rc2", "1.0.0-rc10", -1},
		{"0.7.0", "1.0.0-rc1", -1},
		{"v1.2", "1.2.0", 0},
		{"2.0.0", "1.9.9", 1},
	}
	for _, c := range cases {
		got, err := CompareVersions(c.a, c.b)
		if err != nil || got != c.want {
			t.Errorf("CompareVersions(%q,%q) = %d,%v want %d", c.a, c.b, got, err, c.want)
		}
	}
	if _, _, err := ParseVersion("banana"); err == nil {
		t.Fatal("bad version must error")
	}
	if !WindowsSupported(10, 19045) || !WindowsSupported(10, 26100) || WindowsSupported(6, 9600) {
		t.Fatal("windows support bounds wrong")
	}
	if WindowsName(10, 26100)[:10] != "Windows 11" || WindowsName(10, 19045)[:10] != "Windows 10" {
		t.Fatal("windows naming wrong")
	}
}

func TestParseOptions(t *testing.T) {
	o, err := ParseOptions(nil)
	if err != nil || o.Uninstall || !o.KeepData || o.RemoveUser {
		t.Fatalf("defaults: %+v %v", o, err)
	}
	o, err = ParseOptions([]string{"-uninstall", "-silent", "-remove-user", "-keep-data=false"})
	if err != nil || !o.Uninstall || !o.Silent || !o.RemoveUser || o.KeepData {
		t.Fatalf("uninstall flags: %+v %v", o, err)
	}
	o, err = ParseOptions([]string{"-workspace", `D:\ws`, "-install-user-sid=S-1-5-21-1-2-3-1001"})
	if err != nil || o.Workspace != `D:\ws` || o.InstallUserSID == "" {
		t.Fatalf("workspace flags: %+v %v", o, err)
	}
	if _, err := ParseOptions([]string{"-bogus"}); err == nil {
		t.Fatal("unknown flag must error")
	}
	if _, err := ParseOptions([]string{"-install-user-sid=nope"}); err == nil {
		t.Fatal("bad SID must error")
	}
	if _, err := ParseOptions([]string{"-workspace"}); err == nil {
		t.Fatal("missing workspace value must error")
	}
}

func TestTaskXMLAndFirewall(t *testing.T) {
	d := AgentTaskDef(`C:\ProgramData\MuseME\museme-agent.exe`, `C:\ProgramData\MuseME`, "DESKTOP-X")
	xml := TaskXML(d)
	for _, want := range []string{"<BootTrigger>", `DESKTOP-X\museme`, "<LogonType>Password</LogonType>",
		"<RunLevel>LeastPrivilege</RunLevel>", "<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>"} {
		if !strings.Contains(xml, want) {
			t.Errorf("agent task XML missing %q", want)
		}
	}
	td := TrayTaskDef(`C:\ProgramData\MuseMETray\museme-tray.exe`, `C:\ProgramData\MuseMETray`, "S-1-5-21-1-2-3-1001")
	xml = TaskXML(td)
	for _, want := range []string{"<LogonTrigger>", "<LogonType>InteractiveToken</LogonType>", "S-1-5-21-1-2-3-1001"} {
		if !strings.Contains(xml, want) {
			t.Errorf("tray task XML missing %q", want)
		}
	}
	args := strings.Join(FirewallAddArgs(`C:\ProgramData\MuseME\museme-agent.exe`), " ")
	for _, want := range []string{"name=MuseME", "dir=in", "protocol=TCP", "localport=8765", "remoteip=100.64.0.0/10"} {
		if !strings.Contains(args, want) {
			t.Errorf("firewall args missing %q: %s", want, args)
		}
	}
	if !ValidSID(SIDAdmins) || ValidSID("Administrators") || ValidSID("S-1-5") {
		t.Fatal("SID validation wrong")
	}
}

func TestTaskSDDLGrantFullDescriptor(t *testing.T) {
	sid := "S-1-5-21-111-222-333-1001"
	// Full descriptor as GetSecurityDescriptor(0xF) returns it,
	// including DACL flags (AI) and a SACL.
	full := "O:BAG:SYD:AI(A;;FA;;;BA)(A;;FA;;;SY)S:(AU;FA;GA;;;WD)"
	if TaskSDDLHasGrant(full, sid) {
		t.Fatal("grant must not be reported before append")
	}
	out, added := AppendTaskGrantACE(full, TaskGrantRights, sid)
	if !added || !TaskSDDLHasGrant(out, sid) {
		t.Fatalf("append+verify failed: %s", out)
	}
	want := "O:BAG:SYD:AI(A;;FA;;;BA)(A;;FA;;;SY)(A;;GRGX;;;" + sid + ")S:(AU;FA;GA;;;WD)"
	if out != want {
		t.Fatalf("got  %s\nwant %s", out, want)
	}
	// Owner-only mention is not a grant.
	if TaskSDDLHasGrant("O:"+sid+"G:SYD:(A;;FA;;;BA)", sid) {
		t.Fatal("owner mention counted as grant")
	}
}

func TestCleanPowerShellOutput(t *testing.T) {
	raw := "#< CLIXML\r\n<Objs Version=\"1.1.0.1\" xmlns=\"http://schemas.microsoft.com/powershell/2004/04\">" +
		"<Obj S=\"progress\" RefId=\"0\"><TN RefId=\"0\"><T>System.Management.Automation.PSCustomObject</T></TN>" +
		"<MS><PR N=\"Record\"><AV>Preparing modules for first use.</AV></PR></MS></Obj>" +
		"<S S=\"Error\">Value does not fall within the expected range._x000D__x000A_</S>" +
		"<S S=\"Error\">At line:1 char:101_x000D__x000A_</S>" +
		"<S S=\"Error\">+ $t.SetSecurityDescriptor('D:(A;;GRGX;;;S-1-5-21-1)',4)_x000D__x000A_</S>" +
		"<S S=\"Error\">+ ~~~~~~~~~~~~~~~~~~~~~~~~~~~~~~_x000D__x000A_</S>" +
		"<S S=\"Error\">    + CategoryInfo          : OperationStopped: (:) [], ArgumentException_x000D__x000A_</S></Objs>"
	got := CleanPowerShellOutput(raw)
	if strings.Contains(got, "CLIXML") || strings.Contains(got, "Preparing modules") || strings.Contains(got, "_x000") {
		t.Fatalf("CLIXML noise survived: %s", got)
	}
	if !strings.Contains(got, "Value does not fall within the expected range.") ||
		!strings.Contains(got, "ArgumentException") {
		t.Fatalf("real error lost: %s", got)
	}
	if CleanPowerShellOutput("plain error") != "plain error" {
		t.Fatal("plain output must pass through")
	}
}

func TestClockSkewWarning(t *testing.T) {
	now := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	if ClockSkewWarning(now, now.Add(30*time.Second)) != "" {
		t.Fatal("30s skew should not warn")
	}
	if ClockSkewWarning(now, now.Add(-10*time.Minute)) == "" {
		t.Fatal("10m skew should warn")
	}
}

func TestMuseOnboardingPromptUnpaired(t *testing.T) {
	p := MuseOnboardingPrompt(`C:\Users\me\MuseMEWorkspace`, false)
	for _, want := range []string{
		"You are the brain; MuseME is only your arms and eyes",
		"https://github.com/dochafedh26/museme/blob/v" + Version + "/skill/SKILL.md",
		"museme-client " + Version,
		"https://github.com/dochafedh26/museme/releases/tag/v" + Version,
		"SHA256SUMS",
		"~/.local/bin/museme-client",
		"Preserve any existing ~/.config/museme pairing/config",
		"same tailnet as my PC",
		"Never ask me for my Tailscale or Windows password",
		"ask me for a fresh pairing code",
		"tray icon > Pair a Muse",
		"single-use, expires in " + PairingHintWindow,
		"approve the matching confirmation on the PC",
		"run `status`",
		`Shared folder on my PC: C:\Users\me\MuseMEWorkspace`,
		"do not claim success until `status` succeeds",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("unpaired prompt missing %q:\n%s", want, p)
		}
	}
	// No pairing code/token is baked in: the tray mints it later.
	if strings.Contains(p, "<code>") || strings.Contains(strings.ToLower(p), "pairing code:") {
		t.Errorf("prompt must not embed a pairing code:\n%s", p)
	}
	// Steps are ordered skill -> client -> tailscale -> pair.
	order := []string{"1. Install or update the MuseME skill", "2. Install or update museme-client",
		"3. Check that your VM", "4. When steps 1-3 are ready"}
	last := -1
	for _, s := range order {
		i := strings.Index(p, s)
		if i <= last {
			t.Fatalf("prompt steps out of order at %q:\n%s", s, p)
		}
		last = i
	}
}

func TestMuseOnboardingPromptPairedAndNoWorkspace(t *testing.T) {
	p := MuseOnboardingPrompt("  ", true)
	for _, want := range []string{
		"Setup kept my existing pairing, so run `status` first",
		"Only if status shows the pairing is missing/revoked",
		"ask me for a fresh pairing code",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("paired prompt missing %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "Shared folder on my PC:") {
		t.Errorf("empty workspace must not print a shared-folder line:\n%s", p)
	}
	if strings.Contains(p, "\n\n\n") {
		t.Errorf("prompt has a triple blank line:\n%q", p)
	}
}

func TestDoneScreenTextAndCopyLabel(t *testing.T) {
	h, body := DoneScreenText(false)
	if !strings.Contains(h, "give this prompt to your Muse") ||
		!strings.Contains(body, "paste it into your Muse chat") ||
		!strings.Contains(body, "pairing code from the tray icon") {
		t.Fatalf("unpaired done text: %q / %q", h, body)
	}
	h, body = DoneScreenText(true)
	if !strings.Contains(h, "Pairing kept") || !strings.Contains(body, "connect right away") {
		t.Fatalf("paired done text: %q / %q", h, body)
	}
	cases := []struct {
		paired bool
		state  string
		want   string
	}{
		{false, "", "Copy prompt for Muse"},
		{true, "", "Copy update prompt for Muse"},
		{false, "copied", "Copied ✓ — paste it to Muse"},
		{true, "failed", "Copy failed — text selected, Ctrl+C"},
	}
	for _, c := range cases {
		if got := CopyPromptButtonLabel(c.paired, c.state); got != c.want {
			t.Errorf("CopyPromptButtonLabel(%v,%q) = %q, want %q", c.paired, c.state, got, c.want)
		}
	}
}

func TestSetupVersionSingleSource(t *testing.T) {
	if Version != version.Version {
		t.Fatalf("Setup Version %q != internal/version %q", Version, version.Version)
	}
}
