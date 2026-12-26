#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
MODE=""
NAMESPACE="chronoverse"
DATA_COMPONENTS="database,broker,cache,search,database-pooler,init-job"
APPLICATION_COMPONENTS="backend,frontend,gateway,ingress,proxy,worker,autoscaler"
CONTEXT=""
DRY_RUN=false
SKIP_APPLY=false
CREATE_KIND=false
STORAGE_CLASS=""
PLATFORM_SERVICES=""
REALIP_CIDRS=""
RUNTIME_NODE_CIDRS="${RUNTIME_NODE_CIDRS:-}"
ALLOW_REALIP_SNAPSHOT=false
ROTATE_DOCKER_PROXY_CERTS=false
INGRESS_NGINX_AVAILABLE=false
CHRONOVERSE_IMAGE_TAG="${CHRONOVERSE_IMAGE_TAG:-latest}"

usage() {
  cat <<'EOF'
Usage: scripts/k8s/setup.sh [options]

Options:
  --mode local|production       Deployment strategy.
  --platform-services <list>    Fresh production only. Space-separated platform-managed
                               kafka, postgres, redis, clickhouse, meilisearch or lgtm.
  --context <name>              kubectl context to use.
  --dry-run                     Validate and print dry-run apply output.
  --skip-apply                  Bootstrap prerequisites but do not apply manifests.
  --storage-class <name>        Production StorageClass override.
  --realip-cidrs <list>         Production client-IP trust ranges for nginx
                                 rate limiting (comma/space separated). Overrides
                                 pod-CIDR auto-detection.
  --allow-realip-snapshot       Allow pod-network real-IP trust to be derived from
                                 the current node pod-CIDR snapshot. Use only for
                                 static clusters; scalable production should use
                                 --realip-cidrs with the cluster's pod range
                                 (e.g. --cluster-cidr) so new nodes remain trusted.
  --runtime-node-cidrs <list>   Source CIDRs allowed to reach PgBouncer and LGTM
                                 from host-network runtime-agent traffic
                                 (comma/space separated). Include node and CNI
                                 pod CIDRs; pass stable ranges for scale-out.
                                 Local mode defaults to current node InternalIPs
                                 as /32 (/128 for IPv6), but pod CIDRs still
                                 need to be supplied when the CNI uses them.
  --create-kind                 Create the local kind cluster before applying local.
  --rotate-docker-proxy-certs  After a successful apply, rotate the existing
                                Docker proxy PKI with overlapping CA trust.
  CHRONOVERSE_IMAGE_TAG       Image tag for Chronoverse workloads (default: latest).
  -h, --help                    Show this help.
EOF
}

die() {
  echo "error: $*" >&2
  exit 1
}

info() {
  echo "==> $*"
}

warn() {
  echo "warning: $*" >&2
}

need_cmd() {
  command -v "$1" >/dev/null 2>&1 || die "$1 is required"
}

is_tty() {
  [ -t 0 ]
}

kubectl_cmd() {
  if [ -n "$CONTEXT" ]; then
    kubectl --context "$CONTEXT" "$@"
  else
    kubectl "$@"
  fi
}

confirm() {
  local prompt="$1"
  local answer=""
  read -r -p "$prompt [y/N] " answer
  case "$answer" in
    y|Y|yes|YES) return 0 ;;
    *) return 1 ;;
  esac
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --mode)
      MODE="${2:-}"
      shift 2
      ;;
    --context)
      CONTEXT="${2:-}"
      shift 2
      ;;
    --dry-run)
      DRY_RUN=true
      shift
      ;;
    --skip-apply)
      SKIP_APPLY=true
      shift
      ;;
    --platform-services)
      PLATFORM_SERVICES="${2:?missing platform service list}"
      shift 2
      ;;
    --storage-class)
      STORAGE_CLASS="${2:-}"
      shift 2
      ;;
    --realip-cidrs)
      REALIP_CIDRS="${2:-}"
      shift 2
      ;;
    --runtime-node-cidrs)
      RUNTIME_NODE_CIDRS="${2:-}"
      shift 2
      ;;
    --allow-realip-snapshot)
      ALLOW_REALIP_SNAPSHOT=true
      shift
      ;;
    --create-kind)
      CREATE_KIND=true
      shift
      ;;
    --rotate-docker-proxy-certs)
      ROTATE_DOCKER_PROXY_CERTS=true
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      die "unknown option: $1"
      ;;
  esac
done

select_mode() {
  cat <<'EOF'
Choose a Kubernetes deployment strategy:

1) local
   Single-node, self-contained Kubernetes validation. Best for kind/minikube and
   development checks. Uses in-cluster infra, hostPath storage, one replica per
   app, and generated local bootstrap material.

2) production
   Self-hosted Chronoverse on your Kubernetes infrastructure. Uses in-cluster
   PostgreSQL, Redis, Kafka, ClickHouse, Meilisearch, runtime-agent, workers,
   HPAs, Kubernetes Secrets, and production storage.
EOF
  local choice=""
  read -r -p "Select mode [local/production]: " choice
  case "$choice" in
    local|1) MODE="local" ;;
    production|2) MODE="production" ;;
    *) die "mode must be local or production" ;;
  esac
}

[ -n "$MODE" ] || select_mode
[ "$MODE" = "local" ] || [ "$MODE" = "production" ] || die "--mode must be local or production"
platform_service() {
  [[ " $PLATFORM_SERVICES " == *" $1 "* ]]
}

if [ -n "$PLATFORM_SERVICES" ]; then
  [ "$MODE" = production ] || die "--platform-services requires production mode"
  [[ "$PLATFORM_SERVICES" =~ ^[a-z]+(\ [a-z]+)*$ ]] || die "use a space-separated list of platform services"
  for service in $PLATFORM_SERVICES; do
    case "$service" in
      kafka|postgres|redis|clickhouse|meilisearch|lgtm) ;;
      *) die "unknown platform service: $service" ;;
    esac
  done
  PLATFORM_SERVICES="$(printf '%s\n' $PLATFORM_SERVICES | LC_ALL=C sort -u | paste -sd ' ' -)"
fi

case "$CHRONOVERSE_IMAGE_TAG" in
  ""|*[!A-Za-z0-9._-]*) die "CHRONOVERSE_IMAGE_TAG contains unsafe characters" ;;
esac
if [ "$ROTATE_DOCKER_PROXY_CERTS" = true ] && { [ "$DRY_RUN" = true ] || [ "$SKIP_APPLY" = true ]; }; then
  die "--rotate-docker-proxy-certs requires a real manifest apply; do not combine it with --dry-run or --skip-apply"
fi

need_cmd kubectl
need_cmd openssl
need_cmd jq
if [ "$MODE" = "production" ]; then
  need_cmd keytool
fi

KUSTOMIZE_DIR="$ROOT_DIR/infra/k8s/overlays/$MODE"
[ -d "$KUSTOMIZE_DIR" ] || die "missing overlay: $KUSTOMIZE_DIR"

CURRENT_CONTEXT="$(kubectl_cmd config current-context 2>/dev/null || true)"

if [ "$MODE" = "local" ] && [ "$DRY_RUN" = false ] && [ "$CREATE_KIND" = false ] && [ -z "$CONTEXT" ]; then
  if [ "$CURRENT_CONTEXT" = "docker-desktop" ]; then
    cat <<'EOF'
The current kubectl context is docker-desktop.

Docker Desktop's built-in Kubernetes cluster does not expose Docker Engine at
/var/run/docker.sock inside the node, so Chronoverse container workflows cannot
start the docker-proxy DaemonSet there.
EOF
    if is_tty && confirm "Create or reuse the repo's local kind cluster instead?"; then
      CREATE_KIND=true
    else
      die "use --create-kind or --context <compatible-context> for local Kubernetes setup"
    fi
  elif command -v kind >/dev/null 2>&1 && kind get clusters 2>/dev/null | grep -qx chronoverse; then
    if is_tty && confirm "Use existing kind-chronoverse context for local setup?"; then
      CONTEXT="kind-chronoverse"
      CURRENT_CONTEXT="$CONTEXT"
    fi
  fi
fi

if [ "$CREATE_KIND" = true ]; then
  need_cmd kind
  [ "$MODE" = "local" ] || die "--create-kind is only supported with --mode local"
  info "Preparing local kind cluster"
  if ! kind get clusters 2>/dev/null | grep -qx chronoverse; then
    kind create cluster --name chronoverse --config "$ROOT_DIR/infra/k8s/overlays/local/kind-cluster.yaml"
  fi
  CONTEXT="${CONTEXT:-kind-chronoverse}"
  CURRENT_CONTEXT="$CONTEXT"
fi

info "Using kubectl context: ${CURRENT_CONTEXT:-default}"
info "Using Chronoverse image tag: $CHRONOVERSE_IMAGE_TAG"

if [ "$DRY_RUN" = false ]; then
  info "Ensuring namespace $NAMESPACE exists"
  kubectl_cmd create namespace "$NAMESPACE" --dry-run=client -o yaml | kubectl_cmd apply -f -
fi

if [ "$ROTATE_DOCKER_PROXY_CERTS" = true ]; then
  kubectl_cmd -n "$NAMESPACE" get daemonset/docker-proxy \
    deployment/workflow-worker deployment/execution-worker >/dev/null 2>&1 ||
    die "--rotate-docker-proxy-certs requires an existing Chronoverse deployment; run setup once without the flag first"
fi

random_hex() {
  openssl rand -hex "${1:-24}"
}

secret_keys() {
  case "$1" in
    postgres-secret|postgres-app-secret) echo "POSTGRES_USER POSTGRES_PASSWORD POSTGRES_DB" ;;
    clickhouse-secret) echo "CLICKHOUSE_PASSWORD" ;;
    meilisearch-secret) echo "MEILISEARCH_MASTER_KEY MEILI_MASTER_KEY" ;;
    kafka-tls-secret) echo "KAFKA_SSL_KEYSTORE_PASSWORD KAFKA_SSL_TRUSTSTORE_PASSWORD KAFKA_SSL_KEY_PASSWORD" ;;
    chronoverse-server-security) echo "CRYPTO_SECRET SERVER_CSRF_HMAC_SECRET" ;;
    chronoverse-workflow-payload-encryption) echo "WORKFLOW_PAYLOAD_ENCRYPTION_SECRET" ;;
    docker-proxy-auth) echo "DOCKER_PROXY_TOKEN" ;;
    docker-proxy-ca) echo "ca.crt" ;;
    docker-proxy-server) echo "server.pem" ;;
    docker-proxy-client-runtime-agent) echo "tls.crt tls.key" ;;
    docker-proxy-client-workflow-worker) echo "tls.crt tls.key" ;;
    docker-proxy-client-execution-worker) echo "tls.crt tls.key" ;;
    chronoverse-auth) echo "server-auth.ed server-auth.ed.pub users-service-auth.ed users-service-auth.ed.pub workflows-service-auth.ed workflows-service-auth.ed.pub jobs-service-auth.ed jobs-service-auth.ed.pub notifications-service-auth.ed notifications-service-auth.ed.pub analytics-service-auth.ed analytics-service-auth.ed.pub scheduling-worker-auth.ed scheduling-worker-auth.ed.pub workflow-worker-auth.ed workflow-worker-auth.ed.pub execution-worker-auth.ed execution-worker-auth.ed.pub runtime-agent-auth.ed runtime-agent-auth.ed.pub joblogs-processor-auth.ed joblogs-processor-auth.ed.pub analytics-processor-auth.ed analytics-processor-auth.ed.pub outbox-relay-auth.ed outbox-relay-auth.ed.pub trusted.json" ;;
    chronoverse-ca) echo "ca.crt" ;;
    chronoverse-ingress-tls) echo "tls.crt tls.key" ;;
    chronoverse-client-tls) echo "tls.crt tls.key" ;;
    chronoverse-service-tls) echo "users-service.crt users-service.key workflows-service.crt workflows-service.key jobs-service.crt jobs-service.key notifications-service.crt notifications-service.key analytics-service.crt analytics-service.key" ;;
    chronoverse-infra-tls) echo "postgres.crt postgres.key redis.crt redis.key clickhouse.crt clickhouse.key kafka.crt kafka.key meilisearch.crt meilisearch.key" ;;
    chronoverse-kafka-tls) echo "kafka.keystore.jks kafka.truststore.jks keystore_creds.txt truststore_creds.txt key_creds.txt" ;;
    grafana-secret) echo "GF_SECURITY_ADMIN_USER GF_SECURITY_ADMIN_PASSWORD" ;;
    *) die "unknown secret $1" ;;
  esac
}

