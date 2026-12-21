# Architecture

Chronoverse is a distributed scheduler built around synchronous gRPC services
and asynchronous Kafka workers. The public HTTP server and dashboard handle
user-facing workflows; background workers handle scheduling, builds, execution,
log delivery, notifications, analytics, and replay-safe event publication.

## Runtime Topology

### Entry Points

- `dashboard` is the Next.js UI. Compose development exposes it on host port
  `3001`; Compose production puts it behind Nginx on port `80`.
- `server` is the public HTTP API. In development it is exposed on host port
  `8080`; in production it is only reachable inside the compose network and is
  proxied by Nginx under `/api/`.
- In Compose, `nginx` exists in production only. It proxies dashboard traffic to
  `dashboard:3000`, rewrites `/api/...` to `server:8080`, and disables buffering
  for job log SSE routes.

In Kubernetes, `infra/k8s` provides Kustomize overlays. The local overlay
deploys the same entry points inside a single namespace. The production overlay
deploys the application, workers, Nginx, Docker proxy, Kafka topic initializer,
migration and role-bootstrap jobs, PgBouncer, PostgreSQL, Redis, Kafka,
ClickHouse, Meilisearch, LGTM, dynamic PVCs, service HorizontalPodAutoscalers,
and KEDA Kafka-lag scaling. It is a self-hosted topology; operators own
the StorageClass, Secret lifecycle, ingress hostnames, runtime-node preparation,
backups, and production sizing.

### Domain Services

- `users-service` owns users, authentication, authorization metadata, and
  notification preferences.
- `workflows-service` owns workflow definitions, workflow generations, build
  status, termination/deletion rules, cleanup, and workflow list filters.
- `jobs-service` owns scheduled jobs, manual job creation, job status, job
  leases, runtime assignment, log reads, log search, raw log download, and live
  log streams.
- `notifications-service` owns notification listing and marking notifications as
  read.
- `analytics-service` reads user and workflow analytics.

These services expose gRPC ports `50051` through `50055` inside the stack. The
development compose file also exposes those ports on the host for direct
debugging. Kubernetes exposes the five domain services through headless Services
inside the `chronoverse` namespace. Their DNS records return ready Pod IPs so
the gRPC clients' `round_robin` policy can balance calls across resolved
replicas. The HTTP `server` and `dashboard` retain ordinary ClusterIP Services.

All five services expose gRPC reflection only outside production. Reflection
requires a JWT valid for the target service. Health checks remain available
without a JWT.

### Workers

- `scheduling-worker` scans PostgreSQL for due jobs and creates job dispatch
  work.
- `workflow-worker` consumes workflow events, builds Docker execution metadata,
  resolves container image digests, and updates workflow build state.
- `execution-worker` consumes job events, claims durable leases, runs containers,
  streams/publishes logs through the assigned runtime endpoint, renews leases,
  and recovers expired leases.
- `joblogs-processor` consumes `job_logs`, stores retained logs in ClickHouse
  and indexes them in Meilisearch.
- `analytics-processor` consumes `analytics` and updates workflow and job
  aggregates.
- `outbox-relay` claims transactional outbox rows and publishes them to Kafka.
- `database-migration` applies PostgreSQL migrations, ClickHouse migrations, and
  Meilisearch index setup before application services start.

## Data Stores and Infrastructure

- **PgBouncer** transaction-pools application connections and bounds aggregate
  PostgreSQL backend usage as replicas scale and roll.
- **PostgreSQL** stores users, workflows, jobs, runtime nodes, analytics,
  idempotency keys, outbox events, leases, retry state, and transactional
  metadata, including container intents, verified materializations, cleanup
  receipts, physical capacity holds and administrative redrive audit.
- **Kafka** carries asynchronous events on the `workflows`, `jobs`, `job_logs`,
  and `analytics` topics. Topic creation is explicit; auto-create is disabled.
- **ClickHouse** stores retained job logs.
- **Redis** stores HTTP sessions and supports live log pub/sub, workflow lifecycle
  locks, and runtime-node-scoped image pull locks. Workflow and user reads use
  PostgreSQL directly.
- **Meilisearch** indexes retained job logs for search.
- **Runtime agent** registers each Docker-capable node and heartbeats Docker
  endpoint health/capacity into PostgreSQL.
- **Docker socket proxy** exposes an mTLS- and token-authenticated node-local
  Docker API. Certificate-role ACLs limit runtime-agent to health, workflow-worker
  to image and cancellation-cleanup operations, and execution-worker to the
  container/network execution surface. Server and role private keys are mounted
  separately.
