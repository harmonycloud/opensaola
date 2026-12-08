"""Stage prerequisites shared by the original package regressions."""
import json
import subprocess
import time


def available_at_generation(obj, applied):
    status = obj.get("status", {})
    generation = obj.get("metadata", {}).get("generation")
    if generation is None or status.get("observedGeneration") != generation or status.get("state") != "Available":
        return False
    succeeded = {c["type"] for c in status.get("conditions", [])
                 if c.get("status") == "True" and c.get("observedGeneration") == generation}
    return {"Checked", applied} <= succeeded


def apply_dependencies(namespace, manifest):
    kubectl = ["kubectl", "-n", namespace]
    names = subprocess.check_output([*kubectl, "apply", "-f", str(manifest), "-o", "name"],
                                    text=True, timeout=120).splitlines()
    for name in names:
        kind = name.partition("/")[0]
        if kind in ("deployment.apps", "statefulset.apps", "daemonset.apps"):
            subprocess.run([*kubectl, "rollout", "status", name, "--timeout=5m"], check=True, timeout=315)
        elif kind == "pod":
            subprocess.run([*kubectl, "wait", "--for=condition=Ready", name, "--timeout=5m"],
                           check=True, timeout=315)


def kubectl(namespace, *args, stdin=None, timeout=90):
    cmd = ["kubectl", "-n", namespace, *args]
    # API reads can briefly lose a connection during a local rollout. Retry only
    # idempotent GETs with a transport diagnostic; never repeat a mutation or exec.
    for attempt in range(3):
        result = subprocess.run(cmd, input=stdin, text=True, capture_output=True, timeout=timeout)
        transient = any(message in result.stderr.lower() for message in
                        ("tls handshake timeout", "connection reset by peer", "unexpected eof",
                         "connection refused", "i/o timeout"))
        if not (args[0] == "get" and result.returncode and transient and attempt < 2):
            break
        time.sleep(2)
    if result.returncode:
        raise RuntimeError(f"kubectl {args[0]} in {namespace} exited {result.returncode}: "
                           + (result.stderr or result.stdout).strip()[-2000:])
    return result.stdout.rstrip("\r\n")


def resource(namespace, kind, name):
    raw = kubectl(namespace, "get", kind, name, "--ignore-not-found", "-o", "json")
    return json.loads(raw) if raw else {}


# Primary resource, data container and number of data replicas in each test baseline.
DATA_WORKLOADS = {
    "redis": ("redisclusters.redis.middleware.hc.cn", "redis-cluster", 2),
    "postgresql": ("postgresqls.acid.zalan.do", "postgres", 2),
    "mysql": ("mysqlclusters.mysql.middleware.harmonycloud.cn", "mysql", 2),
    "kafka": ("kafkacluster", "broker", 3),
    "nacos": ("nacos.nacos.io", "nacos", 1),
}


def data_resources(case, spec):
    if case == "kafka":
        return spec
    if case == "redis":
        return spec["pod"][0]["resources"]
    if case == "mysql":
        return spec["statefulset"]["resources"]
    return spec["resources"]


def workload(case, namespace, instance, cpu=None):
    """Wait for the package's data replicas, including the actual serving Pods after a rollout."""
    kind, container_name, replicas = DATA_WORKLOADS[case]
    sts_name = instance + "-broker" if case == "kafka" else instance
    deadline = time.monotonic() + (1200 if case == "kafka" else 600)
    last = {}
    while time.monotonic() < deadline:
        sts = resource(namespace, "sts", sts_name)
        spec, status = sts.get("spec", {}), sts.get("status", {})
        last = {k: status.get(k) for k in ("observedGeneration", "readyReplicas", "updatedReplicas", "updateRevision")}
        if (spec.get("replicas") == replicas and last["readyReplicas"] == last["updatedReplicas"] == replicas
                and last["updateRevision"] and last["observedGeneration"] == sts["metadata"]["generation"]):
            desired = data_resources(case, resource(namespace, kind, instance)["spec"])
            selector = ",".join(f"{k}={v}" for k, v in spec["selector"]["matchLabels"].items())
            pods = json.loads(kubectl(namespace, "get", "pods", "-l", selector, "-o", "json"))["items"]
            live = []
            last["podCPU"] = {}
            for pod in pods:
                meta = pod["metadata"]
                if meta.get("deletionTimestamp") or not any(
                        ref["uid"] == sts["metadata"]["uid"] and ref.get("controller")
                        for ref in meta.get("ownerReferences", [])):
                    continue
                if (meta["labels"].get("controller-revision-hash") != last["updateRevision"] or not any(
                        c["type"] == "Ready" and c["status"] == "True" for c in pod["status"].get("conditions", []))):
                    continue
                container = next(c for c in pod["spec"]["containers"] if c["name"] == container_name)
                request = container["resources"]["requests"]["cpu"]
                limit = container["resources"]["limits"]["cpu"]
                last["podCPU"][meta["name"]] = [request, limit]
                if request == desired["requests"]["cpu"] and (cpu is None or limit == cpu):
                    live.append(pod)
            if len(live) == replicas:
                return sorted(live, key=lambda p: p["metadata"]["name"])
        time.sleep(2)
    raise RuntimeError(f"Waiting for {replicas} current Ready Pods of {sts_name}: {last}")
