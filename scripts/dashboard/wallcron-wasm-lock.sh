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
# The lock is a directory created with mkdir, so no flock
# (absent on macOS and Git Bash) is needed. mkdir is atomic on
# most systems, but uutils coreutils (Ubuntu 26.04) can report
# success to two concurrent creators; the exclusive owner claim
# below is the real arbiter, and a loser that finds a regular
# owner file waits as contention instead of failing. The
# critical sections are a few renames or deletions, so waiting
# is normally instant. A holder
# killed hard enough to skip its exit trap leaves the lock behind;
# rather than stealing it (a steal races a holder that is merely
# slow or suspended, and deleting a live holder's lock reopens the
# race this lock exists to close), acquisition fails closed after
# the timeout with the path to remove by hand once no build or
# cleanup is running. The timeout defaults to 120 seconds and can
# be overridden with WALLCRON_WASM_LOCK_TIMEOUT_SECONDS.

wasm_lock_dir=
wasm_lock_token=
# Signal deferral across the short ownership transitions below.
# A signal landing after mkdir created the lock but before
# the owner file records this process, or during the owner read
# in a normal release, used to exit through the caller's trap
# with the lock stranded: the exit handler either had no token
# yet or had already had its ownership state cleared. Callers
# that install the conventional signal-exit traps (HUP 129,
# INT 130, PIPE 141, QUIT 131, TERM 143) set wasm_lock_defer_signals=1;
# the transitions then
# record a signal instead of acting on it, finish establishing
# or verifying ownership, restore the caller's traps, and only
# then exit with the signal status, so the exit handler releases
# a lock it can verify (or leaves a genuinely unverifiable one,
# exactly as before). Deferral is opt-in and the exit handler
# turns it off before releasing, so masking signals there is
# never undone. Waiting for a contended lock is not deferred: a
# signal while waiting exits promptly, owning nothing.
wasm_lock_defer_signals=0
wasm_lock_pending_signal=
wasm_lock_defer_depth=0

# Exits with 128+signal-number for signals whose numbers differ
# between Linux and macOS (USR1, USR2), resolving the number
# through kill -l instead of hardcoding it. Exiting, rather
# than re-raising under the default disposition, is what runs
# the caller's EXIT trap under dash, which does not run it
# when the process dies by a signal; that trap is what
# releases the lock and removes temporary files.
wasm_lock_exit_signal() {
    _wasm_lock_number=1
    while [ "$_wasm_lock_number" -le 31 ]; do
        if [ "$(kill -l "$_wasm_lock_number" 2> /dev/null)" = "$1" ]; then
            exit $((128 + _wasm_lock_number))
        fi
        _wasm_lock_number=$((_wasm_lock_number + 1))
    done
    exit 1
}

wasm_lock_defer_begin() {
    [ "$wasm_lock_defer_signals" -eq 1 ] || return 0
    wasm_lock_defer_depth=$((wasm_lock_defer_depth + 1))
    [ "$wasm_lock_defer_depth" -eq 1 ] || return 0
    wasm_lock_pending_signal=
    trap '[ -n "$wasm_lock_pending_signal" ] || wasm_lock_pending_signal=129' HUP
    trap '[ -n "$wasm_lock_pending_signal" ] || wasm_lock_pending_signal=130' INT
    trap '[ -n "$wasm_lock_pending_signal" ] || wasm_lock_pending_signal=141' PIPE
    trap '[ -n "$wasm_lock_pending_signal" ] || wasm_lock_pending_signal=131' QUIT
    trap '[ -n "$wasm_lock_pending_signal" ] || wasm_lock_pending_signal=143' TERM
    trap '[ -n "$wasm_lock_pending_signal" ] || wasm_lock_pending_signal=USR1' USR1
    trap '[ -n "$wasm_lock_pending_signal" ] || wasm_lock_pending_signal=USR2' USR2
    trap '[ -n "$wasm_lock_pending_signal" ] || wasm_lock_pending_signal=ALRM' ALRM
    trap '[ -n "$wasm_lock_pending_signal" ] || wasm_lock_pending_signal=XFSZ' XFSZ
}

