#!/bin/sh
set -eu

root_dir=$(CDPATH='' cd -- "$(dirname -- "$0")/../.." && pwd)
env_file="${1:-$root_dir/.env}"
docker_path=$(command -v docker)

if [ "${CRYPTO_SECRET+x}" = x ] || [ "${SERVER_CSRF_HMAC_SECRET+x}" = x ] || [ "${WORKFLOW_PAYLOAD_ENCRYPTION_SECRET+x}" = x ]; then
  echo "unset CRYPTO_SECRET, SERVER_CSRF_HMAC_SECRET and WORKFLOW_PAYLOAD_ENCRYPTION_SECRET before initializing .env" >&2
  exit 1
fi

umask 077
touch "$env_file"
chmod 600 "$env_file"

# Serialize initialization across the complete probe, validation, and
# generation sequence: two concurrent runs must not both observe an absent
# key and append different generated keys. The lock file is created with
# noclobber redirection (a single O_EXCL kernel open), not mkdir: some
# mkdir implementations (uutils coreutils in Ubuntu 26.04) check-then-create
# non-atomically and let synchronized waiters all acquire at once. Waiters
# re-probe after acquiring it and see the winner's generated values. A lock
# left by a killed process blocks later runs with instructions instead of
# silently generating a conflicting key.
lock_file="${env_file}.lock"
lock_attempts=0
while ! (set -C; : >"$lock_file") 2>/dev/null; do
  lock_attempts=$((lock_attempts + 1))
  if [ "$lock_attempts" -gt 30 ]; then
    echo "timed out waiting for $lock_file; if no initializer is running, remove it and retry" >&2
    exit 1
  fi
  sleep 1
done
trap 'rm -f "$lock_file"' 0
trap 'exit 129' 1
trap 'exit 130' 2
trap 'exit 143' 15

# Probe through the JSON service config, not --environment: the latter
# dumps the whole resolved environment, so a key-shaped line inside an
# unrelated multiline dotenv value would masquerade as a real assignment.
# The JSON form contains only the probe service's own environment, with
# values encoded on single lines.
compose_environment=$(
  unset CRYPTO_SECRET SERVER_CSRF_HMAC_SECRET WORKFLOW_PAYLOAD_ENCRYPTION_SECRET
  printf '%s\n' \
    'services:' \
    '  probe:' \
    '    image: scratch' \
    '    environment:' \
    '      CRYPTO_SECRET: ${CRYPTO_SECRET-}' \
    '      SERVER_CSRF_HMAC_SECRET: ${SERVER_CSRF_HMAC_SECRET-}' \
    '      WORKFLOW_PAYLOAD_ENCRYPTION_SECRET: ${WORKFLOW_PAYLOAD_ENCRYPTION_SECRET-}' \
    | env -i "$docker_path" compose --env-file "$env_file" -f - config --format json
)

# A payload key shared with a session key voids the isolation the separate
# secret exists for. Compare resolved values (never print them) and refuse.
resolved_secret() {
  # Not line-anchored: a fully minified JSON document puts every key on one
  # line. Secret values never contain a quote, so the value ends at the next
  # one whichever side the match starts from.
  printf '%s\n' "$compose_environment" | sed -n "s/.*\"$1\":[[:space:]]*\"\\([^\"]*\\)\".*/\\1/p"
}
payload_resolved=$(resolved_secret WORKFLOW_PAYLOAD_ENCRYPTION_SECRET)
if [ -n "$payload_resolved" ] && { [ "$payload_resolved" = "$(resolved_secret CRYPTO_SECRET)" ] || [ "$payload_resolved" = "$(resolved_secret SERVER_CSRF_HMAC_SECRET)" ]; }; then
  echo "WORKFLOW_PAYLOAD_ENCRYPTION_SECRET must be distinct from CRYPTO_SECRET and SERVER_CSRF_HMAC_SECRET" >&2
  exit 1
fi