secret_exists() {
  local found
  found="$(kubectl_cmd -n "$NAMESPACE" get secret "$1" --ignore-not-found -o name)" ||
    die "cannot determine whether secret $1 exists"
  [ -n "$found" ]
}

validate_secret_complete() {
  local name="$1" keys
  keys="$(secret_keys "$name")" || die "unknown secret $name"
  # Check one snapshot without printing values. Local credentials and KEDA
  # placeholders share reserved prefixes, including across Secret keys.
  kubectl_cmd -n "$NAMESPACE" get secret "$name" -o json |
    jq -e --arg keys "$keys" --arg mode "$MODE" '
      .data as $data |
      all($keys | split(" ")[]; ($data[.] // "") != "") and
      ($mode != "production" or all($data[];
        (startswith("chronoverse-local-" | @base64) or
         . == ("pending-local-certificate-bootstrap" | @base64)) | not))
    ' >/dev/null || die "cannot validate secret $name. Check access, required keys and local-only credentials"
}

check_bootstrap_secrets() {
  local name
  case "$MODE:${GF_SECURITY_ADMIN_PASSWORD:-}" in
    production:chronoverse-local-*|production:pending-local-certificate-bootstrap)
      die "GF_SECURITY_ADMIN_PASSWORD uses a reserved local credential" ;;
  esac
  for name in postgres-secret postgres-app-secret clickhouse-secret meilisearch-secret kafka-tls-secret \
    chronoverse-server-security chronoverse-workflow-payload-encryption docker-proxy-auth grafana-secret; do
    if secret_exists "$name"; then
      validate_secret_complete "$name"
    fi
  done
  if [ "$MODE" = production ]; then
    for name in chronoverse-auth chronoverse-ingress-tls; do
      if secret_exists "$name"; then
        validate_secret_complete "$name"
      fi
    done
    check_production_tls_secrets
  fi
  check_docker_proxy_tls_secrets
}

secret_decoded_length() {
  local name="$1"
  local key="$2"
  local encoded
  encoded="$(kubectl_cmd -n "$NAMESPACE" get secret "$name" -o "go-template={{ index .data \"$key\" }}")" || die "cannot read $key from secret $name"
  if [ -z "$encoded" ]; then
    echo 0
    return
  fi
  printf '%s' "$encoded" | openssl base64 -d -A | wc -c | tr -d ' '
}

secret_decoded_value() {
  local name="$1"
  local key="$2"
  local encoded
  encoded="$(kubectl_cmd -n "$NAMESPACE" get secret "$name" -o "go-template={{ index .data \"$key\" }}")" || die "cannot read $key from secret $name"
  [ -n "$encoded" ] || return
  printf '%s' "$encoded" | openssl base64 -d -A
}

create_secret_yaml() {
  local yaml="$1"
  if [ "$DRY_RUN" = true ]; then
    printf '%s\n' "$yaml" | kubectl_cmd create --dry-run=client -f - >/dev/null
  else
    printf '%s\n' "$yaml" | kubectl_cmd create -f - || die "exclusive Secret creation failed. Verify existing credentials before retrying"
  fi
}

create_literal_secret() {
  local name="$1"
  shift
  if secret_exists "$name"; then
    validate_secret_complete "$name"
    info "Keeping existing complete secret $name"
    return
  fi
  info "Creating missing secret $name"
  local yaml
  yaml="$(kubectl_cmd -n "$NAMESPACE" create secret generic "$name" "$@" --dry-run=client -o yaml)"
  create_secret_yaml "$yaml"
}

validate_postgres_database_name() {
  local database_name="$1" LC_ALL=C
  case "$database_name" in
    ""|*[!A-Za-z0-9_]*)
      die "POSTGRES_DB must contain only ASCII letters, digits, or underscore"
      ;;
  esac
  case "$database_name" in
    [Pp][Gg][Bb][Oo][Uu][Nn][Cc][Ee][Rr])
      die "POSTGRES_DB must not use the reserved PgBouncer database name"
      ;;
  esac
  [ "${#database_name}" -le 63 ] || die "POSTGRES_DB must not exceed 63 characters"
}

create_local_keda_tls_placeholders() {
  [ "$MODE" = "local" ] || return 0

  local name yaml
  for name in chronoverse-ca chronoverse-client-tls; do
    if secret_exists "$name"; then
      info "Keeping existing local KEDA TLS secret $name"
      continue
    fi

    info "Creating local KEDA TLS placeholder $name"
    if [ "$name" = "chronoverse-ca" ]; then
      yaml="$(kubectl_cmd -n "$NAMESPACE" create secret generic "$name" \
        --from-literal=ca.crt=pending-local-certificate-bootstrap \
        --dry-run=client -o yaml)"
    else
      yaml="$(kubectl_cmd -n "$NAMESPACE" create secret generic "$name" \
        --from-literal=tls.crt=pending-local-certificate-bootstrap \
        --from-literal=tls.key=pending-local-certificate-bootstrap \
        --dry-run=client -o yaml)"
    fi
    create_secret_yaml "$yaml"
  done
}

TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

create_data_secrets() {
  local postgres_password postgres_app_password postgres_db admin_postgres_db app_postgres_db clickhouse_password meili_key kafka_keystore kafka_truststore crypto_secret csrf_secret payload_secret docker_proxy_token
  if [ "$MODE" = "local" ]; then
    postgres_password="chronoverse-local-postgres-password"
    postgres_app_password="chronoverse-local-app-postgres-password"
    clickhouse_password="chronoverse-local-clickhouse-password"
    meili_key="chronoverse-local-meilisearch-master-key"
    kafka_keystore="chronoverse-local-kafka-keystore-password"
    kafka_truststore="chronoverse-local-kafka-truststore-password"
    crypto_secret="chronoverse-local-crypto-key-001"
    csrf_secret="chronoverse-local-csrf-hmac-0001"
    payload_secret="chronoverse-local-payload-key-01"
  else
    postgres_password="$(random_hex 24)"
    postgres_app_password="$(random_hex 24)"
    clickhouse_password="$(random_hex 24)"
    meili_key="$(random_hex 32)"
    kafka_keystore="$(random_hex 18)"
    kafka_truststore="$(random_hex 18)"
    crypto_secret="$(random_hex 16)"
    csrf_secret="$(random_hex 32)"
    payload_secret="$(random_hex 16)"
  fi
  # A payload key shared with a session key voids the isolation the separate
  # secret exists for. Compare without printing either value.
  if [ "$payload_secret" = "$crypto_secret" ] || [ "$payload_secret" = "$csrf_secret" ]; then
    die "WORKFLOW_PAYLOAD_ENCRYPTION_SECRET must be distinct from CRYPTO_SECRET and SERVER_CSRF_HMAC_SECRET"
  fi
  docker_proxy_token="$(random_hex 32)"

  postgres_db="chronoverse"
  admin_postgres_db=""
  app_postgres_db=""
  if secret_exists postgres-secret; then
    validate_secret_complete postgres-secret
    admin_postgres_db="$(secret_decoded_value postgres-secret POSTGRES_DB)"
    validate_postgres_database_name "$admin_postgres_db"
    postgres_db="$admin_postgres_db"
  fi
  if secret_exists postgres-app-secret; then
    validate_secret_complete postgres-app-secret
    app_postgres_db="$(secret_decoded_value postgres-app-secret POSTGRES_DB)"
    validate_postgres_database_name "$app_postgres_db"
    if [ -n "$admin_postgres_db" ] && [ "$admin_postgres_db" != "$app_postgres_db" ]; then
      die "postgres-secret and postgres-app-secret must use the same POSTGRES_DB"
    fi
    postgres_db="$app_postgres_db"
  fi
  validate_postgres_database_name "$postgres_db"

  create_literal_secret postgres-secret \
    --from-literal=POSTGRES_USER=postgres \
    --from-literal=POSTGRES_PASSWORD="$postgres_password" \
    --from-literal=POSTGRES_DB="$postgres_db"

  create_literal_secret postgres-app-secret \
    --from-literal=POSTGRES_USER=chronoverse_app \
    --from-literal=POSTGRES_PASSWORD="$postgres_app_password" \
    --from-literal=POSTGRES_DB="$postgres_db"

  create_literal_secret clickhouse-secret \
    --from-literal=CLICKHOUSE_PASSWORD="$clickhouse_password"

  create_literal_secret meilisearch-secret \
    --from-literal=MEILISEARCH_MASTER_KEY="$meili_key" \
    --from-literal=MEILI_MASTER_KEY="$meili_key"

  create_literal_secret kafka-tls-secret \
    --from-literal=KAFKA_SSL_KEYSTORE_PASSWORD="$kafka_keystore" \
    --from-literal=KAFKA_SSL_TRUSTSTORE_PASSWORD="$kafka_truststore" \
    --from-literal=KAFKA_SSL_KEY_PASSWORD="$kafka_keystore"

  create_server_security_secret "$crypto_secret" "$csrf_secret"

  create_workflow_payload_secret "$payload_secret"

  create_literal_secret docker-proxy-auth \
    --from-literal=DOCKER_PROXY_TOKEN="$docker_proxy_token"

  # Grafana admin credentials: local uses fixed defaults, production generates random.
  local grafana_user="admin"
  local grafana_password
  if [ -n "${GF_SECURITY_ADMIN_PASSWORD:-}" ]; then
    grafana_password="$GF_SECURITY_ADMIN_PASSWORD"
  elif [ "$MODE" = "local" ]; then
    grafana_password="chronoverse-local-grafana-password"
  else
    grafana_password="$(random_hex 24)"
  fi
  create_literal_secret grafana-secret \
    --from-literal=GF_SECURITY_ADMIN_USER="$grafana_user" \
    --from-literal=GF_SECURITY_ADMIN_PASSWORD="$grafana_password"
}

create_server_security_secret() {
  local crypto_secret="$1"
  local csrf_secret="$2"
  local secret_name="chronoverse-server-security"

  if secret_exists "$secret_name"; then
    validate_secret_complete "$secret_name"

    local crypto_len existing_crypto_secret existing_csrf_secret invalid_reason
    crypto_len="$(secret_decoded_length "$secret_name" CRYPTO_SECRET)"
    existing_crypto_secret="$(secret_decoded_value "$secret_name" CRYPTO_SECRET)"
    existing_csrf_secret="$(secret_decoded_value "$secret_name" SERVER_CSRF_HMAC_SECRET)"
    invalid_reason=""

    if [ "$existing_crypto_secret" = "$existing_csrf_secret" ]; then
      invalid_reason="CRYPTO_SECRET and SERVER_CSRF_HMAC_SECRET must be different"
    elif [ "$crypto_len" != "32" ]; then
      invalid_reason="CRYPTO_SECRET is $crypto_len bytes; expected 32"
    fi

    if [ -z "$invalid_reason" ]; then
      info "Keeping existing complete secret $secret_name"
      return
    fi

    if [ "$MODE" != "local" ]; then
      die "secret $secret_name is invalid: $invalid_reason"
    fi

    info "Replacing invalid local secret $secret_name because $invalid_reason"
    if [ "$DRY_RUN" = true ]; then
      local yaml
      yaml="$(kubectl_cmd -n "$NAMESPACE" create secret generic "$secret_name" \
        --from-literal=CRYPTO_SECRET="$crypto_secret" \
        --from-literal=SERVER_CSRF_HMAC_SECRET="$csrf_secret" \
        --dry-run=client -o yaml)"
      create_secret_yaml "$yaml"
      return
    fi

    kubectl_cmd -n "$NAMESPACE" delete secret "$secret_name" --ignore-not-found >/dev/null
  fi

  create_literal_secret "$secret_name" \
    --from-literal=CRYPTO_SECRET="$crypto_secret" \
    --from-literal=SERVER_CSRF_HMAC_SECRET="$csrf_secret"
}

# compare_payload_key_with_server_security refuses a payload key equal to an
# existing session key (the isolation the separate secret exists for). Only a
# genuine NotFound skips the comparison; any other lookup failure is fatal,
# and values are compared without ever being printed.
compare_payload_key_with_server_security() {
  local payload_value="$1"
  local session_encoded session_key

  if secret_exists chronoverse-server-security; then
    for session_key in CRYPTO_SECRET SERVER_CSRF_HMAC_SECRET; do
      if ! session_encoded="$(kubectl_cmd -n "$NAMESPACE" get secret chronoverse-server-security -o "go-template={{ index .data \"$session_key\" }}")"; then
        die "failed to look up secret chronoverse-server-security"
      fi
      if [ -n "$session_encoded" ] && [ "$payload_value" = "$(printf '%s' "$session_encoded" | openssl base64 -d -A)" ]; then
        die "WORKFLOW_PAYLOAD_ENCRYPTION_SECRET must be distinct from $session_key"
      fi
    done
  fi
}

validate_workflow_payload_secret() {
  local secret_name="chronoverse-workflow-payload-encryption"
  local encoded existing_len existing_payload

  # Every lookup failure is fatal here: a transient error must never be
  # misread as an invalid or missing key, because the only remediations
  # callers may apply are keeping the secret or aborting setup. Capture
  # stdout only: kubectl warnings on stderr are not key data and must not
  # corrupt the decoded length.
  validate_secret_complete "$secret_name"
  if ! encoded="$(kubectl_cmd -n "$NAMESPACE" get secret "$secret_name" -o "go-template={{ index .data \"WORKFLOW_PAYLOAD_ENCRYPTION_SECRET\" }}")"; then
    die "failed to look up secret $secret_name"
  fi
  existing_len="$(printf '%s' "$encoded" | openssl base64 -d -A | wc -c | tr -d ' ')"
  if [ "$existing_len" != "32" ]; then
    die "secret $secret_name is invalid: WORKFLOW_PAYLOAD_ENCRYPTION_SECRET is $existing_len bytes; expected 32"
  fi

  # Includes values that predate this run, and the value about to be created,
  # so a local default colliding with an existing session key is caught now
  # rather than on the next run.
  existing_payload="$(printf '%s' "$encoded" | openssl base64 -d -A)"
  compare_payload_key_with_server_security "$existing_payload"
}

create_workflow_payload_secret() {
  local payload_secret="$1"
  local secret_name="chronoverse-workflow-payload-encryption"

  # A concurrent creator wins. Validate its persistent key before proceeding.
  if secret_exists "$secret_name"; then
    validate_workflow_payload_secret
    info "Keeping existing complete secret $secret_name"
    return
  fi

  info "Creating missing secret $secret_name"
  warn "back up $secret_name with the database; a regenerated key cannot decrypt existing workflows"
  compare_payload_key_with_server_security "$payload_secret"
  local yaml create_output
  yaml="$(kubectl_cmd -n "$NAMESPACE" create secret generic "$secret_name" \
    --from-literal=WORKFLOW_PAYLOAD_ENCRYPTION_SECRET="$payload_secret" \
    --dry-run=client -o yaml)"
  if [ "$DRY_RUN" = true ]; then
    printf '%s\n' "$yaml" | kubectl_cmd create --dry-run=client -f - >/dev/null
    return
  fi
  if ! create_output="$(printf '%s\n' "$yaml" | kubectl_cmd create -f - 2>&1)"; then
    case "$create_output" in
      *AlreadyExists*)
        validate_workflow_payload_secret
        info "Keeping existing complete secret $secret_name created concurrently"
        return
        ;;
      *)
        die "failed to create secret $secret_name: $create_output"
        ;;
    esac
  fi
}

generate_ca() {
  openssl genrsa -out "$TMP_DIR/ca.key" 4096 >/dev/null 2>&1
  openssl req -x509 -new -nodes -key "$TMP_DIR/ca.key" -sha256 -days 3650 -out "$TMP_DIR/ca.crt" -subj "/CN=Chronoverse Kubernetes CA" >/dev/null 2>&1
}

generate_cert() {
  local name="$1"
  local cn="$2"
  local alt_names="$3"
  openssl genrsa -out "$TMP_DIR/$name.key" 4096 >/dev/null 2>&1
  openssl req -new -key "$TMP_DIR/$name.key" -out "$TMP_DIR/$name.csr" -subj "/CN=$cn" >/dev/null 2>&1
  printf "subjectAltName=%s\n" "$alt_names" > "$TMP_DIR/$name-ext.cnf"
  openssl x509 -req -in "$TMP_DIR/$name.csr" -CA "$TMP_DIR/ca.crt" -CAkey "$TMP_DIR/ca.key" -CAcreateserial -out "$TMP_DIR/$name.crt" -days 3650 -extfile "$TMP_DIR/$name-ext.cnf" >/dev/null 2>&1
}

create_file_secret() {
  local name="$1"
  shift
  # Preflight already checked the set. Never adopt a competing CA after
  # generating leaves: the first exclusive CA create owns this chain.
  info "Creating missing secret $name"
  local yaml
  yaml="$(kubectl_cmd -n "$NAMESPACE" create secret generic "$name" "$@" --dry-run=client -o yaml)"
  create_secret_yaml "$yaml"
}

create_tls_secret() {
  local name="$1"
  local cert="$2"
  local key="$3"
  if secret_exists "$name"; then
    validate_secret_complete "$name"
    info "Keeping existing complete secret $name"
    return
  fi
  info "Creating missing secret $name"
  local yaml
  yaml="$(kubectl_cmd -n "$NAMESPACE" create secret tls "$name" --cert="$cert" --key="$key" --dry-run=client -o yaml)"
  create_secret_yaml "$yaml"
}

create_ingress_tls_secret() {
  if secret_exists chronoverse-ingress-tls; then
    validate_secret_complete chronoverse-ingress-tls
    info "Keeping existing complete secret chronoverse-ingress-tls"
    return
  fi

  info "Generating missing production ingress TLS material"
  openssl req -x509 -newkey rsa:4096 -nodes \
    -keyout "$TMP_DIR/ingress.key" \
    -out "$TMP_DIR/ingress.crt" \
    -sha256 -days 365 \
    -subj "/CN=chronoverse.example.com" \
    -addext "subjectAltName=DNS:chronoverse.example.com" >/dev/null 2>&1
  create_tls_secret chronoverse-ingress-tls "$TMP_DIR/ingress.crt" "$TMP_DIR/ingress.key"
}

create_auth_secret() {
  if secret_exists chronoverse-auth; then
    validate_secret_complete chronoverse-auth
    return
  fi

  info "Generating missing production per-issuer auth material"
  AUTH_ISSUERS="server users-service workflows-service jobs-service notifications-service analytics-service scheduling-worker workflow-worker execution-worker runtime-agent joblogs-processor analytics-processor outbox-relay"
  mkdir -p "$TMP_DIR/issuers"
  for iss in $AUTH_ISSUERS; do
    mkdir -p "$TMP_DIR/issuers/$iss"
    openssl genpkey -algorithm ED25519 -outform pem -out "$TMP_DIR/issuers/$iss/auth.ed" >/dev/null 2>&1
    openssl pkey -in "$TMP_DIR/issuers/$iss/auth.ed" -pubout -out "$TMP_DIR/issuers/$iss/auth.ed.pub" >/dev/null 2>&1
  done
  # trusted bundle
  TRUSTED="$TMP_DIR/issuers/trusted.json"
  printf '{\n' > "$TRUSTED.tmp"
  first=1
  for iss in $AUTH_ISSUERS; do
    kid="$iss:$(date +%Y%m%d)-$(openssl rand -hex 4)"
    if [ $first -eq 0 ]; then printf ',\n' >> "$TRUSTED.tmp"; fi
    first=0
    printf '  "%s": {"iss": "%s", "pub": "%s/auth.ed.pub"}' "$kid" "$iss" "$iss" >> "$TRUSTED.tmp"
  done
  printf '\n}\n' >> "$TRUSTED.tmp"
  mv "$TRUSTED.tmp" "$TRUSTED"
  # create secret with per-issuer keys
  create_file_secret chronoverse-auth \
    --from-file=trusted.json="$TRUSTED" \
    --from-file=server-auth.ed="$TMP_DIR/issuers/server/auth.ed" \
    --from-file=server-auth.ed.pub="$TMP_DIR/issuers/server/auth.ed.pub" \
    --from-file=users-service-auth.ed="$TMP_DIR/issuers/users-service/auth.ed" \
    --from-file=users-service-auth.ed.pub="$TMP_DIR/issuers/users-service/auth.ed.pub" \
    --from-file=workflows-service-auth.ed="$TMP_DIR/issuers/workflows-service/auth.ed" \
    --from-file=workflows-service-auth.ed.pub="$TMP_DIR/issuers/workflows-service/auth.ed.pub" \
    --from-file=jobs-service-auth.ed="$TMP_DIR/issuers/jobs-service/auth.ed" \
    --from-file=jobs-service-auth.ed.pub="$TMP_DIR/issuers/jobs-service/auth.ed.pub" \
    --from-file=notifications-service-auth.ed="$TMP_DIR/issuers/notifications-service/auth.ed" \
    --from-file=notifications-service-auth.ed.pub="$TMP_DIR/issuers/notifications-service/auth.ed.pub" \
    --from-file=analytics-service-auth.ed="$TMP_DIR/issuers/analytics-service/auth.ed" \
    --from-file=analytics-service-auth.ed.pub="$TMP_DIR/issuers/analytics-service/auth.ed.pub" \
    --from-file=scheduling-worker-auth.ed="$TMP_DIR/issuers/scheduling-worker/auth.ed" \
    --from-file=scheduling-worker-auth.ed.pub="$TMP_DIR/issuers/scheduling-worker/auth.ed.pub" \
    --from-file=workflow-worker-auth.ed="$TMP_DIR/issuers/workflow-worker/auth.ed" \
    --from-file=workflow-worker-auth.ed.pub="$TMP_DIR/issuers/workflow-worker/auth.ed.pub" \
    --from-file=execution-worker-auth.ed="$TMP_DIR/issuers/execution-worker/auth.ed" \
    --from-file=execution-worker-auth.ed.pub="$TMP_DIR/issuers/execution-worker/auth.ed.pub" \
    --from-file=runtime-agent-auth.ed="$TMP_DIR/issuers/runtime-agent/auth.ed" \
    --from-file=runtime-agent-auth.ed.pub="$TMP_DIR/issuers/runtime-agent/auth.ed.pub" \
    --from-file=joblogs-processor-auth.ed="$TMP_DIR/issuers/joblogs-processor/auth.ed" \
    --from-file=joblogs-processor-auth.ed.pub="$TMP_DIR/issuers/joblogs-processor/auth.ed.pub" \
    --from-file=analytics-processor-auth.ed="$TMP_DIR/issuers/analytics-processor/auth.ed" \
    --from-file=analytics-processor-auth.ed.pub="$TMP_DIR/issuers/analytics-processor/auth.ed.pub" \
    --from-file=outbox-relay-auth.ed="$TMP_DIR/issuers/outbox-relay/auth.ed" \
    --from-file=outbox-relay-auth.ed.pub="$TMP_DIR/issuers/outbox-relay/auth.ed.pub"
}

check_production_tls_secrets() {
  local tls_required=(
    chronoverse-ca
    chronoverse-client-tls
    chronoverse-service-tls
    chronoverse-infra-tls
    chronoverse-kafka-tls
  )

  local existing_count=0
  local secret
  for secret in "${tls_required[@]}"; do
    if secret_exists "$secret"; then
      validate_secret_complete "$secret"
      existing_count=$((existing_count + 1))
    fi
  done
  if [ "$existing_count" -eq "${#tls_required[@]}" ]; then
    kubectl_cmd -n "$NAMESPACE" get secret chronoverse-infra-tls -o jsonpath='{.data.postgres\.crt}' | openssl base64 -d -A > "$TMP_DIR/existing-postgres.crt"
    if ! openssl x509 -in "$TMP_DIR/existing-postgres.crt" -noout -text | grep -q 'DNS:postgres-primary'; then
      die "existing PostgreSQL certificate does not cover postgres-primary; rotate the atomic Chronoverse TLS secret set before applying PgBouncer"
    fi
    return
  fi
  if [ "$existing_count" -gt 0 ]; then
    die "partial production TLS trust chain. Restore the matching set: ${tls_required[*]}"
  fi
  GENERATE_PRODUCTION_TLS=true
}

create_production_tls_secrets() {
  create_auth_secret
  create_ingress_tls_secret
  [ "${GENERATE_PRODUCTION_TLS:-false}" = true ] || return 0
  info "Generating missing production TLS material"
  generate_ca
  local svc
  for svc in users-service workflows-service jobs-service notifications-service analytics-service postgres redis clickhouse kafka meilisearch; do
    if [ "$svc" = postgres ]; then
      generate_cert "$svc" "$svc" "DNS:postgres,DNS:postgres.$NAMESPACE,DNS:postgres.$NAMESPACE.svc,DNS:postgres-primary,DNS:postgres-primary.$NAMESPACE,DNS:postgres-primary.$NAMESPACE.svc,IP:127.0.0.1"
    else
      generate_cert "$svc" "$svc" "DNS:$svc,DNS:$svc.$NAMESPACE,DNS:$svc.$NAMESPACE.svc,IP:127.0.0.1"
    fi
  done
  generate_cert client chronoverse-client "DNS:client"

  create_file_secret chronoverse-ca \
    --from-file=ca.crt="$TMP_DIR/ca.crt"
  create_file_secret chronoverse-client-tls \
    --from-file=tls.crt="$TMP_DIR/client.crt" \
    --from-file=tls.key="$TMP_DIR/client.key"
  create_file_secret chronoverse-service-tls \
    --from-file=users-service.crt="$TMP_DIR/users-service.crt" \
    --from-file=users-service.key="$TMP_DIR/users-service.key" \
    --from-file=workflows-service.crt="$TMP_DIR/workflows-service.crt" \
    --from-file=workflows-service.key="$TMP_DIR/workflows-service.key" \
    --from-file=jobs-service.crt="$TMP_DIR/jobs-service.crt" \
    --from-file=jobs-service.key="$TMP_DIR/jobs-service.key" \
    --from-file=notifications-service.crt="$TMP_DIR/notifications-service.crt" \
    --from-file=notifications-service.key="$TMP_DIR/notifications-service.key" \
    --from-file=analytics-service.crt="$TMP_DIR/analytics-service.crt" \
    --from-file=analytics-service.key="$TMP_DIR/analytics-service.key"
  create_file_secret chronoverse-infra-tls \
    --from-file=postgres.crt="$TMP_DIR/postgres.crt" \
    --from-file=postgres.key="$TMP_DIR/postgres.key" \
    --from-file=redis.crt="$TMP_DIR/redis.crt" \
    --from-file=redis.key="$TMP_DIR/redis.key" \
    --from-file=clickhouse.crt="$TMP_DIR/clickhouse.crt" \
    --from-file=clickhouse.key="$TMP_DIR/clickhouse.key" \
    --from-file=kafka.crt="$TMP_DIR/kafka.crt" \
    --from-file=kafka.key="$TMP_DIR/kafka.key" \
    --from-file=meilisearch.crt="$TMP_DIR/meilisearch.crt" \
    --from-file=meilisearch.key="$TMP_DIR/meilisearch.key"

  local keystore_password truststore_password
  keystore_password="$(random_hex 18)"
  truststore_password="$(random_hex 18)"
  openssl pkcs12 -export -in "$TMP_DIR/kafka.crt" -inkey "$TMP_DIR/kafka.key" -certfile "$TMP_DIR/ca.crt" -out "$TMP_DIR/kafka.p12" -name kafka -password "pass:$keystore_password" >/dev/null 2>&1
  keytool -importkeystore -deststorepass "$keystore_password" -destkeypass "$keystore_password" -destkeystore "$TMP_DIR/kafka.keystore.jks" -srckeystore "$TMP_DIR/kafka.p12" -srcstoretype PKCS12 -srcstorepass "$keystore_password" -alias kafka >/dev/null 2>&1
  keytool -import -trustcacerts -alias CARoot -file "$TMP_DIR/ca.crt" -keystore "$TMP_DIR/kafka.truststore.jks" -storepass "$truststore_password" -noprompt >/dev/null 2>&1
  printf "%s\n" "$keystore_password" > "$TMP_DIR/keystore_creds.txt"
  printf "%s\n" "$truststore_password" > "$TMP_DIR/truststore_creds.txt"
  printf "%s\n" "$keystore_password" > "$TMP_DIR/key_creds.txt"
  create_file_secret chronoverse-kafka-tls \
    --from-file=kafka.keystore.jks="$TMP_DIR/kafka.keystore.jks" \
    --from-file=kafka.truststore.jks="$TMP_DIR/kafka.truststore.jks" \
    --from-file=keystore_creds.txt="$TMP_DIR/keystore_creds.txt" \
    --from-file=truststore_creds.txt="$TMP_DIR/truststore_creds.txt" \
    --from-file=key_creds.txt="$TMP_DIR/key_creds.txt"

}

check_docker_proxy_tls_secrets() {
  local required=(docker-proxy-ca docker-proxy-server docker-proxy-client-runtime-agent docker-proxy-client-workflow-worker docker-proxy-client-execution-worker)
  local existing_count=0
  local secret
  for secret in "${required[@]}"; do
    if secret_exists "$secret"; then
      validate_secret_complete "$secret"
      existing_count=$((existing_count + 1))
    fi
  done
  if [ "$existing_count" -eq "${#required[@]}" ]; then
    return
  fi
  if [ "$existing_count" -gt 0 ]; then
    die "partial docker-proxy trust chain. Restore the matching set: ${required[*]}"
  fi
  GENERATE_PROXY_TLS=true
}

create_docker_proxy_tls_secrets() {
  [ "${GENERATE_PROXY_TLS:-false}" = true ] || return 0
  info "Generating missing docker-proxy mTLS material"
  openssl genrsa -out "$TMP_DIR/docker-proxy-ca.key" 4096 >/dev/null 2>&1
  openssl req -x509 -new -nodes -key "$TMP_DIR/docker-proxy-ca.key" -sha256 -days 3650 -out "$TMP_DIR/docker-proxy-ca.crt" -subj "/CN=docker-proxy-ca" \
    -addext "basicConstraints=critical,CA:TRUE" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" >/dev/null 2>&1

  openssl genrsa -out "$TMP_DIR/docker-proxy-server.key" 4096 >/dev/null 2>&1
  openssl req -new -key "$TMP_DIR/docker-proxy-server.key" -out "$TMP_DIR/docker-proxy-server.csr" -subj "/CN=docker-proxy" >/dev/null 2>&1
  cat > "$TMP_DIR/docker-proxy-server-ext.cnf" <<'EOF'
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=DNS:docker-proxy,DNS:docker-proxy.chronoverse,DNS:docker-proxy.chronoverse.svc,IP:127.0.0.1
EOF
  openssl x509 -req -in "$TMP_DIR/docker-proxy-server.csr" -CA "$TMP_DIR/docker-proxy-ca.crt" -CAkey "$TMP_DIR/docker-proxy-ca.key" -CAcreateserial -out "$TMP_DIR/docker-proxy-server.crt" -days 3650 -extfile "$TMP_DIR/docker-proxy-server-ext.cnf" >/dev/null 2>&1
  cat "$TMP_DIR/docker-proxy-server.crt" "$TMP_DIR/docker-proxy-server.key" > "$TMP_DIR/docker-proxy-server.pem"

  for client in runtime-agent workflow-worker execution-worker; do
    openssl genrsa -out "$TMP_DIR/docker-proxy-client-$client.key" 4096 >/dev/null 2>&1
    openssl req -new -key "$TMP_DIR/docker-proxy-client-$client.key" -out "$TMP_DIR/docker-proxy-client-$client.csr" -subj "/CN=docker-proxy-client-$client" >/dev/null 2>&1
    cat > "$TMP_DIR/docker-proxy-client-$client-ext.cnf" <<EOF
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=clientAuth
subjectAltName=DNS:docker-proxy-client-$client
EOF
    openssl x509 -req -in "$TMP_DIR/docker-proxy-client-$client.csr" -CA "$TMP_DIR/docker-proxy-ca.crt" -CAkey "$TMP_DIR/docker-proxy-ca.key" -CAcreateserial -out "$TMP_DIR/docker-proxy-client-$client.crt" -days 3650 -extfile "$TMP_DIR/docker-proxy-client-$client-ext.cnf" >/dev/null 2>&1
  done

  create_file_secret docker-proxy-ca --from-file=ca.crt="$TMP_DIR/docker-proxy-ca.crt"
  create_file_secret docker-proxy-server --from-file=server.pem="$TMP_DIR/docker-proxy-server.pem"
  create_file_secret docker-proxy-client-runtime-agent --from-file=tls.crt="$TMP_DIR/docker-proxy-client-runtime-agent.crt" --from-file=tls.key="$TMP_DIR/docker-proxy-client-runtime-agent.key"
  create_file_secret docker-proxy-client-workflow-worker --from-file=tls.crt="$TMP_DIR/docker-proxy-client-workflow-worker.crt" --from-file=tls.key="$TMP_DIR/docker-proxy-client-workflow-worker.key"
  create_file_secret docker-proxy-client-execution-worker --from-file=tls.crt="$TMP_DIR/docker-proxy-client-execution-worker.crt" --from-file=tls.key="$TMP_DIR/docker-proxy-client-execution-worker.key"
}

check_storage() {
  if [ "$MODE" != "production" ]; then
    return
  fi
  if platform_service kafka && platform_service postgres && platform_service redis &&
     platform_service clickhouse && platform_service meilisearch; then
    return
  fi
  if [ -n "$STORAGE_CLASS" ]; then
    info "Using requested production StorageClass: $STORAGE_CLASS"
    return
  fi
  if kubectl_cmd get storageclass -o jsonpath='{range .items[?(@.metadata.annotations.storageclass\.kubernetes\.io/is-default-class=="true")]}{.metadata.name}{"\n"}{end}' 2>/dev/null | grep -q .; then
    info "Using cluster default StorageClass"
    return
  fi
  if [ "$DRY_RUN" = true ]; then
    info "No default StorageClass found during dry-run; production apply will require --storage-class"
    return
  fi
  if confirm "No default StorageClass was found. Continue only if your PVCs will bind through another provisioner?"; then
    return
  fi
  die "production requires a default StorageClass, --storage-class, or explicit storage provisioning"
}

check_keda() {
  if [ "$DRY_RUN" = true ]; then
    return
  fi
  if ! kubectl_cmd get crd scaledobjects.keda.sh >/dev/null 2>&1; then
    cat >&2 <<'EOF'
KEDA is required for Chronoverse Kafka-lag autoscaling but is not installed.
Install it as cluster infrastructure, then rerun this script:

  helm repo add kedacore https://kedacore.github.io/charts
  helm repo update
  helm upgrade --install keda kedacore/keda --version 2.21.2 --namespace keda --create-namespace
  kubectl label namespace keda chronoverse.io/keda-kafka-access=true --overwrite

Verify with: kubectl get crd scaledobjects.keda.sh
EOF
    die "missing KEDA prerequisite"
  fi
  if ! kubectl_cmd get apiservice v1beta1.external.metrics.k8s.io -o jsonpath='{.status.conditions[?(@.type=="Available")].status}' 2>/dev/null | grep -q True; then
    die "KEDA CRDs exist but its external metrics API is not available; repair the platform installation and verify kubectl get apiservice v1beta1.external.metrics.k8s.io"
  fi

  local keda_namespace keda_network_access
  keda_namespace="$(kubectl_cmd get apiservice v1beta1.external.metrics.k8s.io \
    -o jsonpath='{.spec.service.namespace}' 2>/dev/null || true)"
  [ -n "$keda_namespace" ] || die "KEDA external metrics API does not identify its serving namespace"
  keda_network_access="$(kubectl_cmd get namespace "$keda_namespace" \
    -o jsonpath='{.metadata.labels.chronoverse\.io/keda-kafka-access}' 2>/dev/null || true)"
  if [ "$keda_network_access" != "true" ]; then
    cat >&2 <<EOF
KEDA is available in namespace $keda_namespace, but that namespace is not
authorized by the Chronoverse Kafka NetworkPolicy. Label this platform-owned
namespace, then rerun setup:

  kubectl label namespace $keda_namespace chronoverse.io/keda-kafka-access=true --overwrite
EOF
    die "KEDA namespace is missing chronoverse.io/keda-kafka-access=true"
  fi

  info "KEDA prerequisite is available in authorized namespace $keda_namespace"
}

check_docker_nodes() {
  if [ "$DRY_RUN" = true ]; then
    return
  fi
  local nodes
  nodes="$(kubectl_cmd get nodes -l chronoverse.io/docker-workloads=true -o name 2>/dev/null || true)"
  if [ -z "$nodes" ]; then
    cat >&2 <<'EOF'
No Docker-capable Kubernetes node is labeled for Chronoverse container jobs.
After confirming /var/run/docker.sock is available on the intended node(s), run:

  kubectl label node <node-name> chronoverse.io/docker-workloads=true

Label every node that may own Chronoverse Docker workloads, then rerun setup.
EOF
    die "missing chronoverse.io/docker-workloads=true node label"
  fi
  info "Docker-capable nodes: $(echo "$nodes" | sed 's|node/||g' | tr '\n' ' ')"
}

check_cluster_services() {
  if [ "$DRY_RUN" = true ]; then
    return
  fi
  if [ "$MODE" = "production" ] && [ "$SKIP_APPLY" != true ] && ! kubectl_cmd get apiservice v1beta1.metrics.k8s.io -o jsonpath='{.status.conditions[?(@.type=="Available")].status}' 2>/dev/null | grep -q True; then
    die "Kubernetes resource metrics API is unavailable; install metrics-server (or your provider's equivalent) before relying on service CPU/memory HPAs"
  fi
  if ! kubectl_cmd get ingressclass nginx >/dev/null 2>&1; then
    warn "IngressClass nginx is unavailable; the Chronoverse Ingress will not route until an nginx-compatible ingress controller is provisioned (port-forward access remains available)"
  else
    INGRESS_NGINX_AVAILABLE=true
    info "IngressClass nginx is available"
  fi
}

delete_bootstrap_jobs() {
  if [ "$DRY_RUN" = true ] || [ "$SKIP_APPLY" = true ]; then
    return
  fi

  local jobs=(init-postgres-app-role database-migration)
  platform_service kafka || jobs+=(init-kafka-topics)
  if [ "$MODE" = "local" ]; then
    jobs+=(init-certs init-service-certs init-keda-secrets)
  fi

  info "Recreating bootstrap jobs for $MODE apply"
  kubectl_cmd -n "$NAMESPACE" delete job "${jobs[@]}" --ignore-not-found --cascade=foreground --wait=true --timeout=5m >/dev/null
}

wait_for_bootstrap_job() {
  local job="$1" state deadline=$((SECONDS + 1200))
  info "Waiting for bootstrap Job $job"
  while [ "$SECONDS" -lt "$deadline" ]; do
    state="$(kubectl_cmd -n "$NAMESPACE" get "job/$job" --request-timeout=10s -o json |
      jq -r '.status.conditions[]? | select(.status == "True") | .type')" ||
      die "cannot read bootstrap Job $job"
    case "$state" in
      *Failed*|*FailureTarget*) die "bootstrap Job $job failed. Inspect its logs before retrying" ;;
      *Complete*) return 0 ;;
    esac
    sleep 3
  done
  die "timed out waiting for bootstrap Job $job"
}

