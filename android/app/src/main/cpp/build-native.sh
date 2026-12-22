#!/usr/bin/env bash
# Build libmuseme_whisper.so (whisper.cpp + ggml CPU backend + JNI bridge,
# statically linked into one .so) for MuseME Android.
#
# No CMake: the NDK does not bundle CMake (it is a separate SDK component),
# so this compiles the pinned whisper.cpp sources directly with NDK clang.
# The source list below mirrors upstream CMake at the pinned commit:
#   whisper.cpp c331e9ca30b539cb5104150cabd654b6d6cd011c
# (src/CMakeLists.txt, ggml/src/CMakeLists.txt, ggml/src/ggml-cpu/CMakeLists.txt)
# CPU backend only: no BLAS/Vulkan/CUDA/OpenMP/KleidiAI, no dynamic backends.
# Re-check the source list when bumping the whisper.cpp commit.
#
# Usage:
#   ./build-native.sh [abi ...]        # default: arm64-v8a armeabi-v7a
# Environment:
#   WHISPER_SRC       whisper.cpp checkout (default: ~/workspace/museme-voice-spike/whisper.cpp)
#   ANDROID_NDK_HOME  NDK root (or NDK_HOME; default: ~/workspace/gotunnel-build/android-sdk/ndk/25.2.9519653)
#   API_LEVEL         Android API level to target (default: 30, the app minSdk)
#   JOBS              parallel compile jobs (default: nproc)
#   KEEP_BUILD=1      keep the temp build dir (objects, unstripped .so)
#
# Output: ../jniLibs/<abi>/libmuseme_whisper.so (stripped, 16 KB page aligned)

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
JNI_SRC="$SCRIPT_DIR/museme_whisper_jni.cpp"
OUT_BASE="$SCRIPT_DIR/../jniLibs"
API_LEVEL="${API_LEVEL:-30}"
JOBS="${JOBS:-$(nproc 2>/dev/null || echo 4)}"

WHISPER_SRC="${WHISPER_SRC:-$HOME/workspace/museme-voice-spike/whisper.cpp}"
NDK="${ANDROID_NDK_HOME:-${NDK_HOME:-$HOME/workspace/gotunnel-build/android-sdk/ndk/25.2.9519653}}"

# --- self-invocation: compile one source file (used via xargs -P) -----------
if [ "${1:-}" = "--compile-one" ]; then
    src="$2"
    obj="$BUILD_DIR/obj/$(echo "$src" | sed "s|^$WHISPER_SRC/||; s|/|_|g").o"
    # shellcheck disable=SC2086  # flag strings are intentionally word-split
    case "$src" in
        *.c)   "$CC"  $COMMON_FLAGS $ARCH_FLAGS $DEFINES $INCLUDES -std=c11   -c "$src" -o "$obj" ;;
        *.cpp) "$CXX" $COMMON_FLAGS $ARCH_FLAGS $DEFINES $INCLUDES -std=c++17 -c "$src" -o "$obj" ;;
        *) echo "unknown source type: $src" >&2; exit 1 ;;
    esac
    exit 0
fi

# --- sanity -----------------------------------------------------------------
[ -f "$WHISPER_SRC/include/whisper.h" ] || {
    echo "error: whisper.cpp not found at WHISPER_SRC=$WHISPER_SRC" >&2; exit 1; }
[ -d "$NDK/toolchains/llvm/prebuilt" ] || {
    echo "error: NDK not found at $NDK (set ANDROID_NDK_HOME)" >&2; exit 1; }
[ -f "$JNI_SRC" ] || { echo "error: missing $JNI_SRC" >&2; exit 1; }

case "$(uname -s)" in
    Linux)  HOST_TAG="linux-x86_64" ;;
    Darwin) HOST_TAG="darwin-x86_64" ;;
    *) echo "error: unsupported host $(uname -s); run under Linux/macOS or WSL" >&2; exit 1 ;;
esac
TOOLCHAIN="$NDK/toolchains/llvm/prebuilt/$HOST_TAG"
[ -d "$TOOLCHAIN" ] || { echo "error: no $HOST_TAG toolchain in NDK" >&2; exit 1; }

if git -C "$WHISPER_SRC" rev-parse HEAD >/dev/null 2>&1; then
    echo "whisper.cpp commit: $(git -C "$WHISPER_SRC" rev-parse HEAD)"
fi
echo "NDK: $NDK"
echo "API level: $API_LEVEL"

