"""User-facing Kafka and Nacos checks for the private package lifecycle cluster."""
import hashlib
import io
import json
import re
import subprocess
import time
import zipfile
from urllib.parse import urlencode

from matrix_workload import kubectl, resource, workload


def wait_dependencies(case, namespace):
    """Provision the chroot in the running, dedicated ZooKeeper through its client Service."""
    if case != "kafka":
        return {}
    kubectl(namespace, "rollout", "status", "sts/kafka-zk", "--timeout=300s", timeout=315)
    command = ["exec", "kafka-zk-0", "--", "zkCli.sh", "-waitforconnection", "-timeout", "10000",
               "-server", "kafka-zk:2181"]
    deadline = time.monotonic() + 120
    while True:
        try:
            try:
                result = kubectl(namespace, *command, "get", "/lifecycle")
            except RuntimeError as err:
                if "Node does not exist" not in str(err) and "NoNode" not in str(err):
                    raise
                kubectl(namespace, *command, "create", "/lifecycle", "opensaola")
                result = kubectl(namespace, *command, "get", "/lifecycle")
            if "opensaola" not in result.splitlines():
                raise RuntimeError("Unexpected data in ZooKeeper chroot /lifecycle")
            return {"service": "kafka-zk:2181", "chroot": "/lifecycle", "readback": "opensaola"}
        except RuntimeError as err:
            # A timed-out create can have succeeded. Always check the path by
            # reading it again before deciding whether it still needs creation.
            transient = ("connectionloss", "sessionexpired", "timed out", "timeout", "already exists", "nodeexists")
            if time.monotonic() >= deadline or not any(reason in str(err).lower() for reason in transient):
                raise
            time.sleep(2)


def configuration(case, namespace, instance, key):
    """Change the MID's CPU limit through its advertised resource field, then verify the actual rollout."""
    before = workload(case, namespace, instance, cpu="1")
    patch = {"spec": {"necessary": {"resource": {case: {"limits": {"cpu": "2"}}}}}}
    kubectl(namespace, "patch", "mid", instance, "--type=merge", "--patch-file=/dev/stdin",
            stdin=json.dumps(patch))
    after = workload(case, namespace, instance, cpu="2")
    primary = resource(namespace, "kafkacluster" if case == "kafka" else "nacos.nacos.io", instance)
    spec = primary["spec"]
    primary_cpu = (spec["limits"] if case == "kafka" else spec["resources"]["limits"])["cpu"]
    if str(primary_cpu) != "2":
        raise RuntimeError(f"Expected {primary['kind']} CPU limit 2, observed {primary_cpu}")
    return {"field": f"spec.necessary.resource.{case}.limits.cpu", "before": "1", "after": "2",
            "primary": primary["kind"], "readyBefore": len(before),
            "readyAfter": [p["metadata"]["name"] for p in after]}


def kafka_probe(namespace, instance, key, operation, pod):
    """Create one replicated topic, then read its acknowledged first record at offset zero on every revisit."""
    init = next(c for c in pod["spec"]["initContainers"] if c["name"] == "init")
    env = {v["name"]: v.get("value") for v in init["env"]}
    client = ("security.protocol=SASL_PLAINTEXT\nsasl.mechanism=SCRAM-SHA-256\n"
              "sasl.jaas.config=org.apache.kafka.common.security.scram.ScramLoginModule required "
              f"username={json.dumps(env['BrokerUser'])} password={json.dumps(env['BrokerPwd'])};\n")
    endpoint = instance + "-headless-svc:9092"
    topic = "lifecycle-" + key
    script = r"""
set -euo pipefail
umask 077
client=$(mktemp)
trap 'rm -f "$client"' EXIT
cat >"$client"
unset KAFKA_OPTS JMX_PORT
export KAFKA_HEAP_OPTS='-Xms64m -Xmx192m'
cd /opt/kafka/bin
if [[ "$4" = seed ]]; then
  until_time=$((SECONDS + 90))
  while true; do
    brokers=$(./kafka-broker-api-versions.sh --bootstrap-server "$1" --command-config "$client")
    if [[ $(grep -c '(id: [0-9]' <<<"$brokers") -ge 3 ]]; then break; fi
    if (( SECONDS >= until_time )); then echo 'Fewer than three registered brokers' >&2; exit 1; fi
    sleep 2
  done
  ./kafka-topics.sh --bootstrap-server "$1" --command-config "$client" --create \
    --topic "$2" --partitions 1 --replication-factor 3 --config min.insync.replicas=2
fi
# A Ready Pod can precede ISR catch-up after a rolling update.
until_time=$((SECONDS + 110))
while true; do
  description=$(./kafka-topics.sh --bootstrap-server "$1" --command-config "$client" --describe --topic "$2")
  if [[ "$description" =~ Isr:[[:space:]]*([0-9]+,[0-9]+,[0-9]+) ]]; then break; fi
  if (( SECONDS >= until_time )); then echo "$description" >&2; exit 1; fi
  sleep 2
done
printf '%s\n' "$description"
if [[ "$4" = seed ]]; then
  printf '%s\n' "$3" | ./kafka-console-producer.sh --bootstrap-server "$1" --producer.config "$client" \
    --producer-property acks=all --topic "$2"
fi
./kafka-console-consumer.sh --bootstrap-server "$1" --consumer.config "$client" --topic "$2" \
  --partition 0 --offset 0 --max-messages 1 --timeout-ms 30000
"""
    output = kubectl(namespace, "exec", "-i", pod["metadata"]["name"], "-c", "broker", "--",
                     "bash", "-c", script, "_", endpoint, topic, key, operation, stdin=client, timeout=240)
    isr = re.search(r"\bIsr:\s*([0-9,]+)", output)
    if key not in output.splitlines() or not isr or len(set(isr[1].split(","))) != 3:
        raise RuntimeError(f"Expected three in-sync replicas and message {key!r} at {topic}[0] offset 0")
    return {"service": endpoint, "topic": topic, "partition": 0, "offset": 0,
            "message": key, "inSyncReplicaIDs": isr[1].split(",")}


