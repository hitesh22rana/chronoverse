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
        *[!0-9]* | "" | ???????*)
            echo "$2: WALLCRON_WASM_LOCK_TIMEOUT_SECONDS must be an integer of at most six digits" >&2
            return 1
            ;;
    esac
    _wasm_lock_path=$1/.wallcron-wasm.lock
    _wasm_lock_waited=0
    while ! mkdir "$_wasm_lock_path" 2> /dev/null; do
        # Only a lock directory is contention worth waiting for.
        # A regular file at the lock path, a permission error or
        # a missing parent fails immediately with its real cause
        # instead of after the full timeout. The retry separates
        # that from the holder releasing between the two checks.
        if [ -e "$_wasm_lock_path" ] && [ ! -d "$_wasm_lock_path" ]; then
            echo "$2: $_wasm_lock_path exists and is not a lock directory; remove it and retry" >&2
            return 1
        fi
        if [ ! -d "$_wasm_lock_path" ]; then
            _wasm_lock_error=$(mkdir "$_wasm_lock_path" 2>&1) && break
            if [ ! -d "$_wasm_lock_path" ]; then
                echo "$2: could not create the bundle lock: $_wasm_lock_error" >&2
                return 1
            fi
        fi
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
        if ! rm -rf "$wasm_lock_dir"; then
            echo "$2: could not remove the unowned bundle lock at $wasm_lock_dir; remove it by hand once no build or cleanup is running" >&2
        fi
        wasm_lock_dir=
        wasm_lock_token=
        return 1
    fi
}

# Releases only a lock this process still owns. Ownership must be
# verified, not assumed: the owner file is read with its exit
# status checked independently of the token comparison, because a
# read that fails without output would otherwise look like a
# mismatch and report success with the lock left behind, and a
# read that prints the token and then fails would release a lock
# whose ownership was never actually verified. When ownership
# cannot be verified (read failure, missing or non-regular owner
# file, or a token that is no longer this process's, as when the
# directory was removed by hand and another process acquired it)
# the lock is left untouched and the release returns nonzero, so
# the caller reports failure instead of success. A lock directory
# that is already gone needs no release and succeeds. Returns
# nonzero likewise when a verified lock cannot be removed.
wasm_lock_release() {
    [ -n "$wasm_lock_dir" ] || return 0
    _wasm_lock_path=$wasm_lock_dir
    _wasm_lock_expected=$wasm_lock_token
    wasm_lock_dir=
    wasm_lock_token=
    if [ ! -e "$_wasm_lock_path" ] && [ ! -L "$_wasm_lock_path" ]; then
        return 0
    fi
    if [ ! -d "$_wasm_lock_path" ] || [ -L "$_wasm_lock_path" ] \
        || [ ! -f "$_wasm_lock_path/owner" ] \
        || [ -L "$_wasm_lock_path/owner" ]; then
        echo "wallcron-wasm-lock: cannot verify ownership of the bundle lock at $_wasm_lock_path; leaving it in place" >&2
        return 1
    fi
    if ! _wasm_lock_owner=$(cat "$_wasm_lock_path/owner" 2> /dev/null); then
        echo "wallcron-wasm-lock: could not read the owner of the bundle lock at $_wasm_lock_path; leaving it in place" >&2
        return 1
    fi
    if [ "$_wasm_lock_owner" != "$_wasm_lock_expected" ]; then
        echo "wallcron-wasm-lock: bundle lock at $_wasm_lock_path no longer records this process as owner; leaving it in place" >&2
        return 1
    fi
    # Trust rm's status: re-testing existence races a waiter
    # acquiring its own lock in the window after removal.
    if ! rm -rf "$_wasm_lock_path"; then
        echo "wallcron-wasm-lock: could not remove the bundle lock at $_wasm_lock_path; remove it by hand once no build or cleanup is running" >&2
        return 1
    fi
}
