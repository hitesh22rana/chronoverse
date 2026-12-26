#!/usr/bin/env bash
set -euo pipefail

# Exercise the installer gates without running top-level cluster setup.
source <(sed -n '/^platform_service() {/,/^}/p; /^check_platform_services() {/,/^}/p; /^check_platform_endpoints() {/,/^}/p; /^wait_for_runtime_nodes() {/,/^}/p; /^wait_for_kafka_metric() {/,/^}/p' scripts/k8s/setup.sh)
NAMESPACE=chronoverse
DRY_RUN=false
SKIP_APPLY=false
PLATFORM_SERVICES=redis
die() { echo "$*" >&2; exit 1; }
info() { :; }
sleep() { tick=$((tick+1)); }
tick=0

MODE=production
stored="" remaining="" kafka_namespace="" ready=true publish=false target=6379
kubectl_cmd() {
  case "$*" in
    'get namespace chronoverse-kafka '*) printf '%s' "$kafka_namespace" ;;
    *'get configmap chronoverse-platform-services '*)
      [[ "$*" == *data.mode* && "$*" == *data.services* ]] || die "incomplete profile read"
      printf '%s' "$stored" ;;
    *'get deployment,daemonset,job '*) return 0 ;;
    *'get pods -l app.kubernetes.io/name=init-keda-secrets '*) return 0 ;;
    *'get job/init-certs '*|*'get secret/chronoverse-auth '*|*'get configmap/kafka-connection-config '*|*'get statefulset/'*|*'get deployment/lgtm '*)
      if [[ -n "$remaining" && " $* " == *" $remaining "* ]]; then echo "$remaining"; fi ;;
    *'get pods -l chronoverse.io/platform-service,'*)
      if [[ "$remaining" == pod/gateway && "$*" == *postgres* ]]; then echo "$remaining"; fi ;;
    *'get service/postgres-primary '*)
      if [ "$remaining" = service/postgres-primary ]; then
        echo '{"items":[{"metadata":{"name":"postgres-primary"},"spec":{"selector":{"chronoverse.io/platform-service":"postgres"}}}]}'
      else
        echo '{"items":[]}'
      fi ;;
    *'get service/redis '*)
      case "$remaining" in
        service/redis) echo '{"spec":{"selector":{"app.kubernetes.io/name":"redis"}}}'; return ;;
        absent) return 0 ;;
      esac
      echo '{"spec":{"publishNotReadyAddresses":'"$publish"',"selector":{"app.kubernetes.io/name":"redis","chronoverse.io/platform-service":"redis"},"ports":[{"protocol":"TCP","port":6379,"targetPort":'"$target"'}]}}' ;;
    *'get endpointslices.discovery.k8s.io -l kubernetes.io/service-name=redis '*)
      echo '{"items":[{"ports":[{"protocol":"TCP","port":6379}],"endpoints":[{"conditions":{"ready":'"$ready"'}}]}]}' ;;
    *'create configmap chronoverse-platform-services '*) echo "$*" ;;
    *) die "unexpected request $*" ;;
  esac
}

reject_profile() {
  local result
  if result="$(check_platform_services 2>&1)" || [[ "$result" != *"$1"* ]]; then
    die "expected $1, got $result"
  fi
}

remaining=statefulset/redis
reject_profile "missing chronoverse-platform-services"
remaining=""
kafka_namespace=namespace/chronoverse-kafka
reject_profile "reserved chronoverse-kafka"
kafka_namespace=""
for skip in false true; do
  claim="$(SKIP_APPLY="$skip" check_platform_services)"
  [[ "$claim" == *"--from-literal=mode=production --from-literal=services=redis" ]] || die "wrong profile claim"
done
SKIP_APPLY=true
remaining=service/redis
reject_profile "requires both platform selectors"
remaining=absent
[[ "$(check_platform_services)" == *"--from-literal=services=redis" ]] || die "missing gateway blocked preparation"
remaining=""
SKIP_APPLY=false
stored=production:redis
check_platform_services
for remaining in statefulset/redis pvc/redis-pvc; do
  reject_profile "still have bundled resources"
