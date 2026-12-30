# Shared publication lock for the schedule preview bundle scripts.
# Sourced by build-wallcron-wasm.sh and clean-wallcron-wasm.sh, not
# executed directly.
#
# The build publishes content-hashed assets and then the manifest
# naming them; cleanup deletes hashed assets the manifest no longer
# names. Without exclusion between the two, cleanup can decide an
# old asset is unreferenced, a rebuild can republish that same
# content hash and point the manifest at it, and cleanup then
# deletes the freshly published, currently referenced binary. Both
# scripts therefore hold this lock across their whole
# read-decide-publish/delete sequence: the build while moving the
# assets and manifest into place, cleanup while reading the
# manifest, judging eligibility and deleting.
#
# The lock is a directory created with mkdir, which is atomic on
# Linux, macOS and Windows under Git Bash, so no flock (absent on
# macOS and Git Bash) is needed. The critical sections are a few
# renames or deletions, so waiting is normally instant. A holder
# killed hard enough to skip its exit trap leaves the lock behind;
# rather than stealing it (a steal races a holder that is merely
# slow or suspended, and deleting a live holder's lock reopens the
# race this lock exists to close), acquisition fails closed after
# the timeout with the path to remove by hand once no build or
# cleanup is running. The timeout defaults to 120 seconds and can
# be overridden with WALLCRON_WASM_LOCK_TIMEOUT_SECONDS.

wasm_lock_dir=
wasm_lock_token=

# wasm_lock_acquire <output-dir> <caller-label>
wasm_lock_acquire() {
    _wasm_lock_timeout=${WALLCRON_WASM_LOCK_TIMEOUT_SECONDS:-120}
    case "$_wasm_lock_timeout" in
        *[!0-9]* | "")
            echo "$2: WALLCRON_WASM_LOCK_TIMEOUT_SECONDS must be a non-negative integer" >&2
            return 1
            ;;
    esac
    _wasm_lock_path=$1/.wallcron-wasm.lock
    _wasm_lock_waited=0
    while ! mkdir "$_wasm_lock_path" 2> /dev/null; do
        if [ "$_wasm_lock_waited" -ge "$_wasm_lock_timeout" ]; then
            echo "$2: timed out waiting for the bundle lock at $_wasm_lock_path; if no build or cleanup is running, remove that directory and retry" >&2
            return 1
        fi
        sleep 1
        _wasm_lock_waited=$((_wasm_lock_waited + 1))
    done
    wasm_lock_dir=$_wasm_lock_path
    wasm_lock_token="$$-$(date +%s 2> /dev/null || echo 0)"
    if ! printf '%s\n' "$wasm_lock_token" > "$wasm_lock_dir/owner"; then
        echo "$2: could not record ownership of the bundle lock at $wasm_lock_dir" >&2
        rm -rf "$wasm_lock_dir"
        wasm_lock_dir=
        wasm_lock_token=
        return 1
    fi
}

# Releases only a lock this process still owns: if the directory
# was removed by hand and another process has since acquired it,
# its owner token differs and it is left alone.
wasm_lock_release() {
    [ -n "$wasm_lock_dir" ] || return 0
    if [ -f "$wasm_lock_dir/owner" ] \
        && [ "$(cat "$wasm_lock_dir/owner" 2> /dev/null)" = "$wasm_lock_token" ]; then
        rm -rf "$wasm_lock_dir"
    fi
    wasm_lock_dir=
    wasm_lock_token=
}