# Generating the payload key is safe only when its assignment is absent or
# literally empty. Any other value the isolated probe could not resolve came
# from interpolation against the operator shell (including empty defaults
# and indirect references), and appending a generated key would silently
# orphan every stored workflow. Refuse before modifying the file further.
if ! printf '%s\n' "$compose_environment" | grep -q '"WORKFLOW_PAYLOAD_ENCRYPTION_SECRET":[[:space:]]*"[^"]'; then
  # Classify assignment presence with Compose itself: a sentinel-default
  # probe reports the key with an empty value whenever the parsed environment
  # contains it, even when that value came from unresolved interpolation,
  # and omits it entirely when no assignment exists in any accepted syntax.
  # Physical lines are then used only to confirm literal emptiness:
  # generation is allowed only when every line mentioning the key parses to
  # an empty value, so a fake empty assignment inside a multiline quoted
  # value cannot mask a real unresolved one.
  payload_assigned=0
  payload_probe_ok=0
  payload_probe=$(printf '%s\n' \
    'services:' \
    '  probe:' \
    '    image: scratch' \
    '    environment:' \
    '      WORKFLOW_PAYLOAD_ENCRYPTION_SECRET: ${WORKFLOW_PAYLOAD_ENCRYPTION_SECRET-sentinel}' \
    | env -i "$docker_path" compose --env-file "$env_file" -f - config --format json 2>/dev/null) && payload_probe_ok=1 || true
  # A nonzero probe exit is tolerated only with complete output (closing
  # brace present): some Compose versions exit nonzero after printing the
  # resolved config, but a truncated document must never classify as absent.
  payload_probe_complete=0
  if printf '%s\n' "$payload_probe" | grep -q '^}$'; then
    payload_probe_complete=1
  fi
  if printf '%s\n' "$payload_probe" | grep -q '"WORKFLOW_PAYLOAD_ENCRYPTION_SECRET":[[:space:]]*""'; then
    payload_assigned=1
  elif [ "$payload_probe_ok" != "1" ] && { [ "$payload_probe_complete" != "1" ] || ! printf '%s\n' "$payload_probe" | grep -q '"WORKFLOW_PAYLOAD_ENCRYPTION_SECRET":'; }; then
    echo "failed to probe WORKFLOW_PAYLOAD_ENCRYPTION_SECRET assignment; refusing to continue" >&2
    exit 1
  fi
  if [ "$payload_assigned" = "1" ]; then
    payload_bom=$(printf '\357\273\277')
    payload_refuse=0
    payload_candidates=0
    for payload_lineno in $(grep -n 'WORKFLOW_PAYLOAD_ENCRYPTION_SECRET' "$env_file" | grep -vE '^[0-9]+:[[:space:]]*#' | cut -d: -f1 || true); do
      payload_candidates=$((payload_candidates + 1))
      payload_line=$(sed -n "${payload_lineno}p" "$env_file" | sed "s/^${payload_bom}//; s/^[[:space:]]*//; s/^export[[:space:]][[:space:]]*//")
      payload_rest=${payload_line#WORKFLOW_PAYLOAD_ENCRYPTION_SECRET}
      if [ "$payload_rest" = "$payload_line" ] || ! printf '%s' "$payload_rest" | grep -qE '^[[:space:]]*[:=]'; then
        payload_refuse=1
      else
        payload_value=$(printf '%s' "$payload_rest" | sed 's/^[[:space:]]*[:=]//; s/[[:space:]][[:space:]]*#.*$//; s/^[[:space:]]*//; s/[[:space:]]*$//; s/^"\(.*\)"$/\1/; s/^'\''\(.*\)'\''$/\1/')
        if [ -n "$payload_value" ]; then
          payload_refuse=1
        fi
      fi
    done
    if [ "$payload_candidates" = "0" ]; then
      payload_refuse=1
    fi
    if [ "$payload_refuse" = "1" ]; then
      echo "WORKFLOW_PAYLOAD_ENCRYPTION_SECRET is set to a value this initializer cannot resolve; refusing to replace it with a generated key. Inline the literal key in $env_file instead." >&2
      exit 1
    fi
  fi
fi

if ! printf '%s\n' "$compose_environment" | grep -q '"CRYPTO_SECRET":[[:space:]]*"[^"]'; then
  crypto_secret=$(openssl rand -hex 16)
  [ -n "$crypto_secret" ] || { echo "OpenSSL did not generate CRYPTO_SECRET" >&2; exit 1; }
  printf '\nCRYPTO_SECRET=%s\n' "$crypto_secret" >> "$env_file"
fi
if ! printf '%s\n' "$compose_environment" | grep -q '"SERVER_CSRF_HMAC_SECRET":[[:space:]]*"[^"]'; then
  csrf_secret=$(openssl rand -hex 32)
  [ -n "$csrf_secret" ] || { echo "OpenSSL did not generate SERVER_CSRF_HMAC_SECRET" >&2; exit 1; }
  printf '\nSERVER_CSRF_HMAC_SECRET=%s\n' "$csrf_secret" >> "$env_file"
fi
if ! printf '%s\n' "$compose_environment" | grep -q '"WORKFLOW_PAYLOAD_ENCRYPTION_SECRET":[[:space:]]*"[^"]'; then
  payload_secret=$(openssl rand -hex 16)
  [ -n "$payload_secret" ] || { echo "OpenSSL did not generate WORKFLOW_PAYLOAD_ENCRYPTION_SECRET" >&2; exit 1; }
  echo "generated WORKFLOW_PAYLOAD_ENCRYPTION_SECRET: back it up with the database; a regenerated key cannot decrypt existing workflows" >&2
  printf '\nWORKFLOW_PAYLOAD_ENCRYPTION_SECRET=%s\n' "$payload_secret" >> "$env_file"
fi
