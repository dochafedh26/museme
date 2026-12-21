# Contributing to MuseME

Thanks for helping. MuseME runs with real privileges on real PCs, so
contributions are held to a simple bar: **consent and least privilege are
features, not friction.** A change that makes a popup easier to bypass, a
root easier to escape, or a key easier to steal will not be merged, however
convenient it is.

## Ground rules

- Security issues go through [SECURITY.md](SECURITY.md) (private reporting),
  never a public issue or PR description.
- No hardcoded addresses, keys, fingerprints, hostnames, or personal paths
  anywhere — code, tests, docs, or examples. Use generic examples
  (`100.x.y.z`, `C:\Users\<user>\MuseMEWorkspace`).
- Never commit binaries, keys, `client.json`/`config.json`, pairing codes,
  or audit logs. `.gitignore` covers the usual suspects; check `git status`
  anyway.
- Windows code must work on localized Windows: use well-known SIDs, not
  English account/group names.
- Fail closed. Timeouts deny, errors deny, missing config denies. If a code
  path is unsure whether the user consented, it didn't.

## Development

Requires Go 1.23+.

```sh
go vet ./...
go test ./...
GOOS=windows go vet ./...   # tray/setup are Windows-only; keep them compiling
```

The setup binary embeds the agent/tray binaries (`go:embed` from
`cmd/museme-setup/assets/`). For a full local release build use
`./scripts/build-release.sh`, which stages the assets before building setup.
For a quick compile check of the setup package, placeholder files in that
assets directory are enough (CI does exactly this).

Testing on a real PC: use a VM or a spare machine with its own tailnet node
and a throwaway shared folder. Never test pairing/revoke/elevation changes
against a machine you depend on without a way back in.

## Pull requests

- One change per PR; describe the user-visible behaviour and the security
  impact (even if "none").
- Add or update tests for protocol, policy, and path-scoping changes.
- Update `CHANGELOG.md` under *Unreleased*, and the docs
  (`README.md`, `docs/`, `skill/SKILL.md`) if behaviour or commands change —
  the skill is how other Muses learn the consent rules, so keep it exact.
- `gofmt` clean; CI (Linux vet/test, Windows cross-build, Windows test)
  must pass.

## Scope

In scope: reliability, security hardening, setup UX, docs, additional
clients. Out of scope for now: public-internet exposure, multi-user/fleet
management, bypassing UAC or the lock screen (ever), and anything that
turns MuseME into general-purpose remote-access malware with better
branding. If unsure, open an issue first.
