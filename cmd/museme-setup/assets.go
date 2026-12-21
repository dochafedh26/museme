package main

import (
	"embed"
	"fmt"
)

// Embedded payload: scripts/build-release.* builds the agent and tray
// and copies them into assets/ before building Setup.exe.
//
// The all: pattern keeps this compiling when assets/ holds only the
// placeholder README/.gitkeep (fresh checkout, CI compile check): the
// exes are then simply absent and install fails at the payload check
// with a clear message instead of the build failing. A release
// Setup.exe built by the script always contains both exes; the Checks
// page shows their sizes so a placeholder build is obvious.

//go:embed all:assets
var assetsFS embed.FS

const (
	assetAgent = "assets/museme-agent.exe"
	assetTray  = "assets/museme-tray.exe"
)

// Payload returns the embedded agent/tray binaries.
func Payload() (agent, tray []byte, err error) {
	agent, err = assetsFS.ReadFile(assetAgent)
	if err != nil || len(agent) == 0 {
		return nil, nil, fmt.Errorf("embedded agent (assets/museme-agent.exe) missing — this Setup.exe was built without payload; build it with scripts/build-release.sh or .ps1")
	}
	tray, err = assetsFS.ReadFile(assetTray)
	if err != nil || len(tray) == 0 {
		return nil, nil, fmt.Errorf("embedded tray (assets/museme-tray.exe) missing — this Setup.exe was built without payload; build it with scripts/build-release.sh or .ps1")
	}
	return agent, tray, nil
}

// PayloadSizes reports embedded sizes for the Checks page (0 = absent).
func PayloadSizes() (agent, tray int) {
	if b, err := assetsFS.ReadFile(assetAgent); err == nil {
		agent = len(b)
	}
	if b, err := assetsFS.ReadFile(assetTray); err == nil {
		tray = len(b)
	}
	return agent, tray
}