def nacos_probe(namespace, instance, key, operation, pod):
    """Publish and register through the 2.5.1 client Service, then verify both persistent records."""
    endpoint = f"http://{instance}:8848/nacos/v1"
    group = "OPENSAOLA_LIFECYCLE"
    service_name = "lifecycle-" + key
    config_params = {"dataId": service_name + ".properties", "group": group}
    naming_params = {"serviceName": service_name, "groupName": group}
    content = "lifecycle.value=" + key
    # Register a reachable endpoint from this disposable namespace.
    address = resource(namespace, "service", instance)["spec"]["clusterIP"]

    def request(method, path, fields):
        url = endpoint + path
        args = ["curl", "--silent", "--show-error", "--max-time", "10", "-w", "\n%{http_code}"]
        if method in ("GET", "DELETE"):
            if method == "GET":
                args += ["--retry", "3", "--retry-connrefused"]
            else:
                args += ["-X", method]
            url += "?" + urlencode(fields)
        else:
            args += ["-X", method, "--data", urlencode(fields)]
        output = kubectl(namespace, "exec", pod["metadata"]["name"], "-c", "nacos", "--", *args, url)
        body, code = output.rsplit("\n", 1)
        return int(code), body

    archive_evidence = {}
    if operation == "seed":
        code, _ = request("GET", "/cs/configs", config_params)
        if code != 404:
            raise RuntimeError(f"Expected HTTP 404 before publishing {service_name}, received {code}")
        result = request("POST", "/cs/configs", {**config_params, "content": content, "type": "text"})
        if result != (200, "true"):
            raise RuntimeError(f"Nacos config publication failed: {result}")
        result = request("POST", "/ns/instance", {**naming_params, "ip": address, "port": 8848,
                                                  "ephemeral": "false", "metadata": json.dumps({"run": key})})
        if result != (200, "ok"):
            raise RuntimeError(f"Nacos persistent service registration failed: {result}")
    elif operation == "recover":
        if request("GET", "/cs/configs", config_params) != (200, content):
            raise RuntimeError("Nacos backup source does not contain the seeded configuration")
        code, body = request("GET", "/cs/configs", dict(config_params, search="accurate", pageNo=1, pageSize=10))
        matches = [c for c in json.loads(body).get("pageItems", []) if c["dataId"] == config_params["dataId"]
                   and c["group"] == group] if code == 200 else []
        if len(matches) != 1 or not matches[0].get("id"):
            raise RuntimeError(f"Could not select the seeded dataId for export (HTTP {code}, matches {len(matches)})")
        # The console exports the IDs of the rows selected in its search results.
        url = endpoint + "/cs/configs?"
        client = ["kubectl", "-n", namespace, "exec", "-i", pod["metadata"]["name"], "-c", "nacos", "--",
                  "curl", "--silent", "--show-error", "--max-time", "30", "-w", "\n%{http_code}"]
        def transfer(args, payload=None):
            result = subprocess.run([*client, *args], input=payload, stdin=subprocess.DEVNULL if payload is None else None,
                                    stdout=subprocess.PIPE, check=True, timeout=45)
            body, code = result.stdout.rsplit(b"\n", 1)
            if code != b"200":
                raise RuntimeError(f"Nacos ZIP API returned HTTP {code.decode()}: {body[:400].decode(errors='replace')}")
            return body
        archive = transfer([url + urlencode(dict(config_params, exportV2="true", ids=matches[0]["id"]))])
        with zipfile.ZipFile(io.BytesIO(archive)) as bundle:
            entries = [name for name in bundle.namelist() if name.rsplit("/", 1)[-1] == config_params["dataId"]]
            if len(entries) != 1 or bundle.read(entries[0]) != content.encode():
                raise RuntimeError("Exported ZIP does not contain exactly one copy of the original dataId and value")
        if request("DELETE", "/cs/configs", config_params) != (200, "true"):
            raise RuntimeError("Nacos did not acknowledge configuration deletion")
        deadline = time.monotonic() + 60
        while request("GET", "/cs/configs", config_params)[0] != 404:
            if time.monotonic() >= deadline:
                raise RuntimeError("Deleted dataId is still readable before ZIP import")
            time.sleep(1)
        body = transfer(["-F", "file=@-;filename=backup.zip;type=application/zip", url + "import=true&policy=ABORT"], archive)
        restored = json.loads(body)
        if restored.get("data", {}).get("succCount") != 1:
            raise RuntimeError(f"Nacos ZIP import did not restore one configuration: {restored}")
        archive_evidence = {"method": "Nacos config exportV2 and ZIP import", "sha256": hashlib.sha256(archive).hexdigest(),
                            "selectedID": matches[0]["id"], "zipEntry": entries[0], "missingBeforeRestore": True, "imported": 1}
    deadline = time.monotonic() + 60
    while time.monotonic() < deadline:
        config = request("GET", "/cs/configs", config_params)
        code, body = request("GET", "/ns/instance/list", {**naming_params, "healthyOnly": "false"})
        hosts = json.loads(body)["hosts"] if code == 200 else []
        if config == (200, content) and any(
                h["ip"] == address and h["port"] == 8848 and h.get("metadata", {}).get("run") == key for h in hosts):
            return {**archive_evidence, "service": f"{instance}:8848", **config_params, "content": content,
                    "registeredService": service_name, "discoveredAddress": f"{address}:8848"}
        time.sleep(2)
    raise RuntimeError(f"Nacos did not return config {config_params['dataId']} and registration {service_name}; "
                       f"last config HTTP {config[0]}, discovery HTTP {code}, hosts {len(hosts)}")