wait_for_bootstrap_jobs() {
  if [ "$DRY_RUN" = true ] || [ "$SKIP_APPLY" = true ]; then
    return
  fi

  local job jobs=(init-postgres-app-role database-migration)
  platform_service kafka || jobs+=(init-kafka-topics)
  for job in "${jobs[@]}"; do
    wait_for_bootstrap_job "$job"
  done
}

# ScalingActive may still reflect an HPA poll from before credential renewal.
# Ask the adapter for the same Kafka metric and selector the HPA uses.
wait_for_kafka_metric() {
  local scaler="$1" hpa="$2" metric path attempt
  metric="$(kubectl_cmd -n "$NAMESPACE" get "hpa/$hpa" \
    -o jsonpath='{.spec.metrics[?(@.type=="External")].external.metric.name}')"
  [[ "$metric" =~ ^[a-zA-Z0-9_-][a-zA-Z0-9_.-]*$ ]] || die "expected one external Kafka metric on $hpa"
  path="/apis/external.metrics.k8s.io/v1beta1/namespaces/$NAMESPACE/$metric?labelSelector=scaledobject.keda.sh%2Fname%3D$scaler"
  for ((attempt=0; attempt<12; attempt++)); do
    if kubectl_cmd get --request-timeout=10s --raw "$path" |
      jq -e --arg metric "$metric" 'any(.items[]; .metricName == $metric and .value != null and .value != "" and
          (.timestamp | fromdateiso8601 | . >= now - 60 and . <= now + 30))' >/dev/null; then
      return 0
    fi
    sleep 5
  done
  die "cannot read $metric for $scaler. Check Kafka TLS, KEDA and external.metrics.k8s.io permissions"
}