# --- source list (pinned commit, CPU backend only) --------------------------
SOURCES="
src/whisper.cpp
src/aneforge/whisper-aneforge.cpp
ggml/src/ggml.c
ggml/src/ggml.cpp
ggml/src/ggml-alloc.c
ggml/src/ggml-backend.cpp
ggml/src/ggml-backend-meta.cpp
ggml/src/ggml-backend-dl.cpp
ggml/src/ggml-backend-reg.cpp
ggml/src/ggml-opt.cpp
ggml/src/ggml-threading.cpp
ggml/src/ggml-quants.c
ggml/src/gguf.cpp
ggml/src/ggml-cpu/ggml-cpu.c
ggml/src/ggml-cpu/ggml-cpu.cpp
ggml/src/ggml-cpu/repack.cpp
ggml/src/ggml-cpu/hbm.cpp
ggml/src/ggml-cpu/quants.c
ggml/src/ggml-cpu/traits.cpp
ggml/src/ggml-cpu/amx/amx.cpp
ggml/src/ggml-cpu/amx/mmq.cpp
ggml/src/ggml-cpu/tiled/tiled.cpp
ggml/src/ggml-cpu/tiled/tiled-kernel.cpp
ggml/src/ggml-cpu/binary-ops.cpp
ggml/src/ggml-cpu/unary-ops.cpp
ggml/src/ggml-cpu/vec.cpp
ggml/src/ggml-cpu/ops.cpp
ggml/src/ggml-cpu/arch/arm/quants.c
ggml/src/ggml-cpu/arch/arm/repack.cpp
"

# Defines mirroring the upstream CMake configuration we selected:
# GGML_USE_CPU (static CPU backend), GGML_USE_CPU_REPACK (upstream default ON),
# GGML_SCHED_MAX_COPIES=4 (upstream default). No GGML_BACKEND_DL / OPENMP /
# BLAS / VULKAN / KLEIDIAI.
export DEFINES="-D_GNU_SOURCE -D_XOPEN_SOURCE=600 -DGGML_USE_CPU -DGGML_USE_CPU_REPACK -DGGML_SCHED_MAX_COPIES=4 -DNDEBUG"
export COMMON_FLAGS="-O3 -fPIC -fvisibility=hidden -ffunction-sections -fdata-sections -fno-math-errno -pthread -Wall -Wno-unused-function -Wno-unused-parameter"

