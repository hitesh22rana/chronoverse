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
cd "$(dirname "$0")/../.."
out_dir=${out_dir:-dashboard/public/wasm}
manifest="$out_dir/manifest.json"
if [ ! -f "$manifest" ]; then
    echo "clean-wallcron-wasm: no manifest at $manifest; refusing to guess which assets are served" >&2
    exit 1
fi
current_wasm=$(grep -o 'wallcron\.[0-9a-f]*\.wasm' "$manifest" | head -n 1 || true)
current_exec=$(grep -o 'wasm_exec\.[0-9a-f]*\.js' "$manifest" | head -n 1 || true)
if [ -z "$current_wasm" ] || [ -z "$current_exec" ]; then
    echo "clean-wallcron-wasm: $manifest does not name hashed assets; refusing to clean" >&2
    exit 1
fi

removed=0
for asset in "$out_dir"/wallcron.*.wasm "$out_dir"/wasm_exec.*.js; do
    [ -f "$asset" ] || continue
    case "$asset" in
        "$out_dir/$current_wasm" | "$out_dir/$current_exec") continue ;;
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
echo "clean-wallcron-wasm: removed $removed asset(s) older than $retention_days day(s) from $out_dir"
