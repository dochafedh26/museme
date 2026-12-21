# Embedded payload (build artifact, do not commit exes)

`scripts/build-release.sh` / `build-release.ps1` build the agent and
tray for windows/amd64 and copy them here as:

- `museme-agent.exe`
- `museme-tray.exe`

then build `MuseME-Setup-<version>.exe`, which embeds both via
`go:embed all:assets`. The script removes the copied exes afterwards
(set `KEEP_ASSETS=1` to keep them).

A checkout without the exes still compiles (this README and `.gitkeep`
satisfy the embed); such a Setup.exe reports the missing payload on its
Checks page and refuses to install.
