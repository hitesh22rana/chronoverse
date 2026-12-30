#!/bin/sh
# Reclaims schedule preview bundle assets that no manifest names
# any more. This is deliberately separate from the build: the
# build retains every content-addressed asset it has ever
# published into the directory, because a reader holding an
# earlier manifest, or a concurrent build that just published
# one, must never find its binary deleted. Cleanup therefore
# only removes hashed assets that the current manifest does not
# name AND that are older than the retention window (7 days by
# default, or $2), which is far longer than any manifest a
# reader can still be acting on: the manifest revalidates on
# every load and a rolling deploy settles in minutes.
#
# Usage: clean-wallcron-wasm.sh [output-dir] [retention-days]
# The output directory resolves like the build script's: relative
# to the caller's working directory, defaulting to
# dashboard/public/wasm/. Run via `make dashboard/wasm-clean`.
set -eu

if [ $# -ge 1 ] && [ -n "$1" ]; then
    case "$1" in
        /*) out_dir=$1 ;;
        *) out_dir=$PWD/$1 ;;
    esac
else
    out_dir=
fi
retention_days=${2:-7}
case "$retention_days" in
    *[!0-9]* | "")
        echo "clean-wallcron-wasm: retention days must be a non-negative integer" >&2
        exit 1
        ;;
esac
script_dir=$(CDPATH= cd -- "$(dirname "$0")" && pwd)
# shellcheck source=scripts/dashboard/wallcron-wasm-lock.sh
. "$script_dir/wallcron-wasm-lock.sh"
cd "$(dirname "$0")/../.."
out_dir=${out_dir:-dashboard/public/wasm}
if [ ! -d "$out_dir" ]; then
    echo "clean-wallcron-wasm: no bundle directory at $out_dir; refusing to guess which assets are served" >&2
    exit 1
fi
# The whole read-decide-delete sequence runs under the shared
# publication lock, so a concurrent build cannot republish an
# asset name (and point the manifest at it) between cleanup
# judging it expired and cleanup deleting it.
trap 'wasm_lock_release' EXIT INT TERM
wasm_lock_acquire "$out_dir" clean-wallcron-wasm
manifest="$out_dir/manifest.json"
if [ ! -f "$manifest" ]; then
    echo "clean-wallcron-wasm: no manifest at $manifest; refusing to guess which assets are served" >&2
    exit 1
fi
# The manifest must match the exact generated contract the worker
# validates: one version and one 16-hex hashed asset path of each
# kind, under /wasm/. Anything else (empty or wrong-length hash,
# another directory, a duplicated key) means the manifest cannot
# be trusted to say what is served, so cleanup refuses rather
# than guessing from a substring.
# Count occurrences, not matching lines: a duplicated key on one
# line is still a duplicated key.
wasm_refs=$(grep -oE '"wasm": "/wasm/wallcron\.[0-9a-f]{16}\.wasm"' "$manifest" | wc -l)
exec_refs=$(grep -oE '"wasmExec": "/wasm/wasm_exec\.[0-9a-f]{16}\.js"' "$manifest" | wc -l)
version_refs=$(grep -oE '"wallcronVersion": "v[0-9]+\.[0-9]+\.[0-9]+[0-9A-Za-z.+-]*"' "$manifest" | wc -l)
wasm_refs=$(printf '%s' "$wasm_refs" | tr -d ' ')
exec_refs=$(printf '%s' "$exec_refs" | tr -d ' ')
version_refs=$(printf '%s' "$version_refs" | tr -d ' ')
if [ "$wasm_refs" != 1 ] || [ "$exec_refs" != 1 ] || [ "$version_refs" != 1 ]; then
    echo "clean-wallcron-wasm: $manifest does not match the generated manifest contract; refusing to clean" >&2
    exit 1
fi
current_wasm=$(grep -oE 'wallcron\.[0-9a-f]{16}\.wasm' "$manifest")
current_exec=$(grep -oE 'wasm_exec\.[0-9a-f]{16}\.js' "$manifest")

removed=0
for asset in "$out_dir"/wallcron.*.wasm "$out_dir"/wasm_exec.*.js; do
    # Only exact generated asset names are deletion candidates:
    # a 16-character lowercase hex hash between the fixed prefix
    # and suffix, as a regular file. Backups, malformed hashes,
    # directories and symlinks that merely resemble assets are
    # not cleanup's to remove.
    name=${asset##*/}
    case "$name" in
        wallcron.*.wasm)
            hash=${name#wallcron.}
            hash=${hash%.wasm}
            ;;
        wasm_exec.*.js)
            hash=${name#wasm_exec.}
            hash=${hash%.js}
            ;;
        *) continue ;;
    esac
    case "$hash" in
        *[!0-9a-f]* | "") continue ;;
    esac
    [ "${#hash}" -eq 16 ] || continue
    [ -f "$asset" ] && [ ! -L "$asset" ] || continue
    case "$name" in
        "$current_wasm" | "$current_exec") continue ;;
    esac
    # Only assets older than the retention window: find's -mtime
    # counts whole days, so this keeps anything touched within
    # the window, including a concurrent build's fresh assets.
    if [ -n "$(find "$asset" -mtime "+$retention_days" -print)" ]; then
        rm -f "$asset"
        removed=$((removed + 1))
        echo "clean-wallcron-wasm: removed $asset"
    fi
done
wasm_lock_release
trap - EXIT INT TERM
echo "clean-wallcron-wasm: removed $removed asset(s) older than $retention_days day(s) from $out_dir"
