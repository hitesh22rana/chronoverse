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

# Bracket ranges in the patterns below are collation-based in
# some locales (gawk under en_US.UTF-8 matches uppercase inside
# [0-9a-f], which would let a manifest naming an uppercase asset
# pass and delete the referenced lowercase one); pin the C
# locale so validation means the same everywhere.
LC_ALL=C
export LC_ALL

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
    *[!0-9]* | "" | ???????*)
        echo "clean-wallcron-wasm: retention days must be an integer of at most six digits" >&2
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
# Signal traps exit: a handler that only releases the lock would
# return to the script, which would keep deleting with no lock
# held and still report success.
cleanup_on_exit() {
    _cleanup_status=$?
    # Mask signals so a second TERM cannot skip the release.
    trap '' INT TERM
    # A release that cannot verify ownership fails the script
    # rather than reporting success with the lock left behind,
    # but it never replaces the status that brought us here: a
    # signal exit stays 130/143 and an earlier failure stays the
    # reported failure.
    if ! wasm_lock_release && [ "$_cleanup_status" -eq 0 ]; then
        _cleanup_status=1
    fi
    exit "$_cleanup_status"
}
trap 'cleanup_on_exit' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
wasm_lock_acquire "$out_dir" clean-wallcron-wasm
manifest="$out_dir/manifest.json"
if [ ! -f "$manifest" ]; then
    echo "clean-wallcron-wasm: no manifest at $manifest; refusing to guess which assets are served" >&2
    exit 1
fi
# The manifest must be exactly the file the build generates:
# five lines, one version and one 16-hex hashed asset path of
# each kind under /wasm/, nothing else. Cleanup is destructive,
# so it does not parse JSON leniently the way the worker can:
# an extra key, a duplicated key in any spacing or escaped
# spelling, or an asset name embedded in another value would
# make a substring extraction name the wrong current asset and
# delete the referenced one. Anything but the generated shape
# refuses; rebuilding regenerates a valid manifest.
manifest_assets=$(awk '
    NR == 1 { if ($0 != "{") bad = 1; next }
    NR == 2 {
        if ($0 !~ /^  "wallcronVersion": "v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?",$/) bad = 1
        next
    }
    NR == 3 {
        if ($0 ~ /^  "wasm": "\/wasm\/wallcron\.[0-9a-f]+\.wasm",$/) {
            match($0, /wallcron\.[0-9a-f]+\.wasm/)
            if (RLENGTH != 30) bad = 1
            wasm = substr($0, RSTART, RLENGTH)
        } else bad = 1
        next
    }
    NR == 4 {
        if ($0 ~ /^  "wasmExec": "\/wasm\/wasm_exec\.[0-9a-f]+\.js"$/) {
            match($0, /wasm_exec\.[0-9a-f]+\.js/)
            if (RLENGTH != 29) bad = 1
            exec_name = substr($0, RSTART, RLENGTH)
        } else bad = 1
        next
    }
    NR == 5 { if ($0 != "}") bad = 1; next }
    { bad = 1 }
    END {
        if (bad || NR != 5) exit 1
        print wasm
        print exec_name
    }
' "$manifest") || {
    echo "clean-wallcron-wasm: $manifest is not the generated manifest shape; refusing to clean" >&2
    exit 1
}
current_wasm=$(printf '%s\n' "$manifest_assets" | sed -n '1p')
current_exec=$(printf '%s\n' "$manifest_assets" | sed -n '2p')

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
    if ! eligible=$(find "$asset" -mtime "+$retention_days" -print); then
        echo "clean-wallcron-wasm: could not check the age of $asset; refusing to continue" >&2
        exit 1
    fi
    if [ -n "$eligible" ]; then
        rm -f "$asset"
        removed=$((removed + 1))
        echo "clean-wallcron-wasm: removed $asset"
    fi
done
wasm_lock_release || exit 1
trap - EXIT INT TERM
echo "clean-wallcron-wasm: removed $removed asset(s) older than $retention_days day(s) from $out_dir"