reconcile_keda_scaled_objects() {
  if [ "$DRY_RUN" = true ] || [ "$SKIP_APPLY" = true ]; then
    return
  fi

  local reconcile_id scaled_object scaled_objects hpa
  scaled_objects="$(awk -F/ '$1 == "scaledobject.keda.sh"' <<<"$applied")"
  [ -n "$scaled_objects" ] || die "no Kafka ScaledObjects applied"

  # KEDA caches Kafka clients by ScaledObject generation. An annotation
  # alone cannot invalidate the cache after bootstrap or TLS renewal.
  reconcile_id="$(random_hex 12)"
  info "Reconciling KEDA ScaledObjects after Kafka bootstrap"
  while IFS= read -r scaled_object; do
    [ -n "$scaled_object" ] || continue
    kubectl_cmd -n "$NAMESPACE" patch "$scaled_object" --type=json -p "[
      {\"op\":\"test\",\"path\":\"/spec/triggers/0/type\",\"value\":\"kafka\"},
      {\"op\":\"add\",\"path\":\"/spec/triggers/0/name\",\"value\":\"kafka_$reconcile_id\"},
      {\"op\":\"add\",\"path\":\"/metadata/labels/chronoverse.io~1reconcile\",\"value\":\"$reconcile_id\"}
    ]" >/dev/null
  done <<EOF
$scaled_objects
EOF

  while IFS= read -r scaled_object; do
    [ -n "$scaled_object" ] || continue
    kubectl_cmd -n "$NAMESPACE" wait --for=condition=Ready "$scaled_object" --timeout=5m
    hpa="$(kubectl_cmd -n "$NAMESPACE" get "$scaled_object" -o jsonpath='{.status.hpaName}')"
    [ -n "$hpa" ] || die "$scaled_object has no generated HPA"
    # KEDA copies labels to the HPA after resolving the new scaler. An
    # already-Ready condition may belong to the previous generation.
    kubectl_cmd -n "$NAMESPACE" wait "hpa/$hpa" --timeout=5m \
      --for="jsonpath={.metadata.labels.chronoverse\.io/reconcile}=$reconcile_id"
    wait_for_kafka_metric "${scaled_object#*/}" "$hpa"
    autoscalers+=("hpa/$hpa")
  done <<EOF
$scaled_objects
EOF
}

wait_for_database_pooler() {
  if [ "$DRY_RUN" = true ] || [ "$SKIP_APPLY" = true ]; then
    return
  fi

  # A PgBouncer configuration change can trigger its rollout during apply.
  # Do not restart database clients until the transaction pool is available;
  # otherwise their first health check can race the temporary empty Service.
  info "Waiting for PgBouncer rollout"
  kubectl_cmd -n "$NAMESPACE" rollout status deployment/pgbouncer --timeout=10m
}

# Existing pods may still hold the previous mounted certificates or config.
# A newly created workload already starts with the current material.
restart_existing() {
  if grep -Fxq "$1" <<<"$existing_workloads"; then
    kubectl_cmd -n "$NAMESPACE" rollout restart "$1"
  fi
}

roll_application_deployments() {
  # Kafka clients load TLS material at startup. Scope restarts to the applied set.
  local deployment deployments=()
  while IFS= read -r deployment; do
    case "$deployment" in
      deployment.apps/lgtm|deployment.apps/nginx|deployment.apps/pgbouncer) continue ;;
      deployment.apps/*) deployments+=("$deployment") ;;
    esac
  done <<<"$applied"
  [ "${#deployments[@]}" -gt 0 ] || die "no application Deployments applied"

  info "Rolling out Chronoverse Deployments after bootstrap"
  for deployment in "${deployments[@]}"; do
    restart_existing "$deployment"
  done
  for deployment in "${deployments[@]}"; do
    kubectl_cmd -n "$NAMESPACE" rollout status "$deployment" --timeout=10m
  done
}

runtime_query() {
  if platform_service postgres; then
    kubectl_cmd -n "$NAMESPACE" exec -i deployment/pgbouncer -c pgbouncer -- sh -c '
      export PGSSLROOTCERT=/certs/ca/ca.crt PGSSLCERT=/certs/clients/client.crt PGSSLKEY=/certs/clients/client.key
      PGSSLMODE=verify-full psql -h postgres-primary -XAt -v ON_ERROR_STOP=1 -v since="$1" -U "$POSTGRES_USER" -d "$POSTGRES_DB"
    ' sh "${1:-infinity}"
    return
  fi
  kubectl_cmd -n "$NAMESPACE" exec -i postgres-0 -c postgres -- sh -c \
    'PGPASSWORD="$POSTGRES_PASSWORD" psql -XAt -v ON_ERROR_STOP=1 -v since="$1" -U "$POSTGRES_USER" -d "$POSTGRES_DB"' sh "${1:-infinity}"
}

# Runtime IDs survive pod replacements. Require a new heartbeat on the
# database clock after observing the current agent containers.
wait_for_runtime_nodes() {
  local rollout desired agents previous="" since="" ready node missing attempt
  info "Waiting for fresh runtime registrations on the scheduled Docker nodes"
  for ((attempt=0; attempt<60; attempt++)); do
    if [ -n "$previous" ] && ! ready="$(runtime_query "$since" <<'SQL'
SELECT node_name
FROM runtime_nodes
WHERE status = 'READY'
  AND last_heartbeat_at > :'since'::timestamp
  AND last_heartbeat_at > (now() AT TIME ZONE 'utc') - interval '30 seconds';
SQL
)"; then
      missing="waiting for the runtime database query"
      sleep 3
      continue
    fi
    if ! rollout="$(kubectl_cmd -n "$NAMESPACE" get ds/docker-proxy -o json |
      jq -er 'select(.metadata.generation == .status.observedGeneration) |
        .status.desiredNumberScheduled as $n |
        select($n > 0 and .status.updatedNumberScheduled == $n and
          .status.numberReady == $n and .status.numberAvailable == $n and .status.numberMisscheduled == 0) |
        [.metadata.uid, .metadata.generation, $n] | @tsv')" ||
      ! agents="$(kubectl_cmd -n "$NAMESPACE" get pods -l app.kubernetes.io/name=docker-proxy -o json |
        jq -r --arg uid "${rollout%%[[:space:]]*}" '
          [.items[] | select(any(.metadata.ownerReferences[]?; .controller and .uid == $uid))] |
          select(all(.[]; .metadata.deletionTimestamp == null)) | .[] |
          .spec.nodeName as $node | .status.containerStatuses[]? |
          select(.name == "runtime-agent" and .ready and .containerID) |
          [$node, .containerID] | @tsv' | sort -u)"; then
      previous=""
      missing="waiting for the current Docker proxy rollout and pod inventory"
      sleep 3
      continue
    fi
    desired="${rollout##*[[:space:]]}"
    if ! awk -v n="$desired" 'NF {if (!seen[$1]++) nodes++; count++} END {exit count != n || nodes != n}' <<<"$agents"; then
      missing="expected $desired ready Docker nodes"
      previous=""
    elif [ "$rollout $agents" != "$previous" ]; then
      previous=""
      missing="waiting for database time"
      if since="$(runtime_query <<<"SELECT now() AT TIME ZONE 'utc';")" && [ -n "$since" ]; then
        previous="$rollout $agents"
        missing="waiting for heartbeats from the current runtime agents"
      fi
    else
      missing=""
      while read -r node _; do
        grep -Fxq -- "$node" <<<"$ready" || missing+=" $node"
      done <<<"$agents"
      [ -n "$missing" ] || return 0
      missing="no fresh READY heartbeat for:$missing"
    fi
    sleep 3
  done
  die "runtime readiness timed out: $missing"
}

# A profile chooses where persistent state lives. Never silently switch
# backends on reapply, including when an operator omits the flag.
check_platform_services() {
  local previous service endpoint existing profile="${PLATFORM_SERVICES:-bundled}"
  previous="$(kubectl_cmd -n "$NAMESPACE" get configmap chronoverse-platform-services --ignore-not-found -o jsonpath='{.data.mode}{":"}{.data.services}')" || die "cannot read deployment profile"
  # A matching profile is not proof that a restore was internally consistent.
  if ! platform_service kafka; then
    existing="$(kubectl_cmd get namespace chronoverse-kafka --ignore-not-found -o name)" ||
      die "cannot check for a surviving Kafka namespace"
    [ -z "$existing" ] || die "reserved chronoverse-kafka namespace present. Verify Kafka ownership before choosing bundled Kafka"
  fi
  local foreign
  if [ "$MODE" = production ]; then
    foreign=(job/init-certs job/init-service-certs job/init-keda-secrets pvc/certs-pvc pvc/auth-certs-pvc
      serviceaccount/chronoverse-bootstrap role/chronoverse-bootstrap rolebinding/chronoverse-bootstrap)
    existing="$(kubectl_cmd -n "$NAMESPACE" get pods -l app.kubernetes.io/name=init-keda-secrets -o name)" ||
      die "cannot check for local KEDA bootstrap pods"
    [ -z "$existing" ] || die "local certificate bootstrap pod present ($existing)"
  else
    foreign=(secret/chronoverse-auth secret/chronoverse-ingress-tls secret/chronoverse-service-tls
      secret/chronoverse-infra-tls secret/chronoverse-kafka-tls)
  fi
  existing="$(kubectl_cmd -n "$NAMESPACE" get "${foreign[@]}" --ignore-not-found -o name)" ||
    die "cannot check for resources from the other deployment mode"
  [ -z "$existing" ] || die "resources from the other deployment mode remain ($existing)"
  if [ -n "$previous" ]; then
    [ "$previous" = "$MODE:$profile" ] ||
      die "installed profile is '$previous', requested '$MODE:$profile'. Verify the original mode and services before migration. See infra/k8s/README.md"
    local conflicts=()
    for service in $PLATFORM_SERVICES; do
      case "$service" in
        lgtm) conflicts+=(deployment/lgtm) ;;
        kafka) conflicts+=(statefulset/kafka pvc/kafka-pvc service/kafka job/init-kafka-topics) ;;
        *) conflicts+=("statefulset/$service" "pvc/$service-pvc") ;;
      esac
    done
    if [ "${#conflicts[@]}" -gt 0 ]; then
      existing="$(kubectl_cmd -n "$NAMESPACE" get "${conflicts[@]}" --ignore-not-found -o name)" ||
        die "cannot check for conflicting bundled resources"
      [ -z "$existing" ] || die "delegated services still have bundled resources ($existing). Verify data ownership before proceeding"
    fi
  else
    # Never infer a previous profile from a partial restore. Claim names
    # remain reserved even when the associated workload is gone.
    local reserved=(configmap/kafka-connection-config job/init-certs job/init-service-certs job/init-keda-secrets
      pvc/certs-pvc pvc/auth-certs-pvc pvc/postgres-pvc pvc/kafka-pvc pvc/clickhouse-pvc pvc/redis-pvc pvc/meilisearch-pvc)
    for service in postgres kafka clickhouse redis meilisearch lgtm; do
      # A restored bundled controller can recreate pods even without its PVC.
      if [ "$service" = lgtm ]; then
        reserved+=(deployment/lgtm)
      else
        reserved+=("statefulset/$service")
      fi
      if [ "$service" = kafka ] || ! platform_service "$service"; then
        endpoint="$service"
        [ "$service" != postgres ] || endpoint=postgres-primary
        reserved+=("service/$endpoint")
      fi
    done
    existing="$(kubectl_cmd -n "$NAMESPACE" get deployment,daemonset,job -l app.kubernetes.io/part-of=chronoverse -o name)"
    if [ -z "$existing" ]; then
      existing="$(kubectl_cmd -n "$NAMESPACE" get "${reserved[@]}" --ignore-not-found -o name)"
    fi
    [ -z "$existing" ] || die "missing chronoverse-platform-services with existing resources ($existing). Restore the verified profile before setup. See infra/k8s/README.md"
  fi

  # Bundled Services select by name alone. Even a gateway whose Service
  # disappeared can still receive traffic through a recreated Service.
  local bundled="" endpoints=()
  for service in postgres redis clickhouse meilisearch lgtm; do
    platform_service "$service" && continue
    bundled="${bundled:+$bundled,}$service"
    endpoint="$service"
    [ "$service" != postgres ] || endpoint=postgres-primary
    endpoints+=("service/$endpoint")
  done
  if [ -n "$bundled" ]; then
    existing="$(kubectl_cmd -n "$NAMESPACE" get pods -l "chronoverse.io/platform-service,app.kubernetes.io/name in ($bundled)" -o name)" ||
      die "cannot check for platform gateway pods"
    [ -z "$existing" ] || die "platform gateway pods conflict with bundled services ($existing)"
    if [ -n "$previous" ]; then
      existing="$(kubectl_cmd -n "$NAMESPACE" get "${endpoints[@]}" --ignore-not-found -o json |
        jq -r '(.items // [.])[] | select(.spec.selector["chronoverse.io/platform-service"] != null) | .metadata.name')" ||
        die "cannot check for platform gateway Services"
      [ -z "$existing" ] || die "platform gateway Services conflict with bundled services ($existing)"
    fi
  fi
  check_platform_endpoints
  [ "$DRY_RUN" = false ] || return 0
  # An exclusive create fences competing first installs before any Secret writes.
  if [ -z "$previous" ]; then
    kubectl_cmd -n "$NAMESPACE" create configmap chronoverse-platform-services --from-literal=mode="$MODE" --from-literal=services="$profile" ||
      die "could not claim platform profile. Verify the installed selection and retry"
  fi
}

check_platform_endpoints() {
  local service endpoint ports service_json timeout=15m
  if [ "$DRY_RUN" = true ]; then timeout=0s; fi
  for service in $PLATFORM_SERVICES; do
    if [ "$service" = kafka ]; then
      [ "$SKIP_APPLY" = false ] || continue
      kubectl_cmd -n chronoverse-kafka wait --for=condition=Ready --timeout="$timeout" \
        kafka.kafka.strimzi.io/events kafkauser.kafka.strimzi.io/events-client \
        kafkatopic.kafka.strimzi.io/workflows kafkatopic.kafka.strimzi.io/jobs \
        kafkatopic.kafka.strimzi.io/job-logs kafkatopic.kafka.strimzi.io/analytics
    else
      endpoint="$service"
      [ "$service" != postgres ] || endpoint=postgres-primary
      case "$service" in
        postgres) ports='[5432]' ;;
        redis) ports='[6379]' ;;
        clickhouse) ports='[9440]' ;;
        meilisearch) ports='[7700]' ;;
        lgtm) ports='[4317,3000]' ;;
      esac
      # Gateways may need the credentials created by --skip-apply. Only
      # absence is safe to defer when checking Service ownership.
      service_json="$(kubectl_cmd -n "$NAMESPACE" get "service/$endpoint" --ignore-not-found -o json)" ||
        die "cannot check service/$endpoint"
      if [ -z "$service_json" ] && [ "$SKIP_APPLY" = true ]; then continue; fi
      jq -e --arg name "$service" --argjson ports "$ports" '
          .spec.publishNotReadyAddresses != true and
          .spec.selector["app.kubernetes.io/name"] == $name and
          .spec.selector["chronoverse.io/platform-service"] == $name and
          ($ports - [.spec.ports[] | select(.protocol == "TCP" and (.targetPort // .port) == .port) | .port] == [])
      ' <<<"$service_json" >/dev/null || die "service/$endpoint requires both platform selectors and matching numeric TCP service and target ports $ports with publishNotReadyAddresses disabled. See infra/k8s/README.md"
      [ "$SKIP_APPLY" = false ] || continue
      kubectl_cmd -n "$NAMESPACE" get endpointslices.discovery.k8s.io -l "kubernetes.io/service-name=$endpoint" -o json |
        jq -e --argjson ports "$ports" '
          ($ports - [.items[] | select(any(.endpoints[]; .conditions.ready == true and .conditions.serving != false and .conditions.terminating != true)) |
            .ports[] | select(.protocol == "TCP") | .port]) == []
        ' >/dev/null || die "service/$endpoint requires ready endpoints on TCP ports $ports"
    fi
  done
}

sync_kafka_client() {
  # Read the pair in one request so a renewal cannot mix two generations.
  local dir="$TMP_DIR/events-client" cert key
  mkdir -m 700 "$dir"
  kubectl_cmd -n chronoverse-kafka get secret events-client \
    -o go-template='{{index .data "user.crt"}} {{index .data "user.key"}}{{"\n"}}' > "$dir/pair"
  read -r cert key < "$dir/pair"
  printf '%s' "$cert" | openssl base64 -d -A > "$dir/tls.crt"
  printf '%s' "$key" | openssl base64 -d -A > "$dir/tls.key"
  openssl x509 -in "$dir/tls.crt" -pubkey -noout > "$dir/public"
  openssl pkey -in "$dir/tls.key" -pubout | cmp -s - "$dir/public" || die "invalid Kafka client key pair"

  # Preserve overlapping broker CAs during rotation. The user CA is distinct.
  local name encoded
  kubectl_cmd -n chronoverse-kafka get secret events-cluster-ca-cert \
    -o go-template='{{range $k,$v := .data}}{{println $k $v}}{{end}}' > "$dir/trust"
  while read -r name encoded; do
    case "$name" in
      *.crt) printf '%s' "$encoded" | openssl base64 -d -A | openssl x509 >> "$dir/ca.crt" ;;
    esac
  done < "$dir/trust"
  [ -s "$dir/ca.crt" ] || die "missing Strimzi broker CA"
  kubectl_cmd -n "$NAMESPACE" create secret generic events-client --dry-run=client -o yaml \
    --from-file="$dir/ca.crt" --from-file="$dir/tls.crt" --from-file="$dir/tls.key" |
    kubectl_cmd -n "$NAMESPACE" apply --server-side --field-manager=chronoverse-kafka-client -f - >/dev/null
}

check_storage
check_keda
check_docker_nodes
check_cluster_services
check_platform_services
GENERATE_PRODUCTION_TLS=false
GENERATE_PROXY_TLS=false
check_bootstrap_secrets
create_data_secrets
create_local_keda_tls_placeholders
if [ "$MODE" = "production" ]; then
  create_production_tls_secrets
fi
create_docker_proxy_tls_secrets

# Prerequisite-only runs do not render or apply the runtime-agent policies, so
# they must not require deployment-time node CIDR configuration.
if [ "$SKIP_APPLY" = true ]; then
  info "Skipping manifest apply"
  exit 0
fi

# Host-network runtime-agent traffic is seen as node traffic by some CNIs.
# Keep PgBouncer closed to arbitrary sources and allow only the nodes that can
# run the Docker proxy. Production requires a stable operator-supplied node
# CIDR so node replacement/scale-out remains covered; local mode may use a
# current-node snapshot for convenience.
append_runtime_node_prefix() {
  case "$1" in
    *:*) echo "$1/128" ;;
    *)   echo "$1/32" ;;
  esac
}
validate_runtime_cidr() {
  local cidr="$1" address prefix octet group compressed nonempty
  case "$cidr" in
    */*) ;;
    *) die "runtime node entries must be CIDRs (for example 10.0.0.0/16): $cidr" ;;
  esac
  address="${cidr%/*}"
  prefix="${cidr##*/}"
  case "$prefix" in
    ''|*[!0-9]*) die "invalid runtime node CIDR prefix: $cidr" ;;
  esac
  [ "$prefix" -gt 0 ] || die "runtime node CIDR must not be /0: $cidr"
  case "$address" in
    *:*)
      [ "$prefix" -le 128 ] || die "invalid IPv6 runtime node CIDR: $cidr"
      case "$address" in *[!0-9A-Fa-f:]*|'') die "invalid IPv6 runtime node CIDR: $cidr" ;; esac
      case "$address" in *:::*) die "invalid IPv6 runtime node CIDR: $cidr" ;; esac
      case "$address" in
        :*) case "$address" in ::*) ;; *) die "invalid IPv6 runtime node CIDR: $cidr" ;; esac ;;
      esac
      case "$address" in
        *:) case "$address" in *::) ;; *) die "invalid IPv6 runtime node CIDR: $cidr" ;; esac ;;
      esac
      compressed=false
      case "$address" in *::* ) compressed=true ;; esac
      case "${address/::/}" in *::* ) die "invalid IPv6 runtime node CIDR: $cidr" ;; esac
      IFS=: read -r -a group_array <<< "$address"
      local group_count="${#group_array[@]}"
      if [ "$compressed" = true ]; then
        nonempty=0
        for group in "${group_array[@]}"; do
          [ -n "$group" ] && nonempty=$((nonempty + 1))
        done
        [ "$nonempty" -le 7 ] || die "invalid IPv6 runtime node CIDR: $cidr"
      else
        [ "$group_count" -eq 8 ] || die "invalid IPv6 runtime node CIDR: $cidr"
        for group in "${group_array[@]}"; do
          [ -n "$group" ] || die "invalid IPv6 runtime node CIDR: $cidr"
        done
      fi
      for group in "${group_array[@]}"; do
        [ -z "$group" ] && continue
        [ "${#group}" -le 4 ] || die "invalid IPv6 runtime node CIDR: $cidr"
      done
      ;;
    *)
      [ "$prefix" -le 32 ] || die "invalid IPv4 runtime node CIDR: $cidr"
      case "$address" in .*|*.|*..*) die "invalid IPv4 runtime node CIDR: $cidr" ;; esac
      local octets=()
      IFS=. read -r -a octets <<< "$address"
      [ "${#octets[@]}" -eq 4 ] || die "invalid IPv4 runtime node CIDR: $cidr"
      for octet in "${octets[@]}"; do
        case "$octet" in ''|*[!0-9]*) die "invalid IPv4 runtime node CIDR: $cidr" ;; esac
        [ "$octet" -le 255 ] || die "invalid IPv4 runtime node CIDR: $cidr"
      done
      ;;
  esac
}

