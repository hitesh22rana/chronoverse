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
# The lock is one file claimed with an exclusive create (set -C,
# O_EXCL), so the kernel is the only arbiter between simultaneous
# creators on Linux, macOS and Git Bash, and no flock (absent on
# macOS and Git Bash) is needed. An earlier design used a lock
# directory plus an owner file inside it; mkdir is not atomic
# everywhere (uutils coreutils can report success to two creators),
# and the resulting two-step claim and release protocol kept
# producing new interleavings, including a release that reported
# failure after a rival had already claimed the emptied directory.
# One file has no handoff state: a rival cannot claim until the
# holder removes the file, and removal is the holder's last step.
# The file's content is this process's ownership token, which
# release verifies before removing anything. A planted symlink
# or fifo at the lock path fails acquisition fast without being
# followed, truncated or opened; a directory there is waited on,
# since it is a holder from the previous lock design and a
# mixed-version run must serialize, never corrupt.
#
# The critical sections are a few renames or deletions, so waiting
# is normally instant. A holder killed hard enough to skip its
# exit trap leaves the lock file behind; rather than stealing it
# (a steal races a holder that is merely slow or suspended, and
# deleting a live holder's lock reopens the race this lock exists
# to close), acquisition fails closed after the timeout with the
# path to remove by hand once no build or cleanup is running. The
# timeout defaults to 120 seconds and can be overridden with
# WALLCRON_WASM_LOCK_TIMEOUT_SECONDS.

wasm_lock_path=
wasm_lock_token=
_wasm_lock_newline='
'
# Signal deferral across the short ownership transitions below.
# A signal landing while the claim write is in flight, or during
# the ownership read in a normal release, used to exit through
# the caller's trap with the lock stranded: the exit handler
# either had no token yet or had already had its ownership state
# cleared. Callers that install the conventional signal-exit
# traps (HUP 129, INT 130, PIPE 141, QUIT 131, TERM 143) set
# wasm_lock_defer_signals=1; the transitions then record a signal
# instead of acting on it, finish establishing or verifying
# ownership, restore the caller's traps, and only then exit with
# the signal status, so the exit handler releases a lock it can
# verify (or leaves a genuinely unverifiable one, exactly as
# before). Deferral is opt-in and the exit handler turns it off
# before releasing, so masking signals there is never undone.
# Token generation and waiting for a contended lock are not
# deferred: neither owns anything yet, so a signal there exits
# promptly through the caller's trap.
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


# Classifies the lock path in one observation where every
# verdict but absent is a positive type test. The residual
# form (exists, but not a regular file or directory) composed
# states that never existed under ordinary cooperating
# handoffs: absent for the type tests, then a rival's regular
# file for the existence test, reported as an invalid lock
# without consuming the timeout budget. Repeating the
# observation until two agreed did not fix that, because two
# successive handoffs fabricate the same residual verdict
# twice. Naming every remaining POSIX file type positively
# (fifo, socket, block and character device) makes invalid
# un-fabricatable: it is reported only when such an object was
# actually there at the instant of its test, and cooperating
# processes never create one. Symlink is likewise true at the
# instant of its test; dir and file are true of the path or,
# under a planted swap after the symlink test, of a symlink
# target, which the next classification or the ownership
# read then refuses. Absent was true at some instant under
# cooperating transitions and can be a composite only under
# planted rename swaps, the documented write-access class.
# Absent can be
# stale by the time it is acted on, but the exclusive create
# arbitrates that: a rival that appeared meanwhile makes the
# claim fail and acquisition reclassifies, and a fifo planted
# in that window remains the documented write-access residual
# below. Sets _wasm_lock_kind to absent, file, dir, symlink
# or invalid. A symlink is reported whatever it points at,
# including nothing, so it is never followed; dir is a holder
# from the previous lock design; invalid must not be opened.
wasm_lock_classify() {
    if [ -L "$_wasm_lock_path" ]; then
        _wasm_lock_kind=symlink
    elif [ -d "$_wasm_lock_path" ]; then
        _wasm_lock_kind=dir
    elif [ -f "$_wasm_lock_path" ]; then
        _wasm_lock_kind=file
    elif [ -p "$_wasm_lock_path" ] || [ -S "$_wasm_lock_path" ] \
        || [ -b "$_wasm_lock_path" ] || [ -c "$_wasm_lock_path" ]; then
        _wasm_lock_kind=invalid
    else
        _wasm_lock_kind=absent
    fi
}

