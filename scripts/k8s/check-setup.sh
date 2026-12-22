#!/usr/bin/env bash
set -euo pipefail

# Exercise the installer gates without running top-level cluster setup.
source <(sed -n '/^platform_service() {/,/^}/p; /^check_platform_services() {/,/^}/p; /^wait_for_runtime_nodes() {/,/^}/p; /^wait_for_kafka_metric() {/,/^}/p' scripts/k8s/setup.sh)
NAMESPACE=chronoverse
DRY_RUN=false
SKIP_APPLY=false
PLATFORM_SERVICES=redis
die() { echo "$*" >&2; exit 1; }
info() { :; }
sleep() { tick=$((tick+1)); }
tick=0

MODE=production
stored="" remaining="" kafka_namespace="" ready=true target=6379
kubectl_cmd() {
  case "$*" in
    'get namespace chronoverse-kafka '*) printf '%s' "$kafka_namespace" ;;
    *'get configmap chronoverse-platform-services '*)
      [[ "$*" == *data.mode* && "$*" == *data.services* ]] || die "incomplete profile read"
      printf '%s' "$stored" ;;
    *'get deployment,daemonset,job '*) return 0 ;;
    *'get configmap/kafka-connection-config '*|*'get statefulset/'*|*'get deployment/lgtm '*)
      if [[ -n "$remaining" && " $* " == *" $remaining "* ]]; then echo "$remaining"; fi ;;
    *'get service/redis '*)
      echo '{"spec":{"selector":{"app.kubernetes.io/name":"redis","chronoverse.io/platform-service":"redis"},"ports":[{"protocol":"TCP","port":6379,"targetPort":'"$target"'}]}}' ;;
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
ready=false
reject_profile "requires ready endpoints"
PLATFORM_SERVICES=""
for stored in production:redis local:bundled :bundled; do
  reject_profile "installed profile"
done
stored=production:bundled
check_platform_services
MODE=local
reject_profile "installed profile"
MODE=production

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
      jq -n --arg id "$id" '{items:[{
        metadata:{ownerReferences:[{controller:true,uid:"ds"}]},spec:{nodeName:"node"},
        status:{containerStatuses:[{name:"runtime-agent",containerID:$id,ready:true}]}
      }]}' ;;
    *) die "unexpected request $*" ;;
  esac
}
scenario=retry
tick=0
wait_for_runtime_nodes
[[ $tick == 6 ]] || die "unexpected readiness at tick $tick"
scenario=stale
tick=0
if (wait_for_runtime_nodes) 2>/dev/null; then die "accepted stale generation"; fi