RUNTIME_NODE_CIDRS="$(echo "$RUNTIME_NODE_CIDRS" | tr ',[:space:]' ' ' | tr -s ' ' | sed 's/^ //; s/ $//')"
if [ -z "$RUNTIME_NODE_CIDRS" ]; then
  if [ "$MODE" = "production" ]; then
    die "production requires --runtime-node-cidrs with the stable node-pool CIDR(s) used by host-network runtime-agent"
  fi
  if ! RUNTIME_NODE_IPS="$(kubectl_cmd get nodes -o jsonpath='{.items[*].status.addresses[?(@.type=="InternalIP")].address}' 2>/dev/null | tr ' ' '\n' | sed '/^$/d' | sort -u)"; then
    RUNTIME_NODE_IPS=""
  fi
  if [ -z "$RUNTIME_NODE_IPS" ]; then
    die "cannot determine node InternalIPs for host-network runtime-agent PostgreSQL access — pass --runtime-node-cidrs <list>"
  fi
  RUNTIME_NODE_CIDRS="$(for ip in $RUNTIME_NODE_IPS; do append_runtime_node_prefix "$ip"; done | tr '\n' ' ' | sed 's/ $//')"
  warn "PgBouncer host-network access uses a current-node CIDR snapshot ($RUNTIME_NODE_CIDRS); pass --runtime-node-cidrs with a stable node range for scale-out"