# Sets _wasm_lock_random to 16 lowercase hex digits from
# /dev/urandom, or fails closed. Shared by the lock token and
# the build temporary names, both of which must not collide
# across pid namespaces sharing an output directory.
wasm_lock_random_hex() {
    # Capture od on its own and check its status before
    # transforming the output: in a pipeline the assignment
    # status is the last stage's, so an od that printed a
    # complete-looking value and then failed was accepted,
    # breaking the fail-closed contract above. The transform
    # is shell-only, removing the spaces and line breaks od
    # separates bytes with, so no second command can mask or
    # be masked. Each command substitution stays its own
    # assignment for the Git Bash signal property above.
    _wasm_lock_random_raw=$(od -An -N8 -tx1 /dev/urandom 2> /dev/null) || {
        echo "$1: could not generate a random token" >&2
        return 1
    }
    if [ "${#_wasm_lock_random_raw}" -gt 64 ]; then
        echo "$1: could not generate a random token" >&2
        return 1
    fi
    _wasm_lock_random=$_wasm_lock_random_raw
    while case "$_wasm_lock_random" in
        *' '* | *"$_wasm_lock_newline"*) true ;;
        *) false ;;
    esac; do
        case "$_wasm_lock_random" in
            *' '*)
                _wasm_lock_random=${_wasm_lock_random%% *}${_wasm_lock_random#* }
                ;;
            *)
                _wasm_lock_random=${_wasm_lock_random%%"$_wasm_lock_newline"*}${_wasm_lock_random#*"$_wasm_lock_newline"}
                ;;
        esac
    done
    case "$_wasm_lock_random" in
        *[!0-9a-f]* | "")
            echo "$1: could not generate a random token" >&2
            return 1
            ;;
    esac
    if [ "${#_wasm_lock_random}" -ne 16 ]; then
        echo "$1: could not generate a random token" >&2
        return 1
    fi
}

# Reads the lock file into _wasm_lock_owner with its exit
# status in _wasm_lock_read_status, checked independently of
# the token comparison: a read that fails without output
# would otherwise look like a mismatch, and a read that
# prints the token and then fails would release a lock whose
# ownership was never verified. A sentinel inside the
# substitution preserves trailing newlines, so the content
# must be exactly the token and its terminator; a file with
# extra blank lines is not this process's lock. The sentinel
# prints only when cat succeeded, preserving its status. One
# command substitution in its own assignment, as token
# generation requires under Git Bash.
wasm_lock_read_owner() {
    _wasm_lock_read_status=0
    _wasm_lock_owner=$(trap '' HUP INT PIPE QUIT TERM USR1 USR2 ALRM XFSZ; cat "$_wasm_lock_path" 2> /dev/null && printf x) \
        || _wasm_lock_read_status=$?
    if [ "$_wasm_lock_read_status" -eq 0 ]; then
        _wasm_lock_owner=${_wasm_lock_owner%x}
    fi
}

