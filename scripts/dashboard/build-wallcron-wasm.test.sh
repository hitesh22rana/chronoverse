#!/bin/sh
# Tests the schedule preview bundle build and cleanup scripts
# with a fake Go toolchain, so the failure modes that only show
# up off the happy path stay covered: a hashing failure must
# fail the build closed, previously published assets must be
# retained, and cleanup must respect the manifest and the
# retention window. Run directly or via CI; needs no Go.
set -eu

# Exported bash functions (BASH_FUNC_<name>%%) can shadow the
# commands and regular builtins below, including rm and cd;
# unset is a special builtin and cannot itself be shadowed.
unset -f '[' awk bash builtin cat cd chmod cmp command cp date \
    dirname echo env find go grep kill ln ls make mkdir mktemp mv \
    node od printf pwd python3 readlink rm rmdir sed setsid sha256sum shasum \
    sh sleep test touch tr true umask wait 2> /dev/null || true
unset CDPATH IFS SLOW_RM_RELEASE test_failure_annotated
# Normalize imported bash options like the scripts under test,
# so a direct bash-as-sh run tests them instead of the caller
# environment. noexec, onecmd and extdebug act before this can
# run; the Makefile recipe strips them for the supported path.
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
script_path=$0
case "$script_path" in
    */*) ;;
    *)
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
            script_link_dir=$(CDPATH= cd -P -- "$(dirname -- "$script_path")" && pwd -P) || break
            script_path=$script_link_dir/$script_link
            ;;
    esac
done
script_dir=$(CDPATH= cd -P -- "$(dirname -- "$script_path")" && pwd -P)
work=$(mktemp -d)
case "$work" in
    /*) ;;
    *) work=$(pwd -P)/$work ;;
esac
cleanup_test() {
    _test_status=$?
    trap '' HUP INT PIPE QUIT TERM USR1 USR2 ALRM XFSZ
    if [ "$_test_status" -ne 0 ] && [ "${GITHUB_ACTIONS:-}" = true ] \
        && [ "${test_failure_annotated:-0}" -eq 0 ]; then
        echo "::error title=wasm bundle scripts::suite exited $_test_status" || true
    fi
    rm -rf "$work"
    exit "$_test_status"
}
trap 'cleanup_test' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 141' PIPE
trap 'exit 131' QUIT
trap 'exit 143' TERM
trap 'exit 1' USR1
trap 'exit 1' USR2
trap 'exit 1' ALRM
trap 'exit 1' XFSZ
out="$work/wasm"
mkdir -p "$out" "$work/bin" "$work/goroot/lib/wasm"
printf 'fake wasm_exec\n' > "$work/goroot/lib/wasm/wasm_exec.js"

cat > "$work/bin/go" <<'FAKE_GO'
#!/bin/sh
case "$1" in
    list)
        echo "${FAKE_VERSION:-v1.0.0}"
        [ "${FAKE_GO_FAIL_AFTER_PRINT:-}" != list ] || exit 1
        ;;
    env)
        if [ "${FAKE_GO_NO_TERMINATOR:-}" = env ]; then
            printf '%s' "$FAKE_GOROOT"
        else
            echo "$FAKE_GOROOT"
        fi
        [ "${FAKE_GO_FAIL_AFTER_PRINT:-}" != env ] || exit 1
        ;;
    build)
        while [ $# -gt 0 ]; do
            if [ "$1" = "-o" ]; then printf 'fake wasm %s\n' "$FAKE_WASM" > "$2"; fi
            shift
        done
        ;;
    *) echo "fake go: unexpected $*" >&2; exit 1 ;;
esac
FAKE_GO
chmod +x "$work/bin/go"
export FAKE_GOROOT="$work/goroot" FAKE_WASM=one
REAL_RM=$(command -v rm)
REAL_CAT=$(command -v cat)
case "$REAL_RM" in /*) ;; *) REAL_RM=$(pwd -P)/$REAL_RM ;; esac
case "$REAL_CAT" in /*) ;; *) REAL_CAT=$(pwd -P)/$REAL_CAT ;; esac
export REAL_RM REAL_CAT
PATH="$work/bin:$PATH"
export PATH

fail() {
    echo "build-wallcron-wasm.test: FAIL: $1" >&2
    # Surface the exact case as a CI annotation: the job log
    # alone does not say which case failed in the summary.
    if [ "${GITHUB_ACTIONS:-}" = true ]; then
        test_failure_annotated=1
        _fail_annotation=$(printf '%s' "$1" | sed 's/%/%25/g; s/\r/%0D/g' | tr '\n' ' ')
        printf '%s\n' "::error title=wasm bundle scripts::$_fail_annotation" || true
    fi
    exit 1
}

# CI runners can inherit SIGPIPE ignored, and a shell cannot
# trap a signal that was ignored on entry, so PIPE cases launch
# through a wrapper that restores the default disposition first.
# Without python3 there is no portable reset, so PIPE cases skip.
pipe_launcher=
if command -v python3 > /dev/null 2>&1; then
    RESET_PIPE_PYTHON=$(command -v python3)
    export RESET_PIPE_PYTHON
    cat > "$work/reset-pipe" <<'RESET_PIPE'
#!/bin/sh
exec "$RESET_PIPE_PYTHON" -I -c 'import os, signal, sys; signal.signal(signal.SIGPIPE, signal.SIG_DFL); signal.signal(signal.SIGXFSZ, signal.SIG_DFL) if hasattr(signal, "SIGXFSZ") else None; os.execv(sys.argv[1], sys.argv[1:])' "$@"
RESET_PIPE
    chmod +x "$work/reset-pipe"
    # Presence is not capability: launch with SIGPIPE ignored
    # and require the child shell to trap PIPE, which only a
    # real reset allows. A stub python3 must skip.
    reset_pipe_status=0
    sh -c 'trap "" PIPE; exec "$1" /bin/sh -c '\''trap "exit 42" PIPE; kill -PIPE $$; exit 7'\''' sh "$work/reset-pipe" 2> /dev/null || reset_pipe_status=$?
    if [ "$reset_pipe_status" -eq 42 ]; then
        pipe_launcher=$work/reset-pipe
    fi
fi

# Whether ln -s really creates a symlink here. Default Git Bash
# on Windows copies the target instead, which used to fail the
# planted-symlink case on the test's own assertion while the
# builder behaved correctly. Probe once and verify: symlink
# cases run only where support is real (on Windows that means
# MSYS=winsymlinks:sys, the Cygwin system-file link type, which
# needs no Windows privilege; native links are the ones gated
# on Developer Mode or elevation), and the regular-file
# refusal is asserted
# independently everywhere.
symlink_supported=0
printf 'probe\n' > "$work/symlink-target"
if ln -s "$work/symlink-target" "$work/symlink-probe" 2> /dev/null \
    && [ -L "$work/symlink-probe" ]; then
    symlink_supported=1
fi
rm -f "$work/symlink-probe"

# A previously published asset, as a concurrent or earlier build
# would have left it, must survive this build.
printf 'earlier build\n' > "$out/wallcron.aaaaaaaaaaaaaaaa.wasm"
"$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null
[ -f "$out/wallcron.aaaaaaaaaaaaaaaa.wasm" ] \
    || fail "build deleted a previously published asset"
grep -Eq '"wasm": "/wasm/wallcron\.[0-9a-f]{16}\.wasm"' "$out/manifest.json" \
    || fail "manifest does not name a 16-hex hashed wasm asset"
grep -Eq '"wasmExec": "/wasm/wasm_exec\.[0-9a-f]{16}\.js"' "$out/manifest.json" \
    || fail "manifest does not name a 16-hex hashed wasm_exec asset"
cp "$out/manifest.json" "$work/manifest.before"

# A hashing failure fails the build and leaves the manifest, and
# the assets it names, untouched.
mkdir -p "$work/failbin"
printf '#!/bin/sh\nexit 1\n' > "$work/failbin/sha256sum"
chmod +x "$work/failbin/sha256sum"
FAKE_WASM=two
export FAKE_WASM
if PATH="$work/failbin:$PATH" "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
    fail "build succeeded when sha256sum failed"
fi
cmp -s "$out/manifest.json" "$work/manifest.before" \
    || fail "failed build replaced the manifest"

# A malformed digest fails closed too, never an empty hash name.
printf '#!/bin/sh\necho not-a-digest\n' > "$work/failbin/sha256sum"
chmod +x "$work/failbin/sha256sum"
if PATH="$work/failbin:$PATH" "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
    fail "build succeeded with a malformed digest"
fi
cmp -s "$out/manifest.json" "$work/manifest.before" \
    || fail "malformed-digest build replaced the manifest"
ls "$out" | grep -q 'wallcron\.\.wasm' && fail "build published an empty-hash asset"

# Cleanup removes only unreferenced assets older than the
# retention window; the manifest's own assets and fresh
# unreferenced assets (a concurrent build's) stay.
touch -t 202001010000 "$out/wallcron.aaaaaaaaaaaaaaaa.wasm"
printf 'fresh\n' > "$out/wallcron.bbbbbbbbbbbbbbbb.wasm"
current=$(grep -o 'wallcron\.[0-9a-f]*\.wasm' "$out/manifest.json")
touch -t 202001010000 "$out/$current"
"$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null
[ ! -e "$out/wallcron.aaaaaaaaaaaaaaaa.wasm" ] \
    || fail "cleanup kept an old unreferenced asset"
[ -f "$out/wallcron.bbbbbbbbbbbbbbbb.wasm" ] \
    || fail "cleanup removed a fresh unreferenced asset"
[ -f "$out/$current" ] || fail "cleanup removed the manifest's asset"

# Cleanup without a manifest refuses rather than guessing.
mkdir -p "$work/empty"
if "$script_dir/clean-wallcron-wasm.sh" "$work/empty" > /dev/null 2>&1; then
    fail "cleanup succeeded without a manifest"
fi

# Cleanup only deletes exact generated asset names. Files that
# merely resemble assets survive however old they are: a backup,
# short, long and uppercase hashes, an unrelated file, a
# directory and a symlink wearing an asset name.
for keep in wasm_exec.backup.js wallcron.abc.wasm \
    wallcron.aaaaaaaaaaaaaaaaa.wasm wallcron.EEEEEEEEEEEEEEEE.wasm \
    unrelated.txt; do
    printf 'keep\n' > "$out/$keep"
    touch -t 202001010000 "$out/$keep"
done
mkdir "$out/wallcron.cccccccccccccccc.wasm"
touch -t 202001010000 "$out/wallcron.cccccccccccccccc.wasm"
if [ "$symlink_supported" -eq 1 ]; then
    ln -s unrelated.txt "$out/wallcron.dddddddddddddddd.wasm"
    touch -t 202001010000 "$out/wallcron.dddddddddddddddd.wasm" 2> /dev/null || true
fi
"$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null
for keep in wasm_exec.backup.js wallcron.abc.wasm \
    wallcron.aaaaaaaaaaaaaaaaa.wasm wallcron.EEEEEEEEEEEEEEEE.wasm \
    unrelated.txt wallcron.cccccccccccccccc.wasm; do
    [ -e "$out/$keep" ] || fail "cleanup deleted non-asset $keep"
done
if [ "$symlink_supported" -eq 1 ]; then
    [ -L "$out/wallcron.dddddddddddddddd.wasm" ] \
        || fail "cleanup deleted an asset-named symlink"
    [ -e "$out/unrelated.txt" ] || fail "cleanup followed an asset-named symlink"
fi

# A manifest outside the generated contract makes cleanup refuse
# and delete nothing: empty hash, asset outside /wasm/, and a
# duplicated wasm key.
for bad_manifest in \
    '{"wallcronVersion": "v1.0.0", "wasm": "/wasm/wallcron..wasm", "wasmExec": "/wasm/wasm_exec.aaaaaaaaaaaaaaaa.js"}' \
    '{"wallcronVersion": "v1.0.0", "wasm": "/other/wallcron.aaaaaaaaaaaaaaaa.wasm", "wasmExec": "/wasm/wasm_exec.aaaaaaaaaaaaaaaa.js"}' \
    '{"wallcronVersion": "v1.0.0", "wasm": "/wasm/wallcron.aaaaaaaaaaaaaaaa.wasm", "wasm": "/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm", "wasmExec": "/wasm/wasm_exec.aaaaaaaaaaaaaaaa.js"}' \
    '{"wallcronVersion": " v1 ", "wasm": "/wasm/wallcron.aaaaaaaaaaaaaaaa.wasm", "wasmExec": "/wasm/wasm_exec.aaaaaaaaaaaaaaaa.js"}'; do
    mkdir -p "$work/badmanifest"
    printf '%s\n' "$bad_manifest" > "$work/badmanifest/manifest.json"
    printf 'old\n' > "$work/badmanifest/wallcron.eeeeeeeeeeeeeeee.wasm"
    touch -t 202001010000 "$work/badmanifest/wallcron.eeeeeeeeeeeeeeee.wasm"
    if "$script_dir/clean-wallcron-wasm.sh" "$work/badmanifest" > /dev/null 2>&1; then
        fail "cleanup accepted a malformed manifest: $bad_manifest"
    fi
    [ -f "$work/badmanifest/wallcron.eeeeeeeeeeeeeeee.wasm" ] \
        || fail "cleanup deleted assets under a malformed manifest"
    rm -rf "$work/badmanifest"
done

# Near-generated manifests that a lenient JSON reader would
# serve differently also refuse, and the referenced asset
# survives: an extra key naming another asset, a duplicated key
# in tighter spacing, an escaped duplicate key, and an asset
# name embedded in the version value.
for variant in note duplicate escaped; do
    mkdir -p "$work/badmanifest"
    {
        printf '{\n'
        printf '  "wallcronVersion": "v1.0.0",\n'
        printf '  "wasm": "/wasm/wallcron.aaaaaaaaaaaaaaaa.wasm",\n'
        printf '  "wasmExec": "/wasm/wasm_exec.aaaaaaaaaaaaaaaa.js"'
        case "$variant" in
            note) printf ',\n  "note": "wallcron.bbbbbbbbbbbbbbbb.wasm"\n' ;;
            duplicate) printf ',\n  "wasm":"/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm"\n' ;;
            escaped) printf ',\n  "\\u0077asm": "/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm"\n' ;;
            *) printf '\n' ;;
        esac
        printf '}\n'
    } > "$work/badmanifest/manifest.json"
    printf 'referenced\n' > "$work/badmanifest/wallcron.aaaaaaaaaaaaaaaa.wasm"
    touch -t 202001010000 "$work/badmanifest/wallcron.aaaaaaaaaaaaaaaa.wasm"
    if "$script_dir/clean-wallcron-wasm.sh" "$work/badmanifest" > /dev/null 2>&1; then
        fail "cleanup accepted a $variant manifest variant"
    fi
    [ -f "$work/badmanifest/wallcron.aaaaaaaaaaaaaaaa.wasm" ] \
        || fail "cleanup deleted the referenced asset under a $variant manifest"
    rm -rf "$work/badmanifest"
done

# A rebuild republishing a previously expired hash while cleanup
# is deleting it must not lose the binary: publication and
# cleanup are serialized, so the build waits, cleanup removes the
# old copy, and the build then publishes the asset and a manifest
# naming it. The fake rm pauses cleanup inside its deletion of
# the expired asset to force the interleaving.
FAKE_WASM=repub
export FAKE_WASM
"$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null
repub=$(grep -o 'wallcron\.[0-9a-f]*\.wasm' "$out/manifest.json")
FAKE_WASM=other
export FAKE_WASM
"$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null
cp "$out/manifest.json" "$work/manifest.other"
touch -t 202001010000 "$out/$repub"
mkdir -p "$work/slowbin"
cat > "$work/slowbin/rm" <<'SLOW_RM'
#!/bin/sh
for arg in "$@"; do
    case "$arg" in
        */"$SLOW_RM_TARGET")
            touch "$SLOW_RM_MARKER"
            if [ -n "${SLOW_RM_RELEASE:-}" ]; then
                _slow_rm_attempts=0
                while [ ! -e "$SLOW_RM_RELEASE" ] && [ "$_slow_rm_attempts" -lt 600 ]; do
                    _slow_rm_attempts=$((_slow_rm_attempts + 1))
                    sleep 0.1
                done
            else
                sleep 5
            fi
            ;;
    esac
