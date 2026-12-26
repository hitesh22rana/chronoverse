require "fileutils"
require "open3"
require "tmpdir"
require "yaml"

def render(path)
  yaml, status = Open3.capture2("kubectl", "kustomize", path)
  abort "Could not render #{path}" unless status.success?
  yaml.split(/^---$/).map { |doc| YAML.safe_load(doc) }.compact
end

def resources(objects, kind)
  objects.select { |r| r["kind"] == kind }.to_h { |r| [r.dig("metadata", "name"), r["spec"]] }
end

services = %w[postgres redis clickhouse meilisearch kafka lgtm]
Dir.mktmpdir(".k8s-check.") do |dir|
  FileUtils.cp_r("infra/k8s", "#{dir}/k8s")
  (services.map { |name| [name] } + [services]).each do |selected|
    puts "Checking platform services #{selected.join(", ")}"
    File.write("#{dir}/kustomization.yaml", YAML.dump({
      "resources" => ["k8s/overlays/production"],
      "components" => selected.map { |name| "k8s/platform/#{name}/component" }
    }))
    app = render(dir)
    bundled = services - selected
    stores = (bundled - ["lgtm"]).sort
    abort "Unexpected datastore workload" unless resources(app, "StatefulSet").keys.sort == stores
    abort "Unexpected datastore PVC" unless resources(app, "PersistentVolumeClaim").keys.sort == stores.map { |s| "#{s}-pvc" }
    deployments = resources(app, "Deployment")
    abort "Unexpected LGTM deployment" unless deployments.key?("lgtm") == bundled.include?("lgtm")
    services.each do |name|
      endpoint = name == "postgres" ? "postgres-primary" : name
      abort "Unexpected #{endpoint} Service" unless resources(app, "Service").key?(endpoint) == bundled.include?(name)
    end
    abort "Unexpected Kafka topic Job" unless resources(app, "Job").key?("init-kafka-topics") == bundled.include?("kafka")
    next unless selected.include?("kafka")

    config = app.find { |r| r.dig("metadata", "name") == "kafka-connection-config" }.fetch("data")
    address = "events-kafka-bootstrap.chronoverse-kafka.svc:9094"
    abort "Kafka seed mismatch" unless config["KAFKA_BROKERS"] == address
    deployments.each do |name, spec|
      pod = spec.dig("template", "spec")
      client = pod["containers"].first
      next unless client.fetch("envFrom", []).any? { |e| e.dig("configMapRef", "name") == "kafka-connection-config" }
      volume = pod["volumes"].find { |v| v.dig("secret", "secretName") == "events-client" }
      abort "Missing TLS mount on #{name}" unless volume && client["volumeMounts"].any? { |m|
        m["name"] == volume["name"] && m["mountPath"] == "/kafka-client" && m["readOnly"]
      }
    end
    refs = resources(app, "TriggerAuthentication").fetch("kafka-tls-auth").fetch("secretTargetRef")
    abort "KEDA client mismatch" unless refs.map { |r| r["name"] }.uniq == ["events-client"]
    scalers = resources(app, "ScaledObject").values
    abort "Missing Kafka scalers" unless scalers.size == 4
    %w[single ha].each do |profile|
      cluster = render("infra/k8s/platform/kafka/#{profile}")
      replicas = profile == "single" ? 1 : 3
      pools = resources(cluster, "KafkaNodePool").values
      %w[controller broker].each do |role|
        count = pools.select { |p| p["roles"].include?(role) }.sum { |p| p["replicas"] }
        abort "Wrong #{profile} #{role} count" unless count == replicas
      end
      topics = resources(cluster, "KafkaTopic").values
      kafka = resources(cluster, "Kafka").fetch("events")
      auth = resources(cluster, "KafkaUser").fetch("events-client").fetch("authorization")
      abort "Expected simple authorization" unless kafka.dig("kafka", "authorization", "type") == "simple" && auth["type"] == "simple"
      expected = [[{"type" => "cluster"}, ["IdempotentWrite"]]]
      pools.each do |pool|
        %w[requests limits].each do |key|
          %w[cpu memory].each { |unit| pool.fetch("resources").fetch(key).fetch(unit) }
        end
      end
      if profile == "ha"
        broker = pools.find { |pool| pool["roles"].include?("broker") }
        capacity = kafka.fetch("cruiseControl").fetch("brokerCapacity")
        abort "Broker CPU capacity mismatch" unless capacity.fetch("cpu") == broker.dig("resources", "limits", "cpu")
      end
      scalers.each do |s|
        trigger = s["triggers"].first["metadata"]
        abort "KEDA bootstrap mismatch" unless trigger["bootstrapServers"] == address
        expected << [{"type" => "topic", "name" => trigger.fetch("topic"), "patternType" => "literal"}, %w[Read Write Describe]]
        expected << [{"type" => "group", "name" => trigger.fetch("consumerGroup"), "patternType" => "literal"}, %w[Read Describe]]
        topic = topics.find { |t| t["topicName"] == trigger["topic"] }
        abort "Topic mismatch for #{trigger["topic"]}" unless topic && topic["replicas"] == replicas &&
          topic["partitions"] >= s["maxReplicaCount"]
      end
      actual = auth.fetch("acls").map { |rule| [rule.fetch("resource"), rule.fetch("operations")] }
      abort "Unexpected Kafka permissions" unless actual.size == expected.size && (expected - actual).empty?
    end
  end
end
