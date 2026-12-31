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

# Exported bash functions (BASH_FUNC_<name>%%) can shadow the
# commands and regular builtins below, including rm and cd;
# unset is a special builtin and cannot itself be shadowed.
unset -f '[' awk bash builtin cat cd chmod cmp command cp date \
    dirname echo env find go grep kill ln ls make mkdir mktemp mv \
    node od printf pwd readlink rm rmdir sed setsid sha256sum shasum \
    sh sleep test touch tr true umask wait 2> /dev/null || true

# Bracket ranges in the patterns below are collation-based in
# some locales (gawk under en_US.UTF-8 matches uppercase inside
# [0-9a-f], which would let a manifest naming an uppercase asset
# pass and delete the referenced lowercase one); pin the C
# locale so validation means the same everywhere.
LC_ALL=C
export LC_ALL
# An exported CDPATH can redirect a relative cd into another
# checkout, and an exported IFS can split expansions the script
# expects whole; neither may steer publication or cleanup.
unset CDPATH IFS
# The lock file must stay inspectable and
# removable by hand after a hard kill, whatever the caller umask.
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

# Command substitution strips trailing newlines, so capturing
# pwd, readlink or dirname output directly resolves a
# directory whose name ends in a newline to its sibling
# without one: cleanup invoked on the requested directory
# would delete from the sibling, and the build would publish
# there. The captures below append a sentinel inside the
# substitution, so no trailing newline is stripped, then
# remove the sentinel and exactly one terminator newline.
# The producer status is preserved: the sentinel prints only
# when the producer succeeded. Each capture is one command
# substitution in its own assignment, as token generation
# requires under Git Bash.
newline='
'
canonical_dir() {
    # A bare "-" is cd's OLDPWD shorthand even after --, and
    # it prints the directory it lands in; name the directory
    # literally instead.
    case "$1" in
        -) canonical_target=./- ;;
        *) canonical_target=$1 ;;
    esac
    # cd itself must be physical: with link -> real/sub, a
    # logical cd collapses link/../out textually to the out
    # beside link before pwd -P runs, not real/out.
    canonical_path=$(CDPATH= cd -P -- "$canonical_target" && pwd -P && printf x) || return 1
    case "$canonical_path" in
        *"$newline"x) ;;
        *) return 1 ;;
    esac
    canonical_path=${canonical_path%"$newline"x}
    # The root is represented as empty so every join below
    # stays single-slash: "//name" is a UNC path under Git
    # Bash/MSYS, not root-relative.
    case "$canonical_path" in
        /) canonical_path= ;;
    esac
}
capture_line() {
    captured_line=$("$@" && printf x) || return 1
    case "$captured_line" in
        *"$newline"x) ;;
        *) return 1 ;;
    esac
    captured_line=${captured_line%"$newline"x}
}

if [ $# -gt 2 ]; then
    echo "clean-wallcron-wasm: usage: clean-wallcron-wasm.sh [output-dir] [retention-days]" >&2
    exit 1
fi
case "${1:-}" in
    -*)
        echo "clean-wallcron-wasm: output directory must not start with '-': $1" >&2
        exit 1
        ;;
esac
if [ $# -ge 1 ] && [ -n "$1" ]; then
    case "$1" in
        /*) out_dir=$1 ;;
        *)
            canonical_dir . || {
                echo "clean-wallcron-wasm: could not resolve the current directory" >&2
                exit 1
            }
            out_dir=$canonical_path/$1
            ;;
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
            # Capture checked on its own and fail closed: a
            # command -v that printed a partial path and then
            # failed must not fall back to guessing the
            # caller's directory as this script's checkout.
            capture_line command -v -- "$script_path" || {
                echo "clean-wallcron-wasm: could not resolve script path $script_path" >&2
                exit 1
            }
            case "$captured_line" in
                */*) ;;
                *)
                    echo "clean-wallcron-wasm: could not resolve script path $script_path" >&2
                    exit 1
                    ;;
            esac
            script_path=$captured_line
        fi
        ;;
