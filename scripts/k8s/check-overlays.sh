#!/usr/bin/env bash
set -euo pipefail

for mode in local production; do
  rendered=$(kubectl kustomize "infra/k8s/overlays/$mode")
  echo "Checking $mode ClickHouse probes and single-node Kafka controller"
  awk '
    /^kind:/ { kind=$2; name="" }
    /^  name:/ { name=$2 }
    kind=="StatefulSet" && name=="clickhouse" {
      if ($2=="/usr/bin/clickhouse-client") clients++
      if ($2=="--config-file=/etc/clickhouse-server/probe-client.xml") configs++
      if ($NF=="/etc/clickhouse-server/probe-client.xml") mounts++
      if ($2=="--secure") tls++
      if ($2=="--query=SELECT" && $3=="1") queries++
    }
    name=="kafka" && /9093/ {
      if (kind!="StatefulSet" || !/127\.0\.0\.1:9093/) exit 1
      if (/1@127/) voter++
      if (/CONTROLLER:\/\/127/) listener++
    }
    END { if (clients!=2 || configs!=2 || mounts!=1 || tls!=2 || queries!=2 || voter!=1 || listener!=1) exit 1 }
  ' <<<"$rendered"
done