- **LGTM** receives OpenTelemetry data and exposes local dashboards.

The Kubernetes local overlay includes these infrastructure systems for
single-node validation. The Kubernetes production overlay is self-hosted:
PostgreSQL, Redis, Kafka, ClickHouse, Meilisearch, runtime-agent, services, and
workers are deployed together on the user's Kubernetes infrastructure.

## Event Flow

### Workflow Create and Update

1. A client sends `POST /workflows` or `PUT /workflows/{workflow_id}` with an
   `Idempotency-Key` header.
2. The HTTP server validates session and CSRF state, then calls
   `workflows-service`.
3. `workflows-service` writes workflow state in PostgreSQL, records the
   idempotency key, updates the workflow generation/build hash as needed, and
   creates outbox events in the same transaction.
4. `outbox-relay` claims pending outbox rows and publishes workflow events to
   Kafka.
5. `workflow-worker` consumes the workflow event, validates the container
   payload when needed, resolves the image digest, stores resolved image
   metadata on the workflow row, and updates the workflow build status through
   `workflows-service`.
6. Notification and analytics events are published through the same durable
   event path.

### Scheduling and Manual Runs

- The workflow worker creates automatic jobs through `ScheduleJob` with an
  internal admin JWT and a workflow generation. The scheduling worker scans for
  due jobs in PostgreSQL and creates replay-safe dispatch events.