done
exec "$REAL_RM" "$@"
SLOW_RM
chmod +x "$work/slowbin/rm"
rm -f "$work/cleanup-release"
SLOW_RM_TARGET=$repub SLOW_RM_MARKER="$work/cleanup-paused" \
    SLOW_RM_RELEASE="$work/cleanup-release" \
    PATH="$work/slowbin:$PATH" \
    "$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null 2>&1 &
cleanup_pid=$!
attempts=0
while [ ! -e "$work/cleanup-paused" ]; do
    attempts=$((attempts + 1))
    [ "$attempts" -lt 300 ] || fail "cleanup never reached the expired asset"
    sleep 0.1
done
FAKE_WASM=repub
export FAKE_WASM
"$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1 &
build_pid=$!
# Wait until the build has prepared its manifest temporary, so
# it is genuinely at the publication lock, not merely started.
attempts=0
while ! ls "$out"/.manifest.json.tmp.* > /dev/null 2>&1; do
    attempts=$((attempts + 1))
    [ "$attempts" -lt 300 ] || fail "build never reached publication during cleanup"
    sleep 0.1
done
kill -0 "$build_pid" 2> /dev/null \
    || fail "build published while cleanup held the bundle"
cmp -s "$out/manifest.json" "$work/manifest.other" \
    || fail "manifest changed while cleanup held the bundle"
touch "$work/cleanup-release"
wait "$cleanup_pid" || fail "cleanup failed during the republication race"
wait "$build_pid" || fail "build failed after cleanup released the bundle"
grep -q "$repub" "$out/manifest.json" \
    || fail "manifest does not name the republished asset"
[ -f "$out/$repub" ] \
    || fail "cleanup deleted the freshly republished, referenced binary"

# A leftover lock (a holder killed before its trap ran) fails
# both scripts closed with the manifest untouched, rather than
# being stolen from a possibly live holder.
cp "$out/manifest.json" "$work/manifest.locked"
printf 'leftover-owner\n' > "$out/.wallcron-wasm.lock"
if WALLCRON_WASM_LOCK_TIMEOUT_SECONDS=1 \
    "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
    fail "build succeeded despite a leftover bundle lock"
fi
if WALLCRON_WASM_LOCK_TIMEOUT_SECONDS=1 \
    "$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
    fail "cleanup succeeded despite a leftover bundle lock"
fi
cmp -s "$out/manifest.json" "$work/manifest.locked" \
    || fail "locked-out build replaced the manifest"
rm -f "$out/.wallcron-wasm.lock"
"$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null \
    || fail "build did not recover after the leftover lock was removed"

# A directory wearing a destination name fails the build instead
# of absorbing the publication: manifest, wasm asset and runtime
# asset destinations are all checked before anything moves, so
# the previous manifest survives each refusal.
cp "$out/manifest.json" "$work/manifest.destdir"
dest_wasm=$(grep -o 'wallcron\.[0-9a-f]*\.wasm' "$out/manifest.json")
dest_exec=$(grep -o 'wasm_exec\.[0-9a-f]*\.js' "$out/manifest.json")
for dest in manifest.json "$dest_wasm" "$dest_exec"; do
    mv "$out/$dest" "$work/dest.saved"
    mkdir "$out/$dest"
    if "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
        fail "build succeeded with a directory at $dest"
    fi
    [ -z "$(ls -A "$out/$dest")" ] \
        || fail "build published inside the directory at $dest"
    rmdir "$out/$dest"
    mv "$work/dest.saved" "$out/$dest"
    cmp -s "$out/manifest.json" "$work/manifest.destdir" \
        || fail "directory-destination build replaced the manifest"
done

# A signal stops the work instead of releasing the lock and
# carrying on unlocked to a successful exit. Build side: TERM
# while waiting for a held lock. Cleanup side: TERM while paused
# inside a deletion; the lock is released and the exit is a
# failure, not success.
cp "$out/manifest.json" "$work/manifest.signal"
printf 'rival-owner\n' > "$out/.wallcron-wasm.lock"
"$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1 &
signal_pid=$!
sleep 1
kill -TERM "$signal_pid"
if wait "$signal_pid"; then
    fail "build reported success after TERM while waiting for the lock"
fi
rm -f "$out/.wallcron-wasm.lock"
cmp -s "$out/manifest.json" "$work/manifest.signal" \
    || fail "signalled build replaced the manifest"

mkdir -p "$work/sigout"
"$script_dir/build-wallcron-wasm.sh" "$work/sigout" > /dev/null
printf 'old\n' > "$work/sigout/wallcron.ffffffffffffffff.wasm"
touch -t 202001010000 "$work/sigout/wallcron.ffffffffffffffff.wasm"
SLOW_RM_TARGET=wallcron.ffffffffffffffff.wasm \
    SLOW_RM_MARKER="$work/cleanup-signalled" \
    PATH="$work/slowbin:$PATH" \
    "$script_dir/clean-wallcron-wasm.sh" "$work/sigout" > /dev/null 2>&1 &
signal_pid=$!
attempts=0
while [ ! -e "$work/cleanup-signalled" ]; do
    attempts=$((attempts + 1))
    [ "$attempts" -lt 300 ] || fail "cleanup never reached the signal test asset"
    sleep 0.1
done
kill -TERM "$signal_pid"
if wait "$signal_pid"; then
    fail "cleanup reported success after TERM during deletion"
fi
[ ! -e "$work/sigout/.wallcron-wasm.lock" ] \
    || fail "signalled cleanup left the bundle lock behind"

# A signal exit keeps its status even when the trap's lock
# release also fails: the release failure must not overwrite
# 143, and the unverified lock stays behind.
mkdir -p "$work/catbin"
cat > "$work/catbin/cat" <<'FAKE_CAT_EARLY'
#!/bin/sh
case "$1" in
    */.wallcron-wasm.lock) exit 1 ;;
esac
exec "$REAL_CAT" "$@"
FAKE_CAT_EARLY
chmod +x "$work/catbin/cat"
printf 'old\n' > "$work/sigout/wallcron.ffffffffffffffff.wasm"
touch -t 202001010000 "$work/sigout/wallcron.ffffffffffffffff.wasm"
rm -f "$work/cleanup-signalled"
SLOW_RM_TARGET=wallcron.ffffffffffffffff.wasm \
    SLOW_RM_MARKER="$work/cleanup-signalled" \
    PATH="$work/catbin:$work/slowbin:$PATH" \
    "$script_dir/clean-wallcron-wasm.sh" "$work/sigout" > /dev/null 2>&1 &
signal_pid=$!
attempts=0
while [ ! -e "$work/cleanup-signalled" ]; do
    attempts=$((attempts + 1))
    [ "$attempts" -lt 300 ] || fail "cleanup never reached the signal-plus-release-failure asset"
    sleep 0.1
done
kill -TERM "$signal_pid"
signal_status=0
wait "$signal_pid" || signal_status=$?
[ "$signal_status" -eq 143 ] \
    || fail "trap release failure overwrote the signal exit status ($signal_status)"
[ -f "$work/sigout/.wallcron-wasm.lock" ] \
    || fail "signalled cleanup released an unverified lock"
rm -f "$work/sigout/.wallcron-wasm.lock"

# The build trap preserves a signal status the same way, even
# though it also removes claimed temporary files: TERM lands
# while the first asset rename is paused under the lock, before
# the manifest rename can run, the trap release cannot verify
# ownership, and the exit stays 143 with the lock left behind.
# The signalled build would publish a different manifest (a
# different fake wasm), so the byte comparison below proves the
# previous manifest was not replaced, not merely rewritten with
# identical content.
mkdir -p "$work/slowmvbin"
REAL_MV_EARLY=$(command -v mv)
case "$REAL_MV_EARLY" in /*) ;; *) REAL_MV_EARLY=$(pwd -P)/$REAL_MV_EARLY ;; esac
export REAL_MV_EARLY
export SIGNAL_MARKER_EARLY=$work/build-signalled
cat > "$work/slowmvbin/mv" <<'FAKE_SLOW_MV'
#!/bin/sh
case "$2" in
    */wallcron.*.wasm)
        touch "$SIGNAL_MARKER_EARLY"
        sleep 5
        ;;
esac
exec "$REAL_MV_EARLY" "$@"
FAKE_SLOW_MV
chmod +x "$work/slowmvbin/mv"
cp "$work/sigout/manifest.json" "$work/manifest.buildsignal"
rm -f "$work/build-signalled"
FAKE_WASM=signalbuild
export FAKE_WASM
PATH="$work/catbin:$work/slowmvbin:$PATH" \
    "$script_dir/build-wallcron-wasm.sh" "$work/sigout" > /dev/null 2>&1 &
signal_pid=$!
attempts=0
while [ ! -e "$work/build-signalled" ]; do
    attempts=$((attempts + 1))
    [ "$attempts" -lt 300 ] || fail "build never reached the asset rename"
    sleep 0.1
done
kill -TERM "$signal_pid"
signal_status=0
wait "$signal_pid" || signal_status=$?
[ "$signal_status" -eq 143 ] \
    || fail "build trap release failure overwrote the signal exit status ($signal_status)"
[ -f "$work/sigout/.wallcron-wasm.lock" ] \
    || fail "signalled build released an unverified lock"
cmp -s "$work/sigout/manifest.json" "$work/manifest.buildsignal" \
    || fail "signalled build replaced the manifest"
rm -f "$work/sigout/.wallcron-wasm.lock"
"$script_dir/build-wallcron-wasm.sh" "$work/sigout" > /dev/null \
    || fail "build did not recover after the signal-plus-release failure"
FAKE_WASM=repub
export FAKE_WASM

# Lock failure modes: a directory at the lock path is a holder
# from the previous lock design, so it is waited on and
# acquisition proceeds once it is removed, serializing a
# mixed-version run instead of corrupting it. A fifo fails fast
# without being opened: noclobber only protects regular files,
# and a bare exclusive-create redirection onto a fifo blocks.
# An empty regular lock file is a rival mid-claim or a partial
# claim, indistinguishable to a waiter, so it is waited out to
# the timeout and left intact. An absurd timeout is rejected
# instead of overflowing the wait comparison.
mkdir "$out/.wallcron-wasm.lock"
(
    sleep 2
    rmdir "$out/.wallcron-wasm.lock"
) &
interop_pid=$!
"$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null \
    || fail "build failed instead of waiting out a previous-design lock directory"
wait "$interop_pid" || true
if command -v mkfifo > /dev/null 2>&1; then
    mkfifo "$out/.wallcron-wasm.lock"
    lock_start=$(date +%s)
    if WALLCRON_WASM_LOCK_TIMEOUT_SECONDS=30 \
        "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
        fail "build succeeded with a fifo at the lock path"
    fi
    [ $(( $(date +%s) - lock_start )) -lt 10 ] \
        || fail "fifo at the lock path blocked or waited instead of failing fast"
    rm -f "$out/.wallcron-wasm.lock"
fi
# A socket at the lock path is invalid and fails fast like
# a fifo, and device nodes classify invalid in the unit
# check, so the claim never opens one.
if command -v python3 > /dev/null 2>&1; then
    python3 -c 'import socket,sys; socket.socket(socket.AF_UNIX).bind(sys.argv[1])' \
        "$out/.wallcron-wasm.lock" 2> /dev/null || true
    if [ -S "$out/.wallcron-wasm.lock" ]; then
        lock_start=$(date +%s)
        socket_status=0
        socket_output=$(WALLCRON_WASM_LOCK_TIMEOUT_SECONDS=30 \
            "$script_dir/build-wallcron-wasm.sh" "$out" 2>&1) || socket_status=$?
        [ "$socket_status" -ne 0 ] \
            || fail "build succeeded with a socket at the lock path"
        [ $(( $(date +%s) - lock_start )) -lt 10 ] \
            || fail "socket at the lock path waited instead of failing fast"
        case "$socket_output" in
            *"exists and is not a lock file"*) ;;
            *) fail "socket lock was not the invalid diagnostic: $socket_output" ;;
        esac
        rm -f "$out/.wallcron-wasm.lock"
    fi
