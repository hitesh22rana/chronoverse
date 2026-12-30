#!/bin/sh
# Builds the dashboard schedule preview WebAssembly bundle into
# dashboard/public/wasm/ (or the directory given as $1, resolved
# relative to the caller's working directory, for the dashboard
# Docker build stage).
#
# The bundle is the wallcron library compiled to WebAssembly through
# cmd/wallcron-wasm, so the dashboard preview runs the same schedule
# engine as the server. The wallcron version is read from go.mod via
# `go list -m`, never pinned here: upgrading wallcron in go.mod is
# the only step, and the next dashboard build picks it up. The
# manifest records that version alongside the content-hashed asset
# names, so a stale or mismatched bundle is identifiable from the
# served files alone.
#
# Output is generated and gitignored. Run via `make dashboard/wasm`;
# the dashboard Docker image and CI run the same script.
set -eu

# Bracket ranges in the patterns below are collation-based in
# some locales (gawk under en_US.UTF-8 matches uppercase inside
# [0-9a-f]); pin the C locale so validation means the same
# everywhere.
LC_ALL=C
export LC_ALL

# Resolve a relative output directory against the caller's working
# directory before changing to the repository root, so the script
# writes where the caller named, not where it happens to live.
if [ $# -ge 1 ] && [ -n "$1" ]; then
    case "$1" in
        /*) out_dir=$1 ;;
        *) out_dir=$PWD/$1 ;;
    esac
else
    out_dir=
fi
script_dir=$(CDPATH= cd -- "$(dirname "$0")" && pwd)
# shellcheck source=scripts/dashboard/wallcron-wasm-lock.sh
. "$script_dir/wallcron-wasm-lock.sh"
cd "$(dirname "$0")/../.."
out_dir=${out_dir:-dashboard/public/wasm}
mkdir -p "$out_dir"

command -v go > /dev/null 2>&1 || {
    echo "build-wallcron-wasm: go is not installed; the dashboard preview bundle needs the Go version in go.mod" >&2
    exit 1
}

version=$(go list -m -f '{{.Version}}' github.com/hitesh22rana/wallcron)
case "$version" in
    v[0-9]*.[0-9]*.[0-9]*)
        case "$version" in
            *[!0-9A-Za-z.+-]*)
                echo "build-wallcron-wasm: unexpected wallcron version '$version' from go.mod" >&2
                exit 1
                ;;
        esac
        ;;
    *)
        echo "build-wallcron-wasm: could not read the wallcron version from go.mod" >&2
        exit 1
        ;;
esac

# The first 16 hex digits of the file's SHA-256. The file is hashed
# through stdin, never by name: on Windows under Git Bash,
# sha256sum escapes backslashes in the paths it prints, which
# corrupts a name-based parse. The digest is captured whole and
# validated before truncating, with no pipeline whose last stage
# could mask a hashing failure: a failed or malformed hash fails
# the build instead of publishing an asset with an empty or
# truncated name. sha256sum on Linux and Git Bash, shasum on macOS.
hash_file() {
    if command -v sha256sum > /dev/null 2>&1; then
        digest=$(sha256sum < "$1") || return 1
    elif command -v shasum > /dev/null 2>&1; then
        digest=$(shasum -a 256 < "$1") || return 1
    else
        echo "build-wallcron-wasm: neither sha256sum nor shasum is installed" >&2
        return 1
    fi
    digest=${digest%% *}
    case "$digest" in
        *[!0-9a-f]* | "")
            echo "build-wallcron-wasm: malformed SHA-256 digest for $1" >&2
            return 1
            ;;
    esac
    if [ "${#digest}" -ne 64 ]; then
        echo "build-wallcron-wasm: malformed SHA-256 digest for $1" >&2
        return 1
    fi
    printf '%.16s' "$digest"
}

tmp_wasm="$out_dir/.wallcron.wasm.tmp.$$"
tmp_exec="$out_dir/.wasm_exec.js.tmp.$$"
tmp_manifest="$out_dir/.manifest.json.tmp.$$"
# Signal traps exit: a handler that only cleans up would return
# to the script, which would keep publishing or deleting with no
# lock held and still report success.
# Only temporary names this process actually claimed are removed
# on exit: a refusal over a pre-existing file must leave that
# file exactly as it found it.
claimed_wasm=0
claimed_exec=0
claimed_manifest=0
remove_claimed_tmps() {
    # Each removal is guarded so one failure neither stops the
    # others under set -e nor overwrites the exit status.
    if [ "$claimed_wasm" -eq 1 ]; then rm -f "$tmp_wasm" || true; fi
    if [ "$claimed_exec" -eq 1 ]; then rm -f "$tmp_exec" || true; fi
    if [ "$claimed_manifest" -eq 1 ]; then rm -f "$tmp_manifest" || true; fi
}
cleanup_on_exit() {
    _cleanup_status=$?
    # Mask signals so a second TERM (a CI timeout, say) cannot
    # skip the remaining cleanup steps; cleanup is a few removals.
    trap '' INT TERM
    # A release that cannot verify ownership fails the script
    # rather than reporting success with the lock left behind,
    # but it never replaces the status that brought us here: a
    # signal exit stays 130/143 and an earlier failure stays the
    # reported failure.
    if ! wasm_lock_release && [ "$_cleanup_status" -eq 0 ]; then
        _cleanup_status=1
    fi
    remove_claimed_tmps
    exit "$_cleanup_status"
}
trap 'cleanup_on_exit' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
# A directory wearing a temporary or destination name turns mv
# (and cp) into "move inside that directory" and the script would
# report success while publishing nothing at the intended path.
# A pre-existing symlink at a temporary name would be followed
# and then published as the asset, and a fifo would block. Claim
# each temporary name exclusively instead, refusing anything
# already there.
for tmp_path in "$tmp_wasm" "$tmp_exec" "$tmp_manifest"; do
    if [ -e "$tmp_path" ] || [ -L "$tmp_path" ]; then
        echo "build-wallcron-wasm: $tmp_path already exists; refusing to build through it" >&2
        exit 1
    fi
    if ! (set -C; : > "$tmp_path") 2> /dev/null; then
        echo "build-wallcron-wasm: could not claim temporary file $tmp_path" >&2
        exit 1
    fi
    case "$tmp_path" in
        "$tmp_wasm") claimed_wasm=1 ;;
        "$tmp_exec") claimed_exec=1 ;;
        "$tmp_manifest") claimed_manifest=1 ;;
    esac
done
# -s -w keeps the download as small as a Go WebAssembly binary with
# embedded timezone data gets; it is lazy-loaded in a worker, off the
# main thread, only when a schedule form first previews. Compilation
# and hashing happen outside the publication lock below: they only
# touch this process's temporary files, and holding the lock across
# a Go build would block cleanup for no reason.
CGO_ENABLED=0 GOOS=js GOARCH=wasm go build -trimpath -ldflags "-s -w" \
    -o "$tmp_wasm" ./cmd/wallcron-wasm
wasm_name="wallcron.$(hash_file "$tmp_wasm").wasm"

# wasm_exec.js must match the Go toolchain that built the binary, so
# it is copied from GOROOT at build time, never committed or pinned.
# The copy is staged first and the staged file hashed, matching the
# binary's sequence: hashing the GOROOT source before copying would
# let a toolchain replacement between the two publish different
# bytes under an existing immutable, content-hashed name, corrupting
# the asset a previous manifest still references. Hashing the
# staged copy makes the published name describe the published bytes
# whatever happens to GOROOT afterwards.
goroot=$(go env GOROOT)
exec_src="$goroot/lib/wasm/wasm_exec.js"
cp "$exec_src" "$tmp_exec"
exec_name="wasm_exec.$(hash_file "$tmp_exec").js"

# The manifest is written to a temporary file in the same directory
# and renamed over manifest.json, so a reader never sees a partial
# manifest and a failed build leaves the previous manifest naming
# the previous, still present assets. Paths are site-root absolute:
# the worker fetches the manifest from /wasm/manifest.json.
printf '{\n  "wallcronVersion": "%s",\n  "wasm": "/wasm/%s",\n  "wasmExec": "/wasm/%s"\n}\n' \
    "$version" "$wasm_name" "$exec_name" > "$tmp_manifest"

# Publication is serialized against cleanup (and other builds)
# through the shared lock: cleanup decides from the manifest which
# assets are unreferenced, so it must not interleave with a build
# republishing an asset name cleanup has already judged expired.
# Assets move first and the manifest last, so the manifest a reader
# can fetch always names assets that are already in place.
wasm_lock_acquire "$out_dir" build-wallcron-wasm
for dest in "$out_dir/$wasm_name" "$out_dir/$exec_name" "$out_dir/manifest.json"; do
    if [ -d "$dest" ]; then
        echo "build-wallcron-wasm: $dest is a directory; refusing to publish into it" >&2
        exit 1
    fi
done
# Each claimed flag clears before its rename and is restored if
# the rename fails, so an exit after publication never removes
# whatever later appears at a temporary name this process no
# longer owns, even if a signal lands while mv is in flight.
claimed_wasm=0
mv "$tmp_wasm" "$out_dir/$wasm_name" || { claimed_wasm=1; exit 1; }
claimed_exec=0
mv "$tmp_exec" "$out_dir/$exec_name" || { claimed_exec=1; exit 1; }
claimed_manifest=0
mv "$tmp_manifest" "$out_dir/manifest.json" || { claimed_manifest=1; exit 1; }
for dest in "$out_dir/$wasm_name" "$out_dir/$exec_name" "$out_dir/manifest.json"; do
    if [ ! -f "$dest" ] || [ -L "$dest" ]; then
        echo "build-wallcron-wasm: $dest is not a regular file after publication" >&2
        exit 1
    fi
done
wasm_lock_release || exit 1
trap - EXIT INT TERM

# Hashed assets from earlier builds are retained, never deleted
# here. They are content-addressed and immutably cached, a reader
# may still hold the previous manifest (or a concurrent build may
# have just published one naming its own assets), and deleting
# them could leave that manifest pointing at a missing binary.
# Reclaiming them is a separate, explicit step with its own
# retention window: make dashboard/wasm-clean.

echo "build-wallcron-wasm: wallcron $version -> $out_dir/$wasm_name, $out_dir/$exec_name, $out_dir/manifest.json"
