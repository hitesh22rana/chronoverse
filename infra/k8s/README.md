# Chronoverse Kubernetes manifests

Chronoverse Kubernetes support is packaged with Kustomize and an operator-facing
setup script.

Local certificate Jobs use Alpine and install OpenSSL and, for Kafka stores,
OpenJDK before generating keys. Their pods need access to the Alpine package
repositories; Kafka broker images are not used as certificate-tool images.

## Prerequisites

- `kubectl` configured for the intended cluster and `jq` for all setup modes.
- OpenSSL for generated credentials and certificates.
- Java `keytool` when production Kafka TLS material must be generated.
- kind only when using `--create-kind`.
- A default dynamic StorageClass or `--storage-class <name>` for bundled production claims.
- KEDA installed by the platform team; Chronoverse uses it for Kafka consumer
  lag autoscaling in every overlay.
- metrics-server or an equivalent `autoscaling/v2` resource-metrics provider
  before relying on the production HPAs.
- An nginx-compatible ingress controller providing `IngressClass` `nginx` when
  Kubernetes Ingress access is required. Port-forward access does not need it.

Container execution also requires labeled Docker-capable nodes as described
under [Cluster Prerequisites](#cluster-prerequisites).

Chronoverse deliberately does not install cluster-wide controllers. A typical
KEDA installation is:

```sh
helm repo add kedacore https://kedacore.github.io/charts
helm repo update
helm upgrade --install keda kedacore/keda --version 2.21.2 --namespace keda --create-namespace
kubectl label namespace keda chronoverse.io/keda-kafka-access=true --overwrite
kubectl get crd scaledobjects.keda.sh
kubectl get apiservice v1beta1.external.metrics.k8s.io
```

The Kafka NetworkPolicy selects the KEDA installation namespace through
`chronoverse.io/keda-kafka-access=true`, rather than assuming the namespace is
named `keda`. Apply that label to whichever platform-managed namespace serves
`v1beta1.external.metrics.k8s.io`; `setup.sh` discovers that namespace from the
APIService and fails early with the exact label command when the contract is
missing.

Install metrics-server and an ingress controller using the lifecycle mechanism
recommended by the Kubernetes provider. `setup.sh` validates or warns about
these contracts and prints actionable guidance; it never assumes ownership of
them.

`NetworkPolicy/chronoverse-frontend` admits ingress controllers by their own
pod labels, so no operator label is needed. Pods labeled
`app.kubernetes.io/name: ingress-nginx` and
`app.kubernetes.io/component: controller` reach nginx from their pod address in
any namespace; a `hostNetwork` controller is covered separately by the node
CIDRs `setup.sh` fills in. A controller with different pod labels needs its own
selector alongside those.

Internal clients, Kafka broker metadata, and KEDA use namespace-qualified
partial Service names such as `kafka.chronoverse.svc`. They deliberately omit
the cluster DNS suffix, so clusters with a domain other than `cluster.local`
are supported through the standard Kubernetes Pod DNS search list. Preserve
the normal `ClusterFirst` DNS behavior if you customize workload DNS settings.

## Setup

Use the setup script as the primary entrypoint:

```sh
scripts/k8s/setup.sh --mode local
scripts/k8s/setup.sh --mode production --context <context>
```

`local` is a single-node, self-contained validation strategy. It includes
in-cluster PostgreSQL, Redis, ClickHouse, Kafka, Meilisearch, LGTM, hostPath
storage, generated local certificate bootstrap jobs, one replica per app, and a
single-node kind example. Because KEDA cannot read certificates from the local
certificate PVC, a narrowly scoped bootstrap Job mirrors only the local CA and
generic Kafka client identity into `chronoverse-ca` and
`chronoverse-client-tls` Secrets after certificate generation.

`production` is a self-hosted strategy for your Kubernetes infrastructure. It
includes Chronoverse services, workers, PostgreSQL, Redis, Kafka, ClickHouse,
Meilisearch, runtime-agent, Docker proxy, Nginx, migrations, topic
initialization, dynamic PVCs, and HPAs.

Use a cluster with native sidecar support enabled. In both overlays, the Docker
proxy DaemonSet waits for the workload firewall marker and HAProxy listener
before starting the runtime agent. The agent still checks firewall freshness
and authenticates to Docker before registration.

On a fresh install, setup finishes local certificate generation where applicable,
then waits for the bundled datastores, bootstrap Jobs and PgBouncer before
applying application workloads and autoscalers. It checks the rollouts and
KEDA metrics without restarting newly created workloads. On reruns it lists
Deployments and DaemonSets to roll existing application clients and runtime
agents so they reload mounted credentials. Existing workloads continue running
during bootstrap. Direct `kubectl apply -k` bypasses this sequencing.

For real applies, allow the installer to list the Kafka
metrics in `external.metrics.k8s.io` in the Chronoverse namespace. After KEDA
reconciles each scaler, setup reads its external lag metric directly. Zero
lag is valid. Missing or unavailable metrics block completion.

Setup waits for the applied StatefulSets, bundled LGTM and Nginx. Production requires
an available resource metrics API before apply. Both modes require active
metrics (ScalingActive) on each applied or KEDA-generated HPA. Setup also
needs permission to create pods/exec sessions in the Chronoverse namespace. With bundled PostgreSQL it
queries postgres-0 for a READY heartbeat less than 30 seconds
old on every scheduled Docker node. If this fails, inspect runtime-agent logs
and the network path to PgBouncer. Ingress routing and scaling under load need
separate checks.

Both overlays run the authenticated ClickHouse TLS probes directly because
filesystem isolation can hide the shell. The default combined Kafka broker and
controller use loopback for controller traffic. Only the TLS broker port 9094
is exposed by the Service. The optional Strimzi profile supplies separate controller and broker pools.

Run `bash scripts/k8s/check-overlays.sh` with kubectl, jq and Ruby 2.6 or newer
for offline manifest checks. Ruby is only needed for this check. On a
disposable cluster enforcing NetworkPolicy, run setup from empty storage,
then repeat it with the same volumes. Verify the bootstrap Jobs complete,
the ClickHouse and Kafka restart counts stay stable and the HPAs report
metrics. Schedule a container job that prints a unique marker, check its
completed status and logs, and confirm the logs remain after restart.

The script is interactive by default and also supports repeatable flags:

```sh
scripts/k8s/setup.sh --mode production --context my-cluster --dry-run
scripts/k8s/setup.sh --mode production --context my-cluster --storage-class fast-ssd
scripts/k8s/setup.sh --mode production --context my-cluster
scripts/k8s/setup.sh --mode production --context my-cluster --skip-apply
scripts/k8s/setup.sh --mode production --context my-cluster --rotate-docker-proxy-certs
scripts/k8s/setup.sh --mode local --create-kind
```

`--skip-apply` bootstraps prerequisites without applying manifests. `--context`
is passed to every kubectl operation. Run `scripts/k8s/setup.sh --help` for the
authoritative option list.

## Choosing stateful services

Production defaults to one instance of each bundled datastore. Keep these
defaults for small installations. A second pod using the same claim and
identity would risk corruption. For a **fresh** installation, supply
`--platform-services "kafka postgres"` to delegate just those services.
The remaining services stay bundled. Use the same list on every setup run.

Setup adds the Kustomize component at `infra/k8s/platform/<service>/component`
for each selected service. These components modify the Chronoverse overlay.
Provision the service first. For Kafka, apply the `single` or `ha` profile
under `infra/k8s/platform/kafka/` separately. Both profiles reuse `common/`.

Setup records both `mode` and `services` in `chronoverse-platform-services`
before writing Secrets, including with `--skip-apply`. Choose the final service
list even when preparing prerequisites. Serialize installs and retry with the
same mode and selection. Secret lookup failures stop setup. Missing bootstrap
Secrets use create-only writes. Setup checks required keys and TLS sets before
generating credentials. Production rejects the reserved `chronoverse-local-`
credential prefix and local TLS placeholders. Restore persistent secrets from
backup before running setup over retained data. A missing Secret cannot prove
that its data is new. Never regenerate a key to recover encrypted workflows.

Setup stages patches in the system temporary directory. A dry run checks the
profile and platform readiness without claiming the profile or waiting for
Strimzi. Use `--skip-apply` to prepare credentials needed to bring up a gateway.
This checks ownership and claims the profile but defers endpoint readiness
until deployment. A real apply checks endpoints before apply and again near
completion. Both checks are snapshots. Test client connectivity separately.

Each run checks for conflicting bundled workloads and claims for delegated
services. For bundled services it also checks for surviving gateway Services
and pods. A gateway can still receive traffic through a recreated Service.
Stop any controller that could recreate those pods during recovery. Resolve
ownership before continuing. Setup never prunes these
resources. Allow reads of those objects and the profile, and allow creation
of the profile on first install. Bootstrap Job replacement waits for foreground
deletion. Local setup waits for the certificate Jobs before checking StatefulSets.
Setup needs permission to list pods and create pods/exec sessions. Synchronize
host clocks for external metrics checks (60 seconds old to 30 seconds ahead).
Changing mode, changing the list or moving between Kafka profiles requires a separate
migration with backups, data transfer and cutover. Do not apply the plain
production overlay on top of a customized installation.

### Recovering a missing deployment profile

When the profile ConfigMap is missing, setup needs permission to list
Deployments, DaemonSets and Jobs in the namespace. If application resources or reserved
claims remain, setup stops before creating Secrets. This also applies to
installations that predate the ConfigMap. Restore the original ConfigMap
from backup. If no backup exists, verify the original service selection,
credentials and data locations against the deployment records first.
The five bundled claim names (`postgres-pvc`, `redis-pvc`, `clickhouse-pvc`,
`kafka-pvc` and `meilisearch-pvc`) are reserved. Use distinct claim names
for platform storage.

Even with a matching profile, bundled Kafka requires permission to get the
reserved `chronoverse-kafka` Namespace. An empty surviving namespace also
blocks this selection. Check for retained operator resources and broker
storage before restoring the verified profile. Never delete the namespace
to bypass this check. Every run checks for resources from the opposite mode.
Allow production setup to read local certificate Jobs, PVCs and the
`chronoverse-bootstrap` ServiceAccount, Role and RoleBinding, and to list
bootstrap pods. Local setup needs read access to production auth and TLS
Secret names. Resolve conflicting restores before retrying.

If a legacy profile contains only `services`, verify that list and the
original mode against the installation records. Use `kubectl --context
"$context" -n chronoverse edit configmap chronoverse-platform-services`
to add `data.mode` as `local` or `production` without changing `data.services`.

Only after verification, recreate the missing record in the correct context.
Use `bundled` for an all-bundled installation, or the original space-separated
platform service names in alphabetical order. Rerun setup with the original
flags. If the selection is uncertain, stop and recover the deployment records.

```sh
kubectl --context "$context" -n chronoverse create configmap chronoverse-platform-services \
  --from-literal=mode="${VERIFIED_MODE:?set the original local or production mode}" \
  --from-literal=services="${VERIFIED_PROFILE:?set the verified original profile}"
```

### Self-hosted Kafka

For the operator path, use a dedicated namespace and a default dynamic
StorageClass. Run these commands against the intended context after
installing the normal prerequisites, including KEDA. Choose `single` for
one combined broker/controller or `ha` for three controllers and three
brokers on at least three schedulable hosts. Each pool spreads its members
across hosts. Plan 100 GiB per broker and 10 GiB per dedicated controller.
Review the pool storage and resource sizing before first apply. The setup
storage flag applies only to bundled claims. Apply only a complete profile.
The shared `common/` directory lacks node pools and uses HA replication defaults.
The single pool requests one CPU and 1 GiB of memory with limits of two CPUs
and 2 GiB. Budget separately for the operators.

```sh
context="$(kubectl config current-context)"
profile=single
helm upgrade --install strimzi oci://quay.io/strimzi-helm/strimzi-kafka-operator \
  --version 1.4.0 --namespace chronoverse-kafka --create-namespace \
  --kube-context "$context" --wait
kubectl --context "$context" apply -k "infra/k8s/platform/kafka/$profile"
scripts/k8s/setup.sh --mode production --context "$context" \
  --platform-services kafka --runtime-node-cidrs "$RUNTIME_NODE_CIDRS" \
  --realip-cidrs "$INGRESS_CIDRS"
kubectl --context "$context" -n chronoverse-kafka get kafka,kafkanodepool,kafkatopic,kafkauser
```

Set both CIDR variables to the stable ranges for your cluster first.
Both profiles use the same TLS listener on 9094, KafkaUser, topics,
applications and KEDA scalers. Strimzi owns Kafka storage, metadata,
certificate issuance and topic reconciliation. The bundled topic Job is
omitted. Topic replication and minimum in-sync replicas are 1/1 for
`single` and 3/2 for `ha`. Keep the cluster dedicated to Chronoverse.
The application and KEDA share one client identity. Restrict access to both
namespaces, especially Secret reads.

Setup needs read access to the operator resources and Secrets
`events-cluster-ca-cert` and `events-client`. It publishes the broker CA
and client key pair as `chronoverse/events-client` on each apply.
The copy does not update automatically. Monitor certificate expiry and
Strimzi renewal events. After each user or broker CA renewal, repeat the
setup command above with the original service list before old trust expires.
Setup copies overlapping CA certificates and rolls the application deployments.
It changes the Kafka trigger name to refresh KEDA’s cached clients and waits
for the generated HPAs to carry the same reconciliation label. Allow setup
to patch ScaledObjects and keep `chronoverse.io/reconcile` in the labels
KEDA propagates to HPAs. Verify that all four ScaledObjects are Ready,
HPAs report metrics and a new job completes before retiring old trust.
Repeat setup after the old CA is removed. Check the deployed expiry with:

```sh
kubectl -n chronoverse get secret events-client -o jsonpath='{.data.tls\.crt}' | openssl base64 -d -A | openssl x509 -noout -dates
```

Only application clients and KEDA consume this credential. Strimzi manages
broker restarts.

### Rotating production TLS for bundled services

Schedule downtime and back up data and Secrets. Use the original context,
service list, image tag and network flags for each setup run. Keep the Docker
proxy rotation procedure separate.

1. For a CA change, distribute both old and new trust before replacing any
   leaf certificates. Include `chronoverse-ca`, the bundled Kafka truststore
   and any delegated gateways using this CA. Refresh consumers as described
   below while the original certificates still work.
2. Replace the affected server and client pairs together with matching
   keystores and passwords. Include `chronoverse-client-tls`,
   `chronoverse-service-tls`, `chronoverse-infra-tls` and
   `chronoverse-kafka-tls` as applicable. Repeat the refresh.
3. Verify new TLS connections, certificate issuers and expiry, all four Kafka
   lag metrics, fresh runtime heartbeats and a completed test job. Only then
   remove old trust and repeat the refresh and verification.

For each refresh, restart every affected bundled StatefulSet and wait for it.
For example, run `kubectl -n chronoverse rollout restart statefulset/redis`
and `kubectl -n chronoverse rollout status statefulset/redis`. Include
`deployment/pgbouncer` when its trust, client or server material changes.
Repeat the full setup command to rerun bootstrap Jobs, refresh KEDA clients,
roll the runtime DaemonSet and application Deployments, and check readiness.
Setup alone does not force restarts of unchanged StatefulSets or PgBouncer.

### Kafka capacity and scaling

Both Strimzi profiles share one client identity restricted to the four
application topics and consumer groups plus idempotent writes. HA spreads
each pool across hosts. It does not guarantee zone survival. Size the
requests, limits and Cruise Control capacity for your disks and network
before enabling HA. The example assumes two CPUs per broker and 100 MiB/s
each way. Set retention to cover your replay window and size storage for
replication. No custom quotas or retention overrides are imposed.

To add capacity in the HA profile, provision another host and update
`spec.replicas` on the **broker** KafkaNodePool in your deployment source.
For example, change 3 to 4 and reapply that profile. Keep the controller
pool at three. Watch the operator and Cruise Control before another change.

```sh
kubectl -n chronoverse-kafka get kafkanodepool,kafkarebalance
kubectl -n chronoverse-kafka describe kafka events
kubectl -n chronoverse get scaledobjects,hpa
```

Confirm partition reassignment and full replication before removing hosts.
Never shrink below three brokers with replication factor three. PVCs are
retained. Broker count, consumer count and partition count are independent.
Increasing partitions changes keyed routing. Follow the
[Strimzi operations guide](https://strimzi.io/docs/operators/latest/full/deploying.html)
for scaling, recovery and CA rotation.

### Other platform services

For each selected service below, provision a stable Service in
`chronoverse` before setup. The installer omits its bundled workload,
Service and claim. The platform owns clustering, failover, backups and
availability. A same-namespace gateway can front a separately operated
cluster. Create the namespace first. Reserve bundled StatefulSet names and
`deployment/lgtm` for setup. Give gateway workloads distinct names. Both the
Service selector and gateway pods need `app.kubernetes.io/name` and
`chronoverse.io/platform-service` set to the option name (e.g. `postgres`).
Setup checks both selectors and the listed TCP ports. Omit `targetPort` or
set it to the same number as `port` so that pod traffic matches NetworkPolicy.
Named targets cannot be verified at preflight. Leave `publishNotReadyAddresses`
disabled so EndpointSlice readiness reflects pod readiness. Before apply, setup needs
permission to list EndpointSlices. It requires a ready, non-terminating
endpoint on each required port. Verify TLS and writable routing independently. Supply narrow egress policies to their
upstreams and any required peer policies. The namespace denies other
traffic by default. Use server certificates valid for the Service name,
the same trust chain and credentials as the bundled clients, and prepare
the production Secrets before setup. A Service alone cannot replicate data.

| Option and pod label | Service | Required behavior |
| --- | --- | --- |
| postgres | postgres-primary:5432 | Route to the writable primary. Provide the dedicated database, role bootstrap privileges and mTLS. Keep the two bundled PgBouncers. Setup checks heartbeats from PgBouncer with the application role. |
| redis | redis:6379 | Expose one writable mTLS endpoint with failover. Clients use single-server commands and do not follow Redis Cluster redirects. |
| clickhouse | clickhouse:9440 | Expose native TLS and a consistent schema and job-log dataset across failovers. The bundled migration uses ReplacingMergeTree. Arrange replication at the platform level before routing reads across nodes. |
| meilisearch | meilisearch:7700 | Provide HTTPS, the configured master key and one consistent index. Native replication requires a compatible enterprise deployment. |
| lgtm | lgtm:4317 and lgtm:3000 | Provide OTLP gRPC ingestion. Use `kubectl -n chronoverse port-forward svc/lgtm 3000:3000` for Grafana. Default policies keep port 3000 closed to other pods. |

## Render and Apply Directly

Use these commands for offline inspection of the bundled defaults.

```sh
kubectl kustomize infra/k8s/overlays/local
kubectl kustomize infra/k8s/overlays/production
```

Use setup for deployment. Applying a raw overlay bypasses profile and Secret
checks, network patches, platform selection, Job replacement and readiness
verification. Never apply a bundled default over a delegated installation.

Because host-network runtime agents may reach PgBouncer as node IPs, direct
production applies must also carry the private JSON6902 patches described in
`docs/operations.md`, replacing the reserved TEST-NET entry in both
`NetworkPolicy/chronoverse-runtime-agent-postgres` and
`NetworkPolicy/chronoverse-runtime-agent-telemetry` with the stable
Docker-node CIDR(s). Keep those patches in the operator overlay and apply them
every time; the base placeholders are intentionally fail-closed. The supported
setup path is:

```sh
scripts/k8s/setup.sh --mode production --context <context> \
  --runtime-node-cidrs '<stable-node-pool-cidr> <stable-pod-cidr>'
```

## gRPC Service Discovery

The users, workflows, jobs, notifications, and analytics Services are headless.
Kubernetes DNS publishes their ready Pod IPs instead of one virtual ClusterIP,
allowing the gRPC clients' `round_robin` policy to balance calls across the
resolved replicas. The public HTTP server and dashboard continue to use normal
ClusterIP Services.

Headless discovery makes the current replicas visible to gRPC. A healthy,
long-lived gRPC-Go channel may not immediately re-resolve DNS solely because an
HPA added a replica, so proactive endpoint refresh remains a separate scaling
improvement.

## Cluster Prerequisites

Kubernetes does not include a generic `kubectl` command to create a cluster.
Use your lifecycle tool, such as kind, minikube, kubeadm, or managed Kubernetes
provisioning, then apply Chronoverse.

Container workflows require Docker-capable runtime nodes. Label every node that
should own Docker containers:

```sh
kubectl label node <node-name> chronoverse.io/docker-workloads=true
```

Those nodes must expose Docker Engine at `/var/run/docker.sock`. Docker
Desktop's built-in `docker-desktop` Kubernetes context is not sufficient for the
Docker-backed worker path because it does not expose a Docker Engine socket to
pods.

Workers reach node-local Docker proxies on TCP `2376`. The proxy DaemonSet uses
`hostNetwork`, so newly labeled nodes work automatically without a node-CIDR
snapshot or a generated NetworkPolicy. Restrict node-to-node TCP `2376` at the
infrastructure firewall layer.

For kind validation:

```sh
kind create cluster --name chronoverse --config infra/k8s/overlays/local/kind-cluster.yaml
kubectl config use-context kind-chronoverse
scripts/k8s/setup.sh --mode local
```

## Secrets

The setup script checks required Secrets before applying manifests. Valid, complete
operator-provided Secrets are preserved and never overwritten. Missing Secrets
are generated and created. Partial Secrets fail with a clear missing-key error.
Local generated data-store credentials are deterministic development defaults
so retained hostPath data can survive a resource delete/recreate without
drifting away from regenerated Secrets. Production generated fallback
credentials remain random.

For `chronoverse-server-security`, the setup script additionally rejects reuse
of one value for `CRYPTO_SECRET` and `SERVER_CSRF_HMAC_SECRET`, and requires
`CRYPTO_SECRET` to be exactly 32 bytes. An invalid local Secret is replaced with
the safe local values; an invalid production Secret stops setup so the operator
can correct it.

Production Secrets include:

- `postgres-secret`: `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB`
- `postgres-app-secret`: the dedicated, non-superuser application role using
  the same key names; application pods never receive `postgres-secret`
- `clickhouse-secret`: `CLICKHOUSE_PASSWORD`
- `meilisearch-secret`: `MEILISEARCH_MASTER_KEY`, `MEILI_MASTER_KEY`
- `kafka-tls-secret`: `KAFKA_SSL_KEYSTORE_PASSWORD`, `KAFKA_SSL_TRUSTSTORE_PASSWORD`, `KAFKA_SSL_KEY_PASSWORD`
- `chronoverse-server-security`: `CRYPTO_SECRET`, `SERVER_CSRF_HMAC_SECRET`
- `chronoverse-workflow-payload-encryption`: `WORKFLOW_PAYLOAD_ENCRYPTION_SECRET` (mounted only by workflows-service). Back it up with the database: losing or regenerating it makes stored workflow payloads undecryptable, and recovery requires restoring the original key.
- `docker-proxy-auth`: `DOCKER_PROXY_TOKEN`
- `docker-proxy-ca`: `ca.crt` (mTLS CA for Docker proxy)
- `docker-proxy-server`: `server.pem` (HAProxy `crt` + `ca-file` for `:2376`)
- `docker-proxy-client-runtime-agent` / `docker-proxy-client-workflow-worker` / `docker-proxy-client-execution-worker`: `tls.crt`, `tls.key` (separate client-auth-only role identities for `tcp://...:2376`, `DOCKER_PROXY_TLS_*`, `ServerName docker-proxy`)
- `chronoverse-auth`: `auth.ed`, `auth.ed.pub`
- `chronoverse-ca`: `ca.crt`
- `chronoverse-ingress-tls`: `tls.crt`, `tls.key`
- `chronoverse-client-tls`: `tls.crt`, `tls.key`
- `chronoverse-service-tls`: service certificate/key pairs for users, workflows, jobs, notifications, and analytics services
- `chronoverse-infra-tls`: certificate/key pairs for PostgreSQL, Redis, ClickHouse, Kafka, and Meilisearch
- `chronoverse-kafka-tls`: `kafka.keystore.jks`, `kafka.truststore.jks`, `keystore_creds.txt`, `truststore_creds.txt`, `key_creds.txt`

Internal production trust-chain Secrets are atomic. If you bring your own
`chronoverse-ca`, also provide `chronoverse-client-tls`,
`chronoverse-service-tls`, `chronoverse-infra-tls`, and
`chronoverse-kafka-tls` from the same trust chain. The setup script rejects
partial internal TLS Secret sets instead of mixing generated and
operator-provided CAs. `chronoverse-ingress-tls` is external edge TLS and can be
managed independently.

## Storage

The local overlay uses hostPath PVs and is intended for single-node validation.
Those PVs use retained node-local paths; delete the kind cluster or clear the
hostPath directories when you intentionally want a completely empty local data
set.

The production overlay uses dynamic PVCs by default. Provide a StorageClass with
`scripts/k8s/setup.sh --mode production --context <context> --storage-class <name>` or rely on the
cluster default StorageClass. Production requires dynamic storage; use the
`local` strategy for single-node hostPath validation.

## PostgreSQL connection capacity

Applications connect to the `postgres` Service, which is a two-replica
PgBouncer tier using transaction pooling. PgBouncer connects to the database
through the private `postgres-primary` Service. Each pooler is capped at 25
backend connections (20 normal plus 5 reserve), so the pair can consume at most
50 of PostgreSQL's 100 connections and leaves capacity for bootstrap,
migrations, administration, and failure handling.

The `database-migration` Job also connects directly to `postgres-primary`.
`golang-migrate` uses session-level PostgreSQL advisory locks, which are not
compatible with PgBouncer transaction pooling; normal application traffic must
continue to use the pooled `postgres` Service.

The setup script creates `chronoverse_app` as a dedicated non-superuser role.
Only PostgreSQL itself and the role-bootstrap Job receive `postgres-secret`;
application pods receive `postgres-app-secret`. Application pool budgets are
declared per workload ConfigMap. API services use 0 minimum / 4 maximum,
scheduling and analytics use 0 / 2, runtime-agent uses 0 / 2, job-log
processing uses 0 / 4, and outbox uses 1 / 4. The Go client honors a zero
minimum and retries PostgreSQL startup for roughly 30 seconds with bounded
backoff.

`postgres-secret` and `postgres-app-secret` must contain the same
`POSTGRES_DB`. Setup derives a missing peer Secret from the existing value and
rejects a mismatch. PgBouncer generates its single database mapping from that
value at pod startup, so operator-provided names are supported without exposing
a wildcard database route. Names are limited to 63 ASCII letters, digits, or
underscores so they are safe as unquoted PgBouncer mapping keys; the reserved
name `pgbouncer` is rejected.

Datastore-client Deployments use `maxSurge: 0`, and gRPC services drain for up
to 20 seconds on SIGTERM before their pools and telemetry providers close.
These are capacity guards, not proof of workload capacity: validate PgBouncer
queue time, PostgreSQL memory/CPU, transaction duration, and connection counts
under representative load before changing replica or pool ceilings.

Workload and pod-template labels describe each datastore dependency:

| Label | Dependency |
| --- | --- |
| `chronoverse.io/datastore-client=true` | One or more stateful dependencies |
| `chronoverse.io/postgres-client=true` | PostgreSQL or PgBouncer |
| `chronoverse.io/redis-client=true` | Redis |
| `chronoverse.io/kafka-client=true` | Kafka |
| `chronoverse.io/clickhouse-client=true` | ClickHouse |
| `chronoverse.io/meilisearch-client=true` | Meilisearch |

These labels support inventory queries and datastore-specific policy. Every
datastore-client Deployment uses `maxSurge: 0` so a rollout does not create an
extra wave of datastore clients. The specific labels
remain available for targeted inspection; for example, list every Kafka-using
pod with `kubectl -n chronoverse get pods -l chronoverse.io/kafka-client=true`.
This rollout guard does not replace datastore readiness or application startup
retry: a cold cluster can still fail if a dependency stays unavailable beyond
the configured retry window.

## Runtime Ownership

Container workflows use Docker through runtime ownership. Each labeled
Docker-capable node runs one `docker-proxy` DaemonSet pod with a `runtime-agent`
sidecar. Workers do not need the Docker node label and can schedule anywhere.

Official overlays register an IPv4/IPv6-safe `NODE_IP:2376` endpoint through
the Docker proxy `hostNetwork`, not a load-balanced ClusterIP. This keeps
running job cleanup valid across proxy pod restarts on the same node. The
DaemonSet's HAProxy binds
`:2376 ssl crt /certs/docker-proxy/server.pem ca-file /certs/docker-proxy/ca.crt verify required alpn http/1.1`
plus the `X-Chronoverse-Docker-Proxy-Token` header and an exact Docker
method/path allowlist; runtime-agent health probes `tcp://127.0.0.1:2376`
(loopback), while the advertised node endpoint uses role-specific mTLS
certificates (`DOCKER_PROXY_TLS_CA_FILE`/`CERT_FILE`/`KEY_FILE`,
`ServerName docker-proxy` via `internal/pkg/kind/container/docker.go`) —
`docker-proxy-client-runtime-agent` (ping/version), `workflow-worker` (image
inspect/pull plus container logs/stop/delete), and `execution-worker` (the
workflow surface plus container inspect/create/start/wait and network
inspect/create). Unknown identities and cross-role calls are denied. The token
remains as a second factor; workload containers receive neither.

The root HAProxy server key and non-root runtime-agent client key use separate
projected volumes. Worker pods mount only their own role Secret and use
`fsGroup: 101` with `0440` files, so replica count and node count do not change
key readability or expose another role's private key. TLS clients reload the CA
bundle and keypair on new handshakes, and endpoint clients are bounded to 256
entries with idle/LRU eviction to avoid unbounded growth as runtime nodes churn.

Multi-node kind and similar Docker-container-based Kubernetes emulators may
still have topology-specific routing limitations. Use a pod-IP runtime endpoint
override only for emulator-specific validation. Real single-node and multi-node
Kubernetes clusters should use node-stable runtime endpoints.

Worker pods need egress to TCP `2376` on runtime node IPs. The base
NetworkPolicy denies everything by default and allows `2376` egress only to the
node CIDRs `setup.sh` fills in, but `hostNetwork` bypasses pod NetworkPolicy,
so production must restrict `2376` at the infrastructure layer (node firewall /
security group / CNI host policy) in addition to the mTLS + token + allowlist.
Do not expose `2376` publicly.

The supported runtime matrix is explicit:

| Topology | Support and requirement |
| --- | --- |
| Compose development/production | Single Docker host and one proxy; workers may replicate in production and share a least-privilege role identity. |
| Kubernetes single-node | Supported when the node exposes `/var/run/docker.sock` and carries the Docker workload label. |
| Kubernetes multi-node | Supported when every labeled runtime node exposes Docker Engine and worker pods can route to every labeled node IP on `2376`. |
| containerd-only Kubernetes or Docker Desktop's built-in Kubernetes | Not supported for Docker-backed workflows because the required Docker Engine socket is absent. |
| Multi-node kind-like emulators | Conditional: validate emulator routing first; use the documented pod-IP override only for that emulator. |

The execution-worker role can create containers and is therefore
node-root-equivalent if both that role key and token are compromised. mTLS
prevents network impersonation and the role ACL contains runtime-agent and
workflow-worker compromise from container creation, but the workflow cleanup
role can still read logs and stop/delete a known container ID. These calls are
not tenant-scoped at the HAProxy layer. The design does not turn Docker Engine
into a tenant security boundary; use a purpose-built execution broker or
isolated/rootless runtime pools where stronger blast-radius control is required.

## Docker Proxy Certificate Rotation

The setup script creates new installations atomically. Rotate an existing
installation during a maintenance window with:

```sh
scripts/k8s/setup.sh --mode production --context <context> \
  --rotate-docker-proxy-certs
```

The rotation script installs an old+new CA bundle, rolls the DaemonSet, rotates
the three client-role Secrets, rotates the server Secret, then removes the old
CA and rolls all proxy clients again. This order works for single-node and
multi-node clusters without a mixed-issuer authentication gap. A single-node
DaemonSet still has a brief proxy interruption while its host-networked pod restarts.
Use `scripts/k8s/rotate-docker-proxy-certs.sh --context <context>` directly when
the manifests do not need to be reapplied. Setup rejects rotation with
`--dry-run`/`--skip-apply` and requires an existing proxy and worker deployment.

Production authentication cookies are scoped from `SERVER_HOST_URL`. A
production overlay configured for `https://chronoverse.example.com` will reject
cookies when accessed through `http://localhost:8080` port-forwarding. Use the
`local` strategy for normal localhost browser testing. For a temporary
production-overlay smoke test in kind, patch `server-config` to
`http://localhost:8080`, restart `deployment/server`, and reapply the production
overlay before treating the cluster as production again.

## Validation

```sh
make k8s/render/local
make k8s/render/production
make k8s/dry-run/local
make k8s/dry-run/production
scripts/k8s/setup.sh --mode local --dry-run
scripts/k8s/setup.sh --mode production --context <context> --dry-run
```

The render targets work offline. The kubectl and setup-script dry runs still use
API discovery and must point at a reachable cluster. Use a separate validator
such as `kubeconform` when live-cluster OpenAPI validation is not available.