else
  for cidr in $RUNTIME_NODE_CIDRS; do
    validate_runtime_cidr "$cidr"
  done
  info "Using operator-provided runtime-agent node CIDRs: $RUNTIME_NODE_CIDRS"
fi

# Detect the cluster's node pod CIDRs so the nginx ingress can recover real
# client addresses from X-Forwarded-For (see nginx-realip-config). Production
# only: the local overlay's kind default is already correct.
REALIP_DETECTED=""
if [ "$MODE" = "production" ] && [ "$INGRESS_NGINX_AVAILABLE" = true ]; then
  if [ -n "$REALIP_CIDRS" ]; then
    # Operator override via --realip-cidrs: normalize commas to spaces.
    REALIP_DETECTED="$(echo "$REALIP_CIDRS" | tr ',' ' ' | tr -s ' ' | sed 's/^ //; s/ $//')"
    info "Using operator-provided client-IP trust ranges: $REALIP_DETECTED"
  else
    # Trust exactly where the ingress-nginx controllers connect from:
    # hostNetwork controllers connect from node addresses, pod-network
    # controllers from their pod addresses. The Go template emits an
    # explicit boolean because PodSpec.hostNetwork is omitempty — pods
    # omit it entirely, which would shift jsonpath columns.
    append_ip_prefix() {
      case "$1" in
        *:*) echo "$1/128" ;;
        *)   echo "$1/32" ;;
      esac
    }

    # Pipe-delimited with "-" placeholders: podIP and hostIP are optional
    # status fields (a Pending pod may not have them yet), and whitespace
    # separation would shift columns when one is absent.
    if ! CONTROLLER_ROWS="$(kubectl_cmd get pods -A -l app.kubernetes.io/component=controller,app.kubernetes.io/name=ingress-nginx -o go-template='{{range .items}}{{if .spec.hostNetwork}}true{{else}}false{{end}}|{{if .status.podIP}}{{.status.podIP}}{{else}}-{{end}}|{{if .status.hostIP}}{{.status.hostIP}}{{else}}-{{end}}{{"\n"}}{{end}}' 2>/dev/null)"; then
      warn "could not query ingress-nginx controller pods"
      CONTROLLER_ROWS=""
    fi

    # Track observed network MODES separately from address availability: a
    # Pending pod has no podIP/hostIP yet, but during a network-mode rollout
    # it still reveals the mode being rolled out to. Ignoring it would let
    # setup succeed with trust ranges covering only the old mode, leaving
    # the new controller's sources untrusted once it starts serving.
    HOSTNET_SEEN=false
    PODNET_SEEN=false
    PODNET_IPS=""
    while IFS='|' read -r hn pod_ip _host_ip; do
      [ -n "${hn:-}" ] || continue
      case "$hn" in
        true)  HOSTNET_SEEN=true ;;
        false) PODNET_SEEN=true
               [ -n "$pod_ip" ] && [ "$pod_ip" != "-" ] && PODNET_IPS="$PODNET_IPS $pod_ip" ;;
      esac
    done <<EOF
