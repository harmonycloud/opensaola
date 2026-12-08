#!/usr/bin/env python3
# Copyright 2026 The OpenSaola Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""Cross-version Kind upgrade migration runner (e.g., v1.4.0 -> HEAD)."""
import json
import os
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from contextlib import contextmanager
from pathlib import Path
from urllib.parse import urlencode

REPO_ROOT = Path(__file__).resolve().parents[1]
OPS_NS = "operator"
DATA_NS = "saola-data"
APP_NS = "migration-app"
PREFIX = "middleware.cn/"
KUBECTL_IMAGE = "ghcr.io/harmonycloud/kubectl:v1.30.14"


def run(*cmd, timeout=360, input_text=None):
    res = subprocess.run(cmd, input=input_text, text=True, capture_output=True, timeout=timeout)
    if res.returncode != 0:
        raise RuntimeError(
            f"cmd {' '.join(map(str, cmd))} failed (exit {res.returncode}):\n"
            f"stdout: {res.stdout.strip()}\nstderr: {res.stderr.strip()}"
        )
    return res.stdout.strip()


def run_expect_fail(*cmd, input_text=None, timeout=120):
    res = subprocess.run(cmd, input=input_text, text=True, capture_output=True, timeout=timeout)
    combined = "\n".join(part for part in (res.stdout.strip(), res.stderr.strip()) if part)
    if res.returncode == 0:
        raise RuntimeError(f"Expected command to fail, but it exited 0: {' '.join(map(str, cmd))}\n{combined}")
    return combined


def kubectl(ns, *args, input_text=None, timeout=120):
    cmd = ["kubectl"]
    if ns:
        cmd += ["-n", ns]
    cmd += list(args)
    return run(*cmd, input_text=input_text, timeout=timeout)


def get(kind, name, ns=APP_NS):
    cmd = ["kubectl"]
    if ns:
        cmd += ["-n", ns]
    cmd += ["get", kind, name, "-o", "json", "--ignore-not-found"]
    out = run(*cmd)
    return json.loads(out) if out else None


def items(kind, ns=APP_NS, label_selector=None):
    cmd = ["kubectl"]
    if ns:
        cmd += ["-n", ns]
    cmd += ["get", kind, "-o", "json"]
    if label_selector:
        cmd += ["-l", label_selector]
    return json.loads(run(*cmd))["items"]


def uid(obj):
    return (obj or {}).get("metadata", {}).get("uid")


def owned(obj, owner):
    return any(
        ref.get("uid") == uid(owner) and ref.get("controller")
        for ref in (obj or {}).get("metadata", {}).get("ownerReferences", [])
    )


def annotations(obj):
    return (obj or {}).get("metadata", {}).get("annotations", {})


def condition(obj, name):
    return next((c for c in (obj or {}).get("status", {}).get("conditions", []) if c.get("type") == name), {})


def check(ok, msg):
    if not ok:
        raise RuntimeError(msg)


def wait(desc, observe, timeout=420):
    deadline = time.monotonic() + timeout
    while True:
        val = observe()
        if val:
            return val
        if time.monotonic() >= deadline:
            raise RuntimeError(f"Timed out waiting for {desc}")
        time.sleep(2)


def available_at_generation(obj, *required_conditions):
    if not obj:
        return False
    gen = obj["metadata"]["generation"]
    st = obj.get("status", {})
    if st.get("observedGeneration") != gen or st.get("state") != "Available":
        return False
    for cond_name in ("Checked", *required_conditions):
        c = condition(obj, cond_name)
        if c.get("status") != "True" or c.get("observedGeneration") != gen:
            return False
    return True


def checked_package(kind, name):
    def observe():
        obj = get(kind, name, ns=None)
        if not obj:
            return None
        gen = obj["metadata"]["generation"]
        st = obj.get("status", {})
        if st.get("observedGeneration") != gen:
            return None
        if kind != "mp" and st.get("state") != "Available":
            return None
        c = condition(obj, "Checked")
        if c.get("status") == "True" and c.get("observedGeneration") == gen:
            return obj

    return wait(f"{kind}/{name} Checked", observe, timeout=240)


def export_git_revision(repo: Path, ref: str, dest: Path):
    commit = run("git", "-C", str(repo), "rev-parse", "--verify", ref + "^{commit}")
    dest.mkdir(parents=True, exist_ok=True)
    archive = dest.parent / f"{dest.name}.tar"
    subprocess.run(["git", "-C", str(repo), "archive", "-o", str(archive), commit], check=True)
    subprocess.run(["tar", "-xf", str(archive), "-C", str(dest)], check=True)
    archive.unlink()
    return commit


def http_req(port: int, method: str, path: str, body=None, headers=None):
    data = json.dumps(body).encode() if body is not None else None
    hdrs = {"Content-Type": "application/json"}
    if headers:
        hdrs.update(headers)
    req = urllib.request.Request(f"http://127.0.0.1:{port}{path}", data=data, headers=hdrs, method=method)
    try:
        with urllib.request.urlopen(req, timeout=15) as resp:
            raw = resp.read().decode()
            try:
                return resp.status, json.loads(raw) if raw else {}
            except json.JSONDecodeError:
                return resp.status, raw
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode()