# Runs a transition child with the deferred signals ignored.
# Trapped dispositions reset to default in children, so a
# group-delivered signal (terminal INT/QUIT/HUP, CI cancelling
# the group) would kill the mkdir, cat, rm or mv inside the
# transition while the parent merely records it, stranding the
# lock the deferral exists to protect. Ignored dispositions are
# inherited, so the child completes and the parent honours the
# recorded signal at wasm_lock_defer_end. Command substitutions
# inside transitions ignore the signals in the substitution
# shell itself, since that intermediate shell would otherwise
# die on group delivery and fail the capture.
wasm_lock_run() {
    (trap '' HUP INT PIPE QUIT TERM USR1 USR2 ALRM XFSZ; exec "$@")
}

# Restores the caller's signal traps and, if a signal arrived
# during the transition, exits with its status so the caller's
# exit handler runs with ownership state settled. Returns
# normally otherwise; the caller preserves its own status.
wasm_lock_defer_end() {
    [ "$wasm_lock_defer_signals" -eq 1 ] || return 0
    wasm_lock_defer_depth=$((wasm_lock_defer_depth - 1))
    [ "$wasm_lock_defer_depth" -eq 0 ] || return 0
    trap 'exit 129' HUP
    trap 'exit 130' INT
    trap 'exit 141' PIPE
    trap 'exit 131' QUIT
    trap 'exit 143' TERM
    trap 'wasm_lock_exit_signal USR1' USR1
    trap 'wasm_lock_exit_signal USR2' USR2
    trap 'wasm_lock_exit_signal ALRM' ALRM
    trap 'wasm_lock_exit_signal XFSZ' XFSZ
    if [ -n "$wasm_lock_pending_signal" ]; then
        _wasm_lock_signal=$wasm_lock_pending_signal
        wasm_lock_pending_signal=
        case "$_wasm_lock_signal" in
            USR1 | USR2 | ALRM | XFSZ) wasm_lock_exit_signal "$_wasm_lock_signal" ;;
            *) exit "$_wasm_lock_signal" ;;
        esac
    fi
}

