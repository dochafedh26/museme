#!/usr/bin/env bash
# Embed the MuseME icon into the Windows binaries as PE resources.
# Go's linker picks up rsrc_windows_amd64.syso in each cmd package dir
# automatically on GOOS=windows builds; other platforms ignore it.
# Resource 1 = brand icon (Explorer/Start/taskbar + tray runtime load),
# resource 2 (tray only) = amber variant shown during screen control.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WINDRES="${WINDRES:-x86_64-w64-mingw32-windres}"
command -v "$WINDRES" >/dev/null || { echo "error: $WINDRES not found" >&2; exit 1; }
for pkg in museme-agent museme-setup; do
  echo "1 ICON \"$ROOT/assets/icon/museme.ico\"" > /tmp/museme-$pkg.rc
  "$WINDRES" -O coff -o "$ROOT/cmd/$pkg/rsrc_windows_amd64.syso" /tmp/museme-$pkg.rc
done
printf '1 ICON "%s/assets/icon/museme.ico"\n2 ICON "%s/assets/icon/museme-warning.ico"\n' "$ROOT" "$ROOT" > /tmp/museme-tray.rc
"$WINDRES" -O coff -o "$ROOT/cmd/museme-tray/rsrc_windows_amd64.syso" /tmp/museme-tray.rc
ls -lh "$ROOT"/cmd/*/rsrc_windows_amd64.syso