@contextmanager
def qdrant_port_forward(svc_name: str, ns: str = APP_NS):
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    proc = subprocess.Popen(
        ["kubectl", "-n", ns, "port-forward", f"svc/{svc_name}", f"{port}:6333"],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        text=True,
    )
    try:
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            try:
                st, _ = http_req(port, "GET", "/readyz")
                if st in (200, 401, 403):
                    break
            except Exception:
                pass
            time.sleep(0.5)
        else:
            proc.terminate()
            try:
                _, err_out = proc.communicate(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
                _, err_out = proc.communicate()
            raise RuntimeError(f"port-forward to {svc_name} failed: {err_out}")
        yield port
    finally:
        proc.terminate()
        proc.wait(timeout=5)


def wait_sts_ready(sts_name: str, expected_replicas: int = 1, ns: str = APP_NS):
    def observe():
        sts = get("sts", sts_name, ns=ns)
        if not sts:
            return None
        spec, st = sts.get("spec", {}), sts.get("status", {})
        rev = st.get("updateRevision")
        if (
            spec.get("replicas") != expected_replicas
            or st.get("observedGeneration") != sts["metadata"]["generation"]
            or st.get("readyReplicas") != expected_replicas
            or st.get("updatedReplicas") != expected_replicas
            or not rev
        ):
            return None
        selector = ",".join(f"{k}={v}" for k, v in spec.get("selector", {}).get("matchLabels", {}).items())
        if not selector:
            return None
        pods = items("pod", ns=ns, label_selector=selector)
        live = [
            p
            for p in pods
            if not p["metadata"].get("deletionTimestamp")
            and owned(p, sts)
            and p["metadata"].get("labels", {}).get("controller-revision-hash") == rev
            and any(c.get("type") == "Ready" and c.get("status") == "True" for c in p.get("status", {}).get("conditions", []))
        ]
        if len(live) == expected_replicas:
            return sts, sorted(live, key=lambda p: p["metadata"]["name"])
        return None

    return wait(f"StatefulSet {sts_name} ({expected_replicas} Ready pods)", observe, timeout=480)


def qdrant_manifest(name: str, api_key: str):
    return {
        "apiVersion": "middleware.cn/v1",
        "kind": "Middleware",
        "metadata": {"name": name, "namespace": APP_NS},
        "spec": {
            "baseline": "qdrant-standard",
            "necessary": {
                "version": "v1.20.0",
                "repository": "qdrant",
                "serviceType": "ClusterIP",
                "apiKey": api_key,
                "readOnlyApiKey": "",
                "config": "cluster:\n  enabled: true\n  p2p:\n    port: 6335\n    enable_tls: false\n  consensus:\n    tick_period_ms: 100\nservice:\n  enable_tls: false\n",
                "useUnprivilegedImage": False,
                "metricsEnabled": False,
                "snapshotPersistence": False,
                "snapshotRestoration": {
                    "enabled": False,
                    "pvcName": "snapshots-pvc",
                    "mountPath": "/qdrant/snapshot-restoration",
                    "snapshots": "[]",
                },
                "resource": {
                    "qdrant": {
                        "replicas": 1,
                        "requests": {"cpu": "100m", "memory": "256Mi"},
                        "limits": {"cpu": "500m", "memory": "512Mi"},
                        "volume": {"size": "1Gi", "storageClass": "standard"},
                        "snapshotVolume": {"size": "1Gi", "storageClass": "standard"},
                    }
                },
            },
        },
    }


def nacos_request(pod_name: str, instance_svc: str, method: str, path: str, fields: dict):
    endpoint = f"http://{instance_svc}:8848/nacos/v1"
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
    out = kubectl(APP_NS, "exec", pod_name, "-c", "nacos", "--", *args, url)
    body, code = out.rsplit("\n", 1)
    return int(code), body


def wait_nacos_config(pod_name: str, instance_svc: str, data_id: str, group: str, expected_content: str, timeout: int = 60):
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        try:
            code, body = nacos_request(pod_name, instance_svc, "GET", "/cs/configs", {"dataId": data_id, "group": group})
            last = (code, body)
            if (code, body) == (200, expected_content):
                return
        except RuntimeError as err:
            last = str(err)
        time.sleep(2)
    raise RuntimeError(f"Timed out waiting for Nacos config {group}/{data_id}={expected_content!r}: last={last!r}")


def seed_qdrant(svc_name: str, collection: str, payload_from: str, api_key: str = ""):
    hdrs = {"api-key": api_key} if api_key else None
    with qdrant_port_forward(svc_name) as port:
        st, res = http_req(port, "PUT", f"/collections/{collection}", {"vectors": {"size": 4, "distance": "Cosine"}}, headers=hdrs)
        check(st == 200, f"create collection {collection} failed ({st}): {res}")
        st, res = http_req(
            port,
            "PUT",
            f"/collections/{collection}/points?wait=true",
            {"points": [{"id": 1, "vector": [0.1, 0.2, 0.3, 0.4], "payload": {"from": payload_from}}]},
            headers=hdrs,
        )
        check(st == 200, f"upsert {collection} failed ({st}): {res}")
        st, res = http_req(
            port,
            "POST",
            f"/collections/{collection}/points/search",
            {"vector": [0.1, 0.2, 0.3, 0.4], "limit": 1, "with_payload": True},
            headers=hdrs,
        )
        check(st == 200 and res["result"][0]["payload"]["from"] == payload_from, f"search {collection} failed ({st}): {res}")
        return res["result"][0]


def verify_qdrant(svc_name: str, collection: str, expected_from: str, api_key: str = ""):
    hdrs = {"api-key": api_key} if api_key else None
    with qdrant_port_forward(svc_name) as port:
        st, res = http_req(
            port,
            "POST",
            f"/collections/{collection}/points/search",
            {"vector": [0.1, 0.2, 0.3, 0.4], "limit": 1, "with_payload": True},
            headers=hdrs,
        )
        check(st == 200 and res["result"][0]["payload"]["from"] == expected_from, f"verify {collection} failed ({st}): {res}")
        return res["result"][0]


def find_secrets_owned_by_prefix(owner_obj, name_prefix: str):
    return [
        s for s in items("secret", ns=APP_NS)
        if s["metadata"]["name"].startswith(name_prefix) and owned(s, owner_obj)
    ]


def ensure_image_loaded(cluster: str, image: str):
    inspect = subprocess.run(["docker", "image", "inspect", image], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    if inspect.returncode != 0:
        pull = subprocess.run(["docker", "pull", image])
        if pull.returncode != 0:
            print(f"BLOCKED: Image is unavailable: {image}", file=sys.stderr)
            raise SystemExit(77)
    run("bash", str(REPO_ROOT / "hack/load-test-kind-image.sh"), cluster, image)


class MigrationRunner:
    def __init__(self, report_path: Path, stage_dir: Path):
        self.report_path = report_path
        self.stage = stage_dir
        self.saola = os.environ["SAOLA_BIN"]
        self.cluster = os.environ["KIND_CLUSTER"]
        self.packages_root = Path(os.environ["MIGRATION_PACKAGES_ROOT"]).resolve()
        self.prev_version = os.environ["HELM_PREVIOUS_VERSION"]
        self.prev_tuple = tuple(int(p) for p in self.prev_version.split("."))
        self.prev_chart = os.environ.get("HELM_PREVIOUS_CHART", "")
        self.old_image = f"ghcr.io/harmonycloud/opensaola:v{self.prev_version}"
        self.head_image = os.environ["HELM_CANDIDATE_IMAGE"]
        self.head_prefix = os.environ["HELM_CANDIDATE_PREFIX"]
        self.head_tag = os.environ["HELM_CANDIDATE_TAG"]

        self.is_pre_keep_policy = self.prev_tuple < (1, 5, 1)
        self.is_pre_v2_intent = self.prev_tuple < (1, 5, 0)
        self.is_pre_overrides_secret = self.prev_tuple < (1, 6, 0)

        self.log = {
            "cluster": self.cluster,
            "sourceVersion": self.prev_version,
            "targetImage": self.head_image,
            "stages": [],
        }

    def save(self):
        self.report_path.parent.mkdir(parents=True, exist_ok=True)
        tmp = self.report_path.with_suffix(".tmp")
        tmp.write_text(json.dumps(self.log, indent=2, ensure_ascii=False) + "\n")
        tmp.replace(self.report_path)

    @contextmanager
    def step(self, name: str):
        print(f"=== MIGRATION {name} ===", flush=True)
        entry = {"stage": name, "status": "running"}
        self.log["stages"].append(entry)
        self.save()
        try:
            yield entry
        except BaseException as err:
            entry["status"] = "blocked" if isinstance(err, SystemExit) and err.code == 77 else "failed"
            entry["error"] = str(err)
            raise
        else:
            entry["status"] = "passed"
        finally:
            self.save()

    def saola_cmd(self, *args, timeout=300):
        return run(self.saola, "--pkg-namespace", DATA_NS, *args, timeout=timeout)

    def pause_mid(self, mid_name: str, primary_kind: str):
        primary_before = get(primary_kind, mid_name)
        kubectl(APP_NS, "annotate", "mid", mid_name, PREFIX + "suspend-reconcile=true", "--overwrite")

        def paused():
            mid = get("mid", mid_name)
            c = condition(mid, "ReconcilePaused")
            pause = mid.get("status", {}).get("reconcilePause", {})
            if (
                c.get("status") != "True"
                or c.get("observedGeneration") != mid["metadata"]["generation"]
                or pause.get("resourceUID") != uid(primary_before)
                or not pause.get("snapshotSecret")
            ):
                return None
            sec = get("secret", pause["snapshotSecret"])
            if sec and sec.get("immutable") and sec.get("data") and owned(sec, mid):
                return pause["snapshotSecret"]
            return None

        return wait(f"MID {mid_name} ReconcilePaused", paused, timeout=180)

    def resume_merge(self, mid_name: str, snap_secret: str):
        kubectl(APP_NS, "annotate", "mid", mid_name, PREFIX + "resume-policy=merge", "--overwrite")

        def resumed():
            mid = get("mid", mid_name)
            return (
                not condition(mid, "ReconcilePaused")
                and PREFIX + "resume-policy" not in annotations(mid)
                and PREFIX + "suspend-reconcile" not in annotations(mid)
                and not mid.get("status", {}).get("reconcilePause")
                and available_at_generation(mid, "ApplyCluster")
                and mid.get("status", {}).get("customResources", {}).get("phase") == "Running"
            )

        wait(f"MID {mid_name} resume-policy=merge", resumed, timeout=360)
        wait(f"snapshot secret {snap_secret} cleanup", lambda: not get("secret", snap_secret), timeout=180)

    def run_all(self):
        required_images = [
            self.old_image,
            self.head_image,
            KUBECTL_IMAGE,
            "qdrant/qdrant:v1.20.0",
            "harbor.middleware.com/middleware/nacos-operator:v1.6.0",
            "harbor.middleware.com/middleware/nacos:v2.5.1",
        ]
        for img in required_images:
            print(f"Loading image {img} into {self.cluster}...", flush=True)
            ensure_image_loaded(self.cluster, img)

        chart_path = self.prev_chart
        if not chart_path:
            pull = subprocess.run(
                ["helm", "pull", "oci://ghcr.io/harmonycloud/charts/opensaola", "--version", self.prev_version, "--destination", str(self.stage)]
            )
            if pull.returncode != 0:
                print(f"BLOCKED: Previous OCI chart {self.prev_version} is unavailable", file=sys.stderr)
                raise SystemExit(77)
            chart_path = str(self.stage / f"opensaola-{self.prev_version}.tgz")

        with self.step("install-previous-and-guards") as entry:
            run(
                "helm", "install", "opensaola", chart_path,
                "-n", OPS_NS, "--create-namespace",
                "--set", "replicas=1",
                "--set", f"config.dataNamespace={DATA_NS}",
                "--set", "config.createDataNamespace=true",
                "--wait", "--timeout", "3m",
            )
            dep = get("deploy", "opensaola", ns=OPS_NS)
            check(dep and dep["spec"]["template"]["spec"]["containers"][0]["image"] == self.old_image, f"Unexpected previous image: {dep}")
            data_ns = get("namespace", DATA_NS, ns=None)
            check(bool(data_ns), f"Namespace {DATA_NS} was not created")
            if self.is_pre_keep_policy:
                check(annotations(data_ns).get("helm.sh/resource-policy") is None, f"Unexpected keep policy under {self.prev_version}: {annotations(data_ns)}")
                guard1_err = run_expect_fail(
                    "helm", "upgrade", "opensaola", str(REPO_ROOT / "chart/opensaola"),
                    "-n", OPS_NS, "--reuse-values",
                    "--set", "config.createDataNamespace=false",
                )
                check("has no Helm keep policy" in guard1_err, f"Unexpected Guard 1 error: {guard1_err}")
                entry["guard1"] = "blocked-no-keep-policy"
            else:
                entry["guard1"] = "not-applicable-keep-policy-present"

            guard2_err = run_expect_fail(
                "helm", "upgrade", "opensaola", str(REPO_ROOT / "chart/opensaola"),
                "-n", OPS_NS, "--reuse-values",
                "--set", "metrics.enabled=false",
                "--set", "metrics.serviceMonitor.enabled=true",
            )
            check("requires metrics.enabled=true" in guard2_err, f"Unexpected Guard 2 error: {guard2_err}")
            hist = json.loads(run("helm", "history", "opensaola", "-n", OPS_NS, "-o", "json"))
            check(len(hist) == 1 and hist[0]["revision"] == 1, f"Failed guard unexpectedly bumped Helm revision: {hist}")
            before_hook = uid(get("job", "opensaola-install-crds", ns=OPS_NS))
            entry.update(beforeHookUID=before_hook, guard2="blocked-servicemonitor-without-metrics")

        with self.step("install-packages-under-previous") as entry:
            q_dir = self.stage / "qdrant-pkg"
            n_dir = self.stage / "nacos-pkg"
            q_commit = export_git_revision(self.packages_root / "qdrant", "1.20.0-1.0.0", q_dir)
            n_commit = export_git_revision(self.packages_root / "nacos", "1.6.1-1.0.0", n_dir)
            self.saola_cmd("install", str(q_dir), "--name", "qdrant-source", "--wait", "4m")
            self.saola_cmd("install", str(n_dir), "--name", "nacos-source", "--wait", "4m")
            checked_package("mp", "qdrant-source")
            checked_package("mb", "qdrant-standard")
            checked_package("mp", "nacos-source")
            checked_package("mb", "nacos-embedded-standalone")
            checked_package("mob", "nacos-operator-standard")
            run("kubectl", "create", "namespace", APP_NS)
            entry.update(qdrantCommit=q_commit, nacosCommit=n_commit)

        uids = {}
        paused_snap_before = None

        with self.step("create-previous-workloads-and-state") as entry:
            qa_path = self.stage / "qdrant-demo.json"
            qa_path.write_text(json.dumps(qdrant_manifest("qdrant-demo", "V140SecretKey!")))
            self.saola_cmd("create", "-f", str(qa_path), "-n", APP_NS)
            wait(f"MID qdrant-demo Available/Running under {self.prev_version}", lambda: (
                available_at_generation(get("mid", "qdrant-demo"), "ApplyCluster")
                and get("mid", "qdrant-demo").get("status", {}).get("customResources", {}).get("phase") == "Running"
            ), timeout=360)
            sts_qa, _ = wait_sts_ready("qdrant-demo", 1)
            qa_pvc = get("pvc", "qdrant-storage-qdrant-demo-0")
            check(qa_pvc and qa_pvc.get("status", {}).get("phase") == "Bound", f"qdrant-demo PVC not Bound: {qa_pvc}")
            seed_qdrant("qdrant-demo", "v140_vec", f"v{self.prev_version}", api_key="V140SecretKey!")

            qa_mid = get("mid", "qdrant-demo")
            if self.is_pre_v2_intent:
                v1_intents_qa = find_secrets_owned_by_prefix(qa_mid, "opensaola-intent-")
                check(v1_intents_qa and all(s.get("immutable") for s in v1_intents_qa), f"Expected immutable v1 opensaola-intent-* for qdrant-demo, got {v1_intents_qa}")
                entry["v1IntentSecretsQdrantDemo"] = [s["metadata"]["name"] for s in v1_intents_qa]

            snap_qa = self.pause_mid("qdrant-demo", "statefulset.apps")
            kubectl(APP_NS, "patch", "sts", "qdrant-demo", "--type=strategic", "-p", json.dumps({
                "spec": {"template": {"spec": {
                    "terminationGracePeriodSeconds": 55,
                    "containers": [{"name": "qdrant", "readinessProbe": {"periodSeconds": 7}}],
                }}}
            }))
            sts_qa_edited = get("sts", "qdrant-demo")
            c0 = sts_qa_edited["spec"]["template"]["spec"]["containers"][0]
            check(
                sts_qa_edited["spec"]["template"]["spec"].get("terminationGracePeriodSeconds") == 55
                and c0["readinessProbe"].get("periodSeconds") == 7
                and c0.get("image") and c0["readinessProbe"].get("httpGet", {}).get("path") == "/readyz",
                f"Strategic patch check failed on qdrant-demo: {sts_qa_edited}",
            )
            self.resume_merge("qdrant-demo", snap_qa)
            sts_qa_after_merge, _ = wait_sts_ready("qdrant-demo", 1)
            qa_mid_after = get("mid", "qdrant-demo")
            check(bool(qa_mid_after["spec"].get("reconcileOverrides")), f"Expected non-empty spec.reconcileOverrides under {self.prev_version}")
            if self.is_pre_overrides_secret:
                check(not qa_mid_after.get("status", {}).get("reconcileOverridesSecret"), f"Unexpected reconcileOverridesSecret under {self.prev_version}")
            verify_qdrant("qdrant-demo", "v140_vec", f"v{self.prev_version}", api_key="V140SecretKey!")

            qb_path = self.stage / "qdrant-paused.json"
            qb_path.write_text(json.dumps(qdrant_manifest("qdrant-paused", "")))
            self.saola_cmd("create", "-f", str(qb_path), "-n", APP_NS)
            wait(f"MID qdrant-paused Available/Running under {self.prev_version}", lambda: (
                available_at_generation(get("mid", "qdrant-paused"), "ApplyCluster")
                and get("mid", "qdrant-paused").get("status", {}).get("customResources", {}).get("phase") == "Running"
            ), timeout=360)
            sts_qb, _ = wait_sts_ready("qdrant-paused", 1)
            qb_pvc = get("pvc", "qdrant-storage-qdrant-paused-0")
            check(qb_pvc and qb_pvc.get("status", {}).get("phase") == "Bound", f"qdrant-paused PVC not Bound: {qb_pvc}")
            seed_qdrant("qdrant-paused", "paused_vec", f"v{self.prev_version}-paused")

            paused_snap_before = self.pause_mid("qdrant-paused", "statefulset.apps")
            kubectl(APP_NS, "patch", "sts", "qdrant-paused", "--type=strategic", "-p", json.dumps({
                "spec": {"template": {"spec": {
                    "terminationGracePeriodSeconds": 66,
                    "containers": [{"name": "qdrant", "readinessProbe": {"periodSeconds": 9}}],
                }}}
            }))
            sts_qb_edited = get("sts", "qdrant-paused")
            c0_b = sts_qb_edited["spec"]["template"]["spec"]["containers"][0]
            check(
                sts_qb_edited["spec"]["template"]["spec"].get("terminationGracePeriodSeconds") == 66
                and c0_b["readinessProbe"].get("periodSeconds") == 9
                and c0_b.get("image") and c0_b["readinessProbe"].get("httpGet", {}).get("path") == "/readyz",
                f"Strategic patch check failed on qdrant-paused: {sts_qb_edited}",
            )

            mo_obj = json.loads((REPO_ROOT / "hack/fixtures/lifecycle/nacos/mo.json").read_text())
            mo_obj["metadata"]["namespace"] = APP_NS
            mo_path = self.stage / "nacos-mo.json"
            mo_path.write_text(json.dumps(mo_obj))
            self.saola_cmd("create", "-f", str(mo_path), "-n", APP_NS)
            wait(f"MO settings-operator Available/Ready under {self.prev_version}", lambda: (
                available_at_generation(get("mo", "settings-operator"), "ApplyOperator")
                and (get("mo", "settings-operator").get("status", {}) or {}).get("ready") is True
                and get("deploy", "settings-operator")
                and (get("deploy", "settings-operator").get("status", {}).get("readyReplicas") == 1)
            ), timeout=360)

            nacos_mid_obj = json.loads((REPO_ROOT / "hack/fixtures/lifecycle/nacos/mid.json").read_text())
            nacos_mid_obj["metadata"]["namespace"] = APP_NS
            nacos_mid_path = self.stage / "nacos-mid.json"
            nacos_mid_path.write_text(json.dumps(nacos_mid_obj))
            self.saola_cmd("create", "-f", str(nacos_mid_path), "-n", APP_NS)
            wait(f"MID settings Available/Running under {self.prev_version}", lambda: (
                available_at_generation(get("mid", "settings"), "ApplyCluster")
                and get("mid", "settings").get("status", {}).get("customResources", {}).get("phase") == "Running"
            ), timeout=420)
            nacos_cr = get("nacos.nacos.io", "settings")
            check(bool(nacos_cr), "Expected Nacos CR settings to exist")
            sts_nacos, nacos_pods = wait_sts_ready("settings", 1)
            nacos_pvc = get("pvc", "db-settings-0")
            check(nacos_pvc and nacos_pvc.get("status", {}).get("phase") == "Bound", f"Nacos PVC db-settings-0 not Bound: {nacos_pvc}")
            st, body = nacos_request(nacos_pods[0]["metadata"]["name"], "settings", "POST", "/cs/configs", {
                "dataId": "migration.conf", "group": "REHEARSAL", "content": f"hello-from-{self.prev_version}", "type": "text",
            })
            check((st, body) == (200, "true"), f"Nacos seed failed: {(st, body)}")
            wait_nacos_config(nacos_pods[0]["metadata"]["name"], "settings", "migration.conf", "REHEARSAL", f"hello-from-{self.prev_version}")

            uids = {
                "qdrantDemoMID": uid(qa_mid_after),
                "qdrantDemoSTS": uid(sts_qa_after_merge),
                "qdrantDemoPVC": uid(qa_pvc),
                "qdrantPausedMID": uid(get("mid", "qdrant-paused")),
                "qdrantPausedSTS": uid(sts_qb),
                "qdrantPausedPVC": uid(qb_pvc),
                "nacosMO": uid(get("mo", "settings-operator")),
                "nacosOperatorDeploy": uid(get("deploy", "settings-operator")),
                "nacosMID": uid(get("mid", "settings")),
                "nacosPrimary": uid(nacos_cr),
                "nacosSTS": uid(sts_nacos),
                "nacosPVC": uid(nacos_pvc),
            }
            entry.update(uids=uids, pausedSnapshotSecret=paused_snap_before)

        with self.step("helm-upgrade-to-head-step1") as entry:
            before_hook = self.log["stages"][0]["beforeHookUID"]
            run(
                "helm", "upgrade", "opensaola", str(REPO_ROOT / "chart/opensaola"),
                "-n", OPS_NS, "--reuse-values",
                "--set-string", f"image.registry={self.head_prefix}",
                "--set-string", "global.repository=",
                "--set-string", f"image.tag={self.head_tag}",
                "--set-string", "kubectl.image.registry=ghcr.io",
                "--set-string", "kubectl.image.repository=harmonycloud",
                "--wait", "--timeout", "3m",
            )
            dep = get("deploy", "opensaola", ns=OPS_NS)
            check(dep["spec"]["template"]["spec"]["containers"][0]["image"] == self.head_image, f"Manager image not upgraded: {dep}")
            run("kubectl", "-n", OPS_NS, "rollout", "status", "deploy/opensaola", "--timeout=120s")
            after_hook = uid(get("job", "opensaola-install-crds", ns=OPS_NS))
            check(after_hook and after_hook != before_hook, "CRD upgrade hook Job did not re-run")
            run("kubectl", "-n", OPS_NS, "wait", "--for=condition=complete", "job/opensaola-install-crds", "--timeout=60s")
            run("kubectl", "wait", "--for=condition=Established", "crd/middlewares.middleware.cn", "crd/middlewareoperators.middleware.cn", "--timeout=60s")

            data_ns = get("namespace", DATA_NS, ns=None)
            check(annotations(data_ns).get("helm.sh/resource-policy") == "keep", f"saola-data missing keep annotation after step-1 upgrade: {annotations(data_ns)}")

            for crd_name in ("middlewares.middleware.cn", "middlewareoperators.middleware.cn"):
                crd = get("crd", crd_name, ns=None)
                v1_props = next(v for v in crd["spec"]["versions"] if v["name"] == "v1")["schema"]["openAPIV3Schema"]["properties"]
                st_props = v1_props["status"]["properties"]
                check("pendingConfigurationWrite" in st_props, f"{crd_name} missing pendingConfigurationWrite")
                rcr_props = st_props["renderedConfigurationResources"]["items"]["properties"]
                check("controllerReferenceRequired" in rcr_props, f"{crd_name} missing controllerReferenceRequired")
                if crd_name == "middlewares.middleware.cn":
                    check("reconcileOverridesSecret" in st_props, "middlewares CRD missing reconcileOverridesSecret")

            invalid_ma = {
                "apiVersion": "middleware.cn/v1",
                "kind": "MiddlewareAction",
                "metadata": {"name": "invalid-ma", "namespace": APP_NS},
                "spec": {"baseline": "", "middlewareName": "qdrant-demo"},
            }
            ma_err = run_expect_fail("kubectl", "create", "--dry-run=server", "-f", "-", input_text=json.dumps(invalid_ma))
            invalid_mab = {
                "apiVersion": "middleware.cn/v1",
                "kind": "MiddlewareActionBaseline",
                "metadata": {"name": "invalid-mab"},
                "spec": {"baselineType": "BadType", "actionType": "restart"},
            }
            mab_err = run_expect_fail("kubectl", "create", "--dry-run=server", "-f", "-", input_text=json.dumps(invalid_mab))

            qa_mid_post = get("mid", "qdrant-demo")
            qb_mid_post = get("mid", "qdrant-paused")
            nacos_mo_post = get("mo", "settings-operator")
            nacos_mid_post = get("mid", "settings")
            check(uid(qa_mid_post) == uids["qdrantDemoMID"] and qa_mid_post["status"]["state"] == "Available", "qdrant-demo unhealthy right after upgrade")
            check(uid(nacos_mo_post) == uids["nacosMO"] and nacos_mo_post["status"]["state"] == "Available", "settings-operator unhealthy right after upgrade")
            check(uid(nacos_mid_post) == uids["nacosMID"] and nacos_mid_post["status"]["state"] == "Available", "settings unhealthy right after upgrade")
            check(
                condition(qb_mid_post, "ReconcilePaused").get("status") == "True"
                and qb_mid_post.get("status", {}).get("reconcilePause", {}).get("snapshotSecret") == paused_snap_before,
                f"qdrant-paused lost pause state or snapshot right after upgrade: {qb_mid_post}",
            )
            verify_qdrant("qdrant-demo", "v140_vec", f"v{self.prev_version}", api_key="V140SecretKey!")
            verify_qdrant("qdrant-paused", "paused_vec", f"v{self.prev_version}-paused")
            wait_nacos_config("settings-0", "settings", "migration.conf", "REHEARSAL", f"hello-from-{self.prev_version}")

            entry.update(
                afterHookUID=after_hook,
                keepPolicy=annotations(data_ns).get("helm.sh/resource-policy"),
                maValidationErr=ma_err.splitlines()[0],
                mabValidationErr=mab_err.splitlines()[0],
            )

        with self.step("verify-migrations-under-head") as entry:
            kubectl(APP_NS, "patch", "mid", "qdrant-demo", "--type=merge", "-p", json.dumps({"spec": {"necessary": {"apiKey": ""}}}))
            wait("qdrant-demo converged with reconcileOverridesSecret and pruned apikey", lambda: (
                available_at_generation(get("mid", "qdrant-demo"), "ApplyCluster")
                and get("mid", "qdrant-demo").get("status", {}).get("customResources", {}).get("phase") == "Running"
                and bool(get("mid", "qdrant-demo").get("status", {}).get("reconcileOverridesSecret"))
                and not get("secret", "qdrant-demo-apikey")
            ), timeout=360)
            wait_sts_ready("qdrant-demo", 1)
            qa_mid_5a = get("mid", "qdrant-demo")
            ov_secret_name = qa_mid_5a["status"]["reconcileOverridesSecret"]
            ov_secret = get("secret", ov_secret_name)
            check(ov_secret and ov_secret.get("immutable") and owned(ov_secret, qa_mid_5a), f"Invalid reconcileOverridesSecret {ov_secret_name}: {ov_secret}")
            check(bool(qa_mid_5a["spec"].get("reconcileOverrides")), "spec.reconcileOverrides mirror missing after HEAD reconcile")
            sts_5a = get("sts", "qdrant-demo")
            check(
                sts_5a["spec"]["template"]["spec"].get("terminationGracePeriodSeconds") == 55
                and sts_5a["spec"]["template"]["spec"]["containers"][0]["readinessProbe"].get("periodSeconds") == 7,
                f"qdrant-demo overrides not preserved on STS: {sts_5a['spec']['template']['spec']}",
            )
            qa_history = [s for s in find_secrets_owned_by_prefix(qa_mid_5a, "opensaola-history-") if s["metadata"].get("labels", {}).get("middleware.cn/field-history") == "v1"]
            check(bool(qa_history), "Expected v2 opensaola-history-* secret for qdrant-demo")
            verify_qdrant("qdrant-demo", "v140_vec", f"v{self.prev_version}")

            self.resume_merge("qdrant-paused", paused_snap_before)
            wait_sts_ready("qdrant-paused", 1)
            qb_mid_5b = get("mid", "qdrant-paused")
            qb_ov_name = qb_mid_5b.get("status", {}).get("reconcileOverridesSecret")
            check(bool(qb_ov_name), f"Expected reconcileOverridesSecret on qdrant-paused: {qb_mid_5b['status']}")
            qb_ov_secret = get("secret", qb_ov_name)
            check(qb_ov_secret and qb_ov_secret.get("immutable") and owned(qb_ov_secret, qb_mid_5b), f"Invalid reconcileOverridesSecret on qdrant-paused: {qb_ov_secret}")
            sts_5b = get("sts", "qdrant-paused")
            check(
                sts_5b["spec"]["template"]["spec"].get("terminationGracePeriodSeconds") == 66
                and sts_5b["spec"]["template"]["spec"]["containers"][0]["readinessProbe"].get("periodSeconds") == 9,
                f"qdrant-paused edits lost after merge under HEAD: {sts_5b['spec']['template']['spec']}",
            )
            verify_qdrant("qdrant-paused", "paused_vec", f"v{self.prev_version}-paused")

            mo_5c = get("mo", "settings-operator")
            check(mo_5c.get("status", {}).get("ready") is True and mo_5c.get("status", {}).get("runtime") == "Ready", f"Nacos MO runtime mismatch: {mo_5c['status']}")
            kubectl(APP_NS, "patch", "mid", "settings", "--type=merge", "-p", json.dumps({
                "spec": {"necessary": {"resource": {"nacos": {"limits": {"cpu": "2"}}}}}
            }))
            wait("MID settings converged at new generation under HEAD", lambda: (
                available_at_generation(get("mid", "settings"), "ApplyCluster")
                and get("mid", "settings").get("status", {}).get("customResources", {}).get("phase") == "Running"
            ), timeout=420)
            _, nacos_pods_5c = wait_sts_ready("settings", 1)
            nacos_cr_5c = get("nacos.nacos.io", "settings")
            check(str(nacos_cr_5c["spec"]["resources"]["limits"]["cpu"]) == "2", f"Expected Nacos CPU limit 2, got {nacos_cr_5c['spec']}")
            nacos_mid_5c = get("mid", "settings")
            nacos_history = [s for s in find_secrets_owned_by_prefix(nacos_mid_5c, "opensaola-history-") if s["metadata"].get("labels", {}).get("middleware.cn/field-history") == "v1"]
            check(bool(nacos_history), "Expected v2 opensaola-history-* secret for settings")
            wait_nacos_config(nacos_pods_5c[0]["metadata"]["name"], "settings", "migration.conf", "REHEARSAL", f"hello-from-{self.prev_version}")

            run(
                "helm", "upgrade", "opensaola", str(REPO_ROOT / "chart/opensaola"),
                "-n", OPS_NS, "--reuse-values",
                "--set", "config.createDataNamespace=false",
                "--wait", "--timeout", "3m",
            )
            data_ns_after = get("namespace", DATA_NS, ns=None)
            check(bool(data_ns_after) and data_ns_after.get("status", {}).get("phase") == "Active", f"saola-data lost after step-2 upgrade: {data_ns_after}")
            check(bool(get("secret", "qdrant-source", ns=DATA_NS)) and bool(get("secret", "nacos-source", ns=DATA_NS)), "Package secrets lost from saola-data")

            entry.update(
                qdrantDemoOverridesSecret=ov_secret_name,
                qdrantDemoHistorySecrets=[s["metadata"]["name"] for s in qa_history],
                qdrantPausedOverridesSecret=qb_ov_name,
                nacosHistorySecrets=[s["metadata"]["name"] for s in nacos_history],
                dataNamespaceRetained=DATA_NS,
            )

        with self.step("cleanup") as entry:
            for name in ("qdrant-demo", "qdrant-paused", "settings"):
                self.saola_cmd("delete", "middleware", name, "-n", APP_NS, "--wait", "180s")
                wait(f"MID {name} deleted", lambda n=name: not get("mid", n), timeout=180)
            self.saola_cmd("delete", "operator", "settings-operator", "-n", APP_NS, "--wait", "180s")
            wait("MO settings-operator deleted", lambda: not get("mo", "settings-operator"), timeout=180)
            check(not get("sts", "qdrant-demo") and not get("sts", "qdrant-paused") and not get("nacos.nacos.io", "settings") and not get("deploy", "settings-operator"), "Workload children remained after delete")
            retained_pvcs = [c["metadata"]["name"] for c in items("pvc", ns=APP_NS)]
            for expected_pvc in ("qdrant-storage-qdrant-demo-0", "qdrant-storage-qdrant-paused-0", "db-settings-0", "nacos-logs-settings-0"):
                check(expected_pvc in retained_pvcs, f"PVC {expected_pvc} not retained after delete: {retained_pvcs}")
            self.saola_cmd("uninstall", "qdrant-source", "--wait", "60s")
            self.saola_cmd("uninstall", "nacos-source", "--wait", "60s")
            entry.update(retainedPVCs=retained_pvcs, uninstalled=["qdrant-source", "nacos-source"])


def main():
    cluster = os.environ.get("KIND_CLUSTER", "")
    check(
        cluster.startswith("opensaola-e2e-")
        and bool(os.environ.get("KUBECONFIG"))
        and run("kubectl", "config", "current-context") == f"kind-{cluster}",
        f"Expected isolated opensaola-e2e-* Kind cluster, got {cluster}",
    )
    with tempfile.TemporaryDirectory(prefix="opensaola-migration-") as tmp:
        stage = Path(tmp)
        report_env = os.environ.get("MIGRATION_REPORT_PATH", "").strip()
        report = Path(report_env).resolve() if report_env else (stage / "migration-report.json")
        MigrationRunner(report, stage).run_all()
        print(f"PASS: cross-version migration report written to {report}", flush=True)


if __name__ == "__main__":
    main()
