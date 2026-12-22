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

kubectl_cmd() {
  case "$3 $4" in
    'get configmap'|'get deployment,daemonset,job') return 0 ;;
    'get configmap/kafka-connection-config')
      if [[ "$*" == *statefulset/redis* ]]; then echo "$remaining"; fi ;;
    'get service/redis')
      echo '{"spec":{"selector":{"app.kubernetes.io/name":"redis","chronoverse.io/platform-service":"redis"},"ports":[{"protocol":"TCP","port":6379,"targetPort":'"$target"'}]}}' ;;
    'create configmap') return 0 ;;
    *) die "unexpected request $*" ;;
  esac
}
remaining=statefulset/redis
target=6379
if (check_platform_services) 2>/dev/null; then die "accepted orphaned Redis"; fi
remaining=""
check_platform_services
for target in 16379 '"redis"'; do
  if (check_platform_services) 2>/dev/null; then die "accepted unverified target $target"; fi
done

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