build_abi() {
    abi="$1"
    case "$abi" in
        arm64-v8a)
            triple="aarch64-linux-android$API_LEVEL"
            # Baseline ARMv8-A + NEON/FP only: runs on every arm64 device.
            # (No dotprod/i8mm: those would SIGILL on older SoCs.)
            export ARCH_FLAGS="-march=armv8-a+fp+simd"
            ;;
        armeabi-v7a)
            triple="armv7a-linux-androideabi$API_LEVEL"
            export ARCH_FLAGS="-march=armv7-a -mfpu=neon-vfpv4 -mfloat-abi=softfp -mthumb"
            ;;
        *) echo "error: unsupported abi '$abi' (arm64-v8a, armeabi-v7a)" >&2; exit 1 ;;
    esac

    export CC="$TOOLCHAIN/bin/$triple-clang"
    export CXX="$TOOLCHAIN/bin/$triple-clang++"
    [ -x "$CC" ] || { echo "error: compiler not found: $CC" >&2; exit 1; }

    export BUILD_DIR="$(mktemp -d "${TMPDIR:-/tmp}/museme-whisper-$abi.XXXXXX")"
    mkdir -p "$BUILD_DIR/obj" "$BUILD_DIR/gen"
    if [ "${KEEP_BUILD:-0}" != "1" ]; then
        trap 'rm -rf "$BUILD_DIR"' RETURN
    else
        echo "keeping build dir: $BUILD_DIR"
    fi

    # ggml/src/ggml.c includes "ggml-version.h", normally generated by CMake.
    # Generate the same header from the template + version in ggml/CMakeLists.txt.
    local vmaj vmin vpat commit
    vmaj="$(sed -n 's/^set(GGML_VERSION_MAJOR \([0-9]*\)).*/\1/p' "$WHISPER_SRC/ggml/CMakeLists.txt")"
    vmin="$(sed -n 's/^set(GGML_VERSION_MINOR \([0-9]*\)).*/\1/p' "$WHISPER_SRC/ggml/CMakeLists.txt")"
    vpat="$(sed -n 's/^set(GGML_VERSION_PATCH \([0-9]*\)).*/\1/p' "$WHISPER_SRC/ggml/CMakeLists.txt")"
    commit="$(git -C "$WHISPER_SRC" rev-parse --short HEAD 2>/dev/null || echo unknown)"
    sed -e "s/@GGML_VERSION@/$vmaj.$vmin.$vpat/" \
        -e "s/@GGML_BUILD_COMMIT@/$commit/" \
        -e "s/@GGML_VERSION_MAJOR@/$vmaj/" \
        -e "s/@GGML_VERSION_MINOR@/$vmin/" \
        -e "s/@GGML_VERSION_PATCH@/$vpat/" \
        "$WHISPER_SRC/ggml/src/ggml-version.h.in" > "$BUILD_DIR/gen/ggml-version.h"

    # src/whisper.cpp needs WHISPER_VERSION, normally a CMake compile
    # definition; provide it via a generated header force-included below.
    local wmaj wmin wpat
    wmaj="$(sed -n 's/^set(WHISPER_VERSION_MAJOR \([0-9]*\)).*/\1/p' "$WHISPER_SRC/CMakeLists.txt")"
    wmin="$(sed -n 's/^set(WHISPER_VERSION_MINOR \([0-9]*\)).*/\1/p' "$WHISPER_SRC/CMakeLists.txt")"
    wpat="$(sed -n 's/^set(WHISPER_VERSION_PATCH \([0-9]*\)).*/\1/p' "$WHISPER_SRC/CMakeLists.txt")"
    printf '#pragma once\n#define WHISPER_VERSION "%s.%s.%s-dev"\n' \
        "$wmaj" "$wmin" "$wpat" > "$BUILD_DIR/gen/museme-whisper-version.h"

    export INCLUDES="-I$WHISPER_SRC/include -I$WHISPER_SRC/src -I$WHISPER_SRC/ggml/include -I$WHISPER_SRC/ggml/src -I$WHISPER_SRC/ggml/src/ggml-cpu -I$BUILD_DIR/gen -include $BUILD_DIR/gen/museme-whisper-version.h"
    export WHISPER_SRC

    echo "=== $abi ($triple) ==="
    local src_list=""
    for rel in $SOURCES; do
        [ -f "$WHISPER_SRC/$rel" ] || { echo "error: missing source $WHISPER_SRC/$rel" >&2; exit 1; }
        src_list="$src_list $WHISPER_SRC/$rel"
    done
    # shellcheck disable=SC2086
    printf '%s\n' $src_list | xargs -P "$JOBS" -n 1 "$SCRIPT_DIR/build-native.sh" --compile-one

    # JNI bridge (outside WHISPER_SRC, so compiled directly, not via xargs).
    # shellcheck disable=SC2086
    "$CXX" $COMMON_FLAGS $ARCH_FLAGS $DEFINES $INCLUDES -std=c++17 \
        -c "$JNI_SRC" -o "$BUILD_DIR/obj/museme_whisper_jni.o"

    mkdir -p "$OUT_BASE/$abi"
    local out="$OUT_BASE/$abi/libmuseme_whisper.so"
    # -static-libstdc++: statically link libc++ so the .so needs only system
    # libs (libc/libm/libdl/liblog); no libc++_shared.so to bundle.
    # -z max-page-size=16384: loadable on 16 KB page-size devices (Android 15+).
    # shellcheck disable=SC2086
    "$CXX" -shared -O3 $ARCH_FLAGS \
        -Wl,-soname,libmuseme_whisper.so \
        -Wl,--gc-sections \
        -Wl,--exclude-libs,ALL \
        -Wl,-z,max-page-size=16384 \
        -Wl,--no-undefined \
        -static-libstdc++ \
        "$BUILD_DIR"/obj/*.o \
        -llog -lm -ldl \
        -o "$out"
    "$TOOLCHAIN/bin/llvm-strip" --strip-unneeded "$out"
    echo "built $out ($(stat -c%s "$out" 2>/dev/null || stat -f%z "$out") bytes)"
    sha256sum "$out" 2>/dev/null || shasum -a 256 "$out"
}

if [ "$#" -gt 0 ]; then ABIS="$*"; else ABIS="arm64-v8a armeabi-v7a"; fi
for abi in $ABIS; do
    build_abi "$abi"
done
echo "done"