- A workflow's automatic schedule is a five-field cron expression (minute,
  hour, day of month, month, day of week `0`–`6`; or a lowercase descriptor
  such as `@daily`) evaluated as local wall-clock time in the workflow's
  chosen IANA `timezone` (empty or omitted means `UTC`, host-dependent names
  such as `Local` are rejected, and the stored name is canonical, with
  aliases resolved). Expressions with no occurrence within the 400-year
  search horizon (one full Gregorian cycle; e.g. February 30) are rejected
  at create/update; February 29 and sparse pinned dates such as
  `0 0 29 2 */7` (February 29 on a Sunday, decades between occurrences)
  are accepted. A day-of-month or day-of-week field starting with `*` is a star
  field (`*/2` included): if either day field is a star field both must
  match (AND, so `0 0 */2 * MON` is odd-date Mondays only), and only when
  both are restricted does either matching suffice (OR). Equivalent
  spellings of the same schedule, including full-cover day-field spellings
  in context, are canonicalized, so a pure respelling (equivalent
  expression and timezone, nothing else changed) is a no-op for build,
  generation, reschedule, the consecutive failure count, and
  `config_revision` in every
  build state — it neither queues nor retries a build, bumps the
  generation, triggers a reschedule, moves a queued run, nor resets that
  count — and stores the new spelling. Updating a terminated workflow is
  an explicit reactivation and rebuilds it and resets the count,
  repairing an undecryptable stored payload rebuilds and resets it, and
  a genuine change (name, payload, failure threshold, or schedule) also
  resets it and otherwise behaves per build state. Timezone equivalence
  compares canonical IANA names, not
  offset rules (`Europe/Paris` versus `Europe/Berlin`, `EST` (stored as `America/Panama`) versus
  `Etc/GMT+5`, count as a change, while an alias-only respelling such as
  `Africa/Abidjan` to `Africa/Accra` is not). A local time in a
  spring-forward gap does not occur that day; a fall-back ambiguous local
  time fires at both instants when the minute or hour field starts with
  `*` (cadence-like schedules) and at its first instant only for
  fixed-time schedules, even when the processing-time anchor falls in the
  second fold. Anchors are worker processing times: the first
  run is the first occurrence strictly after the time the workflow worker
  samples (`time.Now()`) after marking the build `COMPLETED`
  and then scheduling (no separate build-completion event; if it crashes
  after marking `COMPLETED` but before scheduling, redelivery of the build
  event retries scheduling and re-samples) — or, for a schedule-only
  change to an already-built workflow, strictly after it processes the reschedule event, not after the
  update request; edits that neither change the schedule nor trigger a
  rebuild do not move a queued run, while a rebuild re-anchors the first run
  to the time sampled after the rebuild is marked `COMPLETED`. Each
  follow-up is queued before execution, anchored at the later of the previous
  `scheduled_at` and the current time when the execution worker processes
  the claim and computes the successor, so coalescing covers delayed
  dispatch or claim processing (intermediate occurrences fold into the
  claimed run; crossing a minute boundary under backlog can coalesce that
  minute's occurrence) while execution duration does not coalesce.
- Manual scheduling is driven by `POST /workflows/{workflow_id}/jobs/schedule`,
  also requires `Idempotency-Key`, and does not move the automatic schedule.
- A scheduling instant arriving as text is normalized to UTC in one place, `parseTime`,
  which both paths that accept one from a caller or a peer service go through.
  `jobs.scheduled_at` and `jobs.next_attempt_at` are timestamps without time zone, so an
  offset spelling would otherwise be kept as its own wall clock and compared against
  `now() AT TIME ZONE 'utc'` the offset's distance away from the instant it denotes. Automatic
  scheduling requires a producer-supplied event identity; retries reuse that key
  independently of timestamp spelling. Values that
  round-trip a timestamp this service already wrote, such as a pagination cursor, parse
  their own text and rely on it having come back from the database in UTC. A time
  expression inside SQL carries its own `AT TIME ZONE 'utc'` instead; a bare `NOW()`
  assigned to one of these columns would be cast through the session time zone.
- Job dispatch events include trigger metadata (`AUTOMATIC` or `MANUAL`) and
  dispatch-attempt data so repeated processing does not create duplicate work.

### Job Execution

1. `execution-worker` consumes job events and calls `jobs-service` to claim the
   job.
2. `jobs-service` grants a lease only when the job, workflow, dispatch attempt,
   current state, and runtime availability are valid. `CONTAINER` jobs receive a
   fresh `READY` runtime node whose last heartbeat reflects a successful Docker
   health check; `HEARTBEAT` jobs do not.
3. The worker creates a Docker client for the returned runtime endpoint, ensures
   the resolved image digest exists on that runtime under a runtime-node-scoped
   image pull lock, then persists an immutable intent before obtaining one Create
   grant. It verifies/records the full container ID and attaches it before obtaining
   one Start grant. The worker uses the recorded runtime endpoint and
   checks original-instance identity around observation. It renews the lease while
   the job runs.
4. Logs are emitted both for live streaming and durable processing when retention
   is enabled.
5. Completion, user failures, system failures, retries, and cancellations are
   recorded through lease-token-protected job APIs. Before running a newer
   definition on the final manual attempt, the worker renews the lease with
   that generation. The jobs service serializes this change with lifecycle
   cancellation. When settling a retry or system failure, it cancels jobs
   for terminated workflows and automatic jobs from obsolete schedules.
6. Expired running leases are recovered by workers using the job's stored
   runtime owner and endpoint. If the runtime is unavailable, recovery releases
   or fails the job according to retry policy instead of guessing another node.

### Logs, Search, and Analytics

- `CONTAINER` workflows can retain stdout/stderr logs when `log_retention` is
  enabled.
- `HEARTBEAT` workflows do not generate execution logs.
- `CONTAINER` workflows with retention disabled likewise generate no log
  events and record no log analytics; job execution analytics still apply.
- Running jobs can stream live logs over Server-Sent Events.
- Completed retained logs are read from ClickHouse and searched through
  Meilisearch.
- `joblogs-processor` writes deterministic log event IDs so replayed log events
  do not duplicate retained logs.
- The execution worker counts captured lines before publication. Completion,
  failure, and cancellation after a job has started include this total and
  the attempt duration in milliseconds in the terminal job analytics outbox
  event, counting one terminal job. Retry release can emit a logs-only
  aggregate keyed by job and attempt carrying that attempt's logs and
  duration without counting a job, so duration totals cover all attempts
  while job counts only terminal jobs. Lines settled before cancellation —
  recovered by a cleanup receipt or captured by the final released attempt —
  credit the job as logged without counting it again. Terminal events also
  carry the final attempt's duration and lines for the terminal-scoped
  aggregates (`terminal_duration_ms`, `terminal_logs_count`): a job canceled
  between attempts carries the values persisted at retry release,
  cleanup-recovered lines join the terminal log total, and a plain retry
  release adds nothing terminal-scoped until a terminal event carries that
  attempt. A
  removal receipt can arrive before a
  worker reports its captured lines. A running job keeps the largest count
  for the attempt until settlement consumes and clears it atomically. A
  canceled job records whether it emitted an aggregate so a late receipt
  cannot recreate a pruned event. Cancellation before a job starts emits no
  terminal aggregate.
- `analytics-processor` deduplicates processed events and cleans old processed
  event records.

## Replay-Safety Model

Chronoverse treats duplicate events, worker restarts, and partial failures as
expected operating conditions.

- **Idempotency keys** are required for workflow create/update and manual job
  scheduling. Retrying the same mutation with the same key should not duplicate
  the command.
- **Workflow config revisions** (`config_revision`, starting at 1) guard
  workflow updates optimistically: the required `expected_config_revision`
  is compared with the stored revision under the workflow row lock, after
  the idempotency replay check, and a mismatch is refused with no side
  effects and the key unconsumed. The revision increments only on a
  canonical editable-configuration change (name, payload, schedule, failure
  threshold), an undecryptable-payload repair, termination, or reactivation
  — not on respellings of an active workflow, build status, or failure
  counts. Termination and reactivation each move the revision, so an editor
  loaded before the workflow stopped conflicts instead of silently
  restarting it, and only a save against the current revision reactivates.
  The expected revision is part of the update request hash, and a replay
  returns the revision the original execution recorded.
- **Transactional outbox events** are written alongside state changes and later
  published by `outbox-relay`. This prevents state changes from being committed
  without their matching Kafka event.
- **Outbox processing leases** let multiple relay replicas work safely. Failed
  publication attempts are retried with backoff and eventually marked dead.
- **Workflow generations** guard stale build, scheduling, reschedule,
  termination, and deletion events.
- **Build hashes** avoid unnecessary rebuild work when workflow execution inputs
  have not changed. Resolved image references and digests are derived workflow
  metadata and are not part of the user-authored build hash.
- **Workflow lifecycle locks** use ownership tokens and renew while protected work
  runs. Renewal failure cancels the operation so a later delivery can resume it;
  cancellation cannot undo an external request that has already been accepted.
- **Image pull locks** prevent replicated workers that share a runtime daemon
  from cold-pulling the same image concurrently. Locks are scoped by runtime
  node and image, with Docker host fallback when runtime scope is omitted.
- **Runtime ownership** records `runtime_node_id` and `runtime_endpoint` on
  running container jobs so execution, logs, termination, deletion, and lease
  recovery target the Docker daemon that owns the container.
- **Deterministic event keys** deduplicate workflow, job, notification,
  analytics, and log side effects.
- **Durable job leases** ensure only one execution worker owns a running job at a
  time. Lease tokens are required for status, container, completion, failure, and
  retry operations.
- **Partition-aware Kafka workers** preserve per-partition ordering and commit
  only after the selected retry/commit policy permits it.
- **Cleanup loops** prune ordinary published outbox and processed-event records
  after retention. Unfinished container cleanup remains retained until matching
  removal evidence exists. Creation-name discovery and cleanup audit history have
  no automatic expiry; age cannot release a physical capacity hold.
- **Cleanup observability and audit** use committed state for backlog/quarantine
  gauges. Administrative redrive records its validated principal, repair reason
  and expected/new generation atomically with requeueing; duplicate delivery or a
  stale retry cannot inflate gauges or create another accepted audit transition.

## Security and Observability

- Compose generates a local CA, service certificates, client certificates, and
  Ed25519 auth keys through `init-certs`.
- The Kubernetes local overlay generates development certificates into a local
  certificate PVC and mirrors only the CA and generic Kafka client identity
  into narrowly managed Secrets for KEDA. Production mounts Kubernetes Secrets
  for auth keys, CA material, client TLS, service TLS, infrastructure TLS,
  Kafka stores, and datastore credentials. The setup script preserves valid,
  complete operator-provided Secrets and can generate a missing fallback set;
  partial internal TLS trust chains are rejected.
- PostgreSQL, ClickHouse, Redis, Meilisearch, Kafka, and gRPC services run with
  TLS or mTLS in compose.
- The HTTP server uses encrypted session cookies, constant-time CSRF HMAC
  verification, browser security response headers, and service JWT metadata for
  downstream gRPC calls.
- Workflow payloads are encrypted at rest (AES-256-GCM, ciphertext bound to the
  workflow ID) with a dedicated secret mounted only into workflows-service.
  Plaintext leaves that service only in authenticated gRPC responses to
  internal consumers and to the owning user; losing the secret makes stored
  payloads undecryptable.
- Production startup rejects the known development secret placeholder and
  rejects reuse of one value for encryption and CSRF signing.
- Services and workers export OpenTelemetry data to `lgtm:4317`.
