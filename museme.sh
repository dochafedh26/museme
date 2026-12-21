#!/bin/sh
# MuseME client wrapper.
#
# Locates the museme-client binary and passes all arguments through.
# Pairing state (address, TLS fingerprint, key) lives in
# ~/.config/museme/client.json, written by `pair` — nothing is
# hardcoded here.
#
# Search order:
#   1. $MUSEME_CLIENT, if set
#   2. ./museme-client next to this script
#   3. ~/.local/bin/museme-client
#   4. museme-client on PATH
set -eu

script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)

if [ -n "${MUSEME_CLIENT:-}" ] && [ -x "$MUSEME_CLIENT" ]; then
    exec "$MUSEME_CLIENT" "$@"
elif [ -x "$script_dir/museme-client" ]; then
    exec "$script_dir/museme-client" "$@"
elif [ -x "$HOME/.local/bin/museme-client" ]; then
    exec "$HOME/.local/bin/museme-client" "$@"
elif command -v museme-client >/dev/null 2>&1; then
    exec museme-client "$@"
else
    echo "museme.sh: museme-client not found." >&2
    echo "Download it from the MuseME releases page, build it with" >&2
    echo "  go build -o museme-client ./cmd/museme-client" >&2
    echo "and put it next to this script, in ~/.local/bin, or on PATH" >&2
    echo "(or set MUSEME_CLIENT to its path)." >&2
    exit 127
fi
