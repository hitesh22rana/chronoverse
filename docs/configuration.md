# Configuration

Chronoverse configuration is environment-variable driven. The compose files
provide working local defaults, but production deployments should replace
default credentials, keys, hostnames, retention settings, and resource sizing.

Kubernetes uses the same environment variables through Kustomize-generated
ConfigMaps and Kubernetes Secrets under `infra/k8s`.

## Compose Profiles

### Development: `compose.dev.yaml`

Development builds local images and exposes internal ports for debugging:

Store distinct `CRYPTO_SECRET` and `SERVER_CSRF_HMAC_SECRET` values in the
gitignored root `.env` before rendering or starting the development stack.
Compose automatically reloads this file for later commands and restarts.

| Component | Host port | Notes |
| --- | ---: | --- |
| Dashboard | `3001` | Next.js dashboard, built with `NEXT_PUBLIC_API_URL=http://localhost:8080` |
| HTTP API | `8080` | Direct server access |
| OTLP gRPC | `4317` | OpenTelemetry collector endpoint |
| LGTM Grafana | — | Not host-published by default; use the loopback override or Kubernetes port-forward described in [Grafana access](#grafana-access). Anonymous access is disabled; development credentials default to `admin` / `chronoverse-local-grafana-password` |
| PostgreSQL | `5432` | TLS-enabled database |
| ClickHouse | `9440` | Secure native protocol |
| Redis | `6379` | TLS-enabled Redis |
| Meilisearch | `7700` | HTTPS |
| Kafka | `9094` | SSL broker listener |
| Kafka controller | `9093` | Controller listener |
| gRPC services | `50051`-`50055` | Users, workflows, jobs, notifications, analytics |

Development Kafka topic partition defaults are:

- `KAFKA_WORKFLOWS_TOPIC_PARTITIONS=2`
- `KAFKA_JOBS_TOPIC_PARTITIONS=2`
- `KAFKA_JOB_LOGS_TOPIC_PARTITIONS=2`
- `KAFKA_ANALYTICS_TOPIC_PARTITIONS=2`

### Production: `compose.prod.yaml`

Production uses published `ghcr.io/hitesh22rana/chronoverse/*:latest` images,
internal service networking, resource limits, and replicated workers. Host
exposure is intentionally small:

| Component | Host port | Notes |
| --- | ---: | --- |
| Nginx | `80` | Dashboard and `/api/...` reverse proxy |
| LGTM Grafana | — | Not host-published by default. Access via the opt-in Compose loopback override or `kubectl port-forward`; anonymous access is disabled and production credentials come from `GF_SECURITY_ADMIN_PASSWORD` (Compose, required) or `grafana-secret` (Kubernetes) |

### Grafana access

Compose keeps Grafana private by default. To expose the UI only on the Docker
host loopback interface, recreate `lgtm` with the opt-in override:

```sh
docker compose -f compose.dev.yaml -f compose.grafana.yaml up -d lgtm
# Production uses the same override and requires the production environment:
docker compose -f compose.prod.yaml -f compose.grafana.yaml up -d lgtm
```

The host port defaults to `3000`; set `GRAFANA_HOST_PORT` to choose another.
Kubernetes uses
`kubectl -n chronoverse port-forward svc/lgtm 3000:3000` instead.

Grafana initializes its administrator credentials when it first creates its
database. To rotate the password, update `GF_SECURITY_ADMIN_PASSWORD`, recreate
`lgtm` with the same administrator username, and apply the configured password:

```sh
docker compose -f compose.dev.yaml up -d --force-recreate --no-deps lgtm
# For production, use compose.prod.yaml with its required environment instead.
scripts/grafana/reset-admin-password.sh
```

The helper passes the password to Grafana CLI through standard input and verifies
that anonymous requests return `401` and configured credentials return `200`.
Preserve the `lgtm:/data` volume during password rotation.

## Kubernetes Overlays

`infra/k8s` is organized as Kustomize:

- `base/` contains application services, workers, dashboard, Nginx, Docker
  proxy, PgBouncer, RBAC, network policy, PodDisruptionBudgets, Kafka topic
  initialization, KEDA consumer scaling, and shared ConfigMaps.
- `overlays/local/` adds in-cluster PostgreSQL, Redis, ClickHouse, Kafka,
  Meilisearch, LGTM, hostPath storage, and certificate bootstrap jobs.
- `overlays/production/` deploys self-hosted PostgreSQL, Redis, ClickHouse,
  Kafka, Meilisearch, runtime-agent, dynamic PVCs, service HPAs, production
  topic partitions, and production KEDA ceilings.

Kubernetes runtime endpoints use namespace-qualified partial Service DNS names
such as `kafka.chronoverse.svc`, rather than assuming the default
`cluster.local` cluster domain. These names rely on the standard Pod DNS search
list and `ClusterFirst` behavior.

Common commands:

```sh
kubectl kustomize infra/k8s/overlays/local
kubectl kustomize infra/k8s/overlays/production
scripts/k8s/setup.sh --mode local
scripts/k8s/setup.sh --mode production --context <context>
```

The setup script preserves valid, complete pre-created Secrets and generates missing
bootstrap material. Patch public URLs and allowed origins for your deployment
before exposing the HTTP entrypoint.

## Core Environment Groups

Every Go process accepts `ENV`; its code default is `development`. Compose and
Kubernetes set it explicitly for the selected topology. Treat it as a runtime
mode label rather than a substitute for configuring credentials, TLS, public
origins, or storage.

### Server

The public HTTP server reads:

- `SERVER_HOST`, `SERVER_PORT`
- `SERVER_REQUEST_TIMEOUT`, `SERVER_READ_TIMEOUT`,
  `SERVER_READ_HEADER_TIMEOUT`, `SERVER_IDLE_TIMEOUT`
- `SERVER_REQUEST_BODY_LIMIT`
- `SERVER_SESSION_EXPIRY`, `SERVER_CSRF_EXPIRY`,
  `SERVER_CSRF_HMAC_SECRET`
- `SERVER_HOST_URL`
- `SERVER_ALLOWED_ORIGINS`
- `SERVER_SAME_SITE_MODE`
- `SERVER_COOKIE_DOMAIN` (optional; shares session/CSRF cookies with
  subdomains, e.g. dashboard at `app.example.com` with API at
  `example.com`; must match or parent the host URL; default host-only)
- `CRYPTO_SECRET`

In development the dashboard calls the server directly. In production, Nginx
proxies `/api/` to the server and rewrites the path before forwarding.

`SERVER_HOST_URL` is the public URL used to derive cookie security settings,
not the internal listener address. Use its HTTPS scheme behind a TLS terminator
to enable `Secure` session/CSRF cookies and HSTS; keep
`SERVER_ALLOWED_ORIGINS` aligned with the dashboard's browser origin. See
[Public HTTPS and Session Cookies](operations.md#public-https-and-session-cookies)
for a Compose override example and the risks of choosing HTTP.

### gRPC Servers and Clients

Each gRPC service uses:

- `GRPC_HOST`, `GRPC_PORT`, `GRPC_REQUEST_TIMEOUT`
- `GRPC_TLS_ENABLED`, `GRPC_TLS_CA_FILE`, `GRPC_TLS_CERT_FILE`,
  `GRPC_TLS_KEY_FILE`

The analytics service uses `GRPC_REQUEST_TIMEOUT` (default 500 ms) for
each analytics RPC. The HTTP gateway returns `504 Gateway Timeout` when the
RPC reports that its deadline expired.

Service clients use:

- `USERS_SERVICE_HOST`, `USERS_SERVICE_PORT`, `USERS_SERVICE_TLS_ENABLED`,
  `USERS_SERVICE_TLS_CA_FILE`
- `WORKFLOWS_SERVICE_HOST`, `WORKFLOWS_SERVICE_PORT`,
  `WORKFLOWS_SERVICE_TLS_ENABLED`, `WORKFLOWS_SERVICE_TLS_CA_FILE`
- `JOBS_SERVICE_HOST`, `JOBS_SERVICE_PORT`, `JOBS_SERVICE_TLS_ENABLED`,
  `JOBS_SERVICE_TLS_CA_FILE`
- `NOTIFICATIONS_SERVICE_HOST`, `NOTIFICATIONS_SERVICE_PORT`,
  `NOTIFICATIONS_SERVICE_TLS_ENABLED`, `NOTIFICATIONS_SERVICE_TLS_CA_FILE`
- `ANALYTICS_SERVICE_HOST`, `ANALYTICS_SERVICE_PORT`,
  `ANALYTICS_SERVICE_TLS_ENABLED`, `ANALYTICS_SERVICE_TLS_CA_FILE`
- `CLIENT_TLS_CERT_FILE`, `CLIENT_TLS_KEY_FILE` for mTLS client identity.

### PostgreSQL

Common settings:

- `POSTGRES_HOST`, `POSTGRES_PORT`, `POSTGRES_USER`, `POSTGRES_PASSWORD`,
  `POSTGRES_DB`
- `POSTGRES_MAX_CONNS`, `POSTGRES_MIN_CONNS`,
  `POSTGRES_MAX_CONN_LIFE`, `POSTGRES_MAX_CONN_IDLE`,
  `POSTGRES_DIAL_TIMEOUT`
- `POSTGRES_TLS_ENABLED`, `POSTGRES_TLS_CA_FILE`,
  `POSTGRES_TLS_CERT_FILE`, `POSTGRES_TLS_KEY_FILE`

PostgreSQL holds transactional state, idempotency records, job leases, and
outbox events. In Kubernetes, `POSTGRES_HOST=postgres` addresses PgBouncer and
`postgres-primary` addresses PostgreSQL directly for role bootstrap and schema
migrations. Migrations bypass transaction pooling because their session-level
advisory lock must remain on one PostgreSQL backend. Workload
ConfigMaps set explicit two- or four-connection maxima and allow a zero idle
minimum. Keep TLS and credential values environment-specific outside local
development.

### ClickHouse

Common settings:

- `CLICKHOUSE_HOSTS`, `CLICKHOUSE_DATABASE`, `CLICKHOUSE_USERNAME`,
  `CLICKHOUSE_PASSWORD`
- `CLICKHOUSE_MAX_OPEN_CONNS`, `CLICKHOUSE_MAX_IDLE_CONNS`,
  `CLICKHOUSE_CONN_MAX_LIFETIME`, `CLICKHOUSE_DIAL_TIMEOUT`
- `CLICKHOUSE_TLS_ENABLED`, `CLICKHOUSE_TLS_CA_FILE`,
  `CLICKHOUSE_TLS_CERT_FILE`, `CLICKHOUSE_TLS_KEY_FILE`

ClickHouse stores retained job logs. Analytics are stored in PostgreSQL, while
ClickHouse is only used for job logs when workflow log retention is enabled.

### Redis

Common settings:

- `REDIS_HOST`, `REDIS_PORT`, `REDIS_PASSWORD`, `REDIS_DB`
- `REDIS_POOL_SIZE`, `REDIS_MIN_IDLE_CONNS`
- `REDIS_READ_TIMEOUT`, `REDIS_WRITE_TIMEOUT`
- `REDIS_MAX_MEMORY`, `REDIS_EVICTION_POLICY`,
  `REDIS_EVICTION_POLICY_SAMPLE_SIZE`
- `REDIS_TLS_ENABLED`, `REDIS_TLS_CA_FILE`, `REDIS_TLS_CERT_FILE`,
  `REDIS_TLS_KEY_FILE`

Redis socket I/O uses the earlier of the caller context deadline and the configured
`REDIS_READ_TIMEOUT` or `REDIS_WRITE_TIMEOUT`. Without a caller deadline, the
configured socket timeout applies.

Redis stores HTTP sessions and supports live log pub/sub, workflow lifecycle
locks, and runtime-node-scoped image pull locks. The users and workflows services
use PostgreSQL directly. Production Compose sets
`REDIS_MAX_MEMORY=${REDIS_MAX_MEMORY:-768mb}` on every Redis client process so
late-starting services preserve the deployment limit instead of the code default
of `100mb`.

Under memory pressure the default Redis policy, [`volatile-ttl`](https://redis.io/docs/latest/develop/reference/eviction/),
favors evicting keys with a short remaining lifetime. HTTP sessions have a
fixed two-hour lifetime by default, with no sliding refresh. Redis can evict
session and lock keys before their TTLs expire. Session eviction requires the
user to sign in again. Lock eviction can interrupt worker coordination, so
monitor increases in the cumulative `redis.evicted_keys` metric and check
memory headroom against `REDIS_MAX_MEMORY`.

### Workload isolation

Workload containers run arbitrary user images on the `chronoverse-workloads`
bridge (`EXECUTION_WORKER_WORKLOAD_NETWORK`, ICC disabled, CPU/memory/PID
limits, dropped capabilities, read-only rootfs). Two layers keep them off
infrastructure and each other while preserving internet egress:

- **Fixed subnet.** The bridge is pinned to `EXECUTION_WORKER_WORKLOAD_SUBNET`
  (default `198.18.247.0/24`, RFC 2544 space) at creation, and the runtime
  fail-closes on any other subnet — a miscreated network errors instead of
  silently bypassing the firewall. Compose declares the same subnet via ipam;
  existing deployments must recreate the network once
  (`docker network rm chronoverse-workloads`, it is recreated on demand).
- **Enforced firewall (prod).** The `workload-firewall` unit is plain
  `alpine:3.25.1` plus a runtime `apk add` (no image to build or release; needs
  registry access on (re)create, and any failure fails health checks loudly)
  and runs in the host network namespace, installing filtering in
  two chains:
  `DOCKER-USER` for forwarded traffic and `INPUT` for connections terminating
  on the host itself (DOCKER-USER alone never sees those).
  Denied: the workload subnet itself (bridge gateway), loopback, RFC 1918,
  CGNAT, link-local/metadata (`169.254.169.254`), special-use IPv4
  (including `192.0.0.0/24`), multicast, plus extra
  `WORKLOAD_FIREWALL_CLUSTER_CIDRS`, and new inbound connections to workloads.
  Workload IPv6 is scoped to link-local sources only; everything else returns
  to Docker's own rules untouched. DNS is allowed only after those drops, so
  infrastructure resolvers are unreachable while public DNS works; the
  host-input path carries the same port-53 exception so direct-to-gateway
  queries resolve on setups bypassing 127.0.0.11.
  Daemon-level DNS overrides (`daemon.json dns`) with private resolvers are
  incompatible with workload isolation: forwarding for explicit upstreams
  originates container-side and is dropped — prefer host-inherited DNS. Metadata
  stays unreachable while DNS and plain-HTTP egress work. The apply is
  idempotent (rules are checked before adding, jumps linked last), and a
  minute loop re-applies plus refreshes a ready marker. Admission is gated
  twice: `execution-worker` starts only once the firewall reports healthy, and
  the runtime-agent withholds node registration while the marker is missing or
  older than 5m (`RUNTIME_AGENT_FIREWALL_READY_FILE`). Dev compose runs the same
  service (rules are scoped to the workload subnet, so the shared dev daemon is
  otherwise untouched). Validate the deployment with the
  gated probe: `CHRONOVERSE_WORKLOAD_FIREWALL=1 go test
  ./internal/pkg/kind/container/ -run TestIntegrationWorkloadEgress`.

  Kubernetes: the same subnet is used on every workload node (node-local
  bridges, no cross-node routing of that range — keep it clear of pod/service
  CIDRs). Enforcement is a `workload-firewall` sidecar in the `docker-proxy`
  DaemonSet pod (inherits its per-node placement and host network; only the
  sidecar gets `NET_ADMIN`, with the same chain-jump probes): Kubernetes
  NetworkPolicies cannot select plain Docker containers, so there is no
  NetworkPolicy equivalent. Set `CLUSTER_CIDRS` on the sidecar if pod/service
  CIDRs fall outside RFC 1918.

Residual (explicitly open): Docker *daemon* pull traffic (registry redirects,
auth/token endpoints) never traverses the workload network, so the firewall
cannot pin it to the registry allowlist — that needs a daemon-side registry
mirror or egress proxy (deploy-time, not yet configured).

Accepted risk: shared-disk exhaustion is the operator's responsibility.
There is deliberately no image-storage cap, prune job, or per-user image quota:
a job pulling large images can fill daemon disk and disrupt other jobs, and
the application fails with disk errors until the operator reclaims space.

### Meilisearch

Common settings:

- `MEILISEARCH_URI`
- `MEILISEARCH_MASTER_KEY`
- `MEILISEARCH_TLS_ENABLED`, `MEILISEARCH_TLS_CA_FILE`,
  `MEILISEARCH_TLS_CERT_FILE`, `MEILISEARCH_TLS_KEY_FILE`

The compose defaults include a development master key. Replace it for any
shared or production environment.

### Kafka

Application services and workers use:

- `KAFKA_BROKERS`
- `KAFKA_CONSUMER_GROUP`
- `KAFKA_TLS_ENABLED`, `KAFKA_TLS_CA_FILE`, `KAFKA_TLS_CERT_FILE`,
  `KAFKA_TLS_KEY_FILE`

Topic initialization uses:

- `KAFKA_TOPIC_REPLICATION_FACTOR`
- `KAFKA_WORKFLOWS_TOPIC_PARTITIONS`
- `KAFKA_JOBS_TOPIC_PARTITIONS`
- `KAFKA_JOB_LOGS_TOPIC_PARTITIONS`
- `KAFKA_ANALYTICS_TOPIC_PARTITIONS`

Kafka auto topic creation is disabled in compose. `init-kafka-topics` creates or
expands the expected topics: `workflows`, `jobs`, `job_logs`, and `analytics`.
The Kubernetes overlays include the same topic initializer.

In the production overlay, KEDA scales Kafka consumers by current consumer-group
lag. `execution-worker` keeps a minimum of four replicas (maximum twelve) so
the default two-job-per-worker concurrency provides capacity for the Docker
runtime nodes; the other Kafka consumers retain their overlay-specific floors
and ceilings. These are lag targets, not time-window or arrival-rate metrics.

## Domain and Worker Settings

### Workflows Service

- `WORKFLOW_PAYLOAD_ENCRYPTION_SECRET` (required, exactly 32 bytes) encrypts
  workflow payloads at rest. It is known only to workflows-service; use a
  distinct persistent random value. Losing it makes stored payloads
  undecryptable.
- `WORKFLOWS_SERVICE_CONFIG_FETCH_LIMIT` (must be between 1 and 100)

Shared command-ledger cleanup is owned by the outbox relay and is independent
from published-outbox cleanup; logically expired keys can be replaced even if
cleanup is delayed.

### Jobs Service

- `JOBS_SERVICE_CONFIG_FETCH_LIMIT`
- `JOBS_SERVICE_CONFIG_LOGS_FETCH_LIMIT` sets the maximum rows per retained-log
  page. Meilisearch-backed pages return at most 999 rows, leaving one result
  for the continuation cursor under the default 1,000-hit ceiling. The jobs
  service also caps encoded log records at 3 MiB per page. Meilisearch
  responses are capped at 8 MiB before decoding JSON. Oversized responses
  are retried without highlights and with fewer rows if needed.
  Continue using the cursor even when a page is shorter than the row limit.
- `JOBS_SERVICE_RUNTIME_HEARTBEAT_TTL`
- `JOBS_SERVICE_RUNTIME_LOST_AFTER`
- `COMMAND_IDEMPOTENCY_EVENT_RETENTION`

The jobs service also needs workflows-service client settings so log endpoints
can enforce workflow retention policy. Runtime heartbeat settings control which
`runtime_nodes` are fresh enough for new container claims and when an expired
lease should be treated as owned by an unavailable runtime.

### Notifications Service

- `NOTIFICATIONS_SERVICE_CONFIG_FETCH_LIMIT` caps fetch size for notification list operation.
- `COMMAND_IDEMPOTENCY_EVENT_RETENTION`

Client and random commands remain replayable for 24 hours. Automatic scheduling,
notification creation, and deterministic job cancellation use
`COMMAND_IDEMPOTENCY_EVENT_RETENTION`, which defaults to `336h` and must be at
least `168h`. Set it to at least the longest Kafka retention, published-outbox
redrive window, or supported manual event-redrive window, whichever is greater.

### Execution Worker Replay Safety

- `EXECUTION_WORKER_AWAITING_RECONCILIATION_LIMIT`

`0` uses normalized executor concurrency. A positive value must be at least
executor concurrency or the worker fails during startup. The bound applies to
claiming, active, and ambiguous handoffs; when full, Kafka receives retryable
backpressure instead of starting another workload.

### Runtime Agent

- `RUNTIME_AGENT_ID`
- `RUNTIME_AGENT_NODE_NAME`
- `RUNTIME_AGENT_DOCKER_ENDPOINT`
- `RUNTIME_AGENT_DOCKER_HEALTH_ENDPOINT`
- `RUNTIME_AGENT_DOCKER_ADVERTISE_HOST`
- `RUNTIME_AGENT_DOCKER_ADVERTISE_PORT` (default `2376`)
- `RUNTIME_AGENT_HEARTBEAT_INTERVAL`
- `RUNTIME_AGENT_MAX_CONCURRENCY`
- `DOCKER_HOST`

The command refuses to start when both the advertised endpoint and the health
endpoint resolve to empty. Set `RUNTIME_AGENT_DOCKER_ENDPOINT`,
`RUNTIME_AGENT_DOCKER_HEALTH_ENDPOINT`, or `DOCKER_HOST`; an empty advertised
endpoint would otherwise register a runtime node that workers cannot dial.

`runtime-agent` pings its local Docker endpoint, upserts a `READY` row into
PostgreSQL, then heartbeats Docker endpoint health and capacity. In Compose
there is one runtime named `local-docker` pointing at `tcp://docker-proxy:2376`.
In Kubernetes, run one agent as a sidecar beside each node-local Docker proxy
(`DaemonSet` on `chronoverse.io/docker-workloads=true` nodes) and register a
node-stable endpoint on `NODE_IP:2376` via `hostNetwork` — not a pod IP or
load-balanced `tcp://docker-proxy:2376` `ClusterIP`. The DaemonSet is per-node by design;
a `ClusterIP` would load-balance to a random backend and break the invariant
that `ClaimJob` (`internal/repository/jobs/lease.go:254`) selects one `runtime_nodes`
row and workers later dial its stored `runtime_endpoint` (`internal/repository/executor/executor.go:712`,
`internal/repository/jobs/lease.go:1143` recovery). The DaemonSet's HAProxy
binds `:2376 ssl crt /certs/docker-proxy/server.pem ca-file /certs/docker-proxy/ca.crt verify required alpn http/1.1`
plus the `X-Chronoverse-Docker-Proxy-Token` header allowlist and an exact
Docker method/path allowlist before forwarding to the host socket. Runtime-agent
health probes `tcp://127.0.0.1:2376` (loopback); the
advertised endpoint is constructed from
`RUNTIME_AGENT_DOCKER_ADVERTISE_HOST`/`PORT` with IPv6-safe brackets. Workers
and the agent use a bounded custom Docker HTTP transport with mTLS
(`DOCKER_PROXY_TLS_CA_FILE`/`CERT_FILE`/`KEY_FILE`, `ServerName docker-proxy`)
plus the token second factor. The CA bundle and client keypair are reloaded on
each new TLS handshake so staged certificate rotation does not leave cached
clients pinned to old files.

The proxy DaemonSet uses `hostNetwork` rather than CNI host-port DNAT. This
makes the node endpoint reachable across nodes and remains valid when nodes are
added or replaced; restrict node-to-node TCP 2376 at the infrastructure
firewall layer.

Configure Docker endpoints with the listener's exact host and port. The proxy
uses TCP `2376`; workers connect to the endpoint registered by runtime-agent.
Endpoints are used as configured, including Unix sockets and direct Docker
connections.

Certificate identity is also authorization, not just authentication:

| Certificate role | Allowed Docker API operations |
| --- | --- |
| `runtime-agent` | ping and version only |
| `workflow-worker` | ping/version, image inspect/pull, and container logs/stop/delete for cancellation cleanup |
| `execution-worker` | workflow operations plus container inspect/create/start/wait and network inspect/create |

Unknown client subjects and cross-role operations are denied before the Docker
socket. Workload containers receive neither token nor certificates. The
execution-worker identity remains highly privileged by necessity: Docker
container creation against a host daemon is node-root-equivalent if that
identity and token are compromised. Keep execution workers inside the trusted
control plane and use rootless/isolated runtimes when the threat model requires
a smaller blast radius. The workflow role cannot create containers, but its
log/stop/delete cleanup calls are not tenant-scoped by HAProxy; a compromised
workflow identity can affect a known container ID on any reachable runtime.
Per-container authorization requires a purpose-built broker rather than direct
Docker API access. `hostNetwork` bypasses pod `NetworkPolicy`, so restrict TCP
`2376` at the infrastructure layer (node firewall / security group / host policy).
Multi-node kind and similar Docker-container-based Kubernetes emulators can
make node host ports reachable only from pods on the same emulator node. In that
specific topology, use a pod-IP endpoint override as an emulator workaround; do
not use pod-IP runtime endpoints for real Kubernetes clusters where node IPs are
routable.
`RUNTIME_AGENT_ID` must be stable for the lifetime of that runtime node. Derive
it from durable node identity, such as the Kubernetes node name, hostname, or a
mounted identity file; do not generate a new random ID on every restart.
`last_heartbeat_at` is the last successful Docker-health heartbeat. If Docker
becomes unavailable while PostgreSQL is reachable, the agent marks the runtime
`UNHEALTHY` without refreshing that timestamp; a successful unhealthy update
stops new container claims immediately. If PostgreSQL is unavailable, the agent
exits and existing heartbeat TTL behavior applies. The agent marks itself
`DRAINING` on graceful shutdown; missed heartbeats make it ineligible for new
container job claims.

### Scheduling Worker

- `SCHEDULING_WORKER_POLL_INTERVAL`
- `SCHEDULING_WORKER_CONTEXT_TIMEOUT`
- `SCHEDULING_WORKER_BATCH_SIZE`

The batch size controls how many due jobs are scanned per polling pass.
Workflow schedules themselves are not environment configuration: each
workflow carries its own cron expression and IANA timezone (empty or omitted
means `UTC`), and these settings only bound how promptly due occurrences are
dispatched; a dispatch delay that pushes claim processing past a later
occurrence makes that occurrence coalesce into the claimed run instead of
running separately.

### Workflow Worker

- `WORKFLOW_WORKER_IMAGE_PULL_LOCK_TTL`
- `WORKFLOW_WORKER_IMAGE_PULL_LOCK_WAIT_TIMEOUT`
- `WORKFLOW_WORKER_IMAGE_PULL_LOCK_RETRY_INTERVAL`
- `WORKFLOW_WORKER_IMAGE_PREFETCH_ENABLED`
- `WORKFLOW_WORKER_IMAGE_PREFETCH_MAX_FANOUT`

These settings coordinate Docker image pulls for replicated workflow workers
that share a runtime node. The lock is scoped by runtime node and exact image
string; Docker host is used as a fallback when a request omits an explicit
runtime scope. Compose defaults are `10m`, `10m`, `500ms`, `true`, and `8`.
For both worker types, zero image-pull durations select defaults. Explicit TTLs
must be at least `3ms` and are rounded down to whole milliseconds; negative TTL,
wait timeout, or retry interval settings fail startup. Positive wait/retry
durations are accepted. See [image-pull lease budgets](operations.md#workflow-workers)
for renewal timing and cleanup behavior.

Workflow workers do not
launch workload containers, so `EXECUTION_WORKER_WORKLOAD_CONTAINER_*` limits do
not apply to this image-pull path. For `CONTAINER` workflows, successful build
stores resolved image reference and digest as derived workflow metadata; the
payload remains user-authored configuration.

### Execution Worker

- `EXECUTION_WORKER_ID`
- `EXECUTION_WORKER_CONCURRENCY`
- `EXECUTION_WORKER_WORKLOAD_CONTAINER_MEMORY`
- `EXECUTION_WORKER_WORKLOAD_CONTAINER_CPUS`
- `EXECUTION_WORKER_WORKLOAD_CONTAINER_PIDS_LIMIT`
- `EXECUTION_WORKER_LEASE_DURATION`: whole seconds from `1s` through
  `2147483647s` (default `30s`). Zero, negative, fractional-second and
  out-of-range values fail startup.
- `EXECUTION_WORKER_LEASE_RENEW_INTERVAL`: positive duration below the lease
  duration that leaves a positive renewal RPC budget (default `10s`). Invalid
  explicit intervals fail startup. If unset, the interval remains `10s` even
  when lease duration changes; configure both environment values for a shorter
  lease. Validation checks a positive budget, not adequate RPC latency headroom.
- `EXECUTION_WORKER_SYSTEM_RETRY_LIMIT`
- `EXECUTION_WORKER_SYSTEM_RETRY_BACKOFF`
- `EXECUTION_WORKER_RECOVERY_INTERVAL`
- `EXECUTION_WORKER_RECOVERY_BATCH_SIZE`
- `EXECUTION_WORKER_JOB_LOG_BATCH_SIZE`
- `EXECUTION_WORKER_JOB_LOG_BATCH_INTERVAL`
- `EXECUTION_WORKER_JOB_LOG_PUBLISH_TIMEOUT`
- `EXECUTION_WORKER_JOB_LOG_PUBLISH_RETRIES`
- `EXECUTION_WORKER_JOB_LOG_PUBLISH_BACKOFF`
- `EXECUTION_WORKER_JOB_LOG_LIVE_TIMEOUT`
- `EXECUTION_WORKER_JOB_LOG_LIVE_BUFFER_SIZE`
- `EXECUTION_WORKER_IMAGE_PULL_LOCK_TTL`
- `EXECUTION_WORKER_IMAGE_PULL_LOCK_WAIT_TIMEOUT`
- `EXECUTION_WORKER_IMAGE_PULL_LOCK_RETRY_INTERVAL`

If `EXECUTION_WORKER_ID` is empty, the worker falls back to the container
hostname. `EXECUTION_WORKER_CONCURRENCY=0` means auto concurrency from
`GOMAXPROCS`, which is adjusted by `automaxprocs` from the worker container CPU
quota. Workload container memory, CPU, and PID settings apply to the Docker
containers launched by the worker; they are separate from the worker process
resource limit and from image pulls. A zero workload memory, CPU, or PID limit
means that limit is not applied. `EXECUTION_WORKER_WORKLOAD_CONTAINER_CPUS`
must otherwise be finite and round to at least one nanocpu, and must not exceed
the runtime's nanocpu range. Keep lease duration longer than the renewal
interval. Container execution uses the runtime endpoint
returned by `ClaimJob`, not the worker pod's own Docker host. Before creating a
container, the worker ensures the resolved image exists on that runtime daemon
under a Redis lock scoped to runtime node plus exact image string. The shared
[image-pull duration rules](#workflow-worker) also apply to execution workers.

### Job Logs Processor

- `JOBLOGS_PROCESSOR_BATCH_JOB_LOGS_SIZE_LIMIT`
- `JOBLOGS_PROCESSOR_BATCH_JOB_LOGS_TIME_INTERVAL`

Tune these values together with ClickHouse and Meilisearch capacity.

### Analytics Processor

- `ANALYTICS_PROCESSOR_CLEANUP_ENABLED`
- `ANALYTICS_PROCESSOR_CLEANUP_INTERVAL`
- `ANALYTICS_PROCESSOR_CLEANUP_BATCH_SIZE`
- `ANALYTICS_PROCESSED_EVENTS_RETENTION`

Processed-event retention supports replay-safe analytics dedupe while limiting
metadata growth.

### Outbox Relay

- `OUTBOX_RELAY_WORKFLOW_ENABLED`
- `OUTBOX_RELAY_JOBS_ENABLED`
- `OUTBOX_RELAY_ANALYTICS_ENABLED`
- `OUTBOX_RELAY_BATCH_SIZE`
- `OUTBOX_RELAY_POLL_INTERVAL`
- `OUTBOX_RELAY_CONTEXT_TIMEOUT`
- `OUTBOX_RELAY_MAX_ATTEMPTS`
- `OUTBOX_RELAY_RETRY_BACKOFF`
- `OUTBOX_RELAY_REPLAY_INTERVAL` (default `5m`)
- `OUTBOX_RELAY_REPLAY_MAX_INTERVAL` (default `1h`)
- `OUTBOX_RELAY_PROCESSING_LEASE`
- `OUTBOX_RELAY_WORKER_ID`
- `OUTBOX_RELAY_CLEANUP_ENABLED`
- `OUTBOX_RELAY_CLEANUP_INTERVAL`
- `OUTBOX_RELAY_CLEANUP_BATCH_SIZE`
- `OUTBOX_RELAY_PUBLISHED_RETENTION`
- `OUTBOX_RELAY_IDEMPOTENCY_CLEANUP_MAX_BATCHES`

Compose sets `OUTBOX_RELAY_WORKER_ID` from the hostname when not provided. Keep
the processing lease longer than normal Kafka publish latency. Idempotency
cleanup deletes up to the configured number of batches per cleanup cycle and
stops early after a partial batch. The default is ten batches of 1,000 rows.

Replay intervals require whole milliseconds, with `1ms <= interval <= maximum`.
Zero replay intervals select defaults; negative or fractional-millisecond values
fail validation. Successful cleanup delivery arms the next recovery wave; delays
double to the cap without resetting execution budgets. Configure identical values
across replicas. Existing persisted due times are not rewritten on a config change.
Workflow batches share capacity between initial delivery and replay, including
batch size one; unused slots can be borrowed. `DEAD` publication still needs
operator repair. The cap is a scheduled interval, not a delivery latency guarantee.

Enabled publication requires positive batch/attempt limits and poll/context
durations; transport lease/backoff must be at least one millisecond. Disabled
maintenance settings retain their existing behavior.

## Dashboard Settings

`NEXT_PUBLIC_API_URL` is injected at build time for the dashboard image.

- Development uses `http://localhost:8080`.
- Production uses the Nginx `/api` proxy in the generated Nginx config. If you
  build a custom dashboard image, set `NEXT_PUBLIC_API_URL` to the public API
  origin/path that browser clients should call.

## Secrets and Certificates

`init-certs` generates local certificates and auth keys under the shared `certs`
volume. This is convenient for compose-based development and demos, but
production environments should manage:

- PostgreSQL, ClickHouse, Redis, Meilisearch, Kafka, and gRPC certificates.
- Ed25519 auth key material (`auth.ed` and `auth.ed.pub`).
- `CRYPTO_SECRET` and `SERVER_CSRF_HMAC_SECRET`.
- Database passwords and `MEILISEARCH_MASTER_KEY`.
- Public hostnames, allowed origins, and same-site cookie policy.

Startup rejects empty values and deployments that reuse one value for
`CRYPTO_SECRET` and `SERVER_CSRF_HMAC_SECRET` in any environment. Persist distinct random values
in your secret manager. Both Compose profiles require both variables explicitly.

Kubernetes production deployments may pre-create these Secrets to own their
credentials and trust material. `scripts/k8s/setup.sh` preserves valid, complete
operator-provided Secrets and generates missing bootstrap material; it rejects
partial Secrets, reused server secrets, and partial internal TLS trust chains:

- `postgres-secret`: `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB`
- `postgres-app-secret`: the dedicated `chronoverse_app` non-superuser identity
  used by application workloads through PgBouncer
- `clickhouse-secret`: `CLICKHOUSE_PASSWORD`
- `meilisearch-secret`: `MEILISEARCH_MASTER_KEY`, `MEILI_MASTER_KEY`
- `kafka-tls-secret`: Kafka keystore, truststore, and key passwords
- `chronoverse-server-security`: `CRYPTO_SECRET`, `SERVER_CSRF_HMAC_SECRET`
- `chronoverse-workflow-payload-encryption`: `WORKFLOW_PAYLOAD_ENCRYPTION_SECRET`
  (mounted only by workflows-service). Back it up with the database: losing or
  regenerating it makes stored workflow payloads undecryptable, and recovery
  requires restoring the original key.
- `chronoverse-auth`: `auth.ed`, `auth.ed.pub`
- `chronoverse-ca`: `ca.crt`
- `chronoverse-ingress-tls`: `tls.crt`, `tls.key`
- `chronoverse-client-tls`: `tls.crt`, `tls.key`
- `chronoverse-service-tls`: per-service gRPC certificate and key files
- `chronoverse-infra-tls`: PostgreSQL, Redis, ClickHouse, Kafka, and Meilisearch certificate/key pairs
- `chronoverse-kafka-tls`: Kafka keystore, truststore, and credential files
- `grafana-secret`: `GF_SECURITY_ADMIN_USER`, `GF_SECURITY_ADMIN_PASSWORD` (Grafana admin credentials; `setup.sh` generates for both local and production, preserves operator-provided values; compose production requires `GF_SECURITY_ADMIN_PASSWORD` via env)
- `docker-proxy-auth`: `DOCKER_PROXY_TOKEN` (256-bit haproxy token; `setup.sh` generates, consumed by `docker-proxy` and `runtime-agent`/`execution-worker`/`workflow-worker` via `X-Chronoverse-Docker-Proxy-Token`)
- `docker-proxy-ca`: `ca.crt` (docker-proxy mTLS CA; `setup.sh` generates per-mode)
- `docker-proxy-server`: `server.pem` (HAProxy server `tls.crt`+`tls.key` combined; `setup.sh` generates)
- `docker-proxy-client-runtime-agent` / `docker-proxy-client-workflow-worker` / `docker-proxy-client-execution-worker`: `tls.crt`, `tls.key` (separate role mTLS identities for `tcp://...:2376`; `setup.sh` generates certificates restricted to client authentication)

Both PostgreSQL Secrets must use the same `POSTGRES_DB`. Kubernetes setup
derives a missing peer Secret from the existing database name, rejects
mismatches, and generates PgBouncer's single allowed mapping from the
application Secret. Custom names may contain up to 63 ASCII letters, digits, or
underscores; other characters and the reserved name `pgbouncer` are rejected
before they can be interpreted as PgBouncer configuration.

Kubernetes mounts the HAProxy server identity and runtime-agent client identity
as separate projected volumes. Worker pods receive only their own role Secret,
with an explicit UID/GID and `fsGroup` so non-root images can read `0440` keys.
The Docker proxy CA private key is never stored in a runtime Secret. Rotate an
existing Kubernetes deployment with the overlapping-CA workflow:

```sh
scripts/k8s/setup.sh --mode production --context <context> \
  --rotate-docker-proxy-certs
```

The setup flag requires an existing deployment and delegates to
`scripts/k8s/rotate-docker-proxy-certs.sh` after the manifest apply succeeds.
The standalone script performs the same rotation without reapplying manifests.

Compose generates a dedicated Docker proxy CA outside the shared `./certs`
tree. Runtime services mount only one of
`docker-proxy-certs/{server,runtime-agent,workflow-worker,execution-worker}`;
only `init-certs` can access the issuer directory. Docker proxy clients mount
their role at `/docker-proxy-certs`, separately from the read-only `/certs`
application-certificate mount. Do not nest the role mount below `/certs`:
Docker cannot create a child mountpoint after mounting that parent read-only.
`make compose/validate` checks this invariant in both Compose configurations.

For a maintenance-window rotation, stop the stack, regenerate all proxy
identities, and recreate it:

```sh
docker compose -f compose.prod.yaml down
docker compose -f compose.prod.yaml run --rm --no-deps \
  -e DOCKER_PROXY_ROTATE_CERTS=true init-certs
docker compose -f compose.prod.yaml up -d
```