fi
(
    . "$script_dir/wallcron-wasm-lock.sh"
    _wasm_lock_path=/dev/null
    wasm_lock_classify
    [ "$_wasm_lock_kind" = invalid ] || exit 1
    if [ "$symlink_supported" -eq 1 ]; then
        ln -s /dev/null "$out/device-link"
        _wasm_lock_path=$out/device-link
        wasm_lock_classify
        [ "$_wasm_lock_kind" = symlink ] || exit 1
        rm -f "$out/device-link"
    fi
    for device_path in /dev/*; do
        # A symlink to a block device (such as /dev/root on
        # runners with no earlier real node in glob order)
        # classifies as symlink, by design, so only a real
        # block node proves the invalid verdict here.
        if [ -b "$device_path" ] && [ ! -L "$device_path" ]; then
            _wasm_lock_path=$device_path
            wasm_lock_classify
            [ "$_wasm_lock_kind" = invalid ] || exit 1
            break
        fi
    done
) || fail "device nodes do not classify as invalid locks"
: > "$out/.wallcron-wasm.lock"
lock_start=$(date +%s)
if WALLCRON_WASM_LOCK_TIMEOUT_SECONDS=2 \
    "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
    fail "build succeeded past an empty lock file"
fi
[ $(( $(date +%s) - lock_start )) -ge 2 ] \
    || fail "empty lock file failed fast instead of being waited out"
[ -f "$out/.wallcron-wasm.lock" ] \
    || fail "empty lock file was disturbed while waiting"
rm -f "$out/.wallcron-wasm.lock"
# A token that cannot be generated fails closed before any
# claim: a broken od must not produce a predictable token or a
# lock file.
mkdir -p "$work/odbin"
printf '#!/bin/sh\nexit 1\n' > "$work/odbin/od"
chmod +x "$work/odbin/od"
if PATH="$work/odbin:$PATH" "$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
    fail "cleanup succeeded with a broken od"
fi
[ ! -e "$out/.wallcron-wasm.lock" ] \
    || fail "broken-od cleanup left a lock file behind"
# An od that prints a complete-looking token and then fails
# is still a failed random read: the pipeline status used to
# be tr's, so both scripts accepted the injected token. Both
# must fail closed with no lock left and, for the build, the
# manifest untouched.
printf '#!/bin/sh\nprintf " 00 11 22 33 44 55 66 77\\n"\nexit 1\n' > "$work/odbin/od"
chmod +x "$work/odbin/od"
cp "$out/manifest.json" "$work/manifest.before-od"
od_status=0
od_output=$(PATH="$work/odbin:$PATH" "$script_dir/clean-wallcron-wasm.sh" "$out" 2>&1) \
    || od_status=$?
[ "$od_status" -ne 0 ] \
    || fail "cleanup accepted a token from an od that failed after printing"
case "$od_output" in
    *"could not generate a random token"*) ;;
    *) fail "failed-od cleanup was not the token diagnostic: $od_output" ;;
esac
od_status=0
od_output=$(PATH="$work/odbin:$PATH" "$script_dir/build-wallcron-wasm.sh" "$out" 2>&1) \
    || od_status=$?
[ "$od_status" -ne 0 ] \
    || fail "build accepted a token from an od that failed after printing"
case "$od_output" in
    *"could not generate a random token"*) ;;
    *) fail "failed-od build was not the token diagnostic: $od_output" ;;
esac
[ ! -e "$out/.wallcron-wasm.lock" ] \
    || fail "failed-od scripts left a lock file behind"
cmp -s "$out/manifest.json" "$work/manifest.before-od" \
    || fail "failed-od build replaced the manifest"

# Each od call site fails closed on its own: the build's
# temporary-name generation and its lock-token generation
# are isolated by a stateful fake that fails only the
# configured invocation, with the invocation count proving
# which site was reached. Malformed random output shapes
# fail the same way in cleanup.
cat > "$work/odbin/od" <<'STATEFUL_OD'
#!/bin/sh
count=0
[ ! -f "$OD_COUNT" ] || count=$(cat "$OD_COUNT")
count=$((count + 1))
printf '%s\n' "$count" > "$OD_COUNT"
printf ' 00 11 22 33 44 55 66 77\n'
[ "$count" -ne "$OD_FAIL_AT" ] || exit 1
STATEFUL_OD
chmod +x "$work/odbin/od"
for od_fail_at in 1 2; do
    rm -f "$work/od-count"
    od_status=0
    od_output=$(OD_COUNT="$work/od-count" OD_FAIL_AT=$od_fail_at \
        PATH="$work/odbin:$PATH" "$script_dir/build-wallcron-wasm.sh" "$out" 2>&1) \
        || od_status=$?
    [ "$od_status" -ne 0 ] \
        || fail "build succeeded with od failing at invocation $od_fail_at"
    case "$od_output" in
        *"could not generate a random token"*) ;;
        *) fail "od invocation $od_fail_at was not the token diagnostic: $od_output" ;;
    esac
    [ "$(cat "$work/od-count")" -eq "$od_fail_at" ] \
        || fail "od invocation count did not prove call site $od_fail_at"
    [ ! -e "$out/.wallcron-wasm.lock" ] \
        || fail "od-failure build left a lock file behind"
done
cmp -s "$out/manifest.json" "$work/manifest.before-od" \
    || fail "od-failure builds replaced the manifest"
for bad_od_output in ' 00 11 22 33 44 55 66' ' 00 11 22 33 44 55 66 77 88' \
    ' 00 11 22 33 44 55 66 7A' ' 00 11 22 33 44 55 66 77 garbage'; do
    printf '#!/bin/sh\nprintf "%%s\\n" "$FAKE_OD_OUTPUT"\n' > "$work/odbin/od"
    chmod +x "$work/odbin/od"
    od_status=0
    od_output=$(FAKE_OD_OUTPUT="$bad_od_output" \
        PATH="$work/odbin:$PATH" "$script_dir/clean-wallcron-wasm.sh" "$out" 2>&1) \
        || od_status=$?
    [ "$od_status" -ne 0 ] \
        || fail "cleanup accepted malformed od output: $bad_od_output"
    case "$od_output" in
        *"could not generate a random token"*) ;;
        *) fail "malformed od output was not the token diagnostic: $od_output" ;;
    esac
done
[ ! -e "$out/.wallcron-wasm.lock" ] \
    || fail "malformed-od cleanups left a lock file behind"

# No production pipeline remains for a consumer status to mask
# a producer failure: broken grep, sed and tr on PATH change
# nothing for either script.
mkdir -p "$work/nopipebin"
for nopipe_cmd in grep sed tr; do
    printf '#!/bin/sh\nexit 1\n' > "$work/nopipebin/$nopipe_cmd"
    chmod +x "$work/nopipebin/$nopipe_cmd"
done
PATH="$work/nopipebin:$PATH" "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null \
    || fail "build depended on a pipeline consumer"
PATH="$work/nopipebin:$PATH" "$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null \
    || fail "cleanup depended on a pipeline consumer"

# Version shape is validated as cleanup accepts it, stricter
# on empty prerelease and build identifiers:
# prerelease and build parts pass, malformed shapes fail with
# the manifest untouched.
FAKE_VERSION=v1.2.3-rc.1+build.5
export FAKE_VERSION
"$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null \
    || fail "build rejected a prerelease and build version"
grep -q '"wallcronVersion": "v1.2.3-rc.1+build.5"' "$out/manifest.json" \
    || fail "manifest does not record the prerelease and build version"
cp "$out/manifest.json" "$work/manifest.before-version"
for bad_version in v1.2 v1.2.3.4 v1.2.x 1.2.3 v1.2.3- v1.2.3+ \
    v1.2.3-a..b v1.2.3-a+b+c; do
    FAKE_VERSION=$bad_version
    export FAKE_VERSION
    if "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
        fail "build accepted malformed wallcron version $bad_version"
    fi
    cmp -s "$out/manifest.json" "$work/manifest.before-version" \
        || fail "malformed-version build replaced the manifest"
done
unset FAKE_VERSION
"$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null \
    || fail "build did not recover after malformed versions"

# A symlinked manifest is not the generated file: cleanup
# refuses it and deletes nothing, however valid the target.
if [ "$symlink_supported" -eq 1 ]; then
    mkdir -p "$work/linkmanifest"
    cp "$out/manifest.json" "$work/linkmanifest-real.json"
    ln -s "$work/linkmanifest-real.json" "$work/linkmanifest/manifest.json"
    printf 'old\n' > "$work/linkmanifest/wallcron.eeeeeeeeeeeeeeee.wasm"
    touch -t 202001010000 "$work/linkmanifest/wallcron.eeeeeeeeeeeeeeee.wasm"
    if "$script_dir/clean-wallcron-wasm.sh" "$work/linkmanifest" > /dev/null 2>&1; then
        fail "cleanup accepted a symlinked manifest"
    fi
    [ -f "$work/linkmanifest/wallcron.eeeeeeeeeeeeeeee.wasm" ] \
        || fail "cleanup deleted assets under a symlinked manifest"
fi

# An asset that disappears between the age check and the
# deletion is not counted as removed and does not fail
# cleanup: the shape is rechecked immediately before rm.
mkdir -p "$work/swapasset" "$work/findbin"
cp "$out/manifest.json" "$work/swapasset/manifest.json"
printf 'old\n' > "$work/swapasset/wallcron.eeeeeeeeeeeeeeee.wasm"
touch -t 202001010000 "$work/swapasset/wallcron.eeeeeeeeeeeeeeee.wasm"
cat > "$work/findbin/find" <<'SWAP_FIND'
#!/bin/sh
rm -f "$1"
printf '%s\n' "$1"
SWAP_FIND
chmod +x "$work/findbin/find"
swap_output=$(PATH="$work/findbin:$PATH" "$script_dir/clean-wallcron-wasm.sh" "$work/swapasset") \
    || fail "cleanup failed when an asset vanished before deletion"
case "$swap_output" in
    *"removed 0 asset"*) ;;
    *) fail "cleanup counted a vanished asset as removed: $swap_output" ;;
esac

# Script self-resolution fails closed: a failing dirname must
# not be masked by cd -- "" resolving to the caller's
# directory, and a failing readlink must not leave an
# unresolved symlink trusted as the script path.
mkdir -p "$work/dirnamebin" "$work/readlinkbin"
printf '#!/bin/sh\nexit 1\n' > "$work/dirnamebin/dirname"
printf '#!/bin/sh\nexit 1\n' > "$work/readlinkbin/readlink"
chmod +x "$work/dirnamebin/dirname" "$work/readlinkbin/readlink"
cp "$out/manifest.json" "$work/manifest.before-resolve"
if PATH="$work/dirnamebin:$PATH" "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
    fail "build succeeded with a failing dirname"
fi
if PATH="$work/dirnamebin:$PATH" "$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
    fail "cleanup succeeded with a failing dirname"
fi
cmp -s "$out/manifest.json" "$work/manifest.before-resolve" \
    || fail "failing-dirname scripts touched the manifest"
if [ "$symlink_supported" -eq 1 ]; then
    ln -s "$script_dir/clean-wallcron-wasm.sh" "$work/clean-link.sh"
    if PATH="$work/readlinkbin:$PATH" "$work/clean-link.sh" "$out" > /dev/null 2>&1; then
        fail "cleanup succeeded with a failing readlink on a symlinked script"
    fi
    cmp -s "$out/manifest.json" "$work/manifest.before-resolve" \
        || fail "failing-readlink cleanup touched the manifest"
fi

# A producer that prints a plausible value and then fails,
# or prints it without its terminator newline, fails closed
# the same way: the sentinel capture requires the terminator
# and preserves the producer status.
printf '#!/bin/sh\nprintf "%%s\\n" "$FAKE_DIRNAME"\nexit 1\n' > "$work/dirnamebin/dirname"
chmod +x "$work/dirnamebin/dirname"
if FAKE_DIRNAME="$script_dir" PATH="$work/dirnamebin:$PATH" \
    "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
    fail "build succeeded with a dirname that failed after printing"
fi
printf '#!/bin/sh\nprintf "%%s" "$FAKE_DIRNAME"\n' > "$work/dirnamebin/dirname"
chmod +x "$work/dirnamebin/dirname"
dirname_status=0
dirname_output=$(FAKE_DIRNAME="$script_dir" PATH="$work/dirnamebin:$PATH" \
    "$script_dir/build-wallcron-wasm.sh" "$out" 2>&1) || dirname_status=$?
[ "$dirname_status" -ne 0 ] \
    || fail "build succeeded with a dirname missing its terminator"
case "$dirname_output" in
    *"could not resolve script directory"*) ;;
    *) fail "unterminated dirname was not the resolve diagnostic: $dirname_output" ;;
esac
cmp -s "$out/manifest.json" "$work/manifest.before-resolve" \
    || fail "producer-failure builds touched the manifest"
if [ "$symlink_supported" -eq 1 ]; then
    printf '#!/bin/sh\nprintf "%%s\\n" "$FAKE_READLINK"\nexit 1\n' > "$work/readlinkbin/readlink"
    chmod +x "$work/readlinkbin/readlink"
    if FAKE_READLINK="$script_dir/clean-wallcron-wasm.sh" \
        PATH="$work/readlinkbin:$PATH" "$work/clean-link.sh" "$out" > /dev/null 2>&1; then
        fail "cleanup succeeded with a readlink that failed after printing"
    fi
    printf '#!/bin/sh\nprintf "%%s" "$FAKE_READLINK"\n' > "$work/readlinkbin/readlink"
    chmod +x "$work/readlinkbin/readlink"
    if FAKE_READLINK="$script_dir/clean-wallcron-wasm.sh" \
        PATH="$work/readlinkbin:$PATH" "$work/clean-link.sh" "$out" > /dev/null 2>&1; then
        fail "cleanup succeeded with a readlink missing its terminator"
    fi
    cmp -s "$out/manifest.json" "$work/manifest.before-resolve" \
        || fail "producer-failure cleanups touched the manifest"
fi

# Empty or malformed extraction output never unprotects the
# referenced assets: awk exiting 0 with no output refuses,
# and find printing garbage instead of the asset path
# refuses rather than deleting inside the retention window.
mkdir -p "$work/emptyawk" "$work/awkbin" "$work/garbagefind" "$work/findgarbagebin"
cp "$out/manifest.json" "$work/emptyawk/manifest.json"
cp "$out/manifest.json" "$work/garbagefind/manifest.json"
current=$(grep -o 'wallcron\.[0-9a-f]*\.wasm' "$out/manifest.json")
printf 'referenced\n' > "$work/emptyawk/$current"
touch -t 202001010000 "$work/emptyawk/$current"
printf '#!/bin/sh\nexit 0\n' > "$work/awkbin/awk"
chmod +x "$work/awkbin/awk"
if PATH="$work/awkbin:$PATH" "$script_dir/clean-wallcron-wasm.sh" "$work/emptyawk" > /dev/null 2>&1; then
    fail "cleanup succeeded with empty awk output"
fi
[ -f "$work/emptyawk/$current" ] \
    || fail "empty-awk cleanup deleted the referenced asset"
printf '#!/bin/sh\necho wallcron.aaaaaaaaaaaaaaaa.wasm\necho wasm_exec.bbbbbbbbbbbbbbbb.js\nexit 1\n' \
    > "$work/awkbin/awk"
chmod +x "$work/awkbin/awk"
if PATH="$work/awkbin:$PATH" "$script_dir/clean-wallcron-wasm.sh" "$work/emptyawk" > /dev/null 2>&1; then
    fail "cleanup succeeded with an awk that failed after printing"
fi
[ -f "$work/emptyawk/$current" ] \
    || fail "failed-awk cleanup deleted the referenced asset"
printf 'fresh\n' > "$work/garbagefind/wallcron.eeeeeeeeeeeeeeee.wasm"
printf '#!/bin/sh\necho garbage\n' > "$work/findgarbagebin/find"
chmod +x "$work/findgarbagebin/find"
if PATH="$work/findgarbagebin:$PATH" "$script_dir/clean-wallcron-wasm.sh" "$work/garbagefind" > /dev/null 2>&1; then
    fail "cleanup succeeded with garbage find output"
fi
[ -f "$work/garbagefind/wallcron.eeeeeeeeeeeeeeee.wasm" ] \
    || fail "garbage-find cleanup deleted a fresh asset"

# The age recheck immediately before deleting fails closed
# exactly like the first check: a find that works once and
# then fails, or prints garbage on the second pass, must not
# silently skip an eligible asset and report success.
REAL_FIND=$(command -v find)
export REAL_FIND
for second_find_mode in fail garbage print-fail vanish-fail swap-fail; do
    mkdir -p "$work/secondfind-$second_find_mode" "$work/secondfindbin-$second_find_mode"
    cp "$out/manifest.json" "$work/secondfind-$second_find_mode/manifest.json"
    printf 'old\n' > "$work/secondfind-$second_find_mode/wallcron.eeeeeeeeeeeeeeee.wasm"
    touch -t 202001010000 "$work/secondfind-$second_find_mode/wallcron.eeeeeeeeeeeeeeee.wasm"
    cat > "$work/secondfindbin-$second_find_mode/find" <<'SECOND_FIND'
#!/bin/sh
if [ -e "$FIND_MARKER" ]; then
    case "$FIND_MODE" in
        fail) exit 1 ;;
        print-fail) printf '%s\n' "$1"; exit 1 ;;
        vanish-fail) rm -f "$1"; exit 1 ;;
        swap-fail) rm -f "$1"; mkdir "$1"; exit 1 ;;
        *) echo garbage ;;
    esac
    exit 0
fi
touch "$FIND_MARKER"
exec "$REAL_FIND" "$@"
SECOND_FIND
    chmod +x "$work/secondfindbin-$second_find_mode/find"
    rm -f "$work/find-marker-$second_find_mode"
    second_status=0
    second_output=$(FIND_MARKER="$work/find-marker-$second_find_mode" \
        FIND_MODE=$second_find_mode \
        PATH="$work/secondfindbin-$second_find_mode:$PATH" \
        "$script_dir/clean-wallcron-wasm.sh" "$work/secondfind-$second_find_mode" 7 2>&1) \
        || second_status=$?
    case "$second_find_mode" in
        vanish-fail | swap-fail)
            # The vanished-asset exception is preserved: an
            # asset gone or swapped for a directory by the
            # recheck is skipped, not an error, and the
            # replacement is left untouched.
            [ "$second_status" -eq 0 ] \
                || fail "cleanup failed when the second find $second_find_mode: $second_output"
            case "$second_output" in
                *"removed 0 asset"*) ;;
                *) fail "second-find $second_find_mode counted a removal: $second_output" ;;
            esac
            ;;
        *)
            [ "$second_status" -ne 0 ] \
                || fail "cleanup succeeded when the second find $second_find_mode"
            case "$second_output" in
                *"could not check the age"*) ;;
                *) fail "second-find $second_find_mode was not the age diagnostic: $second_output" ;;
            esac
            [ -f "$work/secondfind-$second_find_mode/wallcron.eeeeeeeeeeeeeeee.wasm" ] \
                || fail "second-find $second_find_mode cleanup deleted the asset anyway"
            ;;
    esac
done

# The first age check fails closed the same way when find
# fails, or prints the eligible path and then fails, while
# the asset is still present.
for first_find_mode in fail print-fail; do
    mkdir -p "$work/firstfind-$first_find_mode" "$work/firstfindbin-$first_find_mode"
    cp "$out/manifest.json" "$work/firstfind-$first_find_mode/manifest.json"
    printf 'old\n' > "$work/firstfind-$first_find_mode/wallcron.eeeeeeeeeeeeeeee.wasm"
    touch -t 202001010000 "$work/firstfind-$first_find_mode/wallcron.eeeeeeeeeeeeeeee.wasm"
    case "$first_find_mode" in
        fail) printf '#!/bin/sh\nexit 1\n' > "$work/firstfindbin-$first_find_mode/find" ;;
        *) printf '#!/bin/sh\nprintf "%%s\\n" "$1"\nexit 1\n' > "$work/firstfindbin-$first_find_mode/find" ;;
    esac
    chmod +x "$work/firstfindbin-$first_find_mode/find"
    first_status=0
    first_output=$(PATH="$work/firstfindbin-$first_find_mode:$PATH" \
        "$script_dir/clean-wallcron-wasm.sh" "$work/firstfind-$first_find_mode" 7 2>&1) \
        || first_status=$?
    [ "$first_status" -ne 0 ] \
        || fail "cleanup succeeded when the first find $first_find_mode"
    case "$first_output" in
        *"could not check the age"*) ;;
        *) fail "first-find $first_find_mode was not the age diagnostic: $first_output" ;;
    esac
    [ -f "$work/firstfind-$first_find_mode/wallcron.eeeeeeeeeeeeeeee.wasm" ] \
        || fail "first-find $first_find_mode cleanup deleted the asset anyway"
done

# A directory name ending in a newline is a different
# directory from its sibling without one, and command
# substitution stripping trailing newlines must not resolve
# one to the other: cleanup deletes only from the requested
# directory, the build publishes only there, and a relative
# output directory resolves against a caller directory whose
# name ends in a newline. Filesystems that forbid newline in
# names (NTFS) skip the case.
newline_dir="$work/newline-wasm
"
if mkdir "$newline_dir" "$work/newline-wasm" 2> /dev/null \
    && [ -d "$newline_dir" ]; then
    for nl_target in "$newline_dir" "$work/newline-wasm"; do
        cp "$out/manifest.json" "$nl_target/manifest.json"
        printf 'old\n' > "$nl_target/wallcron.eeeeeeeeeeeeeeee.wasm"
        touch -t 202001010000 "$nl_target/wallcron.eeeeeeeeeeeeeeee.wasm"
    done
    "$script_dir/clean-wallcron-wasm.sh" "$newline_dir" 0 > /dev/null \
        || fail "cleanup failed on a trailing-newline directory"
    [ ! -e "$newline_dir/wallcron.eeeeeeeeeeeeeeee.wasm" ] \
        || fail "cleanup left the requested trailing-newline directory untouched"
    [ -f "$work/newline-wasm/wallcron.eeeeeeeeeeeeeeee.wasm" ] \
        || fail "cleanup deleted from the sibling of a trailing-newline directory"
    rm -f "$newline_dir/manifest.json"
    "$script_dir/build-wallcron-wasm.sh" "$newline_dir" > /dev/null \
        || fail "build failed on a trailing-newline directory"
    [ -f "$newline_dir/manifest.json" ] \
        || fail "build did not publish into the requested trailing-newline directory"
    cmp -s "$work/newline-wasm/manifest.json" "$out/manifest.json" \
        || fail "build published into the sibling of a trailing-newline directory"
    mkdir -p "$newline_dir/relative" "$work/newline-wasm/relative"
    cp "$out/manifest.json" "$newline_dir/relative/manifest.json"
    cp "$out/manifest.json" "$work/newline-wasm/relative/manifest.json"
    printf 'old\n' > "$newline_dir/relative/wallcron.eeeeeeeeeeeeeeee.wasm"
    printf 'old\n' > "$work/newline-wasm/relative/wallcron.eeeeeeeeeeeeeeee.wasm"
    (cd -- "$newline_dir" && "$script_dir/clean-wallcron-wasm.sh" relative 0 > /dev/null) \
        || fail "relative cleanup failed from a trailing-newline directory"
    [ ! -e "$newline_dir/relative/wallcron.eeeeeeeeeeeeeeee.wasm" ] \
        || fail "relative cleanup left the requested directory untouched"
    [ -f "$work/newline-wasm/relative/wallcron.eeeeeeeeeeeeeeee.wasm" ] \
        || fail "relative cleanup deleted from the sibling directory"
    rm -f "$newline_dir/relative/manifest.json"
    (cd -- "$newline_dir" && "$script_dir/build-wallcron-wasm.sh" relative > /dev/null) \
        || fail "relative build failed from a trailing-newline directory"
    [ -f "$newline_dir/relative/manifest.json" ] \
        || fail "relative build did not publish into the requested directory"
    cmp -s "$work/newline-wasm/relative/manifest.json" "$out/manifest.json" \
        || fail "relative build published into the sibling directory"
fi

# link -> real/sub, so link/../out is real/out, not the out
# beside link that a logical cd in canonicalization chose
# for build publication and cleanup deletion. Cover relative
# and absolute arguments (different construction branches),
# ../out from a cwd reached through link, and a spoofed PWD
# retained for shells that preserve it (dash and bash reset
# an inode-mismatched PWD at startup). The beside-link and
# decoy manifests use valid generated shape, so choosing
# either wrong target is detectable: the build overwrites
# its manifest and cleanup deletes its planted expired asset.
if [ "$symlink_supported" -eq 1 ]; then
    for dotdot_mode in relative absolute cwd-link pwd-spoof; do
        dotdot_base="$work/dotdot-$dotdot_mode"
        mkdir -p "$dotdot_base/real/sub" "$dotdot_base/out" \
            "$dotdot_base/decoy/out"
        ln -s "$dotdot_base/real/sub" "$dotdot_base/link"
        [ -L "$dotdot_base/link" ] \
            || fail "symlink probe passed but dotdot-$dotdot_mode link is no symlink"
        for dotdot_sibling in "$dotdot_base/out" "$dotdot_base/decoy/out"; do
            printf '{\n  "wallcronVersion": "v1.0.0",\n  "wasm": "/wasm/wallcron.aaaaaaaaaaaaaaaa.wasm",\n  "wasmExec": "/wasm/wasm_exec.aaaaaaaaaaaaaaaa.js"\n}\n' \
                > "$dotdot_sibling/manifest.json"
            printf 'expired\n' \
                > "$dotdot_sibling/wallcron.bbbbbbbbbbbbbbbb.wasm"
            touch -t 202001010000 \
                "$dotdot_sibling/wallcron.bbbbbbbbbbbbbbbb.wasm"
        done
        cp "$dotdot_base/out/manifest.json" \
            "$dotdot_base/sibling-manifest.before"
        case "$dotdot_mode" in
            relative)
                dotdot_cwd=$dotdot_base
                dotdot_arg=link/../out
                dotdot_pwd=$dotdot_base
                ;;
            absolute)
                dotdot_cwd=$work
                dotdot_arg=$dotdot_base/link/../out
                dotdot_pwd=$work
                ;;
            cwd-link)
                dotdot_cwd=$dotdot_base/link
                dotdot_arg=../out
                dotdot_pwd=$dotdot_base/link
                ;;
            pwd-spoof)
                dotdot_cwd=$dotdot_base
                dotdot_arg=link/../out
                dotdot_pwd=$dotdot_base/decoy
                ;;
        esac
        (cd -- "$dotdot_cwd" && PWD="$dotdot_pwd" \
            "$script_dir/build-wallcron-wasm.sh" "$dotdot_arg" > /dev/null) \
            || fail "dotdot $dotdot_mode build failed"
        [ -f "$dotdot_base/real/out/manifest.json" ] \
            || fail "dotdot $dotdot_mode build did not publish into real/out"
        cmp -s "$dotdot_base/out/manifest.json" \
            "$dotdot_base/sibling-manifest.before" \
            || fail "dotdot $dotdot_mode build published into the sibling out"
        cmp -s "$dotdot_base/decoy/out/manifest.json" \
            "$dotdot_base/sibling-manifest.before" \
            || fail "dotdot $dotdot_mode build published into the decoy out"
        printf 'expired\n' \
            > "$dotdot_base/real/out/wallcron.cccccccccccccccc.wasm"
        touch -t 202001010000 \
            "$dotdot_base/real/out/wallcron.cccccccccccccccc.wasm"
        (cd -- "$dotdot_cwd" && PWD="$dotdot_pwd" \
            "$script_dir/clean-wallcron-wasm.sh" "$dotdot_arg" 0 > /dev/null) \
            || fail "dotdot $dotdot_mode cleanup failed"
        [ ! -e "$dotdot_base/real/out/wallcron.cccccccccccccccc.wasm" ] \
            || fail "dotdot $dotdot_mode cleanup left real/out untouched"
        [ -f "$dotdot_base/out/wallcron.bbbbbbbbbbbbbbbb.wasm" ] \
            || fail "dotdot $dotdot_mode cleanup deleted from the sibling out"
        [ -f "$dotdot_base/decoy/out/wallcron.bbbbbbbbbbbbbbbb.wasm" ] \
            || fail "dotdot $dotdot_mode cleanup deleted from the decoy out"
    done

    # The same collapse in script self-resolution would select
    # the enclosing decoy tree: invoking through
    # link/../scripts/dashboard must act on the real tree.
    mkdir -p "$work/dotdot-tree/real/sub" \
        "$work/dotdot-tree/real/scripts/dashboard" \
        "$work/dotdot-tree/real/dashboard/public/wasm" \
        "$work/dotdot-tree/scripts/dashboard" \
        "$work/dotdot-tree/dashboard/public/wasm"
    ln -s real/sub "$work/dotdot-tree/link"
    [ -L "$work/dotdot-tree/link" ] \
        || fail "symlink probe passed but dotdot-tree link is no symlink"
    for dotdot_tree in "$work/dotdot-tree/real" "$work/dotdot-tree"; do
        cp "$script_dir/build-wallcron-wasm.sh" \
            "$script_dir/clean-wallcron-wasm.sh" \
            "$script_dir/wallcron-wasm-lock.sh" \
            "$dotdot_tree/scripts/dashboard/"
        printf '{\n  "wallcronVersion": "v1.0.0",\n  "wasm": "/wasm/wallcron.aaaaaaaaaaaaaaaa.wasm",\n  "wasmExec": "/wasm/wasm_exec.aaaaaaaaaaaaaaaa.js"\n}\n' \
            > "$dotdot_tree/dashboard/public/wasm/manifest.json"
        printf 'expired\n' \
            > "$dotdot_tree/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm"
        touch -t 202001010000 \
            "$dotdot_tree/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm"
    done
    cp "$work/dotdot-tree/dashboard/public/wasm/manifest.json" \
        "$work/dotdot-tree/sibling-manifest.before"
    (cd "$work/dotdot-tree" && \
        sh link/../scripts/dashboard/clean-wallcron-wasm.sh "" 0 > /dev/null) \
        || fail "cleanup invoked through symlink/../scripts failed"
    [ ! -e "$work/dotdot-tree/real/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm" ] \
        || fail "cleanup invoked through symlink/../scripts left the real tree untouched"
    [ -f "$work/dotdot-tree/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm" ] \
        || fail "cleanup invoked through symlink/../scripts deleted in the sibling tree"
    rm -f "$work/dotdot-tree/real/dashboard/public/wasm/manifest.json"
    (cd "$work/dotdot-tree" && \
        sh link/../scripts/dashboard/build-wallcron-wasm.sh > /dev/null) \
        || fail "build invoked through symlink/../scripts failed"
    [ -f "$work/dotdot-tree/real/dashboard/public/wasm/manifest.json" ] \
        || fail "build invoked through symlink/../scripts did not publish in the real tree"
    cmp -s "$work/dotdot-tree/dashboard/public/wasm/manifest.json" \
        "$work/dotdot-tree/sibling-manifest.before" \
        || fail "build invoked through symlink/../scripts published in the sibling tree"
fi

# A relative output directory from the root joins with one
# slash: "//name" is a UNC path under Git Bash/MSYS, which
# Linux execution would mask, so assert the constructed
# form in the diagnostic.
root_status=0
root_output=$(cd / && "$script_dir/clean-wallcron-wasm.sh" no-such-bundle-dir 2>&1) \
    || root_status=$?
[ "$root_status" -ne 0 ] \
    || fail "cleanup succeeded for a missing root-relative directory"
case "$root_output" in
    *"no bundle directory at /no-such-bundle-dir"*) ;;
    *) fail "root-relative join was not single-slash: $root_output" ;;
esac
(
    . "$script_dir/wallcron-wasm-lock.sh"
    _wasm_lock_path=/.wallcron-wasm.lock
    wasm_lock_parent_dir
    [ "$_wasm_lock_parent" = / ] || exit 1
    [ -d "$_wasm_lock_parent" ] || exit 1
    _wasm_lock_path=/no-such-bundle-dir/.wallcron-wasm.lock
    wasm_lock_parent_dir
    [ "$_wasm_lock_parent" = /no-such-bundle-dir ] || exit 1
) || fail "root lock parent is not the root directory"

# An empty or relative GOROOT fails before copying any
# runtime, with a diagnostic naming which.
if FAKE_GOROOT= "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
    fail "build succeeded with an empty GOROOT"
fi
goroot_status=0
goroot_output=$(FAKE_GOROOT=relative/go \
    "$script_dir/build-wallcron-wasm.sh" "$out" 2>&1) || goroot_status=$?
[ "$goroot_status" -ne 0 ] \
    || fail "build succeeded with a relative GOROOT"
case "$goroot_output" in
    *"returned a non-absolute path: relative/go"*) ;;
    *) fail "relative GOROOT was not the non-absolute diagnostic: $goroot_output" ;;
esac
cmp -s "$out/manifest.json" "$work/manifest.before-resolve" \
    || fail "empty-GOROOT build replaced the manifest"

# A go that prints the version or GOROOT and then fails, or
# prints GOROOT without its terminator, fails the build
# closed with the manifest untouched.
for go_failure in list env; do
    if FAKE_GO_FAIL_AFTER_PRINT=$go_failure \
        "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
        fail "build succeeded with go $go_failure failing after printing"
    fi
done
goroot_status=0
goroot_output=$(FAKE_GO_NO_TERMINATOR=env \
    "$script_dir/build-wallcron-wasm.sh" "$out" 2>&1) || goroot_status=$?
[ "$goroot_status" -ne 0 ] \
    || fail "build succeeded with GOROOT missing its terminator"
case "$goroot_output" in
    *"go env GOROOT failed"*) ;;
    *) fail "unterminated GOROOT was not the GOROOT diagnostic: $goroot_output" ;;
esac
cmp -s "$out/manifest.json" "$work/manifest.before-resolve" \
    || fail "producer-failure builds replaced the manifest"
# A Windows GOROOT from a native Go under Git Bash is not
# rejected as empty: it reaches the runtime file check.
goroot_status=0
goroot_output=$(FAKE_GOROOT='C:\\Go' \
    "$script_dir/build-wallcron-wasm.sh" "$out" 2>&1) || goroot_status=$?
[ "$goroot_status" -ne 0 ] \
    || fail "build succeeded with a nonexistent Windows GOROOT"
case "$goroot_output" in
    *"is not a regular file"*) ;;
    *) fail "Windows GOROOT was rejected before the file check: $goroot_output" ;;
esac
if command -v sha256sum > /dev/null 2>&1; then
    mkdir -p "$work/shabin"
    printf '#!/bin/sh\necho "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  -"\nexit 1\n' \
        > "$work/shabin/sha256sum"
    chmod +x "$work/shabin/sha256sum"
    if PATH="$work/shabin:$PATH" "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
        fail "build succeeded with a sha256sum that failed after printing"
    fi
    cmp -s "$out/manifest.json" "$work/manifest.before-resolve" \
        || fail "failed-hash build replaced the manifest"
fi

# A lock parent that does not exist fails fast with the
# create diagnostic instead of waiting out the timeout.
missing_status=0
missing_output=$(WALLCRON_WASM_LOCK_TIMEOUT_SECONDS=30 sh -c '
    . "$1/wallcron-wasm-lock.sh"
    wasm_lock_acquire "$2" missing-test
' sh "$script_dir" "$work/no-such-dir" 2>&1) || missing_status=$?
[ "$missing_status" -ne 0 ] \
    || fail "lock acquisition succeeded with a missing parent directory"
case "$missing_output" in
    *"could not create the bundle lock"*) ;;
    *) fail "missing-parent lock failure was not the create diagnostic: $missing_output" ;;
esac

if WALLCRON_WASM_LOCK_TIMEOUT_SECONDS=99999999999999999999999 \
    "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
    fail "build accepted an absurd lock timeout"
fi

# A file planted at the predictable temporary path is refused
# rather than followed, overwritten or published as the asset,
# and the refusal leaves it exactly as found. The regular-file
# case runs everywhere; the symlink case runs where ln -s really
# creates one (see the probe above), since default Git Bash
# copies instead and would only retest the regular-file path
# under a symlink name.
plant_at_tmp() {
    # $1: regular or symlink
    printf 'target\n' > "$work/tmp-target"
    rm -f "$work/build-pid"
    # Temporary names carry a random component; a constant
    # fake od makes the name predictable for planting.
    mkdir -p "$work/plantodbin"
    printf '#!/bin/sh\nprintf " 00 11 22 33 44 55 66 77\\n"\n' > "$work/plantodbin/od"
    chmod +x "$work/plantodbin/od"
    PATH="$work/plantodbin:$PATH" sh -c 'printf %s $$ > "$1"; sleep 3; exec "$2" "$3"' sh \
        "$work/build-pid" "$script_dir/build-wallcron-wasm.sh" "$out" \
        > /dev/null 2>&1 &
    plant_pid=$!
    attempts=0
    while [ ! -s "$work/build-pid" ]; do
        attempts=$((attempts + 1))
        [ "$attempts" -lt 300 ] || fail "planted-$1 build never started"
        sleep 0.1
    done
    planted="$out/.wallcron.wasm.tmp.$(cat "$work/build-pid").0011223344556677"
    if [ "$1" = symlink ]; then
        ln -s "$work/tmp-target" "$planted"
        [ -L "$planted" ] || fail "symlink probe passed but planting created no symlink"
    else
        printf 'planted\n' > "$planted"
    fi
    if wait "$plant_pid"; then
        fail "build succeeded through a planted temporary $1"
    fi
    [ "$(cat "$work/tmp-target")" = "target" ] \
        || fail "build wrote through the planted temporary $1"
    if [ "$1" = symlink ]; then
        [ -L "$planted" ] \
            || fail "refused build deleted the planted temporary symlink"
    else
        [ -f "$planted" ] && [ ! -L "$planted" ] \
            || fail "refused build deleted the planted temporary file"
        [ "$(cat "$planted")" = "planted" ] \
            || fail "refused build overwrote the planted temporary file"
    fi
    rm -f "$planted"
}
plant_at_tmp regular
if [ "$symlink_supported" -eq 1 ]; then
    plant_at_tmp symlink
else
    echo "build-wallcron-wasm.test: note: no real symlink support here, planted-symlink case skipped (on Windows run with MSYS=winsymlinks:sys)"
fi

# Lock ownership read failures fail closed in both scripts: a
# read that fails without output must not look like a mismatch
# that reports success with the lock left behind, and a read that
# prints the expected token and then fails must not release a
# lock whose ownership was never verified. Either way the exit
# is nonzero and the lock stays for a human to inspect.
mkdir -p "$work/catbin"
cat > "$work/catbin/cat" <<'FAKE_CAT'
#!/bin/sh
case "$1" in
    */.wallcron-wasm.lock)
        if [ "$CAT_FAIL_MODE" = token ]; then
            "$REAL_CAT" "$1"
        fi
        exit 1
        ;;