done
remaining=""
for target in 16379 '"redis"'; do
  reject_profile "matching numeric TCP"
done
target=6379
publish=true
reject_profile "publishNotReadyAddresses"
publish=false
ready=false
reject_profile "requires ready endpoints"
PLATFORM_SERVICES=""
for stored in production:redis local:bundled :bundled; do
  reject_profile "installed profile"
done
stored=production:bundled
check_platform_services
for remaining in service/postgres-primary pod/gateway; do
  reject_profile "platform gateway"
done
remaining=""
kafka_namespace=namespace/chronoverse-kafka
reject_profile "reserved chronoverse-kafka"
kafka_namespace=""
for remaining in job/init-keda-secrets rolebinding/chronoverse-bootstrap pvc/certs-pvc; do
  reject_profile "other deployment mode"
done
remaining=""
MODE=local
reject_profile "installed profile"
stored=local:bundled
remaining=secret/chronoverse-infra-tls
reject_profile "other deployment mode"
remaining=""
MODE=production
DRY_RUN=true
reject_profile "installed profile"
DRY_RUN=false

# A failed GET must never become permission to overwrite bootstrap credentials.
source <(sed -n '/^secret_exists() {/,/^}/p; /^create_literal_secret() {/,/^}/p; /^create_secret_yaml() {/,/^}/p; /^secret_decoded_length() {/,/^}/p' scripts/k8s/setup.sh)
kubectl_cmd() {
  case "$*" in
    *'get secret redis-secret --ignore-not-found -o name') return "$read_status" ;;
    *'get secret redis-secret '*) return 1 ;;
    *'create secret generic redis-secret '*) echo fixture ;;
    'create -f -') cat ;;
    *) die "unexpected request $*" ;;
  esac
}
read_status=1
if output="$(create_literal_secret redis-secret 2>&1)" || [[ "$output" != *"cannot determine"* ]]; then
  die "failed Secret lookup treated as absence"
fi
if (secret_decoded_length redis-secret key) 2>/dev/null; then die "ignored key read failure"; fi
read_status=0
[[ "$(create_literal_secret redis-secret)" == fixture ]] || die "expected exclusive Secret creation"

# Two installers preflight empty sets. The other installer publishes its CA
# first. A loser must never accept that CA and publish its own leaves.
source <(sed -n '/^create_file_secret() {/,/^}/p; /^check_bootstrap_secrets() {/,/^}/p' scripts/k8s/setup.sh)
kubectl_cmd() {
  case "$*" in
    *"get secret $ca "*) echo "secret/$ca" ;;
    *"create secret generic $ca "*) echo fixture ;;
    'create -f -') cat >/dev/null; return 1 ;;
    *) die "unexpected request $*" ;;
  esac
}
for ca in chronoverse-ca docker-proxy-ca; do
  if output="$(create_file_secret "$ca" 2>&1)" || [[ "$output" != *"exclusive Secret creation failed"* ]]; then
    die "did not reject concurrent creation of $ca"
  fi
done
for value in chronoverse-local-grafana-password pending-local-certificate-bootstrap; do
  if output="$(GF_SECURITY_ADMIN_PASSWORD="$value" check_bootstrap_secrets 2>&1)" ||
    [[ "$output" != *"reserved local credential"* ]]; then
    die "accepted reserved Grafana credential"
  fi
done

source <(sed -n '/^secret_keys() {/,/^}/p; /^validate_secret_complete() {/,/^}/p; /^wait_for_bootstrap_job() {/,/^}/p' scripts/k8s/setup.sh)
kubectl_cmd() {
  jq -n --arg value "$fixture" '{data:{CLICKHOUSE_PASSWORD:($value | @base64)}}'
}
fixture=chronoverse-local-clickhouse-password
if (validate_secret_complete clickhouse-secret) 2>/dev/null; then die "accepted local password in production"; fi
MODE=local
validate_secret_complete clickhouse-secret
MODE=production
fixture=operator-provided
validate_secret_complete clickhouse-secret
fixture=""
if (validate_secret_complete clickhouse-secret) 2>/dev/null; then die "accepted missing credential"; fi

