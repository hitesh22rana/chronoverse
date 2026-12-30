#!/bin/sh
# Tests the schedule preview bundle build and cleanup scripts
# with a fake Go toolchain, so the failure modes that only show
# up off the happy path stay covered: a hashing failure must
# fail the build closed, previously published assets must be
# retained, and cleanup must respect the manifest and the
# retention window. Run directly or via CI; needs no Go.
set -eu

script_dir=$(CDPATH= cd -- "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT INT TERM
out="$work/wasm"
mkdir -p "$out" "$work/bin" "$work/goroot/lib/wasm"
printf 'fake wasm_exec\n' > "$work/goroot/lib/wasm/wasm_exec.js"

cat > "$work/bin/go" <<'FAKE_GO'
#!/bin/sh
case "$1" in
    list) echo "v1.0.0" ;;
    env) echo "$FAKE_GOROOT" ;;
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
PATH="$work/bin:$PATH"
export PATH

fail() {
    echo "build-wallcron-wasm.test: FAIL: $1" >&2
    exit 1
}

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
    wallcron.aaaaaaaaaaaaaaaaa.wasm wallcron.AAAAAAAAAAAAAAAA.wasm \
    unrelated.txt; do
    printf 'keep\n' > "$out/$keep"
    touch -t 202001010000 "$out/$keep"
done
mkdir "$out/wallcron.cccccccccccccccc.wasm"
touch -t 202001010000 "$out/wallcron.cccccccccccccccc.wasm"
ln -s unrelated.txt "$out/wallcron.dddddddddddddddd.wasm" 2> /dev/null || true
"$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null
for keep in wasm_exec.backup.js wallcron.abc.wasm \
    wallcron.aaaaaaaaaaaaaaaaa.wasm wallcron.AAAAAAAAAAAAAAAA.wasm \
    unrelated.txt wallcron.cccccccccccccccc.wasm; do
    [ -e "$out/$keep" ] || fail "cleanup deleted non-asset $keep"
done
if [ -L "$out/wallcron.dddddddddddddddd.wasm" ]; then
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
            sleep 5
            ;;
    esac
done
exec /bin/rm "$@"
SLOW_RM
chmod +x "$work/slowbin/rm"
SLOW_RM_TARGET=$repub SLOW_RM_MARKER="$work/cleanup-paused" \
    PATH="$work/slowbin:$PATH" \
    "$script_dir/clean-wallcron-wasm.sh" "$out" > /dev/null 2>&1 &
cleanup_pid=$!
attempts=0
while [ ! -e "$work/cleanup-paused" ]; do
    attempts=$((attempts + 1))
    [ "$attempts" -lt 100 ] || fail "cleanup never reached the expired asset"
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
    [ "$attempts" -lt 40 ] || fail "build never reached publication during cleanup"
    sleep 0.1
done
kill -0 "$build_pid" 2> /dev/null \
    || fail "build published while cleanup held the bundle"
cmp -s "$out/manifest.json" "$work/manifest.other" \
    || fail "manifest changed while cleanup held the bundle"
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
mkdir "$out/.wallcron-wasm.lock"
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
rmdir "$out/.wallcron-wasm.lock"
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
mkdir "$out/.wallcron-wasm.lock"
"$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1 &
signal_pid=$!
sleep 1
kill -TERM "$signal_pid"
if wait "$signal_pid"; then
    fail "build reported success after TERM while waiting for the lock"
fi
rmdir "$out/.wallcron-wasm.lock"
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
    [ "$attempts" -lt 100 ] || fail "cleanup never reached the signal test asset"
    sleep 0.1
done
kill -TERM "$signal_pid"
if wait "$signal_pid"; then
    fail "cleanup reported success after TERM during deletion"
fi
[ ! -e "$work/sigout/.wallcron-wasm.lock" ] \
    || fail "signalled cleanup left the bundle lock behind"

# Lock failure modes fail fast with their real cause: a regular
# file at the lock path is not contention, and an absurd timeout
# is rejected instead of overflowing the wait comparison.
printf 'not a lock\n' > "$out/.wallcron-wasm.lock"
if "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
    fail "build succeeded with a regular file at the lock path"
fi
rm -f "$out/.wallcron-wasm.lock"
if WALLCRON_WASM_LOCK_TIMEOUT_SECONDS=99999999999999999999999 \
    "$script_dir/build-wallcron-wasm.sh" "$out" > /dev/null 2>&1; then
    fail "build accepted an absurd lock timeout"
fi

# A symlink planted at the predictable temporary path is refused
# rather than followed and published as the asset.
printf 'target\n' > "$work/tmp-target"
sh -c 'printf %s $$ > "$1"; sleep 1; exec "$2" "$3"' sh \
    "$work/build-pid" "$script_dir/build-wallcron-wasm.sh" "$out" \
    > /dev/null 2>&1 &
plant_pid=$!
attempts=0
while [ ! -s "$work/build-pid" ]; do
    attempts=$((attempts + 1))
    [ "$attempts" -lt 100 ] || fail "planted-symlink build never started"
    sleep 0.1
done
ln -s "$work/tmp-target" "$out/.wallcron.wasm.tmp.$(cat "$work/build-pid")"
if wait "$plant_pid"; then
    fail "build succeeded through a planted temporary symlink"
fi
[ "$(cat "$work/tmp-target")" = "target" ] \
    || fail "build wrote through the planted temporary symlink"
[ -L "$out/.wallcron.wasm.tmp.$(cat "$work/build-pid")" ] \
    || fail "refused build deleted the planted temporary symlink"
rm -f "$out/.wallcron.wasm.tmp.$(cat "$work/build-pid")"

# An absurd retention window is rejected like an absurd lock
# timeout, instead of depending on find saturating or erroring.
if "$script_dir/clean-wallcron-wasm.sh" "$out" 99999999999999999999999 > /dev/null 2>&1; then
    fail "cleanup accepted an absurd retention window"
fi

echo "build-wallcron-wasm.test: all cases passed"