esac
exec "$REAL_CAT" "$@"
FAKE_CAT
chmod +x "$work/catbin/cat"
for mode in empty token; do
    if CAT_FAIL_MODE=$mode PATH="$work/catbin:$PATH" \
        "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
        fail "build reported success when the lock owner read failed ($mode)"
    fi
    [ -f "$out/.wallcron-wasm.lock" ] \
        || fail "build released an unverified lock ($mode owner read)"
    rm -f "$out/.wallcron-wasm.lock"
    if CAT_FAIL_MODE=$mode PATH="$work/catbin:$PATH" \
        "$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
        fail "cleanup reported success when the lock owner read failed ($mode)"
    fi
    [ -f "$out/.wallcron-wasm.lock" ] \
        || fail "cleanup released an unverified lock ($mode owner read)"
    rm -f "$out/.wallcron-wasm.lock"
done
# Recovery once the read failure is gone.
"$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null \
    || fail "build did not recover after lock owner read failures"

# Release semantics directly: a token that is no longer ours and
# a lock file replaced by a directory both refuse and leave the
# path untouched, while a lock file already gone releases
# cleanly. The handoff case is the regression the single-file
# lock exists for: a rival claiming the instant the holder
# removes the file cannot turn the holder's release into a
# failure, because removal is the release's last step.
(
    . "$script_dir/wallcron-wasm-lock.sh"
    wasm_lock_acquire "$out" lock-unit-test
    printf 'someone-else\n' > "$out/.wallcron-wasm.lock"
    if wasm_lock_release; then
        echo "release succeeded with a foreign owner token" >&2
        exit 1
    fi
    [ -f "$out/.wallcron-wasm.lock" ] || exit 1
    rm -f "$out/.wallcron-wasm.lock"
    wasm_lock_acquire "$out" lock-unit-test
    rm -f "$out/.wallcron-wasm.lock"
    mkdir "$out/.wallcron-wasm.lock"
    if wasm_lock_release; then
        echo "release succeeded with a directory at the lock path" >&2
        exit 1
    fi
    [ -d "$out/.wallcron-wasm.lock" ] || exit 1
    rmdir "$out/.wallcron-wasm.lock"
    # The owner content must be exactly the token and its
    # terminator: an extra blank line, or no terminator,
    # refuses release and leaves the file untouched.
    wasm_lock_acquire "$out" lock-unit-test
    printf '%s\n\n' "$wasm_lock_token" > "$out/.wallcron-wasm.lock"
    if wasm_lock_release; then
        echo "release succeeded with a blank line after the owner token" >&2
        exit 1
    fi
    [ -f "$out/.wallcron-wasm.lock" ] || exit 1
    rm -f "$out/.wallcron-wasm.lock"
    wasm_lock_acquire "$out" lock-unit-test
    printf '%s' "$wasm_lock_token" > "$out/.wallcron-wasm.lock"
    if wasm_lock_release; then
        echo "release succeeded with no terminator after the owner token" >&2
        exit 1
    fi
    [ -f "$out/.wallcron-wasm.lock" ] || exit 1
    rm -f "$out/.wallcron-wasm.lock"
    wasm_lock_acquire "$out" lock-unit-test
    rm -f "$out/.wallcron-wasm.lock"
    wasm_lock_release || exit 1
) || fail "lock release semantics are wrong"
(
    . "$script_dir/wallcron-wasm-lock.sh"
    wasm_lock_acquire "$out" lock-handoff-test
    (
        . "$script_dir/wallcron-wasm-lock.sh"
        wasm_lock_acquire "$out" lock-handoff-rival || exit 1
        wasm_lock_release || exit 1
    ) &
    rival_pid=$!
    sleep 1
    wasm_lock_release || exit 1
    wait "$rival_pid" || exit 1
) || fail "lock release handoff to a waiting rival failed"
[ ! -e "$out/.wallcron-wasm.lock" ] \
    || fail "lock handoff left the lock behind"