kubectl_cmd() {
  jq -n --arg state "$condition" '{status:{conditions:[{type:$state,status:"True"}]}}'
}
condition=Complete
wait_for_bootstrap_job example
condition=Failed
if output="$(wait_for_bootstrap_job example 2>&1)" || [[ "$output" != *"Job example failed"* ]]; then
  die "missed failed bootstrap Job"
fi

kubectl_cmd() {
  if [ "$1" = get ]; then
    jq -n --argjson age "$age" '{items:[{metricName:"lag",value:"0",timestamp:((now - $age)|todateiso8601)}]}'
  else
    echo lag
  fi
}
age=0
wait_for_kafka_metric scaler hpa
age=3600
if (wait_for_kafka_metric scaler hpa) 2>/dev/null; then die "accepted stale lag"; fi

# Fail inventory, rollout, clock and heartbeat reads in turn, then replace
# the agent during the first successful heartbeat read.
runtime_query() {
  cat >/dev/null
  if [[ $tick == 2 || $tick == 4 ]]; then return 1; fi
  if [[ $# == 0 ]]; then echo "$tick"; else echo node; fi
}
kubectl_cmd() {
  local generation=2 id=a
  case "$4" in
    ds/docker-proxy)
      [[ $tick != 0 ]] || return 1
      if [[ $tick == 1 || $scenario == stale ]]; then generation=1; fi
      jq -n --argjson observed "$generation" '{
        metadata:{uid:"ds",generation:2},
        status:{desiredNumberScheduled:1,updatedNumberScheduled:1,numberReady:1,
          numberAvailable:1,numberMisscheduled:0,observedGeneration:$observed}
      }' ;;
    pods)
      if [[ $tick -ge 5 ]]; then id=b; fi
      jq -n --arg id "$id" --argjson tick "$tick" '{items:[{
        metadata:{ownerReferences:[{controller:true,uid:"ds"}]},spec:{nodeName:"node"},
        status:{containerStatuses:[{name:"runtime-agent",containerID:$id,ready:true}]}
      }]} | if $tick == 6 then .items += [.items[0] | .metadata.deletionTimestamp = "terminating"] else . end' ;;
    *) die "unexpected request $*" ;;
  esac
}
scenario=retry
tick=0
wait_for_runtime_nodes
[[ $tick == 8 ]] || die "unexpected readiness at tick $tick"
scenario=stale
tick=0
if (wait_for_runtime_nodes) 2>/dev/null; then die "accepted stale generation"; fi

# Cold installs start once. A partial retry refreshes only existing clients
# and still verifies rollout of the newly created ones.
source <(sed -n '/^restart_existing() {/,/^}/p; /^roll_application_deployments() {/,/^}/p' scripts/k8s/setup.sh)
applied=$'deployment.apps/server\ndeployment.apps/users-service\ndeployment.apps/nginx\ndaemonset.apps/docker-proxy'
kubectl_cmd() {
  [[ "$1 $2 $3" == "-n chronoverse rollout" ]] || die "unexpected rollout call $*"
  echo "$4 $5"
}
check_rollouts() {
  restart_existing daemonset.apps/docker-proxy
  restart_existing deployment.apps/nginx
  roll_application_deployments
}
existing_workloads=""
cold="$(check_rollouts)"
[[ "$cold" != *restart* && "$cold" == *"status deployment.apps/server"* && "$cold" == *"status deployment.apps/users-service"* ]] ||
  die "unexpected cold rollout: $cold"
existing_workloads=$'deployment.apps/server\ndaemonset.apps/docker-proxy\ndeployment.apps/nginx'
retry="$(check_rollouts)"
for resource in $existing_workloads; do
  [[ "$retry" == *"restart $resource"* ]] || die "missing refresh for $resource"
done
[[ "$retry" != *"restart deployment.apps/users-service"* ]] || die "restarted a new deployment"
