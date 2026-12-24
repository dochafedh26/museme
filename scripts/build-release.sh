#!/usr/bin/env bash
# Build a MuseME release: Setup.exe (agent+tray embedded) and
# museme-client for Linux/Windows/macOS.
#
#   scripts/build-release.sh
#   GO=/path/to/go KEEP_ASSETS=1 scripts/build-release.sh
#
# Outputs dist/ with SHA256SUMS. Version is read from the single
# source of truth (internal/version/version.go); VERSION env may
# override artifact naming only if it matches that const.
set -euo pipefail

SRC_VERSION="$(sed -n 's/.*const Version = "\([^"]*\)".*/\1/p' "$(dirname "${BASH_SOURCE[0]}")/../internal/version/version.go" | head -1)"
VERSION="${VERSION:-$SRC_VERSION}"
if [ "$VERSION" != "$SRC_VERSION" ]; then echo "error: VERSION=$VERSION != internal/version $SRC_VERSION" >&2; exit 1; fi
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

# Locate Go: $GO, then PATH, then the VM's pinned toolchain.
if [ -z "${GO:-}" ]; then
  if command -v go >/dev/null 2>&1; then
    GO=go
  elif [ -x "$HOME/go1.23.4/go/bin/go" ]; then
    GO="$HOME/go1.23.4/go/bin/go"
  else
    echo "error: Go not found (set GO=/path/to/go)" >&2
    exit 1
  fi
fi
echo "Using $($GO version)"

export CGO_ENABLED=0
DIST="$ROOT/dist"
ASSETS="$ROOT/cmd/museme-setup/assets"
mkdir -p "$DIST" "$ASSETS"

build() { # goos goarch pkg out [extra ldflags]
  local goos="$1" goarch="$2" pkg="$3" out="$4" extra="${5:-}"
  echo "build $goos/$goarch $pkg -> $out"
  GOOS="$goos" GOARCH="$goarch" "$GO" build -trimpath \
    -ldflags "-s -w $extra" -o "$out" "$pkg"
}

# Clean the embedded payload back out of the tree afterwards (exes in
# assets/ are build artifacts, never committed), unless KEEP_ASSETS=1.
cleanup_assets() {
  if [ "${KEEP_ASSETS:-0}" != "1" ]; then
    rm -f "$ASSETS/museme-agent.exe" "$ASSETS/museme-tray.exe"
  fi
}
trap cleanup_assets EXIT

# 1. Agent + tray (windows/amd64) -> embedded payload. Agent stays a
#    console binary (version/fingerprint subcommands print); tray/setup GUI.
#    Setup is amd64-only: it embeds the amd64 payload. On Windows-on-ARM
#    the x64 agent/tray run under emulation. (An arm64 Setup would need
#    an arm64 payload swap; not in rc1.)
build windows amd64 ./cmd/museme-agent      "$ASSETS/museme-agent.exe"
build windows amd64 ./cmd/museme-tray "$ASSETS/museme-tray.exe" "-H windowsgui"

# 2. Setup.exe with payload embedded.
build windows amd64 ./cmd/museme-setup "$DIST/MuseME-Setup-$VERSION.exe" "-H windowsgui"

# 3. Client for the Muse side (and Windows/macOS for testing).
for target in linux/amd64 linux/arm64 windows/amd64 windows/arm64 darwin/amd64 darwin/arm64; do
  goos="${target%/*}"; goarch="${target#*/}"
  ext=""; [ "$goos" = "windows" ] && ext=".exe"
  build "$goos" "$goarch" ./cmd/museme-client \
    "$DIST/museme-client-$VERSION-$goos-$goarch$ext"
done

# 4. Checksums.
(
  cd "$DIST"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum MuseME-Setup-"$VERSION".exe museme-client-"$VERSION"-* > SHA256SUMS
  else
    shasum -a 256 MuseME-Setup-"$VERSION".exe museme-client-"$VERSION"-* > SHA256SUMS
  fi
)

echo
echo "Release $VERSION in $DIST:"
ls -lh "$DIST"
echo
cat "$DIST/SHA256SUMS"