# The runtime is staged before it is hashed, so a toolchain
# replacement landing during the copy cannot publish different
# bytes under an existing immutable name. The fake cp rewrites
# the GOROOT runtime first and then copies, forcing exactly the
# interleaving that used to hash the old bytes and publish the
# new ones under the old name.
real_cp=$(command -v cp)
case "$real_cp" in /*) ;; *) real_cp=$(pwd -P)/$real_cp ;; esac
export REAL_CP=$real_cp
mkdir -p "$work/cpbin"
cat > "$work/cpbin/cp" <<'FAKE_CP'
#!/bin/sh
case "$1" in
    */lib/wasm/wasm_exec.js)
        printf '%s\n' "${CP_REPLACEMENT:-replaced wasm_exec}" > "$1"
        ;;
esac
exec "$REAL_CP" "$@"
FAKE_CP
chmod +x "$work/cpbin/cp"
printf 'original wasm_exec\n' > "$work/goroot/lib/wasm/wasm_exec.js"
"$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null
exec_before=$(grep -o 'wasm_exec\.[0-9a-f]*\.js' "$out/manifest.json")
if PATH="$work/cpbin:$PATH" "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
    :
else
    fail "build failed when the toolchain runtime changed during staging"
fi
exec_after=$(grep -o 'wasm_exec\.[0-9a-f]*\.js' "$out/manifest.json")
[ "$exec_after" != "$exec_before" ] \
    || fail "replaced runtime kept the previous immutable asset name"
[ "$(cat "$out/$exec_after")" = "replaced wasm_exec" ] \
    || fail "published runtime is not the staged bytes"
[ "$(cat "$out/$exec_before")" = "original wasm_exec" ] \
    || fail "previously referenced runtime was corrupted in place"
# The published name is the staged content's hash prefix.
if command -v sha256sum > /dev/null 2>&1; then
    exec_digest=$(sha256sum < "$out/$exec_after")
else
    exec_digest=$(shasum -a 256 < "$out/$exec_after")
fi
case "$exec_after" in
    "wasm_exec.$(printf '%.16s' "$exec_digest").js") ;;
    *) fail "published runtime name does not match its content hash" ;;
esac

# Same interleaving with the manifest rename failing afterwards:
# the previous manifest still names the previous runtime, whose
# bytes must be untouched, and the build reports failure.
real_mv=$(command -v mv)
case "$real_mv" in /*) ;; *) real_mv=$(pwd -P)/$real_mv ;; esac
export REAL_MV=$real_mv
mkdir -p "$work/mvbin"
cat > "$work/mvbin/mv" <<'FAKE_MV'
#!/bin/sh
case "$2" in
    */manifest.json) exit 1 ;;
esac
exec "$REAL_MV" "$@"
FAKE_MV
chmod +x "$work/mvbin/mv"
cp "$out/manifest.json" "$work/manifest.mvfail"
exec_current=$(grep -o 'wasm_exec\.[0-9a-f]*\.js' "$out/manifest.json")
# The source starts as the currently referenced content, so on
# the old hash-then-copy sequence it hashes to the referenced
# asset name and the copy's replacement bytes are renamed over
# that referenced file before the manifest rename fails. With
# staging first, the replacement hashes to its own name and the
# referenced runtime is never touched.
printf 'replaced wasm_exec\n' > "$work/goroot/lib/wasm/wasm_exec.js"
if CP_REPLACEMENT='third wasm_exec' PATH="$work/mvbin:$work/cpbin:$PATH" \
    "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
    fail "build reported success when the manifest rename failed"
fi
cmp -s "$out/manifest.json" "$work/manifest.mvfail" \
    || fail "failed manifest rename replaced the manifest"
[ "$(cat "$out/$exec_current")" = "replaced wasm_exec" ] \
    || fail "manifest rename failure corrupted the referenced runtime"
[ ! -e "$out/.wallcron-wasm.lock" ] \
    || fail "failed build left the bundle lock behind"
# Restore a known runtime for any later case.
printf 'fake wasm_exec\n' > "$work/goroot/lib/wasm/wasm_exec.js"
"$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null \
    || fail "build did not recover after the manifest rename failure"

# An absurd retention window is rejected like an absurd lock
# timeout, instead of depending on find saturating or erroring.
if "$script_dir/clean-wallcron-wasm.sh" "$out" 99999999999999999999999 > /dev/null 2>&1; then
    fail "cleanup accepted an absurd retention window"
fi

# An exported CDPATH must not redirect either script into
# another checkout. Both scripts resolve their own directory
# physically and change to the repository root through that
# absolute path; invoked by relative path without ./, the old
# relative cd honoured CDPATH and published or deleted in the
# alternate tree. Disposable intended and alternate checkouts
# prove which tree each script acted on.
for tree in intended alternate; do
    mkdir -p "$work/$tree/scripts/dashboard" "$work/$tree/dashboard/public/wasm"
    cp "$script_dir/build-wallcron-wasm.sh" "$script_dir/clean-wallcron-wasm.sh" \
        "$script_dir/wallcron-wasm-lock.sh" "$work/$tree/scripts/dashboard/"
    printf '{\n  "wallcronVersion": "v1.0.0",\n  "wasm": "/wasm/wallcron.aaaaaaaaaaaaaaaa.wasm",\n  "wasmExec": "/wasm/wasm_exec.aaaaaaaaaaaaaaaa.js"\n}\n' \
        > "$work/$tree/dashboard/public/wasm/manifest.json"
    printf 'referenced\n' > "$work/$tree/dashboard/public/wasm/wallcron.aaaaaaaaaaaaaaaa.wasm"
    printf 'expired\n' > "$work/$tree/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm"
    touch -t 202001010000 "$work/$tree/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm"