def probe(case, namespace, instance, key, operation):
    if case not in ("kafka", "nacos") or operation not in ("seed", "verify", "recover") or (operation == "recover" and case != "nacos"):
        raise ValueError(f"Unknown lifecycle probe: {case} {operation}")
    pods = workload(case, namespace, instance)
    fn = kafka_probe if case == "kafka" else nacos_probe
    result = fn(namespace, instance, key, operation, pods[0])
    if case == "kafka":
        mid = resource(namespace, "mid", instance)
        selected = mid["spec"]["operatorBaseline"]
        mob = resource(namespace, "middlewareoperatorbaseline", selected["name"])
        gvk, = (g for g in mob["spec"]["gvks"] if g["name"] == selected["gvkName"])
        active = any(ref.get("kind") == "MiddlewarePackage" and ref.get("controller")
                     and ref["name"] == mid["metadata"]["labels"]["middleware.cn/packagename"]
                     for ref in mob["metadata"].get("ownerReferences", []))
        if active and gvk.get("statusRules"):
            # The target MOB counts only brokers. The manager and exporter also
            # appear in Conditions but do not contribute to the user's replica count.
            deadline = time.monotonic() + 90
            while True:
                primary = resource(namespace, "kafkacluster", instance)
                conditions = primary.get("status", {}).get("Conditions") or []
                roles = [c["type"] for c in conditions if c.get("type") in ("leader", "follower", "broker")]
                summary = resource(namespace, "mid", instance)["status"].get("customResources", {})
                if len(roles) == summary.get("replicas") == len(pods):
                    result.update(brokerConditions=roles, projectedReplicas=summary["replicas"])
                    break
                if time.monotonic() >= deadline:
                    raise RuntimeError(f"Expected {len(pods)} brokers in Kafka conditions and MID replicas; "
                                       f"observed {roles} and {summary.get('replicas')}")
                time.sleep(2)
    return result