esac
script_links=0
while [ -L "$script_path" ] && [ "$script_links" -lt 40 ]; do
    script_links=$((script_links + 1))
    # Each capture is its own checked assignment: a dirname
    # failure inside a nested substitution used to be masked
    # by cd -- "" succeeding as a no-op in the caller's
    # directory, resolving this script to the wrong checkout.
    capture_line readlink -- "$script_path" || {
        echo "clean-wallcron-wasm: could not resolve symlinked script path $script_path" >&2
        exit 1
    }
    script_link=$captured_line
    case "$script_link" in
        /*) script_path=$script_link ;;
        "")
            echo "clean-wallcron-wasm: could not resolve symlinked script path $script_path" >&2
            exit 1
            ;;
        *)
            # Join onto the physical containing directory: a
            # symlinked directory component of different depth
            # makes the textual join land in the wrong tree.
            capture_line dirname -- "$script_path" || {
                echo "clean-wallcron-wasm: could not resolve symlinked script path $script_path" >&2
                exit 1
            }
            script_link_dir_name=$captured_line
            [ -n "$script_link_dir_name" ] || {
                echo "clean-wallcron-wasm: could not resolve symlinked script path $script_path" >&2
                exit 1
            }
            canonical_dir "$script_link_dir_name" || {
                echo "clean-wallcron-wasm: could not resolve symlinked script path $script_path" >&2
                exit 1
            }
            script_path=$canonical_path/$script_link
            ;;
    esac
done
if [ -L "$script_path" ]; then
    echo "clean-wallcron-wasm: could not resolve symlinked script path $script_path" >&2
    exit 1
fi
capture_line dirname -- "$script_path" || {
    echo "clean-wallcron-wasm: could not resolve script directory for $script_path" >&2
    exit 1
}
script_dir_name=$captured_line
[ -n "$script_dir_name" ] || {
    echo "clean-wallcron-wasm: could not resolve script directory for $script_path" >&2
    exit 1
}
canonical_dir "$script_dir_name" || {
    echo "clean-wallcron-wasm: could not resolve script directory for $script_path" >&2
    exit 1
}
script_dir=$canonical_path
# shellcheck source=scripts/dashboard/wallcron-wasm-lock.sh
. "$script_dir/wallcron-wasm-lock.sh"
cd -P -- "$script_dir/../.."
out_dir=${out_dir:-dashboard/public/wasm}
if [ ! -d "$out_dir" ]; then
    echo "clean-wallcron-wasm: no bundle directory at $out_dir; refusing to guess which assets are served" >&2
    exit 1
fi
# Canonicalize once so a symlinked output path flipped later
# cannot split manifest reading and deletion across inodes.
canonical_dir "$out_dir" || {
    echo "clean-wallcron-wasm: could not resolve output directory $out_dir" >&2
    exit 1
}
out_dir=$canonical_path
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
    exit "$_cleanup_status"
}
trap 'cleanup_on_exit' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 141' PIPE
trap 'exit 131' QUIT
trap 'exit 143' TERM
trap 'wasm_lock_exit_signal USR1' USR1
trap 'wasm_lock_exit_signal USR2' USR2
trap 'wasm_lock_exit_signal ALRM' ALRM
trap 'wasm_lock_exit_signal XFSZ' XFSZ
# Lock ownership transitions defer signals and honour them
# once ownership is settled, instead of stranding the lock.
wasm_lock_defer_signals=1
wasm_lock_acquire "$out_dir" clean-wallcron-wasm
manifest="$out_dir/manifest.json"
if [ ! -f "$manifest" ] || [ -L "$manifest" ]; then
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
# Split the two asset names in shell rather than through a
# pipeline: a producer failure after a partial first line
# would otherwise be masked by the consumer's status and
# cleanup could judge the referenced asset unreferenced.
manifest_newline='
'
current_wasm=${manifest_assets%%"$manifest_newline"*}
current_exec=${manifest_assets#*"$manifest_newline"}
# Revalidate the extracted names against the exact generated
# shape: an awk that exited 0 with empty or malformed output
# must not leave the referenced assets unprotected.
case "$current_wasm" in
    wallcron.*.wasm) ;;
    *)
        echo "clean-wallcron-wasm: $manifest is not the generated manifest shape; refusing to clean" >&2
        exit 1
        ;;
esac
current_hash=${current_wasm#wallcron.}
current_hash=${current_hash%.wasm}
case "$current_hash" in
    *[!0-9a-f]* | "")
        echo "clean-wallcron-wasm: $manifest is not the generated manifest shape; refusing to clean" >&2
        exit 1
        ;;
esac
[ "${#current_hash}" -eq 16 ] || {
    echo "clean-wallcron-wasm: $manifest is not the generated manifest shape; refusing to clean" >&2
    exit 1
}
case "$current_exec" in
    wasm_exec.*.js) ;;
    *)
        echo "clean-wallcron-wasm: $manifest is not the generated manifest shape; refusing to clean" >&2
        exit 1
        ;;
esac
current_hash=${current_exec#wasm_exec.}
current_hash=${current_hash%.js}
case "$current_hash" in
    *[!0-9a-f]* | "")
        echo "clean-wallcron-wasm: $manifest is not the generated manifest shape; refusing to clean" >&2
        exit 1
        ;;
esac
[ "${#current_hash}" -eq 16 ] || {
    echo "clean-wallcron-wasm: $manifest is not the generated manifest shape; refusing to clean" >&2
    exit 1
}

# Judges one asset's age against the retention window:
# returns 0 when eligible, 1 when too fresh or already gone,
# and 2 when the age cannot be checked. Both age checks (the
# first judgement and the recheck immediately before
# deleting) go through here, so a find that fails or prints
# garbage on either pass fails closed the same way instead of
# the second pass silently skipping an eligible asset and
# reporting success. An asset that vanished is already gone,
# not a reason to abort cleanup partway; any other shape
# still present, or malformed find output, is an error.
# Retention 0 means every unreferenced asset, however fresh:
# find -mtime +0 would still keep anything under a day old.
check_asset_age() {
    case "$retention_days" in
        *[!0]*) ;;
        *) return 0 ;;
    esac
    if ! eligible=$(find "$asset" -mtime "+$retention_days" -print); then
        if [ -f "$asset" ] && [ ! -L "$asset" ]; then
            echo "clean-wallcron-wasm: could not check the age of $asset; refusing to continue" >&2
            return 2
        fi
        return 1
    fi
    case "$eligible" in
        "") return 1 ;;
        "$asset") return 0 ;;
        *)
            echo "clean-wallcron-wasm: could not check the age of $asset; refusing to continue" >&2
            return 2
            ;;
    esac
}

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
    age_status=0
    check_asset_age || age_status=$?
    case "$age_status" in
        0) ;;
        1) continue ;;
        *) exit 1 ;;
    esac
    # Recheck shape and age immediately before deleting: an
    # asset that disappeared, was swapped for a symlink or
    # directory, or was replaced by a fresh file since the
    # glob is not cleanup's to remove, and must not be
    # counted as removed.
    [ -f "$asset" ] && [ ! -L "$asset" ] || continue
    age_status=0
    check_asset_age || age_status=$?
    case "$age_status" in
        0) ;;
        1) continue ;;
        *) exit 1 ;;
    esac
    [ -f "$asset" ] && [ ! -L "$asset" ] || continue
    rm -f "$asset"
    removed=$((removed + 1))
    echo "clean-wallcron-wasm: removed $asset"
done
wasm_lock_release || exit 1
trap - EXIT HUP INT PIPE QUIT TERM USR1 USR2 ALRM XFSZ
retention_display=$retention_days
while [ "${#retention_display}" -gt 1 ]; do
    case "$retention_display" in
        0*) retention_display=${retention_display#0} ;;
        *) break ;;
    esac
done
echo "clean-wallcron-wasm: removed $removed asset(s) older than $retention_display day(s) from ${out_dir:-/}"