# Sets _wasm_lock_parent to the lock path's parent
# directory. Stripping the final component of a root lock
# path leaves empty, which is the root itself, not a
# missing parent.
wasm_lock_parent_dir() {
    _wasm_lock_parent=${_wasm_lock_path%/*}
    [ -n "$_wasm_lock_parent" ] || _wasm_lock_parent=/
}

# wasm_lock_acquire <output-dir> <caller-label>
# One shared timeout budget covers contention waits and absent
# retries alike, so the documented "fails closed after the
# timeout" holds however many rivals cycle through while this
# process waits.
wasm_lock_acquire() {
    _wasm_lock_timeout=${WALLCRON_WASM_LOCK_TIMEOUT_SECONDS:-120}
    case "$_wasm_lock_timeout" in
        *[!0-9]* | "" | ???????*)
            echo "$2: WALLCRON_WASM_LOCK_TIMEOUT_SECONDS must be an integer of at most six digits" >&2
            return 1
            ;;
    esac
    case "$1" in
        /) _wasm_lock_path=/.wallcron-wasm.lock ;;
        *) _wasm_lock_path=$1/.wallcron-wasm.lock ;;
    esac
    # The token is generated before anything is claimed, so a
    # signal here owns nothing and exits through the caller's
    # trap. Each command substitution is its own assignment:
    # under Git Bash a signal delivered during the first of two
    # substitutions in one assignment makes Bash fail processing
    # the deferred trap (exit 2, lock stranded), while successive
    # assignments honour it with the signal status. The random
    # part must be real: pid and second alone can collide across
    # pid namespaces sharing an output directory, so a failed or
    # short random read fails closed before any claim instead of
    # falling back to a predictable token.
    _wasm_lock_date=$(date +%s 2> /dev/null || echo 0)
    case "$_wasm_lock_date" in
        *[!0-9]* | "" | ?????????????????????*)
            _wasm_lock_date=0
            ;;
    esac
    wasm_lock_random_hex "$2" || return 1
    _wasm_lock_claim_token="$$ $_wasm_lock_date $_wasm_lock_random"
    _wasm_lock_waited=0
    _wasm_lock_absent_retries=0
    _wasm_lock_timeout_rechecked=0
    while :; do
        # Defer across the claim: the window between creating
        # the lock file and recording ownership in this process
        # is exactly where a signal would strand it.
        wasm_lock_defer_begin
        # Classify by type before claiming. Noclobber only
        # protects regular files: a bare exclusive-create
        # redirection onto a pre-planted fifo blocks opening it
        # in both dash and bash, so a fifo, socket or device at
        # the lock path must fail fast without ever being
        # opened, and a symlink must never be followed. A
        # regular file is a rival holder. A directory is a
        # holder from the previous lock design, waited on so a
        # mixed-version run serializes instead of corrupting;
        # the previous design fails fast against this file, so
        # exclusion holds in both directions. Only an absent
        # path is claimed. A fifo planted in the window between
        # this check and the claim can still block the claim;
        # that needs write access to the bundle directory, which
        # already permits deleting the bundle.
        wasm_lock_classify
        if [ "$_wasm_lock_kind" = symlink ]; then
            echo "$2: $_wasm_lock_path is a symlink, not a lock file; remove it and retry" >&2
            wasm_lock_defer_end
            return 1
        fi
        if [ "$_wasm_lock_kind" = invalid ]; then
            echo "$2: $_wasm_lock_path exists and is not a lock file; remove it and retry" >&2
            wasm_lock_defer_end
            return 1
        fi
        if [ "$_wasm_lock_kind" = absent ]; then
            # Open and write are separate steps with distinct
            # failures: exit 2 means the exclusive create lost
            # or was impossible and nothing of ours exists, exit
            # 3 means the file is ours but the token write or
            # close failed, leaving a partial lock that fails
            # closed for manual removal rather than being
            # deleted unverified or waited on as a rival. No
            # content inspection is needed to tell them apart,
            # and waiters never open a rival's lock file, so no
            # reader can block the holder's removal.
            _wasm_lock_claim_status=0
            (trap '' HUP INT PIPE QUIT TERM USR1 USR2 ALRM XFSZ; set -C; { exec 9> "$_wasm_lock_path"; } || exit 2; printf '%s\n' "$_wasm_lock_claim_token" >&9 || exit 3; exec 9>&- || exit 3) 2> /dev/null \
                || _wasm_lock_claim_status=$?
            if [ "$_wasm_lock_claim_status" -eq 0 ]; then
                wasm_lock_path=$_wasm_lock_path
                wasm_lock_token=$_wasm_lock_claim_token
                # Ownership is recorded; a signal deferred above
                # now exits through the caller's handler, which
                # can verify and release this lock instead of
                # stranding it.
                wasm_lock_defer_end
                return 0
            fi
            if [ "$_wasm_lock_claim_status" -eq 3 ]; then
                echo "$2: could not record ownership of the bundle lock at $_wasm_lock_path; remove it by hand once no build or cleanup is running" >&2
                wasm_lock_defer_end
                return 1
            fi
            wasm_lock_classify
            if [ "$_wasm_lock_kind" = symlink ] \
                || [ "$_wasm_lock_kind" = invalid ]; then
                # Something unclaimable appeared between the
                # classification and the claim. Reclassify at
                # the top of the loop so the verdict comes from
                # what is there now, not from the claim failure;
                # the retry bound below keeps a flipping path
                # on the timeout budget instead of spinning here.
                _wasm_lock_absent_retries=$((_wasm_lock_absent_retries + 1))
                if [ "$_wasm_lock_absent_retries" -le 3 ] \
                    && [ -z "$wasm_lock_pending_signal" ]; then
                    wasm_lock_defer_end
                    continue
                fi
            elif [ "$_wasm_lock_kind" = absent ]; then
                # The claim failed and no lock is there: either a
                # rival claimed and released between the type
                # check and the claim, or the create itself is
                # impossible (missing parent, permission). A few
                # immediate retries handle the single vanished
                # rival. Beyond that, repeated handoffs charge
                # the shared timeout budget through the
                # contention wait below instead of failing on a
                # fixed count before the deadline: a queue of
                # rivals each claiming and releasing inside this
                # window is contention, not a create error. A
                # missing parent fails fast, since waiting
                # cannot create it; a permission error waits out
                # the budget and then reports the same
                # diagnostic. A recorded signal is honoured
                # instead of retrying, so the exit stays prompt.
                _wasm_lock_absent_retries=$((_wasm_lock_absent_retries + 1))
                if [ "$_wasm_lock_absent_retries" -le 3 ] \
                    && [ -z "$wasm_lock_pending_signal" ]; then
                    wasm_lock_defer_end
                    continue
                fi
                wasm_lock_parent_dir
                if [ -z "$wasm_lock_pending_signal" ] \
                    && { [ ! -d "$_wasm_lock_parent" ] \
                        || [ "$_wasm_lock_waited" -ge "$_wasm_lock_timeout" ]; }; then
                    echo "$2: could not create the bundle lock at $_wasm_lock_path; check that the output directory exists and is writable" >&2
                    wasm_lock_defer_end
                    return 1
                fi
            fi
            # The claim lost to a rival that appeared between
            # the type check and the claim: fall through to the
            # contention wait, where the next iteration
            # classifies what is actually there.
        fi
        if [ "$_wasm_lock_waited" -ge "$_wasm_lock_timeout" ]; then
            # Reclassify before the timeout verdict: a rival
            # that released after the claim attempt above, or
            # an unclaimable path that replaced it, must not
            # be reported as a timeout from a stale
            # observation. Absent claims at the top of the
            # loop (bounded by the absent-retry diagnostic if
            # creation is genuinely impossible); symlink and
            # invalid fail there with their own verdict. The
            # reclassification happens at most once, so a path
            # flipping at the deadline cannot busy-loop past
            # the budget.
            if [ "$_wasm_lock_timeout_rechecked" -eq 0 ]; then
                _wasm_lock_timeout_rechecked=1
                wasm_lock_classify
                case "$_wasm_lock_kind" in
                    absent | symlink | invalid)
                        if [ -z "$wasm_lock_pending_signal" ]; then
                            wasm_lock_defer_end
                            continue
                        fi
                        ;;
                esac
            fi
            echo "$2: timed out waiting for the bundle lock at $_wasm_lock_path; if no build or cleanup is running, remove that file and retry" >&2
            wasm_lock_defer_end
            return 1
        fi
        # Contention: restore the caller's traps before waiting,
        # so a signal during the wait exits promptly and a signal
        # recorded during the attempt above is honoured now,
        # before sleeping.
        _wasm_lock_absent_retries=0
        wasm_lock_defer_end
        sleep 1
        _wasm_lock_waited=$((_wasm_lock_waited + 1))
    done
}

# Releases only a lock this process still owns. Ownership must be
# verified, not assumed: the lock file is read with its exit
# status checked independently of the token comparison, because a
# read that fails without output would otherwise look like a
# mismatch and report success with the lock left behind, and a
# read that prints the token and then fails would release a lock
# whose ownership was never actually verified. When ownership
# cannot be verified (read failure, missing or non-regular lock
# file, or a token that is no longer this process's, as when the
# file was removed by hand and another process acquired it) the
# lock is left untouched and the release returns nonzero, so the
# caller reports failure instead of success. A lock file that is
# already gone needs no release and succeeds. Removing the file
# is the last step and nothing follows it, so a rival claiming
# the instant the file disappears cannot turn this release into
# a failure. Returns nonzero likewise when a verified lock
# cannot be removed.
# A pathname swap of the lock for a fifo between the regular
# file check and the read would block the read with signals
# deferred; that needs write access to the bundle directory,
# which already permits deleting the bundle, and SIGKILL plus
# manual lock removal remains the recovery. Likewise a manual
# removal and rival claim between the verification read and the
# removal would delete the rival's file; that needs the same
# write access plus removing a live holder's lock by hand, which
# the timeout diagnostic already tells operators not to do while
# a build or cleanup is running.
# A signal during a normal release is deferred across the
# verification and removal (see wasm_lock_defer_signals above):
# ownership state is cleared up front so the exit handler cannot
# double-release, which is exactly why an undeferred signal here
# used to strand a verified-owned lock.
wasm_lock_release() {
    [ -n "$wasm_lock_path" ] || return 0
    wasm_lock_defer_begin
    _wasm_lock_release_status=0
    _wasm_lock_path=$wasm_lock_path
    _wasm_lock_expected=$wasm_lock_token
    wasm_lock_path=
    wasm_lock_token=
    wasm_lock_classify
    if [ "$_wasm_lock_kind" = absent ]; then
        wasm_lock_defer_end
        return 0
    fi
    if [ "$_wasm_lock_kind" != file ]; then
        echo "wallcron-wasm-lock: cannot verify ownership of the bundle lock at $_wasm_lock_path; leaving it in place" >&2
        _wasm_lock_release_status=1
    else
        # A group signal can kill a transition child in the
        # fork-to-ignore window before cat or rm starts, while
        # this shell only records it as pending. Retry a failed
        # step once when a signal is pending: the retry child
        # inherits ignored dispositions after its own window,
        # and a genuine failure still fails closed.
        _wasm_lock_owner=
        wasm_lock_read_owner
        if [ "$_wasm_lock_read_status" -ne 0 ] \
            && [ -n "$wasm_lock_pending_signal" ]; then
            wasm_lock_read_owner
        fi
        if [ "$_wasm_lock_read_status" -ne 0 ]; then
            # A read that failed because the lock disappeared
            # under it has nothing left to release; any other
            # shape still present fails closed unverified.
            wasm_lock_classify
            if [ "$_wasm_lock_kind" != absent ]; then
                echo "wallcron-wasm-lock: could not read the owner of the bundle lock at $_wasm_lock_path; leaving it in place" >&2
                _wasm_lock_release_status=1
            fi
        elif [ "$_wasm_lock_owner" != "$_wasm_lock_expected$_wasm_lock_newline" ]; then
            echo "wallcron-wasm-lock: bundle lock at $_wasm_lock_path no longer records this process as owner; leaving it in place" >&2
            _wasm_lock_release_status=1
        elif ! wasm_lock_run rm -f "$_wasm_lock_path"; then
            # Retry only after re-verifying ownership. The
            # first rm can remove our file and then be killed
            # by the pending signal before reporting success; a
            # rival may already have claimed a new lock file,
            # and a blind retry would delete the rival's lock
            # and break exclusion. Absent, or a foreign token,
            # means our lock is already gone and the release
            # has taken effect. Only our own token still
            # present is removed again.
            wasm_lock_classify
            if [ "$_wasm_lock_kind" = absent ]; then
                # The removal took effect and only its report
                # failed; there is nothing left to release.
                :
            elif [ -z "$wasm_lock_pending_signal" ]; then
                echo "wallcron-wasm-lock: could not remove the bundle lock at $_wasm_lock_path; remove it by hand once no build or cleanup is running" >&2
                _wasm_lock_release_status=1
            elif [ "$_wasm_lock_kind" = file ]; then
                # Classify before reading, as everywhere else: a
                # fifo swapped in here would block the read, and
                # a directory is a previous-design holder. Either
                # means our file is already gone, so the release
                # has taken effect and the path stays untouched.
                # A read that fails because a rival claimed and
                # released again under it reclassifies the same
                # way instead of failing a release that already
                # took effect; a regular file still present gets
                # one more read before failing closed.
                _wasm_lock_retry_attempts=0
                while :; do
                    _wasm_lock_retry_attempts=$((_wasm_lock_retry_attempts + 1))
                    _wasm_lock_owner=
                    wasm_lock_read_owner
                    if [ "$_wasm_lock_read_status" -eq 0 ]; then
                        break
                    fi
                    wasm_lock_classify
                    if [ "$_wasm_lock_kind" != file ]; then
                        _wasm_lock_read_status=0
                        _wasm_lock_owner=
                        break
                    fi
                    if [ "$_wasm_lock_retry_attempts" -ge 2 ]; then
                        break
                    fi
                done
                if [ "$_wasm_lock_read_status" -ne 0 ]; then
                    echo "wallcron-wasm-lock: could not verify the bundle lock at $_wasm_lock_path after a failed removal; leaving it in place" >&2
                    _wasm_lock_release_status=1
                elif [ "$_wasm_lock_owner" = "$_wasm_lock_expected$_wasm_lock_newline" ] \
                    && ! wasm_lock_run rm -f "$_wasm_lock_path"; then
                    echo "wallcron-wasm-lock: could not remove the bundle lock at $_wasm_lock_path; remove it by hand once no build or cleanup is running" >&2
                    _wasm_lock_release_status=1
                fi
            fi
        fi
    fi
    # A deferred signal exits here with its status, whether the
    # release succeeded or refused an unverifiable lock.
    wasm_lock_defer_end
    return "$_wasm_lock_release_status"
}