# wasm_lock_acquire <output-dir> <caller-label>
# One shared timeout budget covers mkdir contention, rival
# ownership waits and vanished-rival retries alike, so the
# documented "fails closed after the timeout" holds however
# many rivals cycle through while this process waits.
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
    while :; do
        # Defer from before mkdir: the window between creating
        # the lock directory and recording ownership is exactly
        # where a signal would strand an ownerless lock.
        wasm_lock_defer_begin
        _wasm_lock_created=0
        if wasm_lock_run mkdir "$_wasm_lock_path" 2> /dev/null; then
            _wasm_lock_created=1
        else
            # Only a lock directory is contention worth waiting
            # for. A regular file at the lock path, a permission
            # error or a missing parent fails immediately with
            # its real cause instead of after the full timeout.
            # The retry separates that from the holder releasing
            # between the two checks.
            if [ -L "$_wasm_lock_path" ]; then
                echo "$2: $_wasm_lock_path is a symlink, not a lock directory; remove it and retry" >&2
                wasm_lock_defer_end
                return 1
            fi
            if [ ! -d "$_wasm_lock_path" ] && [ -e "$_wasm_lock_path" ]; then
                echo "$2: $_wasm_lock_path exists and is not a lock directory; remove it and retry" >&2
                wasm_lock_defer_end
                return 1
            fi
            if [ ! -d "$_wasm_lock_path" ]; then
                if _wasm_lock_error=$(trap '' HUP INT PIPE QUIT TERM USR1 USR2 ALRM XFSZ; mkdir "$_wasm_lock_path" 2>&1); then
                    _wasm_lock_created=1
                elif [ ! -d "$_wasm_lock_path" ]; then
                    # A rival created and released during the
                    # retry mkdir: one more attempt separates
                    # that from a genuine create error, which
                    # fails again here with its real cause.
                    if _wasm_lock_error=$(trap '' HUP INT PIPE QUIT TERM USR1 USR2 ALRM XFSZ; mkdir "$_wasm_lock_path" 2>&1); then
                        _wasm_lock_created=1
                    elif [ ! -d "$_wasm_lock_path" ]; then
                        echo "$2: could not create the bundle lock: $_wasm_lock_error" >&2
                        wasm_lock_defer_end
                        return 1
                    fi
                fi
            fi
        fi
        if [ "$_wasm_lock_created" -eq 1 ]; then
            wasm_lock_dir=$_wasm_lock_path
            wasm_lock_token="$$ $(date +%s 2> /dev/null || echo 0) $(od -An -N8 -tx1 /dev/urandom 2> /dev/null | tr -d ' \n' || echo 0)"
            # Exclusive creation, like the build's temporary
            # claims: a planted symlink or fifo at the
            # predictable owner path must fail closed, never be
            # followed, truncated or blocked on.
            _wasm_lock_owner_existed=0
            if [ -e "$wasm_lock_dir/owner" ] || [ -L "$wasm_lock_dir/owner" ]; then
                _wasm_lock_owner_existed=1
            fi
            if [ "$_wasm_lock_owner_existed" -eq 0 ] \
                && (trap '' HUP INT PIPE QUIT TERM USR1 USR2 ALRM XFSZ; set -C; printf '%s\n' "$wasm_lock_token" > "$wasm_lock_dir/owner") 2> /dev/null; then
                # Ownership is recorded; a signal deferred above
                # now exits through the caller's handler, which
                # can verify and release this lock instead of
                # stranding it.
                wasm_lock_defer_end
                return 0
            fi
            if [ ! -e "$wasm_lock_dir" ] && [ ! -L "$wasm_lock_dir" ]; then
                # Simultaneous creation, and the rival already
                # published and released while this process was
                # generating its token. The lock is simply free:
                # retry instead of failing the build.
                wasm_lock_dir=
                wasm_lock_token=
            elif [ -f "$wasm_lock_dir/owner" ] && [ ! -L "$wasm_lock_dir/owner" ]; then
                # A regular owner file. It is a rival only when
                # its content is a complete foreign token: our
                # own claim can create the file and then fail
                # the write (ENOSPC, quota, file-size limit),
                # leaving an empty or token-prefix file that
                # nobody will ever release, and waiting on that
                # would hang for the full timeout. A rival's
                # write is a single short printf, so a brief
                # recheck separates its in-progress write from
                # our partial one. A rival suspended mid-write
                # past the recheck is indistinguishable from
                # our partial write and fails closed, the safe
                # side of that bound. The recheck second is
                # charged to the shared timeout budget.
                _wasm_lock_owner_content=$(trap '' HUP INT PIPE QUIT TERM USR1 USR2 ALRM XFSZ; cat "$wasm_lock_dir/owner" 2> /dev/null) || _wasm_lock_owner_content=
                if [ "$_wasm_lock_owner_existed" -eq 0 ]; then
                    case "$wasm_lock_token" in
                        "$_wasm_lock_owner_content"*)
                            wasm_lock_run sleep 1
                            _wasm_lock_waited=$((_wasm_lock_waited + 1))
                            _wasm_lock_owner_content=$(trap '' HUP INT PIPE QUIT TERM USR1 USR2 ALRM XFSZ; cat "$wasm_lock_dir/owner" 2> /dev/null) || _wasm_lock_owner_content=
                            ;;
                    esac
                fi
                if [ ! -e "$wasm_lock_dir" ] && [ ! -L "$wasm_lock_dir" ]; then
                    # The rival completed and released during
                    # the recheck: the lock is free, retry
                    # instead of misreading the vanished owner
                    # as our own partial write.
                    wasm_lock_dir=
                    wasm_lock_token=
                elif [ ! -e "$wasm_lock_dir/owner" ] && [ ! -L "$wasm_lock_dir/owner" ]; then
                    # Owner gone but directory present: rival
                    # mid-release, or released and recreated
                    # empty by a new creator still generating
                    # its token. Wait and retry like the
                    # directory-gone case above.
                    wasm_lock_dir=
                    wasm_lock_token=
                elif [ ! -f "$wasm_lock_dir/owner" ] || [ -L "$wasm_lock_dir/owner" ]; then
                    if { [ ! -e "$wasm_lock_dir" ] && [ ! -L "$wasm_lock_dir" ]; } \
                        || { [ ! -e "$wasm_lock_dir/owner" ] && [ ! -L "$wasm_lock_dir/owner" ]; }; then
                        # Vanished between the checks above and
                        # this one: retry like the owner-gone
                        # case; a still-present owner fails
                        # closed below.
                        wasm_lock_dir=
                        wasm_lock_token=
                    else
                        echo "$2: could not record ownership of the bundle lock at $wasm_lock_dir" >&2
                        echo "$2: could not remove the unowned bundle lock at $wasm_lock_dir; remove it by hand once no build or cleanup is running" >&2
                        wasm_lock_dir=
                        wasm_lock_token=
                        wasm_lock_defer_end
                        return 1
                    fi
                else
                    case "$wasm_lock_token" in
                        "$_wasm_lock_owner_content"*)
                            if [ "$_wasm_lock_owner_existed" -eq 0 ]; then
                                echo "$2: could not record ownership of the bundle lock at $wasm_lock_dir" >&2
                                echo "$2: could not remove the unowned bundle lock at $wasm_lock_dir; remove it by hand once no build or cleanup is running" >&2
                                wasm_lock_dir=
                                wasm_lock_token=
                                wasm_lock_defer_end
                                return 1
                            fi
                            ;;
                    esac
                    # Rival recorded ownership first (or a planted
                    # regular owner, indistinguishable from one):
                    # wait for its release below, then retry,
                    # instead of failing a build that should simply
                    # serialize. Claiming inside a third party's
                    # freshly created empty lock directory is the
                    # mirror case: exclusion still holds through
                    # the owner claim, and that party waits here.
                    wasm_lock_dir=
                    wasm_lock_token=
                fi
            elif [ "$_wasm_lock_owner_existed" -eq 1 ] && [ ! -e "$wasm_lock_dir/owner" ] && [ ! -L "$wasm_lock_dir/owner" ]; then
                # The rival owner vanished between the existed
                # check and now, mid-release or already
                # recreated empty by a new creator: wait and
                # retry instead of failing, and never rmdir a
                # directory that may be another creator's.
                wasm_lock_dir=
                wasm_lock_token=
            else
                echo "$2: could not record ownership of the bundle lock at $wasm_lock_dir" >&2
                # Remove only the directory itself, and only if
                # it is empty: a planted owner, a partial owner
                # from a failed write, and any other unexpected
                # contents stay for a human rather than being
                # deleted unverified.
                if ! wasm_lock_run rmdir "$wasm_lock_dir" 2> /dev/null; then
                    echo "$2: could not remove the unowned bundle lock at $wasm_lock_dir; remove it by hand once no build or cleanup is running" >&2
                fi
                wasm_lock_dir=
                wasm_lock_token=
                wasm_lock_defer_end
                return 1
            fi
        fi
        if [ "$_wasm_lock_waited" -ge "$_wasm_lock_timeout" ]; then
            echo "$2: timed out waiting for the bundle lock at $_wasm_lock_path; if no build or cleanup is running, remove that directory and retry" >&2
            wasm_lock_defer_end
            return 1
        fi
        # Contention or a vanished rival: restore the caller's
        # traps before waiting, so a signal during the wait
        # exits promptly and a signal recorded during the
        # attempt above is honoured now, before sleeping.
        wasm_lock_defer_end
        sleep 1
        _wasm_lock_waited=$((_wasm_lock_waited + 1))
    done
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
# A pathname swap of the owner for a fifo between the regular
# file check and the read would block the read with signals
# deferred; that needs write access to the lock directory,
# which already permits deleting the bundle, and SIGKILL plus
# manual lock removal remains the recovery.
# A signal during a normal release is deferred across the
# verification and removal (see wasm_lock_defer_signals above):
# ownership state is cleared up front so the exit handler cannot
# double-release, which is exactly why an undeferred signal here
# used to strand a verified-owned lock.
wasm_lock_release() {
    [ -n "$wasm_lock_dir" ] || return 0
    wasm_lock_defer_begin
    _wasm_lock_release_status=0
    _wasm_lock_path=$wasm_lock_dir
    _wasm_lock_expected=$wasm_lock_token
    wasm_lock_dir=
    wasm_lock_token=
    if [ ! -e "$_wasm_lock_path" ] && [ ! -L "$_wasm_lock_path" ]; then
        wasm_lock_defer_end
        return 0
    fi
    if [ ! -d "$_wasm_lock_path" ] || [ -L "$_wasm_lock_path" ] \
        || [ ! -f "$_wasm_lock_path/owner" ] \
        || [ -L "$_wasm_lock_path/owner" ]; then
        echo "wallcron-wasm-lock: cannot verify ownership of the bundle lock at $_wasm_lock_path; leaving it in place" >&2
        _wasm_lock_release_status=1
    else
        # A group signal can kill a transition child in the
        # fork-to-ignore window before cat, rm or rmdir starts,
        # while this shell only records it as pending. Retry a
        # failed step once when a signal is pending: the retry
        # child inherits ignored dispositions after its own
        # window, and a genuine failure still fails closed.
        _wasm_lock_owner=
        if ! _wasm_lock_owner=$(trap '' HUP INT PIPE QUIT TERM USR1 USR2 ALRM XFSZ; cat "$_wasm_lock_path/owner" 2> /dev/null) \
            && { [ -z "$wasm_lock_pending_signal" ] \
                || ! _wasm_lock_owner=$(trap '' HUP INT PIPE QUIT TERM USR1 USR2 ALRM XFSZ; cat "$_wasm_lock_path/owner" 2> /dev/null); }; then
            echo "wallcron-wasm-lock: could not read the owner of the bundle lock at $_wasm_lock_path; leaving it in place" >&2
            _wasm_lock_release_status=1
        elif [ "$_wasm_lock_owner" != "$_wasm_lock_expected" ]; then
            echo "wallcron-wasm-lock: bundle lock at $_wasm_lock_path no longer records this process as owner; leaving it in place" >&2
            _wasm_lock_release_status=1
        # Remove the owner file and then the directory itself,
        # never recursively: anything planted inside the lock
        # meanwhile is not this process's to delete, and rmdir
        # failing on it reports the lock left behind instead
        # of destroying it. Each removal retries once under a
        # pending signal, for the fork window above; retrying
        # rm -f or rmdir after a partial success is harmless.
        elif { ! wasm_lock_run rm -f "$_wasm_lock_path/owner" \
                && { [ -z "$wasm_lock_pending_signal" ] \
                    || ! wasm_lock_run rm -f "$_wasm_lock_path/owner"; }; } \
            || { ! wasm_lock_run rmdir "$_wasm_lock_path" \
                && { [ -z "$wasm_lock_pending_signal" ] \
                    || ! wasm_lock_run rmdir "$_wasm_lock_path"; }; }; then
            echo "wallcron-wasm-lock: could not remove the bundle lock at $_wasm_lock_path; remove it by hand once no build or cleanup is running" >&2
            _wasm_lock_release_status=1
        fi
    fi
    # A deferred signal exits here with its status, whether the
    # release succeeded or refused an unverifiable lock.
    wasm_lock_defer_end
    return "$_wasm_lock_release_status"
}
