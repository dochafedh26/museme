package elevated

import (
	"strings"
	"testing"
)

func TestPSQuote(t *testing.T) {
	if got := PSQuote(`D:\Workspace\it's here`); got != `'D:\Workspace\it''s here'` {
		t.Fatalf("PSQuote = %s", got)
	}
	if got := PSQuote("plain"); got != "'plain'" {
		t.Fatalf("PSQuote plain = %s", got)
	}
}

func TestBuildWrapper(t *testing.T) {
	w := BuildWrapper(
		`C:\ProgramData\MuseMETray\elevated\abc\command.ps1`,
		`D:\Workspace\it's`,
		`C:\ProgramData\MuseMETray\elevated\abc\stdout.txt`,
		`C:\ProgramData\MuseMETray\elevated\abc\stderr.txt`,
		`C:\ProgramData\MuseMETray\elevated\abc\exit.txt`,
		`C:\ProgramData\MuseMETray\elevated\abc\timedout.txt`,
		45,
	)
	for _, want := range []string{
		`$commandPath = 'C:\ProgramData\MuseMETray\elevated\abc\command.ps1'`,
		`$cwd = 'D:\Workspace\it''s'`,
		"$timeoutMs = 45000",
		"Start-Process",
		"-RedirectStandardOutput $stdoutPath",
		"-RedirectStandardError $stderrPath",
		"taskkill.exe /T /F /PID $proc.Id",
		"'124'",
	} {
		if !strings.Contains(w, want) {
			t.Fatalf("wrapper missing %q:\n%s", want, w)
		}
	}
	// Default timeout when non-positive.
	if w2 := BuildWrapper("c", "d", "o", "e", "x", "t", 0); !strings.Contains(w2, "$timeoutMs = 120000") {
		t.Fatalf("default timeout missing:\n%s", w2)
	}
}

// The user command is written to command.ps1 verbatim by the tray;
// the wrapper must never embed it, so quotes/$/backticks/unicode in
// the command cannot break out of the wrapper.
func TestWrapperDoesNotEmbedCommand(t *testing.T) {
	w := BuildWrapper("command.ps1", `D:\Workspace`, "o", "e", "x", "t", 10)
	for _, bad := range []string{"$env:SECRET", "`n", "héllo"} {
		if strings.Contains(w, bad) {
			t.Fatalf("wrapper unexpectedly contains %q", bad)
		}
	}
}

func TestTruncateDisplay(t *testing.T) {
	if got := TruncateDisplay("short", 1000); got != "short" {
		t.Fatalf("short = %q", got)
	}
	long := strings.Repeat("é", 1500) // multibyte: count runes
	got := TruncateDisplay(long, 1000)
	if !strings.Contains(got, "[truncated, 1500 chars total]") {
		t.Fatalf("missing truncation note: %q", got[len(got)-60:])
	}
	if n := len([]rune(strings.Split(got, "\n")[0])); n != 1000 {
		t.Fatalf("truncated body = %d runes, want 1000", n)
	}
}