$CONTROLLER_ROWS
EOF
    PODNET_IPS="$(echo "$PODNET_IPS" | tr ' ' '\n' | sed '/^$/d' | sort -u | tr '\n' ' ' | sed 's/ $//')"

    NODE_POD_CIDRS=""
    if ! NODE_POD_CIDRS="$(kubectl_cmd get nodes -o jsonpath='{.items[*].spec.podCIDRs[*]}' 2>/dev/null | tr ' ' '\n' | sed '/^$/d' | sort -u | tr '\n' ' ' | sed 's/ $//')"; then
      warn "could not query node pod CIDRs"
      NODE_POD_CIDRS=""
    fi
    if [ -z "$NODE_POD_CIDRS" ]; then
      if ! NODE_POD_CIDRS="$(kubectl_cmd get nodes -o jsonpath='{.items[*].spec.podCIDR}' 2>/dev/null | tr ' ' '\n' | sed '/^$/d' | sort -u | tr '\n' ' ' | sed 's/ $//')"; then
        warn "could not query node pod CIDR (spec.podCIDR)"
        NODE_POD_CIDRS=""
      fi
    fi

    # Assemble independently: hostNetwork controllers contribute their node
    # address; pod-network controllers are covered by node pod CIDRs when
    # the cluster allocates them, otherwise by their current pod addresses.
    TRUST_IPS=""
    if [ "$HOSTNET_SEEN" = true ]; then
      # hostNetwork controllers connect from node addresses. Trust every
      # node InternalIP so reschedules or scale-out to existing nodes stay
      # trusted; nodes added after this setup run still require a re-run
      # or an explicit --realip-cidrs with the node range.
      if ! NODE_IPS="$(kubectl_cmd get nodes -o jsonpath='{.items[*].status.addresses[?(@.type=="InternalIP")].address}' 2>/dev/null | tr ' ' '\n' | sed '/^$/d' | sort -u | tr '\n' ' ' | sed 's/ $//')"; then
        warn "could not query node addresses"
        NODE_IPS=""
      fi
      if [ -z "$NODE_IPS" ]; then
        die "cannot determine host-network node address range — pass --realip-cidrs <list> with the ingress-nginx node range (e.g. the cluster's node InternalIPs) so per-client rate limits survive controller rescheduling (node listing failed or returned empty while hostNetwork controllers were detected)"
      fi
      TRUST_IPS="$(for ip in $NODE_IPS; do append_ip_prefix "$ip"; done | tr '\n' ' ' | sed 's/ $//')"
      warn "hostNetwork trust ranges cover the cluster's current nodes — nodes added later need a setup re-run, or set --realip-cidrs with the node range for stability"
    fi
    if [ "$PODNET_SEEN" = true ]; then
      if [ -n "$NODE_POD_CIDRS" ]; then
        if [ "$ALLOW_REALIP_SNAPSHOT" != true ]; then
          die "pod-network trust ranges are a point-in-time snapshot of node pod CIDRs ($NODE_POD_CIDRS) — for scalable production, pass --realip-cidrs <list> with the cluster's stable pod range (e.g. the kube-controller-manager --cluster-cidr); for static clusters where nodes never scale out, pass --allow-realip-snapshot to acknowledge that new nodes with disjoint CIDRs will be untrusted until a setup re-run and nginx rollout"
        fi
        TRUST_IPS="$TRUST_IPS $NODE_POD_CIDRS"
        warn "pod-network trust ranges are a snapshot of current node pod CIDRs ($NODE_POD_CIDRS) — new nodes with disjoint CIDRs need a setup re-run or --realip-cidrs with the cluster's pod range for stability (e.g. the cluster's --cluster-cidr or pod CIDR supernet); otherwise clients via new controllers will share one rate-limit bucket"
      elif [ -n "$PODNET_IPS" ]; then
        if [ "$ALLOW_REALIP_SNAPSHOT" != true ]; then
          die "trusted ranges derived from current ingress-nginx pod IPs are ephemeral ($PODNET_IPS) — for production, pass --realip-cidrs <list> with the cluster's stable pod range (e.g. the kube-controller-manager --cluster-cidr); for ephemeral or static clusters, pass --allow-realip-snapshot to acknowledge that a controller rollout will leave clients sharing one rate-limit bucket until a setup re-run and nginx rollout"
        fi
        TRUST_IPS="$TRUST_IPS $(for ip in $PODNET_IPS; do append_ip_prefix "$ip"; done | tr '\n' ' ' | sed 's/ $//')"
        warn "trusted ranges derived from current ingress-nginx pod IPs; these are ephemeral — prefer --realip-cidrs with a stable range for production"
      else
        die "pod-network controllers detected but neither node pod CIDRs nor usable pod addresses are available — pass --realip-cidrs <list> with the cluster's pod-network range (or restore node/pod query access) so pod-network controller clients get per-client rate limits"
      fi
    fi
    if [ -z "$TRUST_IPS" ]; then
      # Controller mode could not be determined (query failed, or no
      # controller pods matched the labels). The production overlay ships
      # a placeholder trust list, so applying anything here would either
      # break hostNetwork deployments or stomp a previously-correct
      # configuration. Refuse to guess: the operator must state the range.
      die "cannot determine the ingress-nginx client-IP source range — pass --realip-cidrs <list> (the addresses your ingress-nginx controllers connect from) so per-client rate limits match this deployment"
    fi

    if [ -n "$TRUST_IPS" ]; then
      REALIP_DETECTED="$(echo "$TRUST_IPS" | tr ' ' '\n' | sed '/^$/d' | sort -u | tr '\n' ' ' | sed 's/ $//')"
      if [ "$HOSTNET_SEEN" = true ]; then
        info "Client-IP trust ranges include hostNetwork controller node addresses: $REALIP_DETECTED"
      else
        info "Detected client-IP trust ranges for nginx: $REALIP_DETECTED"
      fi
    fi
  fi
  REALIP_CIDRS="$REALIP_DETECTED"
  if [ -z "$REALIP_CIDRS" ]; then
    warn "could not detect client-IP trust ranges; keeping the placeholder range in infra/k8s/overlays/production/nginx-realip.yaml — set it for your cluster (or pass --realip-cidrs), otherwise every client shares one rate-limit bucket"
  fi
