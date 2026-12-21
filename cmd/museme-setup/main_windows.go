//go:build windows

package main

// MuseME Setup entry point.
//
// Elevation: a stdlib-only Go build cannot embed an application
// manifest (that needs an external resource compiler such as rsrc or
// goversioninfo), so there is no requestedExecutionLevel manifest.
// Instead setup checks its token and relaunches itself via
// ShellExecute "runas" (UAC prompt), carrying the installing user's
// SID/profile in arguments — the elevated process may be a different
// admin account, but the tray, workspace and shortcuts belong to the
// user who launched setup. If a future release pipeline adds a
// manifest with requireAdministrator, this self-elevation simply
// becomes a no-op.

import (
	"fmt"
	"os"
	"sync/atomic"
)

var procAttachConsole = kernel32.NewProc("AttachConsole")

// attachConsole lets silent mode print to the launching terminal
// despite being a windowsgui binary.
func attachConsole() {
	if r, _, _ := procAttachConsole.Call(^uintptr(0)); r != 0 { // ATTACH_PARENT_PROCESS
		if f, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0); err == nil {
			os.Stdout = f
			os.Stderr = f
		}
	}
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	opts, err := ParseOptions(args)
	if err == ErrHelp {
		attachConsole()
		fmt.Println(UsageText)
		if !opts.Silent {
			messageBox(UsageText, "MuseME Setup")
		}
		return 0
	}
	if err != nil {
		attachConsole()
		fmt.Fprintln(os.Stderr, "MuseME Setup:", err)
		if !opts.Silent {
			messageBox(err.Error()+"\n\n"+UsageText, "MuseME Setup")
		}
		return 2
	}
	if opts.ShowVersion {
		attachConsole()
		fmt.Println("MuseME Setup", Version)
		if !opts.Silent {
			messageBox("MuseME Setup "+Version, "MuseME Setup")
		}
		return 0
	}

	if !isElevated() {
		if opts.NoElevate || opts.ElevatedAttempt {
			msg := "MuseME Setup needs administrator rights. Right-click it and choose 'Run as administrator'."
			attachConsole()
			fmt.Fprintln(os.Stderr, msg)
			if !opts.Silent {
				messageBox(msg, "MuseME Setup")
			}
			return 1
		}
		code, err := relaunchElevated(opts, opts.Silent)
		if err != nil {
			attachConsole()
			fmt.Fprintln(os.Stderr, err)
			if !opts.Silent {
				messageBox(err.Error(), "MuseME Setup")
			}
			return 1
		}
		if opts.Silent {
			return code // child's exit code
		}
		return 0 // elevated wizard is now running
	}

	if opts.Silent {
		return runSilent(opts)
	}
	return runWizard(opts)
}

func runSilent(opts Options) int {
	attachConsole()
	progress := func(step int, state, detail string) {
		switch state {
		case "run":
			fmt.Printf("[%d] %s\n", step+1, detail)
		case "ok":
			fmt.Printf("    ok: %s\n", detail)
		case "warn":
			fmt.Printf("    WARNING: %s\n", detail)
		case "fail":
			fmt.Printf("    FAILED: %s\n", detail)
		}
	}
	cancel := &atomic.Bool{}
	eng := newEngine(opts, progress, cancel)
	if opts.Uninstall {
		res, err := eng.uninstall()
		if err != nil {
			fmt.Fprintln(os.Stderr, "Uninstall failed:", err)
			return 1
		}
		fmt.Println("MuseME uninstalled. Shared folder kept:", res.Workspace)
		if res.BackupDir != "" {
			fmt.Println("Logs backed up to:", res.BackupDir)
		}
		if res.RebootNeeded {
			fmt.Println("A reboot is needed to finish removing locked files.")
		}
		return 0
	}
	res, err := eng.install()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Install failed:", err)
		return 1
	}
	fmt.Println("MuseME installed:", res.Addr, "workspace", res.Workspace)
	fmt.Println("Certificate fingerprint:", res.Fingerprint)
	if !res.Paired {
		fmt.Println("Next: tray icon -> 'Pair a Muse' -> paste the code to your Muse.")
	}
	return 0
}
