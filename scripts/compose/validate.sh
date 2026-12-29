#!/bin/sh
set -eu
unset CRYPTO_SECRET SERVER_CSRF_HMAC_SECRET WORKFLOW_PAYLOAD_ENCRYPTION_SECRET

command -v docker >/dev/null 2>&1 || {
  echo "docker is required to validate Compose configuration" >&2
  exit 1
}
command -v jq >/dev/null 2>&1 || {
  echo "jq is required to validate Compose configuration" >&2
  exit 1
}

root_dir=$(CDPATH='' cd -- "$(dirname -- "$0")/../.." && pwd)
tmp_dir=$(mktemp -d)
trap 'rm -rf "$tmp_dir"' EXIT HUP INT TERM

file_permissions() {
  if stat -f '%Lp' "$1" >/dev/null 2>&1; then
    stat -f '%Lp' "$1"
  else
    stat -c '%a' "$1"
  fi
}

render_compose() {
  compose_file=$1
  output_file=$2

  if [ "$compose_file" = "compose.prod.yaml" ]; then
    KAFKA_SSL_KEYSTORE_PASSWORD=0123456789abcdef0123456789abcdef \
      KAFKA_SSL_TRUSTSTORE_PASSWORD=abcdef0123456789abcdef0123456789 \
      POSTGRES_PASSWORD=compose-validation \
      CLICKHOUSE_PASSWORD=compose-validation \
      MEILI_MASTER_KEY=compose-validation \
      CRYPTO_SECRET=0123456789abcdef0123456789abcdef \
      SERVER_CSRF_HMAC_SECRET=abcdef0123456789abcdef0123456789 \
      WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=fedcba9876543210fedcba9876543210 \
      GF_SECURITY_ADMIN_PASSWORD=compose-validation \
      docker compose -f "$root_dir/$compose_file" config --format json > "$output_file"
  else
    CRYPTO_SECRET=0123456789abcdef0123456789abcdef \
      SERVER_CSRF_HMAC_SECRET=abcdef0123456789abcdef0123456789 \
      WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=fedcba9876543210fedcba9876543210 \
      docker compose -f "$root_dir/$compose_file" config --format json > "$output_file"
  fi
}