fi

USE_PATCH_DIR=false
if [ -n "$PLATFORM_SERVICES" ] || [ -n "$STORAGE_CLASS" ] || [ -n "$REALIP_CIDRS" ] || [ -n "$RUNTIME_NODE_CIDRS" ]; then
  USE_PATCH_DIR=true
  PATCH_DIR="$TMP_DIR/overlay"
  mkdir -p "$PATCH_DIR"
  cp -R "$ROOT_DIR/infra/k8s" "$PATCH_DIR/k8s"
  # Copies inherit read-only directory modes, which would prevent cleanup.
  chmod -R u+w "$PATCH_DIR/k8s"
  {
    cat <<EOF
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
- k8s/overlays/$MODE
EOF
    if [ -n "$PLATFORM_SERVICES" ]; then
      echo "components:"
      for service in $PLATFORM_SERVICES; do
        echo "- k8s/platform/$service/component"
      done
    fi
    echo "patches:"
    if [ -n "$STORAGE_CLASS" ]; then
      cat <<EOF
- target:
    kind: PersistentVolumeClaim
  patch: |-
    - op: add
      path: /spec/storageClassName
      value: $STORAGE_CLASS
EOF
    fi
    if [ -n "$REALIP_CIDRS" ]; then
      echo "- path: nginx-realip-patch.yaml"
    fi
    if [ -n "$RUNTIME_NODE_CIDRS" ]; then
      cat <<'EOF'
- target:
    group: networking.k8s.io
    version: v1
    kind: NetworkPolicy
    name: chronoverse-runtime-agent-postgres
  path: runtime-agent-postgres-network-policy-patch.yaml
- target:
    group: networking.k8s.io
    version: v1
    kind: NetworkPolicy
    name: chronoverse-runtime-agent-telemetry
  path: runtime-agent-telemetry-network-policy-patch.yaml
- target:
    group: networking.k8s.io
    version: v1
    kind: NetworkPolicy
    name: chronoverse-frontend
  path: chronoverse-frontend-network-policy-patch.yaml
- target:
    group: networking.k8s.io
    version: v1
    kind: NetworkPolicy
    name: chronoverse-kubelet-probes
  path: chronoverse-kubelet-probes-network-policy-patch.yaml
- target:
    group: networking.k8s.io
    version: v1
    kind: NetworkPolicy
    name: chronoverse-egress
  path: chronoverse-egress-network-policy-patch.yaml
EOF
    fi
  } > "$PATCH_DIR/kustomization.yaml"
  if [ -n "$REALIP_CIDRS" ]; then
    {
      echo "apiVersion: v1"
      echo "kind: ConfigMap"
      echo "metadata:"
      echo "  name: nginx-realip-config"
      echo "data:"
      echo "  realip.conf: |"
      echo "    # Auto-generated by scripts/k8s/setup.sh from the cluster's node pod CIDRs."
      for cidr in $REALIP_CIDRS; do
        echo "    set_real_ip_from $cidr;"
      done
      echo "    real_ip_header X-Forwarded-For;"
      echo "    real_ip_recursive on;"
    } > "$PATCH_DIR/nginx-realip-patch.yaml"
  fi
  if [ -n "$RUNTIME_NODE_CIDRS" ]; then
    {
      cat <<'EOF'
- op: replace
  path: /spec/ingress/0/from
  value:
  - podSelector: {}
EOF
      for cidr in $RUNTIME_NODE_CIDRS; do
        echo "  - ipBlock:"
        echo "      cidr: $cidr"
      done
    } > "$PATCH_DIR/runtime-agent-postgres-network-policy-patch.yaml"
    cp "$PATCH_DIR/runtime-agent-postgres-network-policy-patch.yaml" \
      "$PATCH_DIR/runtime-agent-telemetry-network-policy-patch.yaml"
    # The frontend policy keeps its node rule at ingress index 0 and admits
    # pod-network ingress controllers after it, so replacing only the node
    # rule leaves that selector intact.
    cp "$PATCH_DIR/runtime-agent-postgres-network-policy-patch.yaml" \
      "$PATCH_DIR/chronoverse-frontend-network-policy-patch.yaml"
    # The probes policy admits node addresses only: no podSelector peer,
    # so pod traffic to the upstreams stays restricted to nginx.
    {
      cat <<'EOF'
- op: replace
  path: /spec/ingress/0/from
  value:
EOF
      for cidr in $RUNTIME_NODE_CIDRS; do
        echo "  - ipBlock:"
        echo "      cidr: $cidr"
      done
    } > "$PATCH_DIR/chronoverse-kubelet-probes-network-policy-patch.yaml"
    {
      cat <<'EOF'
- op: replace
  path: /spec/egress/0/to
  value:
EOF
      for cidr in $RUNTIME_NODE_CIDRS; do
        echo "  - ipBlock:"
        echo "      cidr: $cidr"
      done
    } > "$PATCH_DIR/chronoverse-egress-network-policy-patch.yaml"
  fi
  KUSTOMIZE_DIR="$PATCH_DIR"
fi

if [ "$SKIP_APPLY" = true ]; then
  info "Skipping manifest apply"
  exit 0
fi

if [ "$DRY_RUN" = false ]; then
  if platform_service kafka; then
    sync_kafka_client
  fi
fi
delete_bootstrap_jobs

render_manifests() {
  kubectl_cmd kustomize --load-restrictor=LoadRestrictionsNone "$KUSTOMIZE_DIR" |
    sed "s#ghcr.io/hitesh22rana/chronoverse/\([^:[:space:]]*\):latest#ghcr.io/hitesh22rana/chronoverse/\1:$CHRONOVERSE_IMAGE_TAG#g"
}

if [ "$DRY_RUN" = true ]; then
  info "Running dry-run apply for $MODE"
  render_manifests | kubectl_cmd apply --dry-run=client --validate=false -f -
else
  # All phases must see the same inputs, even during a long bootstrap.
  manifests="$TMP_DIR/manifests.yaml"
  render_manifests >"$manifests"
  component=app.kubernetes.io/component
  data_selector="$component notin ($APPLICATION_COMPONENTS)"
  if [ "$MODE" = local ]; then
    # A missing file mounted via subPath can become a directory. Finish
    # writing the shared certificate volumes before creating their readers.
    info "Applying local storage, configuration and certificate Jobs"
    kubectl_cmd apply -f "$manifests" -o name -l "$component notin ($APPLICATION_COMPONENTS,$DATA_COMPONENTS)"
    wait_for_bootstrap_job init-certs
    wait_for_bootstrap_job init-service-certs
    data_selector="$component in ($DATA_COMPONENTS)"
  fi

  info "Applying $MODE infrastructure and bootstrap Jobs"
  applied="$(kubectl_cmd apply -f "$manifests" -o name -l "$data_selector")"
  printf '%s\n' "$applied"
  if [ "$MODE" = local ]; then
    wait_for_bootstrap_job init-keda-secrets
  fi
  while IFS= read -r resource; do
    case "$resource" in
      statefulset.apps/*) kubectl_cmd -n "$NAMESPACE" rollout status "$resource" --timeout=10m ;;
    esac
  done <<<"$applied"
  wait_for_bootstrap_jobs
  wait_for_database_pooler

  info "Applying $MODE applications and autoscalers"
  existing_workloads="$(kubectl_cmd -n "$NAMESPACE" get deployment,daemonset -l app.kubernetes.io/part-of=chronoverse -o name)"
  applied="$(kubectl_cmd apply -f "$manifests" -o name -l "$component in ($APPLICATION_COMPONENTS)")"
  printf '%s\n' "$applied"
  autoscalers=()
  while IFS= read -r resource; do
    case "$resource" in
      horizontalpodautoscaler.autoscaling/*) autoscalers+=("$resource") ;;
    esac
  done <<<"$applied"

  # nginx reads the trusted client-IP ranges only at startup.
  if [ -n "$REALIP_CIDRS" ]; then
    restart_existing deployment.apps/nginx
  fi
  reconcile_keda_scaled_objects
  restart_existing daemonset.apps/docker-proxy
  kubectl_cmd -n "$NAMESPACE" rollout status daemonset/docker-proxy --timeout=10m
  roll_application_deployments

  if [ "$ROTATE_DOCKER_PROXY_CERTS" = true ]; then
    info "Rotating Docker proxy certificates with overlapping CA trust"
    rotation_args=(--namespace "$NAMESPACE")
    if [ -n "$CONTEXT" ]; then
      rotation_args+=(--context "$CONTEXT")
    fi
    "$ROOT_DIR/scripts/k8s/rotate-docker-proxy-certs.sh" "${rotation_args[@]}"
  fi

  platform_service lgtm || kubectl_cmd -n "$NAMESPACE" rollout status deployment/lgtm --timeout=10m
  kubectl_cmd -n "$NAMESPACE" rollout status deployment/nginx --timeout=10m
  kubectl_cmd -n "$NAMESPACE" wait --for=condition=ScalingActive --timeout=5m "${autoscalers[@]}"
  check_platform_endpoints
  wait_for_runtime_nodes

  KUBECTL_CONTEXT_PREFIX=""
  if [ -n "$CONTEXT" ]; then
    KUBECTL_CONTEXT_PREFIX="--context $CONTEXT "
  fi
  cat <<EOF

Chronoverse Kubernetes resources were applied.

Watch pod rollout:
  kubectl ${KUBECTL_CONTEXT_PREFIX}-n $NAMESPACE get pods -w

Check jobs and daemonsets:
  kubectl ${KUBECTL_CONTEXT_PREFIX}-n $NAMESPACE get jobs,ds

EOF
  if [ "$MODE" = "local" ]; then
    cat <<EOF
Open the dashboard/API locally:
  kubectl ${KUBECTL_CONTEXT_PREFIX}-n $NAMESPACE port-forward svc/nginx 8080:80
  http://localhost:8080

Open LGTM locally:
  kubectl ${KUBECTL_CONTEXT_PREFIX}-n $NAMESPACE port-forward svc/lgtm 3000:3000
  http://localhost:3000

EOF
  else
    cat <<EOF
Production access:
  Chronoverse is exposed through the Kubernetes Ingress named chronoverse.
  The default host is chronoverse.example.com; replace it with your domain and
  point DNS to your ingress controller external address. The generated fallback
  ingress TLS certificate is self-signed; use a trusted certificate before
  exposing production traffic.

Authentication cookies are issued for SERVER_HOST_URL. Do not use
http://localhost port-forwarding as the normal production access URL unless you
also override SERVER_HOST_URL, SERVER_FRONTEND_URL, and SERVER_ALLOWED_ORIGINS
for a local-only smoke test.

Inspect the production ingress:
  kubectl ${KUBECTL_CONTEXT_PREFIX}-n $NAMESPACE get ingress chronoverse

Check the ingress controller address:
  kubectl ${KUBECTL_CONTEXT_PREFIX}get ingressclass
  kubectl ${KUBECTL_CONTEXT_PREFIX}get svc -A | grep -E 'ingress|nginx'

EOF
  fi
  if ! platform_service postgres; then
    cat <<EOF
Check registered runtimes:
  kubectl ${KUBECTL_CONTEXT_PREFIX}-n $NAMESPACE exec postgres-0 -- sh -c 'PGPASSWORD="\$POSTGRES_PASSWORD" psql -U "\$POSTGRES_USER" -d "\$POSTGRES_DB" -c "select id,node_name,docker_endpoint,status from runtime_nodes;"'
EOF
  fi
fi
