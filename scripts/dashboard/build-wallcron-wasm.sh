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

# Exported bash functions (BASH_FUNC_<name>%%) can shadow the
# commands and regular builtins below, including rm and cd;
# unset is a special builtin and cannot itself be shadowed.
unset -f '[' awk bash builtin cat cd chmod cmp command cp date \
    dirname echo env find go grep kill ln ls make mkdir mktemp mv \
    node od printf pwd readlink rm rmdir sed setsid sha256sum shasum \
    sh sleep test touch tr true umask wait 2> /dev/null || true

# Bracket ranges in the patterns below are collation-based in
# some locales (gawk under en_US.UTF-8 matches uppercase inside
# [0-9a-f]); pin the C locale so validation means the same
# everywhere.
LC_ALL=C
export LC_ALL
# An exported CDPATH can redirect a relative cd into another
# checkout, and an exported IFS can split expansions the script
# expects whole; neither may steer publication or cleanup.
unset CDPATH IFS
# Published bundle files and directories are served, possibly
# by another user; do not inherit a strict caller umask.
umask 022
# Bash as sh (macOS, Git Bash) imports exported BASHOPTS and
# SHELLOPTS; failglob, noglob and nocasematch would steer glob
# and case matching, noclobber the manifest write, and allexport
# or xtrace would expose the lock token. Normalize them all.
# noexec, onecmd and extdebug act before any of this can run,
# so the
# Makefile and Docker invocation sites strip SHELLOPTS and
# BASHOPTS from the environment instead.
# Detect bash by shopt working, not by BASH_VERSION, which a
# caller can export into dash where set +o pipefail is fatal.
if [ "$(command -v shopt 2> /dev/null)" = shopt ]; then
    for shell_option in autocd cdspell checkhash checkjobs direxpand \
        dirspell dotglob execfail expand_aliases extdebug extglob \
        extquote failglob globasciiranges globskipdots globstar \
        histappend inherit_errexit lastpipe lithist nocaseglob \
        nocasematch nullglob progcomp progcomp_alias promptvars \
        sourcepath xpg_echo; do
        builtin shopt -u "$shell_option" 2> /dev/null || true
    done
    set +a +C +f +v +x
    set +o pipefail 2> /dev/null || true
fi

# Resolve a relative output directory against the caller's working
# directory before changing to the repository root, so the script
# writes where the caller named, not where it happens to live.
if [ $# -gt 1 ]; then
    echo "build-wallcron-wasm: usage: build-wallcron-wasm.sh [output-dir]" >&2
    exit 1
fi
case "${1:-}" in
    -*)
        echo "build-wallcron-wasm: output directory must not start with '-': $1" >&2
        exit 1
        ;;
esac
if [ $# -ge 1 ] && [ -n "$1" ]; then
    case "$1" in
        /*) out_dir=$1 ;;
        *) out_dir=$(pwd -P)/$1 ;;
    esac
else
    out_dir=
fi
# Resolve the script's own directory once, physically, and
# change to the repository root through that absolute path: a
# relative cd back through dirname -- "$0" honours CDPATH and can
# land in a different checkout when invoked without ./.
# A symlinked script file or directory must still find its own
# checkout, not the link's neighbourhood.
script_path=$0
case "$script_path" in
    */*) ;;
    *)
        # sh name opens ./name first; only fall back to PATH
        # when no such file exists, or another checkout earlier
        # in PATH would be resolved instead of the running one.
        if [ -f "./$script_path" ]; then
            script_path=./$script_path
        else
            script_path=$(command -v -- "$script_path" || printf '%s' "$script_path")
        fi
        ;;
