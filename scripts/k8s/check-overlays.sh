#!/usr/bin/env bash
set -euo pipefail

for mode in local production; do
  echo "Checking $mode ClickHouse probes and single-node Kafka controller"
  kubectl kustomize "infra/k8s/overlays/$mode" | ruby -ryaml -e '
    resources = STDIN.read.split(/^---$/).map { |doc| YAML.safe_load(doc) }.compact
    # Setup uses this label to recognize surviving application workloads
    # when the profile record is missing. Local certificate jobs and LGTM
    # are checked by name.
    resources.each do |r|
      next unless %w[Deployment DaemonSet Job].include?(r["kind"])
      name = r.dig("metadata", "name")
      next if %w[lgtm init-certs init-service-certs init-keda-secrets].include?(name)
      abort "Missing profile recovery label on #{name}" unless r.dig("metadata", "labels", "app.kubernetes.io/part-of") == "chronoverse"
    end
    specs = resources.to_h { |r| [[r["kind"], r.dig("metadata", "name")], r["spec"]] }
    pod = specs.fetch(["StatefulSet", "clickhouse"]).dig("template", "spec")
    client = pod.fetch("containers").find { |c| c["name"] == "clickhouse" }
    config = "/etc/clickhouse-server/probe-client.xml"
    mount = client.fetch("volumeMounts").find { |m| m["mountPath"] == config }
    abort "Missing read-only probe configuration" unless mount && mount["readOnly"] && mount["subPath"] == "config.xml"
    init = pod.fetch("initContainers").find { |c| c["name"] == "prepare-clickhouse-tls" }
    abort "Probe volume mismatch" unless init.fetch("volumeMounts").any? { |m|
      m["mountPath"] == "/clickhouse-client" && m["name"] == mount["name"]
    }
    xml = init.fetch("command").last[/cat > \/clickhouse-client\/config.xml <<EOF(.*?)\nEOF/m, 1]
    abort "Missing probe credentials" unless xml && xml.include?("<user>${CLICKHOUSE_USERNAME}</user>") &&
      xml.include?("<password>${password}</password>") && xml.include?("<verificationMode>strict</verificationMode>")
    %w[livenessProbe readinessProbe].each do |probe|
      command = client.dig(probe, "exec", "command")
      abort "Invalid ClickHouse #{probe}: expected direct TLS query" unless command == [
        "/usr/bin/clickhouse-client", "--config-file=#{config}", "--secure",
        "--host=127.0.0.1", "--port=9440", "--query=SELECT 1"
      ]
    end

    broker = specs.fetch(["StatefulSet", "kafka"]).dig("template", "spec", "containers").find { |c| c["name"] == "kafka" }
    env = broker.fetch("env").to_h { |e| [e["name"], e["value"]] }
    abort "Invalid Kafka voter" unless env["KAFKA_CONTROLLER_QUORUM_VOTERS"] == "1@127.0.0.1:9093"
    abort "Invalid Kafka listeners" unless env.fetch("KAFKA_LISTENERS").split(",").sort ==
      ["CONTROLLER://127.0.0.1:9093", "SSL://0.0.0.0:9094"]
    ports = specs.fetch(["Service", "kafka"]).fetch("ports")
    abort "Expected only the Kafka TLS broker" unless ports.map { |p| [p["port"], p["targetPort"]] } == [[9094, "kafka"]]
  '
done
ruby scripts/k8s/check-platform.rb
bash scripts/k8s/check-setup.sh