done
(cd "$work/intended" && CDPATH="$work/alternate" \
    sh scripts/dashboard/clean-wallcron-wasm.sh > /dev/null) \
    || fail "cleanup failed under an exported CDPATH"
[ ! -e "$work/intended/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm" ] \
    || fail "cleanup under CDPATH did not clean the intended checkout"
[ -f "$work/alternate/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm" ] \
    || fail "cleanup under CDPATH deleted in the alternate checkout"
rm -f "$work/intended/dashboard/public/wasm/manifest.json"
(cd "$work/intended" && CDPATH="$work/alternate" \
    sh scripts/dashboard/build-wallcron-wasm.sh > /dev/null) \
    || fail "build failed under an exported CDPATH"
[ -f "$work/intended/dashboard/public/wasm/manifest.json" ] \
    || fail "build under CDPATH did not publish in the intended checkout"
grep -q 'wallcron.aaaaaaaaaaaaaaaa.wasm' \
    "$work/alternate/dashboard/public/wasm/manifest.json" \
    || fail "build under CDPATH published in the alternate checkout"

# A signal during a lock ownership transition must not strand
# the lock. Acquisition: the fake date signals the script while
# the token is generated, before anything is claimed, so the
# exit owns nothing. Normal release: the fake cat signals during
# the ownership read, after ownership state was cleared for the
# exit handler, and the deferred transition finishes the
# release. Either way the exit status is the signal's and no
# lock remains. Build and cleanup, both transitions. Under
# bash-as-sh the acquisition cases also cover the Git Bash
# hazard of a signal during token generation: each command
# substitution is its own assignment, so the trap is honoured
# with the signal status instead of a shell error.
mkdir -p "$work/sigbin"
cat > "$work/sigbin/date" <<'FAKE_DATE'
#!/bin/sh
if [ ! -e "$SIGNAL_MARKER" ]; then
    touch "$SIGNAL_MARKER"
    while [ ! -e "$SIGNAL_RELEASE" ]; do sleep 0.1; done
fi
echo 1700000000
FAKE_DATE
cat > "$work/sigbin/cat" <<'FAKE_SIGNAL_CAT'
#!/bin/sh
case "$1" in
    */.wallcron-wasm.lock)
        if [ ! -e "$SIGNAL_MARKER" ]; then
            touch "$SIGNAL_MARKER"
            while [ ! -e "$SIGNAL_RELEASE" ]; do sleep 0.1; done
        fi
        ;;
esac
exec "$REAL_CAT" "$@"
FAKE_SIGNAL_CAT
chmod +x "$work/sigbin/date" "$work/sigbin/cat"

signal_transition_case() {
    # $1 build|clean, $2 acquire|release, $3 signal, $4 status
    sig_out="$work/sig-$1-$2-$3"
    mkdir -p "$sig_out"
    "$script_dir/build-wallcron-wasm.sh" "$sig_out" > /dev/null
    cp "$sig_out/manifest.json" "$work/sig-manifest.before"
    printf 'expired\n' > "$sig_out/wallcron.ffffffffffffffff.wasm"
    touch -t 202001010000 "$sig_out/wallcron.ffffffffffffffff.wasm"
    rm -f "$work/signal-fired" "$work/signal-release"
    # Acquisition signals through date, release through cat;
    # each fake is inert outside its transition.
    if [ "$2" = acquire ]; then
        # Keep cat real so only acquisition can signal: the
        # release read must not fire a second signal.
        mkdir -p "$work/sigdatebin"
        cp "$work/sigbin/date" "$work/sigdatebin/date"
        sig_path="$work/sigdatebin:$PATH"
    else
        mkdir -p "$work/sigcatbin"
        cp "$work/sigbin/cat" "$work/sigcatbin/cat"
        sig_path="$work/sigcatbin:$PATH"
    fi
    if [ "$3" = PIPE ] && [ -z "$pipe_launcher" ]; then
        echo "build-wallcron-wasm.test: note: no python3 to reset SIGPIPE, $1 $2 PIPE case skipped"
        return 0
    fi
    if [ "$1" = build ]; then
        sig_script="$script_dir/build-wallcron-wasm.sh"
    else
        sig_script="$script_dir/clean-wallcron-wasm.sh"
    fi
    if [ "$3" = PIPE ]; then
        SIGNAL_MARKER="$work/signal-fired" SIGNAL_RELEASE="$work/signal-release" PATH="$sig_path" \
            "$pipe_launcher" "$sig_script" "$sig_out" \
            > /dev/null 2>&1 &
    else
        SIGNAL_MARKER="$work/signal-fired" SIGNAL_RELEASE="$work/signal-release" PATH="$sig_path" \
            "$sig_script" "$sig_out" \
            > /dev/null 2>&1 &
    fi
    signal_pid=$!
    attempts=0
    while [ ! -e "$work/signal-fired" ]; do
        attempts=$((attempts + 1))
        [ "$attempts" -lt 300 ] || fail "$1 $2 signal case never fired ($3)"
        sleep 0.1
    done
    kill -"$3" "$signal_pid"
    touch "$work/signal-release"
    signal_status=0
    wait "$signal_pid" || signal_status=$?
    [ "$signal_status" -eq "$4" ] \
        || fail "$1 $2 $3 exit status was $signal_status, want $4"
    [ ! -e "$sig_out/.wallcron-wasm.lock" ] \
        || fail "$1 $2 $3 stranded the bundle lock"
    if [ "$2" = acquire ]; then
        # The signal is honoured before any publication or
        # deletion under the newly acquired lock.
        cmp -s "$sig_out/manifest.json" "$work/sig-manifest.before" \
            || fail "$1 acquisition $3 changed the manifest"
        [ -f "$sig_out/wallcron.ffffffffffffffff.wasm" ] \
            || fail "$1 acquisition $3 deleted an asset"
    elif [ "$1" = clean ]; then
        [ ! -e "$sig_out/wallcron.ffffffffffffffff.wasm" ] \
            || fail "cleanup release $3 did not finish its deletion"
    fi
}
signal_transition_case build acquire TERM 143
signal_transition_case clean acquire TERM 143
signal_transition_case build release TERM 143
signal_transition_case clean release TERM 143
signal_transition_case build acquire HUP 129
signal_transition_case clean release HUP 129
# INT and QUIT share the same deferral path; they cannot be
# exercised here because a background job in a non-interactive
# shell inherits both ignored, so the script could never trap
# them.

# Audit regressions: argument validation, retention 0, strict
# umask modes, version shape, symlinked invocation, planted
# owner, lock symlink, and PIPE during a transition.
if "$script_dir/build-wallcron-wasm.sh" "$out" extra > /dev/null 2>&1; then
    fail "build accepted an extra argument"
fi
if "$script_dir/clean-wallcron-wasm.sh" "$out" 7 extra > /dev/null 2>&1; then
    fail "cleanup accepted an extra argument"
fi
mkdir -p "$work/argcheck"
(cd "$work/argcheck" && "$script_dir/build-wallcron-wasm.sh" --help > /dev/null 2>&1) \
    && fail "build treated --help as an output directory"
[ ! -e "$work/argcheck/--help" ] || fail "build created a --help directory"

printf 'fresh\n' > "$out/wallcron.1234567890abcdef.wasm"
"$script_dir/clean-wallcron-wasm.sh" "$out" 0 > /dev/null
[ ! -e "$out/wallcron.1234567890abcdef.wasm" ] \
    || fail "retention 0 kept a fresh unreferenced asset"

(umask 077; "$script_dir/build-wallcron-wasm.sh" "$work/umaskout" > /dev/null)
case "$(ls -ld "$work/umaskout")" in
    drwxr-xr-x*) ;;
    *) fail "created output directory inherited a strict umask" ;;
esac
for published in "$work/umaskout/manifest.json" "$work/umaskout"/wallcron.*.wasm "$work/umaskout"/wasm_exec.*.js; do
    case "$(ls -l "$published")" in
        -rw-r--r--*) ;;
        *) fail "published file inherited a strict umask: $published" ;;
    esac
done

for bad_version in v1.2.3.4 v1a.2.3 1.2.3 v1.2; do
    if FAKE_VERSION=$bad_version "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
        fail "build accepted version shape $bad_version"
    fi
done
FAKE_VERSION=v1.2.3-rc.1+build.5 "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null \
    || fail "build rejected a valid prerelease version"
"$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null \
    || fail "cleanup refused the prerelease-version manifest"
"$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null

if [ "$symlink_supported" -eq 1 ]; then
    ln -s "$script_dir" "$work/dashlink"
    mkdir -p "$work/linkout"
    "$work/dashlink/build-wallcron-wasm.sh" "$work/linkout" > /dev/null \
        || fail "build through a symlinked script directory failed"
    [ -f "$work/linkout/manifest.json" ] \
        || fail "build through a symlinked script directory published nothing"
    ln -s "$script_dir/build-wallcron-wasm.sh" "$work/build-link.sh"
    mkdir -p "$work/linkout2"
    "$work/build-link.sh" "$work/linkout2" > /dev/null \
        || fail "build through a symlinked script file failed"
    [ -f "$work/linkout2/manifest.json" ] \
        || fail "build through a symlinked script file published nothing"
    # A script symlink inside a directory named "-" resolves
    # literally, not through cd's OLDPWD shorthand.
    mkdir -p "$work/-/dashreal/scripts/dashboard" "$work/dashout"
    cp "$script_dir/clean-wallcron-wasm.sh" "$script_dir/wallcron-wasm-lock.sh" \
        "$work/-/dashreal/scripts/dashboard/"
    cp "$out/manifest.json" "$work/dashout/manifest.json"
    ln -s dashreal/scripts/dashboard/clean-wallcron-wasm.sh "$work/-/clean-link.sh"
    (cd -- "$work" && OLDPWD=/ sh -- -/clean-link.sh "$work/dashout" > /dev/null) \
        || fail "cleanup through a symlink in a dash directory failed"
    # A symlinked lock path fails fast, not after the timeout.
    ln -s "$work" "$out/.wallcron-wasm.lock"
    lock_start=$(date +%s)
    if WALLCRON_WASM_LOCK_TIMEOUT_SECONDS=30 \
        "$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
        fail "cleanup accepted a symlinked lock path"
    fi
    [ $(( $(date +%s) - lock_start )) -lt 10 ] \
        || fail "symlinked lock path waited instead of failing fast"
    rm -f "$out/.wallcron-wasm.lock"
fi

# A symlink planted at the lock path while the token is being
# generated is refused by the exclusive claim: the target is
# never truncated and the plant is left in place. The fake date
# pauses acquisition before the claim so the plant lands first.
printf 'victim\n' > "$work/owner-victim"
rm -f "$work/signal-fired" "$work/signal-release"
SIGNAL_MARKER="$work/signal-fired" SIGNAL_RELEASE="$work/signal-release" PATH="$work/sigdatebin:$PATH" \
    "$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null 2>&1 &
plant_pid=$!
attempts=0
while [ ! -e "$work/signal-fired" ]; do
    attempts=$((attempts + 1))
    [ "$attempts" -lt 300 ] || fail "lock-plant cleanup never reached token generation"
    sleep 0.1
done
if [ "$symlink_supported" -eq 1 ]; then
    ln -s "$work/owner-victim" "$out/.wallcron-wasm.lock"
fi
touch "$work/signal-release"
if wait "$plant_pid"; then
    [ "$symlink_supported" -eq 0 ] \
        || fail "cleanup succeeded through a planted lock symlink"
fi
[ "$(cat "$work/owner-victim")" = "victim" ] \
    || fail "planted lock symlink target was truncated"
if [ "$symlink_supported" -eq 1 ]; then
    [ -L "$out/.wallcron-wasm.lock" ] \
        || fail "planted lock symlink was deleted"
fi
rm -f "$out/.wallcron-wasm.lock"

signal_transition_case build acquire PIPE 141
signal_transition_case clean release PIPE 141

# Bare-name invocation from inside a checkout resolves to that
# checkout, not another copy earlier in PATH.
printf 'expired\n' > "$work/intended/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm"
touch -t 202001010000 "$work/intended/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm"
(cd "$work/intended/scripts/dashboard" && \
    PATH="$work/alternate/scripts/dashboard:$PATH" \
    sh clean-wallcron-wasm.sh > /dev/null) \
    || fail "bare-name cleanup failed"
[ ! -e "$work/intended/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm" ] \
    || fail "bare-name cleanup did not clean its own checkout"
[ -f "$work/alternate/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm" ] \
    || fail "bare-name cleanup deleted in the PATH checkout"

if [ -n "$pipe_launcher" ]; then
    # PIPE after a transition, and while waiting on a contended
    # lock, exits 141 promptly instead of being recorded and
    # erased by the next transition.
    printf 'rival-owner\n' > "$out/.wallcron-wasm.lock"
    mkdir -p "$work/waitsleepbin"
    cat > "$work/waitsleepbin/sleep" <<'WAIT_SLEEP'
#!/bin/sh
touch "$LOCK_WAIT_MARKER"
exec /bin/sleep "$@"
WAIT_SLEEP
    chmod +x "$work/waitsleepbin/sleep"
    rm -f "$work/lock-waiting"
    LOCK_WAIT_MARKER=$work/lock-waiting
    export LOCK_WAIT_MARKER
    WALLCRON_WASM_LOCK_TIMEOUT_SECONDS=15 \
        PATH="$work/waitsleepbin:$PATH" \
        "$pipe_launcher" "$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null 2>&1 &
    pipe_pid=$!
    attempts=0
    while [ ! -e "$work/lock-waiting" ]; do
        attempts=$((attempts + 1))
        [ "$attempts" -lt 300 ] || fail "cleanup never reached the lock wait"
        sleep 0.1
    done
    kill -PIPE "$pipe_pid"
    pipe_status=0
    wait "$pipe_pid" || pipe_status=$?
    rm -f "$out/.wallcron-wasm.lock"
    [ "$pipe_status" -eq 141 ] \
        || fail "PIPE while waiting for the lock exited $pipe_status, want 141"
    printf 'expired\n' > "$work/sigout/wallcron.ffffffffffffffff.wasm"
    touch -t 202001010000 "$work/sigout/wallcron.ffffffffffffffff.wasm"
    rm -f "$work/cleanup-signalled"
    SLOW_RM_TARGET=wallcron.ffffffffffffffff.wasm \
        SLOW_RM_MARKER="$work/cleanup-signalled" \
        PATH="$work/slowbin:$PATH" \
        "$pipe_launcher" "$script_dir/clean-wallcron-wasm.sh" "$work/sigout" > /dev/null 2>&1 &
    pipe_pid=$!
    attempts=0
    while [ ! -e "$work/cleanup-signalled" ]; do
        attempts=$((attempts + 1))
        [ "$attempts" -lt 300 ] || fail "cleanup never reached the post-transition PIPE asset"
        sleep 0.1
    done
    kill -PIPE "$pipe_pid"
    pipe_status=0
    wait "$pipe_pid" || pipe_status=$?
    [ "$pipe_status" -eq 141 ] \
        || fail "post-transition PIPE exited $pipe_status, want 141"
    [ ! -e "$work/sigout/.wallcron-wasm.lock" ] \
        || fail "post-transition PIPE stranded the lock"

