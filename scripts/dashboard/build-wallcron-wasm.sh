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
        *)
            canonical_dir . || {
                echo "build-wallcron-wasm: could not resolve the current directory" >&2
                exit 1
            }
            out_dir=$canonical_path/$1
            ;;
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
            # Capture checked on its own and fail closed: a
            # command -v that printed a partial path and then
            # failed must not fall back to guessing the
            # caller's directory as this script's checkout.
            capture_line command -v -- "$script_path" || {
                echo "build-wallcron-wasm: could not resolve script path $script_path" >&2
                exit 1
            }
            case "$captured_line" in
                */*) ;;
                *)
                    echo "build-wallcron-wasm: could not resolve script path $script_path" >&2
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
        echo "build-wallcron-wasm: could not resolve symlinked script path $script_path" >&2
        exit 1
    }
    script_link=$captured_line
    case "$script_link" in
        /*) script_path=$script_link ;;
        "")
            echo "build-wallcron-wasm: could not resolve symlinked script path $script_path" >&2
            exit 1
            ;;
        *)
            # Join onto the physical containing directory: a
            # symlinked directory component of different depth
            # makes the textual join land in the wrong tree.
            capture_line dirname -- "$script_path" || {
                echo "build-wallcron-wasm: could not resolve symlinked script path $script_path" >&2
                exit 1
            }
            script_link_dir_name=$captured_line
            [ -n "$script_link_dir_name" ] || {
                echo "build-wallcron-wasm: could not resolve symlinked script path $script_path" >&2
                exit 1
            }
            canonical_dir "$script_link_dir_name" || {
                echo "build-wallcron-wasm: could not resolve symlinked script path $script_path" >&2
                exit 1
            }
            script_path=$canonical_path/$script_link
            ;;
    esac
done
if [ -L "$script_path" ]; then
    echo "build-wallcron-wasm: could not resolve symlinked script path $script_path" >&2
    exit 1
fi
capture_line dirname -- "$script_path" || {
    echo "build-wallcron-wasm: could not resolve script directory for $script_path" >&2
    exit 1
}
script_dir_name=$captured_line
[ -n "$script_dir_name" ] || {
    echo "build-wallcron-wasm: could not resolve script directory for $script_path" >&2
    exit 1
}
canonical_dir "$script_dir_name" || {
    echo "build-wallcron-wasm: could not resolve script directory for $script_path" >&2
    exit 1
}
script_dir=$canonical_path
# shellcheck source=scripts/dashboard/wallcron-wasm-lock.sh
. "$script_dir/wallcron-wasm-lock.sh"
cd -P -- "$script_dir/../.."
out_dir=${out_dir:-dashboard/public/wasm}
mkdir -p "$out_dir"
# Canonicalize once so a symlinked output path flipped later
# cannot split staging, lock and publication across inodes.
canonical_dir "$out_dir" || {
    echo "build-wallcron-wasm: could not resolve output directory $out_dir" >&2
    exit 1
}
out_dir=$canonical_path

command -v go > /dev/null 2>&1 || {
    echo "build-wallcron-wasm: go is not installed; the dashboard preview bundle needs the Go version in go.mod" >&2
    exit 1
}

version=$(go list -m -f '{{.Version}}' github.com/hitesh22rana/wallcron)
# A shape cleanup accepts in the manifest, so the build can
# never publish a manifest cleanup refuses forever.
case "$version" in
    *[!0-9A-Za-z.+-]* | "")
        echo "build-wallcron-wasm: unexpected wallcron version '$version' from go.mod" >&2
        exit 1
        ;;
esac
# Validate the version shape in shell rather than through a
# pipeline: a
# producer that printed a valid-looking prefix and then
# failed would otherwise be masked by the consumer's status
# and publish a manifest naming the wrong version. The shape
# is v<digits>.<digits>.<digits> with optional prerelease and
# build parts, each a dot-separated list of nonempty
# alphanumeric-or-hyphen identifiers.
version_core=$version
case "$version_core" in
    *+*)
        version_build=${version_core#*+}
        version_core=${version_core%%+*}
        case "$version_build" in
            "" | .* | *. | *..* | *[!0-9A-Za-z.-]*)
                echo "build-wallcron-wasm: unexpected wallcron version '$version' from go.mod" >&2
                exit 1
                ;;
        esac
        ;;
esac
case "$version_core" in
    *-*)
        version_pre=${version_core#*-}
        version_core=${version_core%%-*}
        case "$version_pre" in
            "" | .* | *. | *..* | *[!0-9A-Za-z.-]*)
                echo "build-wallcron-wasm: unexpected wallcron version '$version' from go.mod" >&2
                exit 1
                ;;
        esac
        ;;
esac
case "$version_core" in
    v[0-9]*.[0-9]*.[0-9]*) ;;
    *)
        echo "build-wallcron-wasm: unexpected wallcron version '$version' from go.mod" >&2
        exit 1
        ;;
esac
version_rest=${version_core#v}
version_major=${version_rest%%.*}
version_rest=${version_rest#*.}
version_minor=${version_rest%%.*}
version_patch=${version_rest#*.}
case "$version_major$version_minor$version_patch" in
    *[!0-9]* | "")
        echo "build-wallcron-wasm: unexpected wallcron version '$version' from go.mod" >&2
        exit 1
        ;;
esac
case "$version_patch" in
    *.*)
        echo "build-wallcron-wasm: unexpected wallcron version '$version' from go.mod" >&2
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

# Temporary names carry a random component as well as the
# pid: two builds with the same pid in different namespaces
# sharing an output directory must not refuse each other
# before the publication lock can serialize them.
wasm_lock_random_hex build-wallcron-wasm || exit 1
tmp_suffix="$$.$_wasm_lock_random"
tmp_wasm="$out_dir/.wallcron.wasm.tmp.$tmp_suffix"
tmp_exec="$out_dir/.wasm_exec.js.tmp.$tmp_suffix"
tmp_manifest="$out_dir/.manifest.json.tmp.$tmp_suffix"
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
trap 'wasm_lock_exit_signal USR1' USR1
trap 'wasm_lock_exit_signal USR2' USR2
trap 'wasm_lock_exit_signal ALRM' ALRM
trap 'wasm_lock_exit_signal XFSZ' XFSZ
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
capture_line go env GOROOT || {
    echo "build-wallcron-wasm: go env GOROOT failed" >&2
    exit 1
}
goroot=$captured_line
# Absolute in POSIX form, or a Windows drive or UNC path
# from a native Go under Git Bash, which MSYS path handling
# resolves for the file check and copy below.
case "$goroot" in
    /* | [A-Za-z]:[/\\]* | \\\\*) ;;
    "")
        echo "build-wallcron-wasm: go env GOROOT returned nothing" >&2
        exit 1
        ;;
    *)
        echo "build-wallcron-wasm: go env GOROOT returned a non-absolute path: $goroot" >&2
        exit 1
        ;;
esac
case "$goroot" in
    /) goroot= ;;
esac
exec_src="$goroot/lib/wasm/wasm_exec.js"
if [ ! -f "$exec_src" ] || [ -L "$exec_src" ]; then
    echo "build-wallcron-wasm: $exec_src is not a regular file" >&2
    exit 1
fi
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
# Each claimed flag clears before its rename and is restored if
# the rename fails, so an exit after publication never removes
# whatever later appears at a temporary name this process no
# longer owns, even if a signal lands while mv is in flight.
if [ -d "$out_dir/$wasm_name" ]; then
    echo "build-wallcron-wasm: $out_dir/$wasm_name is a directory; refusing to publish into it" >&2
    exit 1
fi
wasm_lock_defer_begin
claimed_wasm=0
wasm_lock_run mv "$tmp_wasm" "$out_dir/$wasm_name" || { claimed_wasm=1; wasm_lock_defer_end; exit 1; }
wasm_lock_defer_end
if [ -d "$out_dir/$exec_name" ]; then
    echo "build-wallcron-wasm: $out_dir/$exec_name is a directory; refusing to publish into it" >&2
    exit 1
fi
wasm_lock_defer_begin
claimed_exec=0
wasm_lock_run mv "$tmp_exec" "$out_dir/$exec_name" || { claimed_exec=1; wasm_lock_defer_end; exit 1; }
wasm_lock_defer_end
# Verify both assets before the manifest names them, so a
# destination swapped for a directory in the move window is
# caught before a broken manifest goes live.
for dest in "$out_dir/$wasm_name" "$out_dir/$exec_name"; do
    if [ ! -f "$dest" ] || [ -L "$dest" ]; then
        echo "build-wallcron-wasm: $dest is not a regular file after publication" >&2
        exit 1
    fi
done
if [ -d "$out_dir/manifest.json" ]; then
    echo "build-wallcron-wasm: $out_dir/manifest.json is a directory; refusing to publish into it" >&2
    exit 1
fi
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
