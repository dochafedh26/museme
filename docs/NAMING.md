# Naming

**Product name: MuseME** (ME capitalized), chosen by Hafedh on
2026-12-21 before the first public release. The pre-release working
title was MuseAgent; the rename to MuseME happened while still at
1.0.0-rc2, so no public user ever installed the old name and no
migration path is needed.

**Meaning:** Muse + ME — your Muse, personally connected to your
machine. The ME is the user: their PC, their folders, their consent
popup, their Stop button.

## Candidates considered

- **Musi** — rejected: a well-known iOS music app; search results and
  GitHub are dominated by music projects.
- **MuseLink** — rejected: already taken by a direct competitor,
  [Aenvo/MuseLink](https://github.com/Aenvo/MuseLink) (MIT, ~892 stars
  at check time), which connects Muse to Windows/Linux/macOS machines
  over tailnet/HTTPS via Muse's official custom connector/MCP, with
  approvals and sandboxing. Using the name would be direct confusion.
  MuseME's differentiation: native Go agent + tray, screen control
  with a visible red frame/pill/Stop overlay excluded from
  screenshots, human-like cursor motion, elevated exec gated by
  consent popup + real Windows UAC, modern consent card, watchdog.
- **Medev Link / TailBridge** — safe and professional, but less
  memorable; Medev remains the author's brand, not the product name.
- **MuseME** — chosen for memorability and the personal-connection
  story. Known unrelated collisions: a MuseMe makeup virtual try-on
  app (App Store), museme.ai, and a German museme GmbH — all in
  unrelated categories. Search results will not be perfectly clean at
  first; the security tagline and GitHub presence are how devs find
  the right one.

## Trademark note

"Muse" is Meta's product name, and MuseME contains it. MuseME is an
independent community project, not affiliated with, endorsed by, or
supported by Meta — that disclaimer is in the README and must stay.
If Meta ever objects, the fallback names are Medev Link / TailBridge
and the rename cost is bounded (binaries, dirs, task names, docs).

## What the name covers

Binaries `museme-agent.exe` / `museme-tray.exe` / `museme-client` /
`MuseME-Setup-<version>.exe`, Windows account `museme`, install dirs
`C:\ProgramData\MuseME` and `C:\ProgramData\MuseMETray`, scheduled
tasks `MuseME` / `MuseMETray`, Start menu **MuseME → MuseME Tray /
MuseME Setup / Uninstall MuseME**, default workspace
`%USERPROFILE%\MuseMEWorkspace`, client config `~/.config/museme`
(`%APPDATA%\MuseME` on Windows), and `X-MuseME-*` request headers.