else
    echo "build-wallcron-wasm.test: note: no python3 to reset SIGPIPE, PIPE lock cases skipped"
fi

# Group delivery: the transition child receives the signal too.
# It runs with the deferred signals ignored, so it completes,
# the parent honours the recorded signal, and no lock remains.
if command -v setsid > /dev/null 2>&1; then
    mkdir -p "$work/groupbin"
    cat > "$work/groupbin/cat" <<'GROUP_CAT'
#!/bin/sh
case "$1" in
    */.wallcron-wasm.lock)
        touch "$SIGNAL_MARKER"
        while [ ! -e "$SIGNAL_RELEASE" ]; do sleep 0.1; done
        ;;
esac
exec "$REAL_CAT" "$@"
GROUP_CAT
    chmod +x "$work/groupbin/cat"
    rm -f "$work/signal-fired" "$work/signal-release"
    SIGNAL_MARKER="$work/signal-fired" SIGNAL_RELEASE="$work/signal-release" \
        PATH="$work/groupbin:$PATH" \
        setsid "$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null 2>&1 &
    group_pid=$!
    attempts=0
    while [ ! -e "$work/signal-fired" ]; do
        attempts=$((attempts + 1))
        [ "$attempts" -lt 300 ] || fail "group TERM case never reached the owner read"
        sleep 0.1
    done
    kill -TERM "-$group_pid"
    touch "$work/signal-release"
    group_status=0
    wait "$group_pid" || group_status=$?
    [ "$group_status" -eq 143 ] \
        || fail "group TERM during release exited $group_status, want 143"
    [ ! -e "$out/.wallcron-wasm.lock" ] \
        || fail "group TERM during release stranded the lock"
fi