esac
script_links=0
while [ -L "$script_path" ] && [ "$script_links" -lt 40 ]; do
    script_links=$((script_links + 1))
    script_link=$(readlink -- "$script_path") || break
    case "$script_link" in
        /*) script_path=$script_link ;;
        *)
            # Join onto the physical containing directory: a
            # symlinked directory component of different depth
            # makes the textual join land in the wrong tree.
            script_link_dir=$(CDPATH= cd -- "$(dirname -- "$script_path")" && pwd -P) || break
            script_path=$script_link_dir/$script_link
            ;;
    esac
done
script_dir=$(CDPATH= cd -- "$(dirname -- "$script_path")" && pwd -P)
# shellcheck source=scripts/dashboard/wallcron-wasm-lock.sh
. "$script_dir/wallcron-wasm-lock.sh"
cd -- "$script_dir/../.."
out_dir=${out_dir:-dashboard/public/wasm}
mkdir -p "$out_dir"

command -v go > /dev/null 2>&1 || {
    echo "build-wallcron-wasm: go is not installed; the dashboard preview bundle needs the Go version in go.mod" >&2
    exit 1
}

version=$(go list -m -f '{{.Version}}' github.com/hitesh22rana/wallcron)
# Exactly the shape cleanup accepts in the manifest, so the
# build can never publish a manifest cleanup refuses forever.
case "$version" in
    *[!0-9A-Za-z.+-]* | "")
        echo "build-wallcron-wasm: unexpected wallcron version '$version' from go.mod" >&2
        exit 1
        ;;
esac
if ! printf '%s' "$version" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$'; then
    echo "build-wallcron-wasm: unexpected wallcron version '$version' from go.mod" >&2
    exit 1
fi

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
    trap '' HUP INT PIPE QUIT TERM USR1 USR2 ALRM XFSZ
    wasm_lock_defer_signals=0
    # A release that cannot verify ownership fails the script
    # rather than reporting success with the lock left behind,
    # but it never replaces the status that brought us here: a
    # signal exit stays 129/130/131/141/143 and an earlier
    # failure stays the
    # reported failure.
    if ! wasm_lock_release && [ "$_cleanup_status" -eq 0 ]; then
        _cleanup_status=1
    fi
    remove_claimed_tmps
    exit "$_cleanup_status"
}
trap 'cleanup_on_exit' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 141' PIPE
trap 'exit 131' QUIT
trap 'exit 143' TERM
trap 'trap - USR1; kill -USR1 $$' USR1
trap 'trap - USR2; kill -USR2 $$' USR2
trap 'trap - ALRM; kill -ALRM $$' ALRM
trap 'trap - XFSZ; kill -XFSZ $$' XFSZ
# Lock ownership transitions defer signals and honour them
# once ownership is settled, instead of stranding the lock.
wasm_lock_defer_signals=1
# A directory wearing a temporary or destination name turns mv
# (and cp) into "move inside that directory" and the script would
# report success while publishing nothing at the intended path.
# A pre-existing symlink at a temporary name would be followed
# and then published as the asset, and a fifo would block. Claim
# each temporary name exclusively instead, refusing anything
# already there.
wasm_lock_defer_begin
for tmp_path in "$tmp_wasm" "$tmp_exec" "$tmp_manifest"; do
    if [ -e "$tmp_path" ] || [ -L "$tmp_path" ]; then
        echo "build-wallcron-wasm: $tmp_path already exists; refusing to build through it" >&2
        wasm_lock_defer_end
        exit 1
    fi
    if ! (trap '' HUP INT PIPE QUIT TERM USR1 USR2 ALRM XFSZ; set -C; : > "$tmp_path") 2> /dev/null; then
        echo "build-wallcron-wasm: could not claim temporary file $tmp_path" >&2
        wasm_lock_defer_end
        exit 1
    fi
    case "$tmp_path" in
        "$tmp_wasm") claimed_wasm=1 ;;
        "$tmp_exec") claimed_exec=1 ;;
        "$tmp_manifest") claimed_manifest=1 ;;
    esac
done
wasm_lock_defer_end
# Published modes must not inherit a strict caller umask: the
# claimed temporary files become the served assets.
chmod 644 "$tmp_wasm" "$tmp_exec" "$tmp_manifest"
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
wasm_lock_defer_begin
claimed_wasm=0
wasm_lock_run mv "$tmp_wasm" "$out_dir/$wasm_name" || { claimed_wasm=1; wasm_lock_defer_end; exit 1; }
wasm_lock_defer_end
wasm_lock_defer_begin
claimed_exec=0
wasm_lock_run mv "$tmp_exec" "$out_dir/$exec_name" || { claimed_exec=1; wasm_lock_defer_end; exit 1; }
wasm_lock_defer_end
wasm_lock_defer_begin
claimed_manifest=0
wasm_lock_run mv "$tmp_manifest" "$out_dir/manifest.json" || { claimed_manifest=1; wasm_lock_defer_end; exit 1; }
wasm_lock_defer_end
for dest in "$out_dir/$wasm_name" "$out_dir/$exec_name" "$out_dir/manifest.json"; do
    if [ ! -f "$dest" ] || [ -L "$dest" ]; then
        echo "build-wallcron-wasm: $dest is not a regular file after publication" >&2
        exit 1
    fi
done
wasm_lock_release || exit 1
trap - EXIT HUP INT PIPE QUIT TERM USR1 USR2 ALRM XFSZ

# Hashed assets from earlier builds are retained, never deleted
# here. They are content-addressed and immutably cached, a reader
# may still hold the previous manifest (or a concurrent build may
# have just published one naming its own assets), and deleting
# them could leave that manifest pointing at a missing binary.
# Reclaiming them is a separate, explicit step with its own
# retention window: make dashboard/wasm-clean.

echo "build-wallcron-wasm: wallcron $version -> $out_dir/$wasm_name, $out_dir/$exec_name, $out_dir/manifest.json"