validate_compose() {
  compose_file=$1
  output_file="$tmp_dir/$compose_file.json"
  render_compose "$compose_file" "$output_file"

  nested_mounts=$(jq -r '
    [
      .services
      | to_entries[]
      | .key as $service
      | (.value.volumes // []) as $volumes
      | $volumes[] as $parent
      | select($parent.read_only == true)
      | $volumes[] as $child
      | select(
          $child.target != $parent.target
          and ($child.target | startswith($parent.target + "/"))
        )
      | "\($service): \($child.target) is nested below read-only \($parent.target)"
    ]
    | .[]
  ' "$output_file")
  if [ -n "$nested_mounts" ]; then
    echo "$compose_file contains mount targets that Docker cannot create:" >&2
    echo "$nested_mounts" >&2
    exit 1
  fi

  if ! jq -e '
    .services as $s
    | $s["docker-proxy"].healthcheck.test == ["CMD", "nc", "-z", "-w", "1", "127.0.0.1", "2376"]
      and $s["runtime-agent"].depends_on["workload-firewall"].condition == "service_healthy"
      and all(["runtime-agent", "workflow-worker", "execution-worker"][];
        $s[.].depends_on["docker-proxy"].condition == "service_healthy" and
        $s[.].depends_on["init-database-migration"].condition == "service_completed_successfully")
  ' "$output_file" >/dev/null; then
    echo "$compose_file must gate Docker clients on proxy readiness and database migration" >&2
    exit 1
  fi

  if ! jq -e '
    . as $root
    | ["runtime-agent", "workflow-worker", "execution-worker"]
    | all(
        .[];
        . as $role
        | $root.services[$role] as $service
        | ([
            $service.volumes[]?
            | select(
                .target == "/docker-proxy-certs"
                and .read_only == true
                and (.source | endswith("/" + $role))
              )
          ] | length == 1)
        and $service.environment.DOCKER_PROXY_TLS_CA_FILE == "/docker-proxy-certs/ca.crt"
        and $service.environment.DOCKER_PROXY_TLS_CERT_FILE == "/docker-proxy-certs/client.crt"
        and $service.environment.DOCKER_PROXY_TLS_KEY_FILE == "/docker-proxy-certs/client.key"
      )
  ' "$output_file" >/dev/null; then
    echo "$compose_file does not isolate every Docker proxy client role" >&2
    exit 1
  fi

  # No service (except init-certs) should mount the whole ./certs tree or the
  # ./certs/issuers subtree, which would expose every issuer private key.
  if jq -e '[.services | to_entries[] | select(.key != "init-certs") | .value.volumes // [] | any(.target == "/certs" or ((.source // "") | test("(^|/)certs(/issuers)?/?$")))] | any' "$output_file" >/dev/null; then
    echo "$compose_file mounts whole ./certs tree (exposes all issuer private keys); mount only own private + pubs + trusted.json + needed TLS subtrees" >&2
    exit 1
  fi

  # No runtime service may mount the ./certs/ca directory (it holds ca.key);
  # mount ca.crt as a file instead. init-certs needs the directory rw.
  if jq -e '[.services | to_entries[] | select(.key != "init-certs") | .value.volumes // [] | any((.source // "") | endswith("/certs/ca"))] | any' "$output_file" >/dev/null; then
    echo "$compose_file mounts ./certs/ca directory into a runtime service (exposes ca.key); mount ca.crt as a file" >&2
    exit 1
  fi

  if [ "$compose_file" = "compose.prod.yaml" ] && ! jq -e '
    .services as $services
    | ($services.clickhouse.healthcheck.test[0] == "CMD")
      and ($services.clickhouse.healthcheck.test | contains(["--password=compose-validation"]))
      and ($services["init-certs"].entrypoint[2] | contains("<password from_env=\"CLICKHOUSE_PASSWORD\"/>"))
      and ([
        "init-database-migration",
        "jobs-service",
        "workflow-worker",
        "joblogs-processor"
      ] | all(.[]; $services[.].environment.MEILISEARCH_MASTER_KEY == "compose-validation"))
  ' "$output_file" >/dev/null; then
    echo "$compose_file does not propagate ClickHouse or Meilisearch credentials consistently" >&2
    exit 1
  fi
}

validate_env_init() {
  env_file="$tmp_dir/.env"
  output_file="$tmp_dir/compose.dev.env.json"
  printf 'GRAFANA_HOST_PORT=3100\n' > "$env_file"
  original_checksum=$(cksum "$env_file")
  if CRYPTO_SECRET=0123456789abcdef0123456789abcdef \
    "$root_dir/scripts/compose/init-env.sh" "$env_file" >/dev/null 2>&1; then
    echo "dotenv initializer accepted an exported server secret" >&2
    exit 1
  fi
  [ "$original_checksum" = "$(cksum "$env_file")" ]

  mkdir "$tmp_dir/bin"
  printf '#!/bin/sh\nexit 1\n' > "$tmp_dir/bin/openssl"
  chmod +x "$tmp_dir/bin/openssl"
  chmod 644 "$env_file"
  if PATH="$tmp_dir/bin:$PATH" "$root_dir/scripts/compose/init-env.sh" "$env_file" >/dev/null 2>&1; then
    echo "dotenv initializer ignored an OpenSSL failure" >&2
    exit 1
  fi
  [ "$original_checksum" = "$(cksum "$env_file")" ]
  [ "$(file_permissions "$env_file")" = 600 ]

  printf 'CRYPTO_SECRET=${SEED}\nSERVER_CSRF_HMAC_SECRET=abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789\n' > "$env_file"
  SEED=ambient-only "$root_dir/scripts/compose/init-env.sh" "$env_file" >/dev/null 2>&1
  grep -Eq '^CRYPTO_SECRET=[[:xdigit:]]{32}$' "$env_file"
  grep -Eq '^WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=[[:xdigit:]]{32}$' "$env_file"
  interpolation_checksum=$(cksum "$env_file")
  "$root_dir/scripts/compose/init-env.sh" "$env_file" >/dev/null 2>&1
  [ "$interpolation_checksum" = "$(cksum "$env_file")" ]

  printf 'GRAFANA_HOST_PORT=3100\nexport CRYPTO_SECRET=0123456789abcdef0123456789abcdef\nSERVER_CSRF_HMAC_SECRET="" # intentionally unset\n' > "$env_file"

  "$root_dir/scripts/compose/init-env.sh" "$env_file"
  first_checksum=$(cksum "$env_file")
  "$root_dir/scripts/compose/init-env.sh" "$env_file"

  [ "$first_checksum" = "$(cksum "$env_file")" ]
  grep -q '^export CRYPTO_SECRET=0123456789abcdef0123456789abcdef$' "$env_file"
  grep -q '^SERVER_CSRF_HMAC_SECRET="" # intentionally unset$' "$env_file"
  [ "$(grep -c '^GRAFANA_HOST_PORT=3100$' "$env_file")" -eq 1 ]
  [ "$(file_permissions "$env_file")" = 600 ]

  docker compose --env-file "$env_file" -f "$root_dir/compose.dev.yaml" config --format json > "$output_file"
  jq -e '
    .services.server.environment.CRYPTO_SECRET | length == 32
  ' "$output_file" >/dev/null
  jq -e '
    .services.server.environment.SERVER_CSRF_HMAC_SECRET | length == 64
  ' "$output_file" >/dev/null
  jq -e '
    .services["workflows-service"].environment.WORKFLOW_PAYLOAD_ENCRYPTION_SECRET | length == 32
  ' "$output_file" >/dev/null

  # An externally interpolated payload key must be refused, never replaced:
  # the isolated probe cannot resolve it, and appending a generated key
  # would orphan every stored workflow.
  printf 'WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=${PAYLOAD_KEY_FROM_SHELL}\n' > "$env_file"
  payload_refusal_checksum=$(cksum "$env_file")
  if "$root_dir/scripts/compose/init-env.sh" "$env_file" >/dev/null 2>&1; then
    echo "dotenv initializer replaced an externally interpolated payload key" >&2
    exit 1
  fi
  [ "$payload_refusal_checksum" = "$(cksum "$env_file")" ]

  # A reference defined in the same file resolves through Compose and must
  # be preserved verbatim, with no generated replacement appended.
  printf 'PAYLOAD_KEY_FROM_SHELL=0123456789abcdef0123456789abcdef\nWORKFLOW_PAYLOAD_ENCRYPTION_SECRET=${PAYLOAD_KEY_FROM_SHELL}\n' > "$env_file"
  "$root_dir/scripts/compose/init-env.sh" "$env_file"
  [ "$(grep -c '^WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=' "$env_file")" -eq 1 ]
  grep -q '^WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=${PAYLOAD_KEY_FROM_SHELL}$' "$env_file"

  # An empty default still depends on the shell for its value, so it must be
  # refused exactly like a directly unresolved reference.
  printf 'WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=${PAYLOAD_KEY_FROM_SHELL:-}\n' > "$env_file"
  payload_refusal_checksum=$(cksum "$env_file")
  if "$root_dir/scripts/compose/init-env.sh" "$env_file" >/dev/null 2>&1; then
    echo "dotenv initializer replaced a payload key with an empty default" >&2
    exit 1
  fi
  [ "$payload_refusal_checksum" = "$(cksum "$env_file")" ]

  # An indirect reference through an alias defined in the same file still
  # depends on the shell at the end of the chain and must be refused.
  printf 'ALIAS=${PAYLOAD_KEY_FROM_SHELL}\nWORKFLOW_PAYLOAD_ENCRYPTION_SECRET=${ALIAS}\n' > "$env_file"
  payload_refusal_checksum=$(cksum "$env_file")
  if "$root_dir/scripts/compose/init-env.sh" "$env_file" >/dev/null 2>&1; then
    echo "dotenv initializer replaced an indirectly interpolated payload key" >&2
    exit 1
  fi
  [ "$payload_refusal_checksum" = "$(cksum "$env_file")" ]

  # Colon-separated assignments (with or without export) are accepted by
  # Compose but must be classified like equals-separated ones.
  for payload_assignment in 'WORKFLOW_PAYLOAD_ENCRYPTION_SECRET: ${PAYLOAD_KEY_FROM_SHELL}' 'export WORKFLOW_PAYLOAD_ENCRYPTION_SECRET: ${PAYLOAD_KEY_FROM_SHELL}'; do
    printf '%s\n' "$payload_assignment" > "$env_file"
    payload_refusal_checksum=$(cksum "$env_file")
    if "$root_dir/scripts/compose/init-env.sh" "$env_file" >/dev/null 2>&1; then
      echo "dotenv initializer replaced a colon-separated payload key" >&2
      exit 1
    fi
    [ "$payload_refusal_checksum" = "$(cksum "$env_file")" ]
  done

  # A BOM-prefixed assignment is likewise accepted by Compose and must not
  # be mistaken for an absent key.
  printf '\357\273\277WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=${PAYLOAD_KEY_FROM_SHELL}\n' > "$env_file"
  payload_refusal_checksum=$(cksum "$env_file")
  if "$root_dir/scripts/compose/init-env.sh" "$env_file" >/dev/null 2>&1; then
    echo "dotenv initializer replaced a BOM-prefixed payload key" >&2
    exit 1
  fi
  [ "$payload_refusal_checksum" = "$(cksum "$env_file")" ]

  # A colon-separated literal resolves through Compose and is preserved.
  printf 'WORKFLOW_PAYLOAD_ENCRYPTION_SECRET: 0123456789abcdef0123456789abcdef\n' > "$env_file"
  "$root_dir/scripts/compose/init-env.sh" "$env_file"
  [ "$(grep -c '^WORKFLOW_PAYLOAD_ENCRYPTION_SECRET' "$env_file")" -eq 1 ]
  grep -q '^WORKFLOW_PAYLOAD_ENCRYPTION_SECRET: 0123456789abcdef0123456789abcdef$' "$env_file"

  # A fake empty assignment inside a multiline quoted value must not mask a
  # real unresolved assignment above it.
  {
    printf '%s\n' 'WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=${PAYLOAD_KEY_FROM_SHELL}'
    printf '%s\n' "TEMPLATE='settings"
    printf '%s\n' 'WORKFLOW_PAYLOAD_ENCRYPTION_SECRET='
    printf '%s\n' "end'"
  } > "$env_file"
  payload_refusal_checksum=$(cksum "$env_file")
  if "$root_dir/scripts/compose/init-env.sh" "$env_file" >/dev/null 2>&1; then
    echo "dotenv initializer replaced a payload key hidden by a multiline value" >&2
    exit 1
  fi
  [ "$payload_refusal_checksum" = "$(cksum "$env_file")" ]

  # A key mentioned only inside a multiline quoted value is not assigned, so
  # generation proceeds and appends exactly one real assignment.
  {
    printf '%s\n' "TEMPLATE='settings"
    printf '%s\n' 'WORKFLOW_PAYLOAD_ENCRYPTION_SECRET='
    printf '%s\n' "end'"
  } > "$env_file"
  "$root_dir/scripts/compose/init-env.sh" "$env_file"
  grep -q "^TEMPLATE='settings$" "$env_file"
  [ "$(grep -cE '^WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=[0-9a-f]{32}$' "$env_file")" -eq 1 ]

  # A non-empty key-shaped line inside a multiline quoted value is still
  # not an assignment: generation must proceed (the JSON probe only sees
  # the probe service's own environment).
  {
    printf '%s\n' "TEMPLATE='settings"
    printf '%s\n' 'WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=example'
    printf '%s\n' "end'"
  } > "$env_file"
  "$root_dir/scripts/compose/init-env.sh" "$env_file"
  grep -q "^TEMPLATE='settings$" "$env_file"
  grep -q '^WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=example$' "$env_file"
  [ "$(grep -cE '^WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=[0-9a-f]{32}$' "$env_file")" -eq 1 ]

  # A literally empty assignment is safe to generate over.
  printf 'WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=\n' > "$env_file"
  "$root_dir/scripts/compose/init-env.sh" "$env_file"
  [ "$(grep -cE '^WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=[0-9a-f]{32}$' "$env_file")" -eq 1 ]

  # Concurrent initializers must serialize and generate exactly one key.
  printf 'GRAFANA_HOST_PORT=3100\n' > "$env_file"
  init_pids=""
  for _ in 1 2 3 4 5; do
    "$root_dir/scripts/compose/init-env.sh" "$env_file" >/dev/null 2>&1 &
    init_pids="$init_pids $!"
  done
  for init_pid in $init_pids; do
    wait "$init_pid"
  done
  [ "$(grep -cE '^WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=[0-9a-f]{32}$' "$env_file")" -eq 1 ]
  [ ! -e "$env_file.lock" ]

  # An interrupted initializer must exit by signal (releasing the lock via
  # the exit trap only), never continue generating after releasing it.
  mkdir "$tmp_dir/fakebin"
  printf '#!/bin/sh\nsleep 5\n' > "$tmp_dir/fakebin/docker"
  chmod +x "$tmp_dir/fakebin/docker"
  printf 'GRAFANA_HOST_PORT=3100\n' > "$env_file"
  PATH="$tmp_dir/fakebin:$PATH" "$root_dir/scripts/compose/init-env.sh" "$env_file" >/dev/null 2>&1 &
  init_pid=$!
  sleep 1
  kill -TERM "$init_pid"
  init_code=0
  wait "$init_pid" || init_code=$?
  [ "$init_code" -eq 143 ]
  [ ! -e "$env_file.lock" ]
  if grep -q '^WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=[0-9a-f]' "$env_file"; then
    echo "interrupted initializer generated a payload key after releasing its lock" >&2
    exit 1
  fi

  # A failing sentinel probe must refuse, never look like an absent key:
  # the stub delegates the first probe to real Compose and fails the second
  # with no output, so classification has nothing usable to read.
  real_docker=$(command -v docker)
  mkdir "$tmp_dir/probebin"
  printf '#!/bin/sh\ncount_file="%s/probe-count"\nn=$(cat "$count_file" 2>/dev/null || echo 0)\nn=$((n + 1))\necho "$n" > "$count_file"\nif [ "$n" -ge 2 ]; then exit 3; fi\nexec %s "$@"\n' "$tmp_dir" "$real_docker" > "$tmp_dir/probebin/docker"
  chmod +x "$tmp_dir/probebin/docker"
  printf 'WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=${PAYLOAD_KEY_FROM_SHELL}\n' > "$env_file"
  payload_refusal_checksum=$(cksum "$env_file")
  if PATH="$tmp_dir/probebin:$PATH" "$root_dir/scripts/compose/init-env.sh" "$env_file" >/dev/null 2>&1; then
    echo "dotenv initializer replaced a payload key after a failed assignment probe" >&2
    exit 1
  fi
  [ "$payload_refusal_checksum" = "$(cksum "$env_file")" ]

  # A truncated probe document (key present, no closing brace, nonzero
  # exit) must also refuse: partial output never classifies as absent.
  mkdir "$tmp_dir/partialbin"
  printf '#!/bin/sh\ncount_file="%s/partial-count"\nn=$(cat "$count_file" 2>/dev/null || echo 0)\nn=$((n + 1))\necho "$n" > "$count_file"\nif [ "$n" -ge 2 ]; then echo %s; exit 3; fi\nexec %s "$@"\n' "$tmp_dir" "'{\"WORKFLOW_PAYLOAD_ENCRYPTION_SECRET\":\"sentinel\"'" "$real_docker" > "$tmp_dir/partialbin/docker"
  chmod +x "$tmp_dir/partialbin/docker"
  printf 'WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=${PAYLOAD_KEY_FROM_SHELL}\n' > "$env_file"
  payload_refusal_checksum=$(cksum "$env_file")
  if PATH="$tmp_dir/partialbin:$PATH" "$root_dir/scripts/compose/init-env.sh" "$env_file" >/dev/null 2>&1; then
    echo "dotenv initializer replaced a payload key after a truncated assignment probe" >&2
    exit 1
  fi
  [ "$payload_refusal_checksum" = "$(cksum "$env_file")" ]

  # A non-empty default resolves in the isolated probe and is preserved.
  printf 'WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=${PAYLOAD_KEY_FROM_SHELL:-0123456789abcdef0123456789abcdef}\n' > "$env_file"
  "$root_dir/scripts/compose/init-env.sh" "$env_file"
  [ "$(grep -c '^WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=' "$env_file")" -eq 1 ]
  grep -q '^WORKFLOW_PAYLOAD_ENCRYPTION_SECRET=${PAYLOAD_KEY_FROM_SHELL:-0123456789abcdef0123456789abcdef}$' "$env_file"

  # A payload key equal to a session key is refused, never silently kept.
  printf 'CRYPTO_SECRET=0123456789abcdef0123456789abcdef\nWORKFLOW_PAYLOAD_ENCRYPTION_SECRET=0123456789abcdef0123456789abcdef\n' > "$env_file"
  payload_refusal_checksum=$(cksum "$env_file")
  if "$root_dir/scripts/compose/init-env.sh" "$env_file" >/dev/null 2>&1; then
    echo "dotenv initializer accepted a payload key equal to CRYPTO_SECRET" >&2
    exit 1
  fi
  [ "$payload_refusal_checksum" = "$(cksum "$env_file")" ]
}

validate_env_init
validate_compose compose.dev.yaml
validate_compose compose.prod.yaml

# Exercise the production password guard before any certificate files are touched.
prod_json="$tmp_dir/compose.prod.yaml.json"
jq -r '.services["init-certs"].entrypoint[2]' "$prod_json" | sed 's/\$\$/$/g; /AUTH_ISSUERS=/,$d' > "$tmp_dir/kafka-password-guard.sh"
for bad_password in '' chronoverse 0123456789abcdef0123456789abcdefZ; do
  for bad_variable in KAFKA_SSL_KEYSTORE_PASSWORD KAFKA_SSL_TRUSTSTORE_PASSWORD; do
    if env KAFKA_SSL_KEYSTORE_PASSWORD=0123456789abcdef0123456789abcdef \
      KAFKA_SSL_TRUSTSTORE_PASSWORD=abcdef0123456789abcdef0123456789 \
      "$bad_variable=$bad_password" sh -e "$tmp_dir/kafka-password-guard.sh" >/dev/null 2>&1; then
      echo "production Kafka accepted an invalid $bad_variable" >&2
      exit 1
    fi
  done
done
KAFKA_SSL_KEYSTORE_PASSWORD=0123456789abcdef0123456789abcdef \
  KAFKA_SSL_TRUSTSTORE_PASSWORD=abcdef0123456789abcdef0123456789 \
  sh -e "$tmp_dir/kafka-password-guard.sh"
jq -e '
  .services["init-certs"].environment.KAFKA_SSL_KEYSTORE_PASSWORD == "0123456789abcdef0123456789abcdef"
  and .services["init-certs"].environment.KAFKA_SSL_TRUSTSTORE_PASSWORD == "abcdef0123456789abcdef0123456789"
  and (.services["init-kafka-topics"].entrypoint[2] | contains("cat /etc/kafka/secrets/keystore_creds.txt") and contains("cat /etc/kafka/secrets/truststore_creds.txt") and contains("cat /etc/kafka/secrets/key_creds.txt"))
' "$prod_json" >/dev/null

validate_auth_bundle() {
  # Per-issuer JWT keys must be wired through build args, Compose init-certs, and K8s volumes.
  for svc in users-service workflows-service jobs-service notifications-service analytics-service scheduling-worker workflow-worker execution-worker runtime-agent joblogs-processor analytics-processor outbox-relay server; do
    if ! grep -q "PRIVATE_KEY_PATH=certs/issuers/$svc/auth.ed" "$root_dir/compose.dev.yaml"; then
      echo "compose.dev.yaml missing per-issuer key for $svc" >&2
      exit 1
    fi
    if ! grep -q "PUBLIC_KEY_PATH=certs/issuers/$svc/auth.ed.pub" "$root_dir/compose.dev.yaml"; then
      echo "compose.dev.yaml missing per-issuer public key for $svc" >&2
      exit 1
    fi
  done
  # database-migration reuses server key; ensure it is per-issuer as well
  if ! grep -q "PRIVATE_KEY_PATH=certs/issuers/server/auth.ed" "$root_dir/compose.dev.yaml"; then
    echo "compose.dev.yaml missing per-issuer key for database-migration (server)" >&2
    exit 1
  fi
  # init-certs must generate per-issuer keys and trusted bundle
  for f in compose.dev.yaml compose.prod.yaml; do
    if ! grep -q 'AUTH_ISSUERS=' "$root_dir/$f"; then
      echo "$f init-certs does not generate per-issuer keys (missing AUTH_ISSUERS)" >&2
      exit 1
    fi
    if ! grep -q 'issuers/trusted.json' "$root_dir/$f"; then
      echo "$f init-certs does not generate trusted.json bundle" >&2
      exit 1
    fi
    if grep -q 'cp -f /certs/issuers/server/auth.ed /certs/auth.ed' "$root_dir/$f"; then
      echo "$f must not copy the server private key to a shared auth path" >&2
      exit 1
    fi
  done
  # init-certs cert-bootstrap must also be per-issuer
  if ! grep -q 'AUTH_ISSUERS=' "$root_dir/infra/k8s/overlays/local/cert-bootstrap.yaml"; then
    echo "infra/k8s/overlays/local/cert-bootstrap.yaml init-certs is not per-issuer" >&2
    exit 1
  fi
  if ! grep -q 'issuers/trusted.json' "$root_dir/infra/k8s/base/workloads.yaml"; then
    echo "infra/k8s/base/workloads.yaml does not mount trusted.json bundle" >&2
    exit 1
  fi
  for f in infra/k8s/overlays/local/cert-bootstrap.yaml scripts/k8s/setup.sh; do
    if grep -Fq '\"%s\": {\"iss\":' "$root_dir/$f"; then
      echo "$f escapes quotes inside a single-quoted printf and emits invalid JSON" >&2
      exit 1
    fi
  done
  local_kustomization="$root_dir/infra/k8s/overlays/local/kustomization.yaml"
  issuer_mounts=$(grep -c 'subPath: issuers/' "$local_kustomization")
  isolated_issuer_mounts=$(grep -B2 'subPath: issuers/' "$local_kustomization" | grep -c 'name: auth-certs')
  if [ "$issuer_mounts" -ne "$isolated_issuer_mounts" ] || ! grep -q 'claimName: auth-certs-pvc' "$root_dir/infra/k8s/overlays/local/cert-bootstrap.yaml"; then
    echo "local Kubernetes issuer material must use only the isolated auth-certs PVC" >&2
    exit 1
  fi
  # Check expanded recipes so shared Make rules retain each binary's issuer.
  for cmd_dir in "$root_dir"/cmd/*; do
    svc=${cmd_dir##*/}
    # wallcron-wasm is the dashboard schedule preview bundle, not a
    # service binary: it has no issuer keys and no build target.
    [ "$svc" != wallcron-wasm ] || continue
    issuer=$svc
    [ "$svc" != database-migration ] || issuer=server
    recipe=$(make -s -n -C "$root_dir" -o dependencies "build/$svc")
    for key in "authPrivateKeyPath=certs/issuers/$issuer/auth.ed'" "authPublicKeyPath=certs/issuers/$issuer/auth.ed.pub'"; do
      if ! printf '%s\n' "$recipe" | grep -Fq "$key"; then
        echo "Makefile does not inject $key for $svc" >&2
        exit 1
      fi
    done
  done
  # Auth package must expose kid-aware bundle
  if ! grep -q 'kidForKey' "$root_dir/internal/pkg/auth/bundle.go"; then
    echo "internal/pkg/auth/bundle.go missing kid handling" >&2
    exit 1
  fi
  if ! grep -q 'trusted.json' "$root_dir/internal/pkg/auth/bundle.go" && ! grep -q 'trusted.json' "$root_dir/internal/pkg/auth/auth.go"; then
    echo "internal/pkg/auth bundle verification missing trusted.json handling" >&2
    exit 1
  fi
}

validate_auth_bundle

validate_k8s_network_lockdown() {
  # Invariants: default-deny with scoped allows, every pod spec opts out of
  # the API token mount, the unused service account stays deleted, and
  # node-CIDR placeholders survive until setup.sh fills them in.
  if ! grep -q 'name: chronoverse-default-deny' "$root_dir/infra/k8s/base/network-policy.yaml"; then
    echo "infra/k8s/base/network-policy.yaml lost the default-deny policy" >&2
    exit 1
  fi
  if grep -rq 'chronoverse-sa' "$root_dir/infra/k8s/base"; then
    echo "infra/k8s/base still references the removed chronoverse-sa" >&2
    exit 1
  fi
  for f in \
    infra/k8s/base/workloads.yaml \
    infra/k8s/base/docker-proxy.yaml \
    infra/k8s/base/nginx.yaml \
    infra/k8s/base/pgbouncer.yaml \
    infra/k8s/base/init-kafka-topics.yaml \
    infra/k8s/overlays/production/infrastructure.yaml \
    infra/k8s/overlays/local/infrastructure.yaml \
  ; do
    templates=$(grep -c 'template:$' "$root_dir/$f" || true)
    unmounted=$(grep -c 'automountServiceAccountToken: false' "$root_dir/$f" || true)
    if [ "$templates" != "$unmounted" ]; then
      echo "$f has pod specs without automountServiceAccountToken: false" >&2
      exit 1
    fi
  done
  if [ "$(grep -c '192.0.2.1/32' "$root_dir/infra/k8s/base/network-policy.yaml" || true)" -ne 3 ]; then
    echo "infra/k8s/base/network-policy.yaml must keep three TEST-NET node-CIDR placeholders" >&2
    exit 1
  fi
  # Any pod or namespace peer reopens pod traffic to the upstreams, in
  # any YAML style. Only the policy's own 2-space podSelector (the
  # deny-all target, not a peer) is allowed; comments are ignored.
  if awk '/^  name: /{pol=$2} pol=="chronoverse-kubelet-probes" {line=$0; sub(/#.*/, "", line); if ((line ~ /podSelector/ && line !~ /^  podSelector:[[:space:]]*$/) || (line ~ /namespaceSelector/ && line !~ /^  namespaceSelector:[[:space:]]*$/)) print line}' \
    "$root_dir/infra/k8s/base/network-policy.yaml" | grep -q .; then
    echo "chronoverse-kubelet-probes must admit node addresses only, not pods" >&2
    exit 1
  fi
  for policy in \
    chronoverse-runtime-agent-postgres \
    chronoverse-runtime-agent-telemetry \
    chronoverse-frontend \
    chronoverse-kubelet-probes \
    chronoverse-egress \
  ; do
    if ! grep -q "name: $policy" "$root_dir/scripts/k8s/setup.sh"; then
      echo "scripts/k8s/setup.sh stopped patching node CIDRs into $policy" >&2
      exit 1
    fi
  done

  # Pod-network ingress controllers reach nginx from their own pod
  # addresses, which no node CIDR covers, so the frontend policy selects
  # them in ingress rule 1. Rule 0 stays the node rule setup.sh replaces;
  # dropping or reordering either one re-blocks those controllers.
  frontend_policy=$(sed -n '/^  name: chronoverse-frontend$/,/^---$/p' "$root_dir/infra/k8s/base/network-policy.yaml")
  for pattern in \
    '    - namespaceSelector: {}' \
    'app.kubernetes.io/name: ingress-nginx' \
    'app.kubernetes.io/component: controller' \
  ; do
    if ! printf '%s\n' "$frontend_policy" | grep -Fq "$pattern"; then
      echo "NetworkPolicy/chronoverse-frontend no longer admits pod-network ingress controllers ($pattern)" >&2
      exit 1
    fi
  done
  first_rule=$(printf '%s\n' "$frontend_policy" | awk '/- from:/{n++} n==1{print} n==2{exit}')
  if ! printf '%s\n' "$first_rule" | grep -Fq '192.0.2.1/32'; then
    echo "NetworkPolicy/chronoverse-frontend must keep the node-CIDR rule first; setup.sh replaces /spec/ingress/0/from" >&2
    exit 1
  fi
}

validate_docker_proxy_hardening() {
  # The proxy keeps hostNetwork and root for the socket, so these
  # controls must stay intact: capability drop without privilege
  # escalation, read-only filesystem, RuntimeDefault seccomp,
  # terminal-deny allowlist, and a server-only certificate projection.
  proxy="$root_dir/infra/k8s/base/docker-proxy.yaml"
  # Asserted on the proxy container block only, so matching lines on
  # sibling containers cannot mask a regression.
  proxy_block=$(sed -n '/^      - name: docker-proxy$/,/^      - name: runtime-agent/p' "$proxy")
  for pattern in \
    'drop: ["ALL"]' \
    'allowPrivilegeEscalation: false' \
    'readOnlyRootFilesystem: true' \
  ; do
    if ! printf '%s\n' "$proxy_block" | grep -Fq "$pattern"; then
      echo "infra/k8s/base/docker-proxy.yaml proxy container lost confinement ($pattern)" >&2
      exit 1
    fi
  done
  # Seccomp is asserted on the pod securityContext block only (the type
  # must stay RuntimeDefault), so a sibling profile cannot mask its loss.
  pod_security=$(sed -n '/^      securityContext:$/,/^      tolerations:/p' "$proxy")
  for pattern in \
    'seccompProfile:' \
    'type: RuntimeDefault' \
  ; do
    if ! printf '%s\n' "$pod_security" | grep -Fq "$pattern"; then
      echo "infra/k8s/base/docker-proxy.yaml pod securityContext lost default seccomp profile ($pattern)" >&2
      exit 1
    fi
  done
  if ! grep -q '^      http-request deny$' "$proxy"; then
    echo "infra/k8s/base/docker-proxy.yaml haproxy allowlist lost its terminal deny" >&2
    exit 1
  fi
  server_keys=$(sed -n '/^      - name: docker-proxy-server-certs/,/^      - name: docker-proxy-runtime-client-certs/p' "$proxy" | grep -- '- key: ' || true)
  if ! printf '%s\n' "$server_keys" | grep -Fq -- '- key: ca.crt'; then
    echo "docker-proxy server projection lost ca.crt" >&2
    exit 1
  fi
  if ! printf '%s\n' "$server_keys" | grep -Fq -- '- key: server.pem'; then
    echo "docker-proxy server projection lost server.pem" >&2
    exit 1
  fi
  if [ "$(printf '%s\n' "$server_keys" | grep -c -- '- key: ' || true)" -ne 2 ]; then
    echo "docker-proxy server projection must carry only ca.crt and server.pem" >&2
    exit 1
  fi
  if printf '%s\n' "$server_keys" | grep -Fq -- 'client'; then
    echo "docker-proxy server projection must not carry client material" >&2
    exit 1
  fi
}

validate_k8s_service_tls_scoping() {
  # Every service-TLS private key must be mounted only by its owning
  # workload: each serving deployment projects exactly its own pair,
  # and all other workloads mount no service-TLS material at all.
  # A bare secret source (no items:) mounts the whole secret, so an
  # allowed owner referencing it without its own two keys also fails.
  violations=$(
    for manifest in \
      infra/k8s/base/workloads.yaml \
      infra/k8s/overlays/production/kustomization.yaml \
      infra/k8s/overlays/local/kustomization.yaml \
    ; do
      awk '
        /^---$/ { owner = "" }
        /^- target:$/ { owner = "" }
        /^  name: [a-z-]+$/ { owner = $2 }
        /^    name: [a-z-]+$/ { owner = $2 }
        /- key: [a-z-]+-service\.(crt|key)/ {
          key = $3
          sub(/\.(crt|key)$/, "", key)
          if (key != owner) {
            print FILENAME": "owner" mounts peer key "$3
          } else {
            own_keys[owner]++
          }
        }
        /name: chronoverse-service-tls/ {
          tls_ref[owner] = 1
          if (owner != "users-service" && owner != "workflows-service" && owner != "jobs-service" && owner != "notifications-service" && owner != "analytics-service") {
            print FILENAME": "owner" mounts service-TLS secret"
          }
        }
        /mountPath: \/certs\/(users|workflows|jobs|notifications|analytics)-service$/ {
          dir = $2
          sub(/.*\//, "", dir)
          if (dir != owner) { print FILENAME": "owner" mounts peer dir "dir }
        }
        END {
          for (o in tls_ref) {
            if ((o == "users-service" || o == "workflows-service" || o == "jobs-service" || o == "notifications-service" || o == "analytics-service") && own_keys[o] != 2) {
              print FILENAME": "o" must project exactly its own service-TLS pair"
            }
          }
        }
      ' "$root_dir/$manifest"
    done
  )
  if [ -n "$violations" ]; then
    printf '%s\n' "$violations" >&2
    echo "service-TLS private keys must be mounted only by their owning workload" >&2
    exit 1
  fi
}

validate_docker_proxy_hardening
validate_k8s_service_tls_scoping

validate_k8s_network_lockdown

validate_key_permissions() {
  # init-certs must give every private key an explicit owner and a
  # restrictive mode (never world-readable).
  for f in compose.dev.yaml compose.prod.yaml; do
    for pattern in \
      'chmod 600 /certs/ca/ca.key' \
      'chown 70:70' \
      'chown 999:1000' \
      'chown 1000:1000' \
      'chown 0:101 /certs/clients/client.key' \
      'rm -f /certs/kafka/kafka.p12' \
      'certs/ca/ca.crt:/certs/ca/ca.crt:ro' \
    ; do
      if ! grep -Fq "$pattern" "$root_dir/$f"; then
        echo "$f init-certs missing private-key hardening ($pattern)" >&2
        exit 1
      fi
    done
    for bad in \
      'chmod 444 /certs/ca/ca.key' \
      'chmod 444 /certs/kafka/kafka.key' \
      'chmod 444 /certs/$$svc/$$svc.key' \
    ; do
      if grep -Fq "$bad" "$root_dir/$f"; then
        echo "$f leaves a private key world-readable ($bad)" >&2
        exit 1
      fi
    done
  done

  # The checks below need a generated tree; CI checks out clean.
  if [ ! -f "$root_dir/certs/ca/ca.key" ]; then
    # Static ownership/mode pins above run everywhere including CI; the live
    # tree checks below are local verification where certs were generated.
    echo "note: ./certs not generated; skipping live key permission smoke test"
    return 0
  fi

  # Mode bits persist on every platform: no private key may be other-readable.
  check_mode() {
    # $1 = path relative to certs/, $2... = acceptable modes
    rel="$1"; shift
    f="$root_dir/certs/$rel"
    if [ ! -f "$f" ]; then
      echo "key permission smoke: missing $rel (regenerate with a fresh init-certs run)" >&2
      exit 1
    fi
    got="$(file_permissions "$f")"
    for want in "$@"; do
      if [ "$got" = "$want" ]; then
        return 0
      fi
    done
    echo "key permission smoke: $rel has mode $got, want one of: $*" >&2
    exit 1
  }
  for iss in "$root_dir"/certs/issuers/*/auth.ed; do
    rel="issuers/$(basename "$(dirname "$iss")")/auth.ed"
    check_mode "$rel" 440
  done
  check_mode ca/ca.key 600
  check_mode kafka/kafka.key 440
  check_mode kafka/kafka.keystore.jks 440
  check_mode kafka/kafka.truststore.jks 440
  for creds in "$root_dir"/certs/kafka/*_creds.txt; do
    check_mode "kafka/$(basename "$creds")" 440
  done
  if [ -e "$root_dir/certs/kafka/kafka.p12" ]; then
    echo "key permission smoke: kafka.p12 transport bundle should be removed after import" >&2
    exit 1
  fi
  check_mode postgres/postgres.key 600
  check_mode redis/redis.key 440
  check_mode meilisearch/meilisearch.key 600
  check_mode clients/client.key 440
  for svc in users-service workflows-service jobs-service notifications-service analytics-service; do
    check_mode "$svc/$svc.key" 440
    check_mode "$svc/$svc.crt" 444
  done
  check_mode clickhouse/clickhouse.key 640
  check_mode clickhouse/clients/client.key 640

  # Ownership does not survive macOS bind mounts (observed non-deterministic
  # there), so UID readability checks only enforce on Linux; modes persist
  # everywhere and are always checked.
  if [ "$(uname -s)" != "Linux" ]; then
    echo "note: skipping UID readability checks on non-Linux (mode checks above still apply)"
    return 0
  fi
  if ! docker run --rm alpine:3.25.1 true >/dev/null 2>&1; then
    echo "note: docker unavailable for UID readability checks; skipping"
    return 0
  fi
  check_can_read() {
    # $1 = uid:gid, $2... = paths relative to certs/
    id="$1"; shift
    for rel in "$@"; do
      if ! docker run --rm -u "$id" -v "$root_dir/certs:/certs:ro" alpine:3.25.1 test -r "/certs/$rel" >/dev/null 2>&1; then
        echo "key permission smoke: $id cannot read $rel" >&2
        exit 1
      fi
    done
  }
  check_cannot_read() {
    id="$1"; shift
    for rel in "$@"; do
      if docker run --rm -u "$id" -v "$root_dir/certs:/certs:ro" alpine:3.25.1 test -r "/certs/$rel" >/dev/null 2>&1; then
        echo "key permission smoke: $id can read $rel (should be denied)" >&2
        exit 1
      fi
    done
  }
  check_can_read 100:101 issuers/users-service/auth.ed issuers/trusted.json clients/client.key clients/client.crt ca/ca.crt users-service/users-service.key users-service/users-service.crt
  check_cannot_read 100:101 ca/ca.key postgres/postgres.key
  check_can_read 70:70 postgres/postgres.key postgres/postgres.crt ca/ca.crt
  check_cannot_read 70:70 clients/client.key issuers/users-service/auth.ed
  check_can_read 1000:1000 kafka/kafka.keystore.jks kafka/keystore_creds.txt
  check_cannot_read 1000:1000 clients/client.key
  check_can_read 101:101 clickhouse/clickhouse.key
  check_can_read 999:1000 redis/redis.key
}

validate_key_permissions

validate_rotate_helper() {
	# Previous quoting regression (5f4da2b4): echo "..." inside run_in_certs "..."
	# truncated the outer sh -c argument and weakened 0440→0640. Guard it.
	if grep -q 'echo "backup of old private key failed"' "$root_dir/scripts/compose/rotate-auth-key.sh"; then
		echo "rotate-auth-key.sh helper contains echo \"...\" inside run_in_certs \"...\" — use single quotes" >&2
		exit 1
	fi
	if grep -q 'echo "public key install failed' "$root_dir/scripts/compose/rotate-auth-key.sh"; then
		echo "rotate-auth-key.sh helper contains echo \"...\" inside run_in_certs \"...\" — use single quotes" >&2
		exit 1
	fi
	if grep -q 'echo "no backup available' "$root_dir/scripts/compose/rotate-auth-key.sh"; then
		echo "rotate-auth-key.sh helper contains echo \"...\" inside run_in_certs \"...\" — use single quotes" >&2
		exit 1
	fi
	if grep -q 'chmod u+w [^;&|]*auth\.ed' "$root_dir/scripts/compose/rotate-auth-key.sh"; then
		echo "rotate-auth-key.sh should not chmod u+w live auth.ed files — directory write suffices" >&2
		exit 1
	fi
	# Bundle-derived old_kid is interpolated into the helper sh -c; it must be
	# allowlisted first or metacharacters break out of quoting (RCE as container root).
	if ! grep -q 'A-Za-z0-9_.:/-' "$root_dir/scripts/compose/rotate-auth-key.sh"; then
		echo "rotate-auth-key.sh must allowlist old_kid before helper interpolation" >&2
		exit 1
	fi
	if [ "$(grep -c 'force-recreate \$all_issuers' "$root_dir/scripts/compose/rotate-auth-key.sh")" -ne 2 ]; then
		echo "rotate-auth-key.sh must restart every auth service after pruning" >&2
		exit 1
	fi
	sh -n "$root_dir/scripts/compose/rotate-auth-key.sh" || {
		echo "rotate-auth-key.sh has shell syntax errors" >&2
		exit 1
	}
}

validate_rotate_helper

sh -n "$root_dir/scripts/compose/up.sh"
sh -n "$root_dir/scripts/compose/init-env.sh"
# setup.sh is a bash script (arrays, BASH_SOURCE); sh -n would reject it on dash hosts.
bash -n "$root_dir/scripts/k8s/setup.sh"

echo "Compose configurations, development secrets, and Docker proxy credential mounts are valid"