# Exported BASHOPTS and SHELLOPTS must not steer either script
# under bash-as-sh: failglob on a no-match directory, nocasematch
# deleting an uppercase non-asset, noglob skipping deletion,
# noclobber failing the manifest write.
bash_as_sh=
bash_path=$(command -v bash 2> /dev/null || true)
case "$bash_path" in
    /*) ;;
    ?*) bash_path=$(pwd -P)/$bash_path ;;
esac
if [ -n "$bash_path" ] && [ -x "$bash_path" ]; then
    ln -s "$bash_path" "$work/sh" 2> /dev/null || true
    [ -x "$work/sh" ] || { rm -f "$work/sh"; cp "$bash_path" "$work/sh" 2> /dev/null && chmod +x "$work/sh"; } || true
    [ -x "$work/sh" ] && bash_as_sh=$work/sh
fi
if [ -n "$bash_as_sh" ]; then
    mkdir -p "$work/nomatch"
    printf '{\n  "wallcronVersion": "v1.0.0",\n  "wasm": "/wasm/wallcron.aaaaaaaaaaaaaaaa.wasm",\n  "wasmExec": "/wasm/wasm_exec.aaaaaaaaaaaaaaaa.js"\n}\n' \
        > "$work/nomatch/manifest.json"
    env BASHOPTS=failglob "$bash_as_sh" "$script_dir/clean-wallcron-wasm.sh" "$work/nomatch" > /dev/null \
        || fail "cleanup failed under exported BASHOPTS=failglob"
    printf 'keep\n' > "$work/nomatch/wallcron.EEEEEEEEEEEEEEEE.wasm"
    touch -t 202001010000 "$work/nomatch/wallcron.EEEEEEEEEEEEEEEE.wasm"
    env BASHOPTS=nocasematch "$bash_as_sh" "$script_dir/clean-wallcron-wasm.sh" "$work/nomatch" > /dev/null \
        || fail "cleanup failed under exported BASHOPTS=nocasematch"
    [ -f "$work/nomatch/wallcron.EEEEEEEEEEEEEEEE.wasm" ] \
        || fail "nocasematch cleanup deleted an uppercase non-asset"
    printf 'expired\n' > "$work/nomatch/wallcron.bbbbbbbbbbbbbbbb.wasm"
    touch -t 202001010000 "$work/nomatch/wallcron.bbbbbbbbbbbbbbbb.wasm"
    env SHELLOPTS=noglob "$bash_as_sh" "$script_dir/clean-wallcron-wasm.sh" "$work/nomatch" > /dev/null \
        || fail "cleanup failed under exported SHELLOPTS=noglob"
    [ ! -e "$work/nomatch/wallcron.bbbbbbbbbbbbbbbb.wasm" ] \
        || fail "noglob cleanup skipped an expired asset"
    env SHELLOPTS=noclobber "$bash_as_sh" "$script_dir/build-wallcron-wasm.sh" "$work/nomatch" > /dev/null \
        || fail "build failed under exported SHELLOPTS=noclobber"
    BASH_VERSION=5.2 sh "$script_dir/clean-wallcron-wasm.sh" "$work/nomatch" > /dev/null \
        || fail "cleanup failed under an exported BASH_VERSION in dash"
fi

# Nested deferral: an inner end must not restore exit traps or
# erase a signal recorded inside the outer transition.
(
    . "$script_dir/wallcron-wasm-lock.sh"
    trap 'exit 143' TERM
    wasm_lock_defer_signals=1
    wasm_lock_defer_begin
    wasm_lock_defer_begin
    wasm_lock_pending_signal=143
    wasm_lock_defer_end
    [ "$wasm_lock_pending_signal" -eq 143 ] || exit 1
    touch "$work/nested-deferral-reached"
    wasm_lock_defer_end
    exit 0
 ) || nested_status=$?
nested_status=${nested_status:-0}
[ "$nested_status" -eq 143 ] \
    || fail "nested deferral exited $nested_status, want 143"
[ -e "$work/nested-deferral-reached" ] \
    || fail "inner deferral end exited before the outer end"

# Combined symlinked directory of different depth plus a
# relative symlinked script file resolves to its own checkout.
if [ "$symlink_supported" -eq 1 ]; then
    mkdir -p "$work/combo/a/b/c" "$work/combo/real/scripts/dashboard" \
        "$work/combo/other/scripts/dashboard" \
        "$work/combo/other/dashboard/public/wasm"
    cp "$script_dir/clean-wallcron-wasm.sh" "$script_dir/wallcron-wasm-lock.sh" \
        "$work/combo/other/scripts/dashboard/"
    printf '{\n  "wallcronVersion": "v1.0.0",\n  "wasm": "/wasm/wallcron.aaaaaaaaaaaaaaaa.wasm",\n  "wasmExec": "/wasm/wasm_exec.aaaaaaaaaaaaaaaa.js"\n}\n' \
        > "$work/combo/other/dashboard/public/wasm/manifest.json"
    printf 'expired\n' > "$work/combo/other/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm"
    touch -t 202001010000 "$work/combo/other/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm"
    ln -s ../../../other/scripts/dashboard/clean-wallcron-wasm.sh \
        "$work/combo/real/scripts/dashboard/clean-wallcron-wasm.sh"
    ln -s "$work/combo/real" "$work/combo/a/b/c/link"
    "$work/combo/a/b/c/link/scripts/dashboard/clean-wallcron-wasm.sh" > /dev/null \
        || fail "cleanup through a combined symlinked path failed"
    [ ! -e "$work/combo/other/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm" ] \
        || fail "combined symlinked cleanup cleaned the wrong tree"
fi

# Cleanup lock modes under a strict umask stay inspectable.
rm -f "$work/signal-fired" "$work/signal-release"
SIGNAL_MARKER="$work/signal-fired" SIGNAL_RELEASE="$work/signal-release" \
    PATH="$work/sigcatbin:$PATH" \
    sh -c 'umask 077; exec "$1" "$2"' sh \
    "$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null 2>&1 &
umask_pid=$!
attempts=0
while [ ! -e "$work/signal-fired" ]; do
    attempts=$((attempts + 1))
    [ "$attempts" -lt 300 ] || fail "cleanup umask case never reached the owner read"
    sleep 0.1
done
case "$(ls -l "$out/.wallcron-wasm.lock")" in
    -rw-r--r--*) ;;
    *) fail "cleanup lock file inherited a strict umask" ;;
esac
touch "$work/signal-release"
wait "$umask_pid" || fail "cleanup under a strict umask failed"

# allexport and xtrace must not expose the lock token.
if [ -n "$bash_as_sh" ]; then
    token_output=$(env SHELLOPTS=allexport:xtrace "$bash_as_sh" \
        "$script_dir/clean-wallcron-wasm.sh" "$out" 2>&1) \
        || fail "allexport/xtrace cleanup failed: $token_output"
    case "$token_output" in
        *wasm_lock_token* | *-[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]-*)
            fail "allexport/xtrace cleanup exposed the lock token" ;;
    esac
fi

# The Makefile site itself must survive SHELLOPTS=noexec under a
# bash-as-sh recipe shell: clearing at Makefile level plus the
# recipe env -u means the bundle actually builds.
if command -v make > /dev/null 2>&1 && [ -n "$bash_as_sh" ]; then
    cp "$script_dir/../../Makefile" "$work/intended/Makefile"
    rm -f "$work/intended/dashboard/public/wasm/manifest.json"
    (cd "$work/intended" && env SHELLOPTS=noexec \
        make SHELL="$work/sh" dashboard/wasm > /dev/null) \
        || fail "make dashboard/wasm failed under SHELLOPTS=noexec"
    [ -f "$work/intended/dashboard/public/wasm/manifest.json" ] \
        || fail "make dashboard/wasm silently did nothing under SHELLOPTS=noexec"
    rm -f "$work/intended/dashboard/public/wasm/manifest.json"
    (cd "$work/intended" && env MAKEFLAGS=-e SHELLOPTS=noexec \
        make SHELL="$work/sh" dashboard/wasm > /dev/null) \
        || fail "make dashboard/wasm failed under MAKEFLAGS=-e SHELLOPTS=noexec"
    [ -f "$work/intended/dashboard/public/wasm/manifest.json" ] \
        || fail "make dashboard/wasm silently did nothing under MAKEFLAGS=-e"
    printf 'expired\n' > "$work/intended/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm"
    touch -t 202001010000 "$work/intended/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm"
    (cd "$work/intended" && env SHELLOPTS=noexec \
        make SHELL="$work/sh" dashboard/wasm-clean > /dev/null) \
        || fail "make dashboard/wasm-clean failed under SHELLOPTS=noexec"
    [ ! -e "$work/intended/dashboard/public/wasm/wallcron.bbbbbbbbbbbbbbbb.wasm" ] \
        || fail "make dashboard/wasm-clean silently did nothing under SHELLOPTS=noexec"
fi

# Exported bash functions must not shadow cleanup commands.
if [ -n "$bash_as_sh" ]; then
    printf 'expired\n' > "$out/wallcron.bbbbbbbbbbbbbbbb.wasm"
    touch -t 202001010000 "$out/wallcron.bbbbbbbbbbbbbbbb.wasm"
    env 'BASH_FUNC_rm%%=() { return 0; }' "$bash_as_sh" \
        "$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null \
        || fail "cleanup with an exported rm function failed"
    [ ! -e "$out/wallcron.bbbbbbbbbbbbbbbb.wasm" ] \
        || fail "exported rm function shadowed cleanup deletion"
    env 'BASH_FUNC_true%%=() { return 1; }' BASHOPTS=failglob \
        "$bash_as_sh" "$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null \
        || fail "exported true function shadowed cleanup"
fi


# A transition child killed in the fork-to-ignore window fails
# its step while the parent only records the signal; release
# retries the step once under the pending signal. Fake cat and
# rm signal the parent and fail on first call, then delegate.
mkdir -p "$work/retrybin"
cat > "$work/retrybin/cat" <<'FAKE_CAT'
#!/bin/sh
if [ ! -e "$RETRY_MARKER" ]; then
    touch "$RETRY_MARKER"
    kill -TERM "$RETRY_PARENT"
    exit 143
fi
exec /bin/cat "$@"
FAKE_CAT
cat > "$work/retrybin/rm" <<'FAKE_RM'
#!/bin/sh
if [ ! -e "$RETRY_MARKER" ]; then
    touch "$RETRY_MARKER"
    kill -TERM "$RETRY_PARENT"
    exit 143
fi
exec /bin/rm "$@"
FAKE_RM
chmod +x "$work/retrybin/cat" "$work/retrybin/rm"
rm -f "$work/retry-fired"
retry_status=0
RETRY_MARKER="$work/retry-fired" PATH="$work/retrybin:$PATH" \
    sh -c '
        . "$1/wallcron-wasm-lock.sh"
        trap "exit 143" TERM
        wasm_lock_defer_signals=1
        wasm_lock_acquire "$2" retry-test || exit 1
        RETRY_PARENT=$$
        export RETRY_PARENT
        wasm_lock_release
    ' sh "$script_dir" "$out" > /dev/null 2>&1 || retry_status=$?
[ "$retry_status" -eq 143 ] \
    || fail "release retry exited $retry_status, want 143"
[ ! -e "$out/.wallcron-wasm.lock" ] \
    || fail "release retry stranded the lock"

# The mirror retry case: the first rm removes our lock and is
# then killed by the pending signal, a rival claims a new lock
# file, and the retry must re-verify ownership instead of
# deleting the rival's lock. The fake rm performs exactly that
# sequence on its first call.
mkdir -p "$work/swapbin"
cat > "$work/swapbin/rm" <<'FAKE_SWAP_RM'
#!/bin/sh
if [ ! -e "$RETRY_MARKER" ]; then
    touch "$RETRY_MARKER"
    for swap_path in "$@"; do :; done
    /bin/rm -f "$swap_path"
    printf 'rival-owner\n' > "$swap_path"
    kill -TERM "$RETRY_PARENT"
    exit 143
fi
exec /bin/rm "$@"
FAKE_SWAP_RM
chmod +x "$work/swapbin/rm"
rm -f "$work/retry-fired"
retry_status=0
RETRY_MARKER="$work/retry-fired" PATH="$work/swapbin:$PATH" \
    sh -c '
        . "$1/wallcron-wasm-lock.sh"
        trap "exit 143" TERM
        wasm_lock_defer_signals=1
        wasm_lock_acquire "$2" retry-test || exit 1
        RETRY_PARENT=$$
        export RETRY_PARENT
        wasm_lock_release
    ' sh "$script_dir" "$out" > /dev/null 2>&1 || retry_status=$?
[ "$retry_status" -eq 143 ] \
    || fail "release swap retry exited $retry_status, want 143"
[ "$(cat "$out/.wallcron-wasm.lock")" = "rival-owner" ] \
    || fail "release retry deleted a rival lock claimed after the first removal"
rm -f "$out/.wallcron-wasm.lock"

# USR1 while the lock is held exits through the handler and
# releases, instead of stranding the lock by default death.
rm -f "$work/signal-fired" "$work/signal-release"
SIGNAL_MARKER="$work/signal-fired" SIGNAL_RELEASE="$work/signal-release" \
    PATH="$work/sigcatbin:$PATH" \
    "$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null 2>&1 &
usr1_pid=$!
attempts=0
while [ ! -e "$work/signal-fired" ]; do
    attempts=$((attempts + 1))
    [ "$attempts" -lt 300 ] || fail "cleanup USR1 case never reached the owner read"
    sleep 0.1
done
kill -USR1 "$usr1_pid"
touch "$work/signal-release"
usr1_status=0
wait "$usr1_pid" || usr1_status=$?
[ "$usr1_status" -ne 0 ] || fail "cleanup USR1 case exited 0"
[ ! -e "$out/.wallcron-wasm.lock" ] \
    || fail "cleanup USR1 stranded the lock"


# USR1 during acquire deferral and in the main body must exit
# through the EXIT trap and release, not die by the signal
# under dash with the lock stranded.
rm -f "$work/signal-fired" "$work/signal-release"
SIGNAL_MARKER="$work/signal-fired" SIGNAL_RELEASE="$work/signal-release" \
    PATH="$work/sigdatebin:$PATH" \
    "$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null 2>&1 &
usr1_pid=$!
attempts=0
while [ ! -e "$work/signal-fired" ]; do
    attempts=$((attempts + 1))
    [ "$attempts" -lt 300 ] || fail "cleanup acquire USR1 case never fired"
    sleep 0.1
done
kill -USR1 "$usr1_pid"
touch "$work/signal-release"
usr1_status=0
wait "$usr1_pid" || usr1_status=$?
[ "$usr1_status" -ne 0 ] || fail "cleanup acquire USR1 exited 0"
[ ! -e "$out/.wallcron-wasm.lock" ] \
    || fail "cleanup acquire USR1 stranded the lock"
usr1_status=0
sh -c '
    . "$1/wallcron-wasm-lock.sh"
    trap "wasm_lock_release" EXIT
    trap "wasm_lock_exit_signal USR1" USR1
    wasm_lock_defer_signals=1
    wasm_lock_acquire "$2" usr1-test || exit 1
    kill -USR1 $$
    sleep 5
' sh "$script_dir" "$out" > /dev/null 2>&1 || usr1_status=$?
[ "$usr1_status" -ne 0 ] || fail "main-body USR1 exited 0"
[ ! -e "$out/.wallcron-wasm.lock" ] \
    || fail "main-body USR1 stranded the lock"

# A rival holder is contention to wait out, not a failure: the
# exclusive claim fails while the rival lock file exists, and
# acquisition proceeds once the rival releases. Simultaneous
# creators need no special case, because the kernel admits
# exactly one exclusive create; the concurrent-creators case
# below proves serialization directly.
printf 'rival-owner\n' > "$out/.wallcron-wasm.lock"
(
    sleep 2
    rm -f "$out/.wallcron-wasm.lock"
    touch "$work/rival-released"
) &
rival_pid=$!
rm -f "$work/rival-released"
"$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null \
    || fail "build failed instead of waiting out a rival holder"
[ -e "$work/rival-released" ] \
    || fail "rival-wait build finished before the rival released"
wait "$rival_pid" || true
[ ! -e "$out/.wallcron-wasm.lock" ] \
    || fail "rival-wait build left the lock behind"

# Rival that never releases: acquisition times out on the shared
# budget and leaves the rival lock intact.
printf 'rival-owner\n' > "$out/.wallcron-wasm.lock"
rival_status=0
rival_started=$(date +%s)
WALLCRON_WASM_LOCK_TIMEOUT_SECONDS=2 \
    "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1 || rival_status=$?
[ "$rival_status" -ne 0 ] \
    || fail "build proceeded past a rival that never released"
[ $(($(date +%s) - rival_started)) -ge 2 ] \
    || fail "build failed immediately instead of waiting out the rival timeout"
[ "$(cat "$out/.wallcron-wasm.lock")" = "rival-owner" ] \
    || fail "rival timeout disturbed the rival lock"
rm -f "$out/.wallcron-wasm.lock"

# Rival releasing during token generation: the lock file
# vanishes before the claim, and acquisition claims cleanly
# instead of failing. A pausing date holds token generation
# open.
mkdir -p "$work/pausedatebin"
printf 'rival-owner\n' > "$out/.wallcron-wasm.lock"
cat > "$work/pausedatebin/date" <<'PAUSE_DATE'
#!/bin/sh
touch "$TOKEN_GENERATING_MARKER"
attempts=0
while [ ! -e "$TOKEN_RELEASE_MARKER" ] && [ "$attempts" -lt 300 ]; do
    attempts=$((attempts + 1))
    sleep 0.1
done
exec /bin/date "$@"
PAUSE_DATE
chmod +x "$work/pausedatebin/date"
rm -f "$work/token-generating" "$work/token-release"
TOKEN_GENERATING_MARKER=$work/token-generating
TOKEN_RELEASE_MARKER=$work/token-release
export TOKEN_GENERATING_MARKER TOKEN_RELEASE_MARKER
(
    attempts=0
    while [ ! -e "$work/token-generating" ] && [ "$attempts" -lt 300 ]; do
        attempts=$((attempts + 1))
        sleep 0.1
    done
    rm -f "$out/.wallcron-wasm.lock"
    touch "$work/token-release"
) &
vanish_pid=$!
PATH="$work/pausedatebin:$PATH" \
    "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null \
    || fail "build failed when the rival released during token generation"
wait "$vanish_pid" || true
[ ! -e "$out/.wallcron-wasm.lock" ] \
    || fail "vanished-rival build left the lock behind"

# Concurrent creators serialize: eight processes claim the same
# lock, each records entry and exit around a short hold, and no
# two holds overlap. This is the simultaneous-creator case the
# exclusive create arbitrates, including release handing off to
# the next creator without either side failing.
rm -f "$work/lock-order"
creator_pids=
creator_index=0
while [ "$creator_index" -lt 8 ]; do
    creator_index=$((creator_index + 1))
    sh -c '
        . "$1/wallcron-wasm-lock.sh"
        wasm_lock_acquire "$2" creator-test || exit 1
        printf "enter %s\n" "$3" >> "$4"
        sleep 0.2
        printf "exit %s\n" "$3" >> "$4"
        wasm_lock_release || exit 1
    ' sh "$script_dir" "$out" "$creator_index" "$work/lock-order" &
    creator_pids="$creator_pids $!"
done
for creator_pid in $creator_pids; do
    wait "$creator_pid" || fail "a concurrent lock creator failed"
done
[ "$(grep -c '^enter ' "$work/lock-order")" -eq 8 ] \
    || fail "concurrent creators did not all acquire the lock"
awk '/^enter / { if (held) exit 1; held = 1 } /^exit / { held = 0 } END { if (held) exit 1 }' \
    "$work/lock-order" \
    || fail "concurrent creators held the lock at the same time"
[ ! -e "$out/.wallcron-wasm.lock" ] \
    || fail "concurrent creators left the lock behind"

# Exact classification interleavings. Classification is pure
# shell builtins, so no PATH fake can pause inside it; an
# instrumented copy of the lock script with a barrier call
# before each individual filesystem test drives the swaps
# deterministically in dash, bash-as-sh and Git Bash alike.
# The copy is proven to differ from production only by those
# barrier calls, every anchor must match, and every case
# asserts the barrier actually fired, so a barrier that never
# runs cannot satisfy a case vacuously.
awk '
    $0 == "    if [ -L \"$_wasm_lock_path\" ]; then" {
        print "    if wasm_lock_test_barrier L && [ -L \"$_wasm_lock_path\" ]; then"
        inserted++
        next
    }
    $0 == "    elif [ -d \"$_wasm_lock_path\" ]; then" {
        print "    elif wasm_lock_test_barrier d && [ -d \"$_wasm_lock_path\" ]; then"
        inserted++
        next
    }
    $0 == "    elif [ -f \"$_wasm_lock_path\" ]; then" {
        print "    elif wasm_lock_test_barrier f && [ -f \"$_wasm_lock_path\" ]; then"
        inserted++
        next
    }
    $0 ~ /^    elif \[ -p / {
        print "    elif wasm_lock_test_barrier p && " substr($0, 10)
        inserted++
        next
    }
    { print }
    END { if (inserted != 4) exit 1 }
' "$script_dir/wallcron-wasm-lock.sh" > "$work/wallcron-wasm-lock.instrumented.sh" \
    || fail "classification barrier anchors did not each match exactly once"
sed 's/wasm_lock_test_barrier [A-Za-z] && //g' \
    "$work/wallcron-wasm-lock.instrumented.sh" \
    > "$work/wallcron-wasm-lock.stripped.sh"
cmp -s "$work/wallcron-wasm-lock.stripped.sh" "$script_dir/wallcron-wasm-lock.sh" \
    || fail "instrumented lock copy differs from production beyond the barriers"
classify_case() {
    # $1: initial shape, $2: barrier action, $3: expected status
    rm -rf "$work/classify"
    mkdir -p "$work/classify"
    case "$1" in
        file) printf 'rival-owner\n' > "$work/classify/.wallcron-wasm.lock" ;;
        dir) mkdir "$work/classify/.wallcron-wasm.lock" ;;
        fifo) mkfifo "$work/classify/.wallcron-wasm.lock" ;;
        symlink) ln -s absent-target "$work/classify/.wallcron-wasm.lock" ;;
        absent) ;;
    esac
    classify_status=0
    classify_output=$(BARRIER_ACTION=$2 CLASSIFY_DIR=$work/classify sh -c '
        barrier_p_count=0
        barrier_l_count=0
        wasm_lock_test_barrier() {
            printf "%s\n" "$1" >> "$CLASSIFY_DIR/barrier-fired"
            case "$BARRIER_ACTION" in
                remove-at-L)
                    if [ "$1" = L ]; then
                        rm -rf "$CLASSIFY_DIR/.wallcron-wasm.lock"
                    fi
                    ;;
                remove-at-d)
                    if [ "$1" = d ]; then
                        rm -rf "$CLASSIFY_DIR/.wallcron-wasm.lock"
                    fi
                    ;;
                remove-at-f)
                    if [ "$1" = f ]; then
                        rm -rf "$CLASSIFY_DIR/.wallcron-wasm.lock"
                    fi
                    ;;
                remove-at-p)
                    if [ "$1" = p ]; then
                        rm -rf "$CLASSIFY_DIR/.wallcron-wasm.lock"
                    fi
                    ;;
                fifo-at-f)
                    if [ "$1" = f ]; then
                        rm -rf "$CLASSIFY_DIR/.wallcron-wasm.lock"
                        mkfifo "$CLASSIFY_DIR/.wallcron-wasm.lock"
                    fi
                    ;;
                rival-at-f)
                    if [ "$1" = f ]; then
                        printf "rival-owner\n" > "$CLASSIFY_DIR/.wallcron-wasm.lock"
                    fi
                    ;;
                double-handoff)
                    # Absent for the type tests, then a rival
                    # exclusively creates a regular lock just
                    # before the invalid-type tests; it
                    # releases and a second rival does the
                    # same on the next classification. The
                    # residual exists-but-not-a-file verdict
                    # fabricated an invalid lock from exactly
                    # this, twice agreeing.
                    if [ "$1" = p ]; then
                        barrier_p_count=$((barrier_p_count + 1))
                        if [ "$barrier_p_count" -le 2 ]; then
                            (set -C; printf "rival-%s\n" "$barrier_p_count" \
                                > "$CLASSIFY_DIR/.wallcron-wasm.lock")
                        fi
                    elif [ "$1" = L ]; then
                        barrier_l_count=$((barrier_l_count + 1))
                        if [ "$barrier_l_count" -eq 2 ]; then
                            rm -f "$CLASSIFY_DIR/.wallcron-wasm.lock"
                        fi
                    fi
                    ;;
            esac
            return 0
        }
        . "$1"
        WALLCRON_WASM_LOCK_TIMEOUT_SECONDS=1 wasm_lock_acquire "$3" classify-test || exit 1
        wasm_lock_release || exit 1
    ' sh "$work/wallcron-wasm-lock.instrumented.sh" unused "$work/classify" \
        2>&1) || classify_status=$?
    [ -s "$work/classify/barrier-fired" ] \
        || fail "classification $1 then $2 never fired the barrier"
    [ "$classify_status" -eq "$3" ] \
        || fail "classification $1 then $2 exited $classify_status, expected $3: $classify_output"
    case "$1 $2" in
        "file fifo-at-f")
            case "$classify_output" in
                *"exists and is not a lock file"*) ;;
                *) fail "classification file then fifo did not fail fast as invalid: $classify_output" ;;
            esac
            ;;
        "absent rival-at-f" | "absent double-handoff")
            case "$classify_output" in
                *"timed out waiting for the bundle lock"*) ;;
                *) fail "classification $1 then $2 did not wait out the timeout: $classify_output" ;;
            esac
            case "$classify_output" in
                *"exists and is not a lock file"*)
                    fail "classification $1 then $2 fabricated an invalid lock: $classify_output"
                    ;;
            esac
            ;;
    esac
    if [ "$2" = double-handoff ]; then
        # L d f p, claim fails and reclassifies L d f p,
        # then L d f sees the second rival, waits, and
        # reclassifies twice more at the timeout. The
        # exact barrier sequence proves both handoffs landed
        # inside classification, not beside it.
        [ "$(grep -c '' "$work/classify/barrier-fired")" -eq 17 ] \
            || fail "double-handoff barrier sequence was not the exact interleaving"
        [ "$(cat "$work/classify/.wallcron-wasm.lock")" = rival-2 ] \
            || fail "double-handoff disturbed the second rival lock"
    fi
    rm -rf "$work/classify"
}
# A rival releasing inside classification is claimed, not
# misreported as an invalid lock. The same holds when a fifo,
# a dangling symlink or a previous-design directory is
# removed at its own test, and a regular file swapped for a
# fifo before the regular-file test fails fast as invalid
# instead of being waited on as a rival. An absent path
# claimed by a rival inside classification, once or through
# two successive handoffs, is waited out to the timeout.
classify_case file remove-at-f 0
classify_case dir remove-at-d 0
if command -v mkfifo > /dev/null 2>&1; then
    classify_case fifo remove-at-p 0
    classify_case file fifo-at-f 1
fi
if [ "$symlink_supported" -eq 1 ]; then
    classify_case symlink remove-at-L 0
fi
classify_case absent rival-at-f 1
classify_case absent double-handoff 1

# Own partial claim write (file-size limit with XFSZ ignored in
# the claim) fails closed after the recheck, not as a rival wait.
partial_status=0
partial_output=$(sh -c '
    . "$1/wallcron-wasm-lock.sh"
    trap "wasm_lock_release" EXIT
    wasm_lock_defer_signals=1
    ulimit -f 0
    WALLCRON_WASM_LOCK_TIMEOUT_SECONDS=30 wasm_lock_acquire "$2" partial-test
' sh "$script_dir" "$out" 2>&1) || partial_status=$?
[ "$partial_status" -ne 0 ] \
    || fail "partial claim write acquired the lock"
case "$partial_output" in
    *"could not record ownership"*) ;;
    *) fail "partial claim write was not reported as a claim failure: $partial_output" ;;
esac
rm -f "$out/.wallcron-wasm.lock"

echo "build-wallcron-wasm.test: all cases passed"
