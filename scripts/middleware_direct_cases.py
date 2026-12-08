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
"""Direct-StatefulSet lifecycle checks (Qdrant) for scripts/middleware_lifecycle_case.py."""
from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import time
import urllib.error
import urllib.request

from matrix_registry import check_pull_blocker, public_message
from matrix_workload import available_at_generation, kubectl, resource


def run(*cmd, timeout=330):
    return subprocess.check_output(cmd, text=True, timeout=timeout).strip()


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
def qdrant_port_forward(namespace: str, svc_name: str):
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    proc = subprocess.Popen(
        ["kubectl", "-n", namespace, "port-forward", f"svc/{svc_name}", f"{port}:6333"],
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


def run_qdrant_lifecycle(stage: Path, report: Path, manager: Path, images: list[str]):
    """Run the Direct-StatefulSet Qdrant lifecycle inside the prepared Kind cluster."""
    import middleware_lifecycle_case as base

    ns, ops, prefix = base.NS, base.OPS, base.PREFIX
    get, items, uid, owned = base.get, base.items, base.uid, base.owned
    check, condition, annotations = base.check, base.condition, base.annotations
    wait, checked, receipt = base.wait, base.checked, base.receipt
    patch, annotate = base.patch, base.annotate

    cluster = os.environ["KIND_CLUSTER"]
    cli = os.environ["SAOLA_BIN"]
    revisions = json.loads((stage / "revisions.json").read_text())
    log = {
        "package": "qdrant",
        "cluster": cluster,
        "scope": os.environ.get("LIFECYCLE_TEST_SCOPE", "lifecycle"),
        "revisions": revisions,
        "stages": [],
    }

    def save():
        pending = report.with_suffix(".tmp")
        pending.write_text(json.dumps(log, indent=2, ensure_ascii=False) + "\n")
        pending.replace(report)

    @contextmanager
    def step(name: str):
        print("TEST qdrant", name, flush=True)
        entry = {"stage": name, "status": "running"}
        log["stages"].append(entry)
        save()
        try:
            yield entry
        except BaseException as err:
            entry.update(
                status="blocked" if isinstance(err, SystemExit) and err.code == 76 else "failed",
                error=str(err),
            )
            raise
        else:
            entry["status"] = "passed"
        finally:
            save()

    def wait_sts_ready(sts_name: str, expected_replicas: int = 1):
        def observe():
            sts = get("sts", sts_name)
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
            pods = json.loads(kubectl(ns, "get", "pods", "-l", selector, "-o", "json"))["items"]
            live = [
                p
                for p in pods
                if not p["metadata"].get("deletionTimestamp")
                and owned(p, sts)
                and p["metadata"].get("labels", {}).get("controller-revision-hash") == rev
                and any(c.get("type") == "Ready" and c.get("status") == "True" for c in p.get("status", {}).get("conditions", []))
            ]
            if len(live) == expected_replicas:
                return sorted(live, key=lambda p: p["metadata"]["name"])
            return None

        return wait(f"StatefulSet {sts_name} ({expected_replicas} Ready Pods)", observe, pod_name_prefix=sts_name + "-", timeout=480)

    def pause_mid(mid_name: str):
        before = get("statefulset.apps", mid_name)
        annotate("mid", mid_name, "suspend-reconcile=true")

        def paused_snap():
            mid = get("mid", mid_name)
            c = condition(mid, "ReconcilePaused")
            pause = mid.get("status", {}).get("reconcilePause", {})
            if (
                c.get("status") != "True"
                or c.get("observedGeneration") != mid["metadata"]["generation"]
                or pause.get("resourceUID") != uid(before)
                or not pause.get("snapshotSecret")
            ):
                return None
            sec = get("secret", pause["snapshotSecret"])
            return pause["snapshotSecret"] if sec.get("immutable") and sec.get("data") and owned(sec, mid) else None

        return wait(f"MID {mid_name} ReconcilePaused snapshot", paused_snap)

    def resume_mid(mid_name: str, secret_name: str, policy: str):
        annotate("mid", mid_name, f"resume-policy={policy}")

        def resumed():
            mid = get("mid", mid_name)
            return (
                not condition(mid, "ReconcilePaused")
                and prefix + "resume-policy" not in annotations(mid)
                and not mid.get("status", {}).get("reconcilePause")
                and available_at_generation(mid, "ApplyCluster")
                and mid.get("status", {}).get("customResources", {}).get("phase") == "Running"
            )

        wait(f"MID {mid_name} resumed with policy={policy}", resumed, timeout=360)
        wait(f"snapshot secret {secret_name} cleanup", lambda: not get("secret", secret_name))

    def diagnostics():
        result = {
            "mp": [receipt(o) for o in items("mp") if o.get("status")],
            "mid": [
                receipt(o)
                | {
                    "failures": [
                        c["message"][:600]
                        for c in o.get("status", {}).get("conditions", [])
                        if c.get("status") == "False" and c.get("message")
                    ]
                }
                for o in items("mid")
                if o.get("status")
            ],
            "pods": [
                {
                    "name": p["metadata"]["name"],
                    "phase": p["status"].get("phase"),
                    "conditions": p["status"].get("conditions", []),
                    "containers": [
                        {
                            "image": c["image"],
                            "ready": c["ready"],
                            "restartCount": c.get("restartCount"),
                            "waiting": {k: public_message(v) for k, v in c.get("state", {}).get("waiting", {}).items()},
                        }
                        for c in p["status"].get("initContainerStatuses", []) + p["status"].get("containerStatuses", [])
                    ],
                }
                for p in items("pod")
            ],
        }
        log["diagnostics"] = result
        save()

    def cleanup_after_failure(mid_name: str, pkg_name: str):
        cleanup = log["teardownAfterFailure"] = []
        try:
            obj = get("mid", mid_name)
            if obj:
                run(cli, "delete", "middleware", mid_name, "-n", ns, "--wait", "60s", timeout=70)
                cleanup.append({"deleted": mid_name, "uid": uid(obj)})
            if get("secret", pkg_name, ops):
                run(cli, "uninstall", pkg_name, "--wait", "60s", timeout=70)
                cleanup.append({"uninstalled": pkg_name})
        except (RuntimeError, subprocess.SubprocessError) as error:
            cleanup.append({"error": str(error)})
        finally:
            save()

    with step("environment") as entry:
        entry.update(
            controllerCommit=run("git", "-C", str(base.ROOT), "rev-parse", "HEAD"),
            managerSHA256=hashlib.sha256(manager.read_bytes()).hexdigest(),
            cli=run(cli, "version"),
            cliSHA256=hashlib.sha256(Path(cli).read_bytes()).hexdigest(),
            kube=json.loads(run("kubectl", "version", "-o", "json"))["serverVersion"]["gitVersion"],
            nodes={n["metadata"]["name"]: n["status"]["nodeInfo"]["architecture"] for n in items("nodes")},
        )
        run("kubectl", "apply", "--server-side", "-f", "config/crd/bases")
        run("kubectl", "wait", "--for=condition=Established", "--timeout=90s", "-f", "config/crd/bases")
        for namespace in (ns, ops):
            run("kubectl", "create", "ns", namespace)
        for path in images:
            for archive in sorted(Path(path).glob("*.tar")):
                for node in run(os.environ["KIND_BIN"], "get", "nodes", "--name", cluster).splitlines():
                    with archive.open("rb") as data:
                        subprocess.run(
                            ["docker", "exec", "-i", node, "ctr", "-n", "k8s.io", "images", "import", "--local", "--all-platforms", "-"],
                            stdin=data,
                            stdout=subprocess.DEVNULL,
                            check=True,
                            timeout=1200,
                        )

    (stage / "pkg/config").mkdir(parents=True)
    shutil.copy(base.ROOT / "pkg/config/config.yaml", stage / "pkg/config/config.yaml")
    blocker = stage / "registry-blocker.json"
    os.environ["MATRIX_BLOCKER"] = str(blocker)
    mid_name = "qdrant-demo"
    pkg_name = "qdrant-source"

    with (stage / "manager.log").open("w") as log_fh, subprocess.Popen(
        [manager, "--leader-elect=false", "--metrics-bind-address=0", "--health-probe-bind-address=0"],
        env={k: v for k, v in os.environ.items() if k != "opensaola_env"},
        cwd=stage,
        stdout=log_fh,
        stderr=log_fh,
    ) as proc:
        try:
            with step("install-and-select-baseline") as entry:
                directory = stage / "source"
                run(cli, "validate", str(directory))
                archive = stage / "source.pkg"
                run(cli, "build", str(directory), "-o", str(archive))
                digest = hashlib.sha256(archive.read_bytes()).hexdigest()
                run(cli, "install", str(directory), "--name", pkg_name, "--wait", "4m")
                mp = checked("mp", pkg_name)
                mb = checked("middlewarebaseline", "qdrant-standard")
                check(owned(mb, mp), "MB qdrant-standard not owned by qdrant-source")
                entry.update(name=pkg_name, version=mp["spec"]["version"], sha256=digest, mp=receipt(mp), mb=receipt(mb))

            if log["scope"] == "catalog":
                with step("uninstall-packages") as entry:
                    run(cli, "uninstall", pkg_name, "--wait", "4m")
                    check(not get("mp", pkg_name) and not get("secret", pkg_name, ops), "Package remains after uninstall")
                    entry["uninstalled"] = [pkg_name]
                return 0

            with step("instance-create-and-converge") as entry:
                manifest = stage / "qdrant-mid.json"
                manifest.write_text(
                    json.dumps(
                        {
                            "apiVersion": "middleware.cn/v1",
                            "kind": "Middleware",
                            "metadata": {"name": mid_name, "namespace": ns},
                            "spec": {
                                "baseline": "qdrant-standard",
                                "necessary": {
                                    "version": "v1.20.0",
                                    "repository": "qdrant",
                                    "serviceType": "ClusterIP",
                                    "apiKey": "",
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
                    )
                )
                run(cli, "create", "-f", str(manifest))
                wait(
                    f"MID {mid_name} Running with StatefulSet",
                    lambda: (
                        available_at_generation(get("mid", mid_name), "ApplyCluster")
                        and owned(get("statefulset.apps", mid_name), get("mid", mid_name))
                        and get("mid", mid_name).get("status", {}).get("customResources", {}).get("phase") == "Running"
                    ),
                    pod_name_prefix=mid_name + "-",
                    timeout=480,
                )
                pods = wait_sts_ready(mid_name, 1)
                mid = get("mid", mid_name)
                primary = get("statefulset.apps", mid_name)
                claim_names = sorted(
                    {
                        v["persistentVolumeClaim"]["claimName"]
                        for p in pods
                        for v in p["spec"]["volumes"]
                        if "persistentVolumeClaim" in v
                    }
                )
                pvcs = base.bound_claims(claim_names)
                inv = mid.get("status", {}).get("renderedConfigurationResources", [])
                check(not any(r.get("kind") == "Secret" and r.get("name") == f"{mid_name}-apikey" for r in inv), "apikey Secret should not exist initially")
                entry.update(mid=receipt(mid), primaryUID=uid(primary), pods=[p["metadata"]["name"] for p in pods], pvcs=pvcs, inventoryCount=len(inv))

            with step("vector-write-and-search") as entry:
                with qdrant_port_forward(ns, mid_name) as port:
                    st, res = http_req(port, "PUT", "/collections/lifecycle_vec", {"vectors": {"size": 4, "distance": "Cosine"}})
                    check(st == 200, f"create collection failed ({st}): {res}")
                    st, res = http_req(
                        port,
                        "PUT",
                        "/collections/lifecycle_vec/points?wait=true",
                        {"points": [{"id": 1, "vector": [0.1, 0.2, 0.3, 0.4], "payload": {"suite": "lifecycle"}}]},
                    )
                    check(st == 200, f"upsert failed ({st}): {res}")
                    st, res = http_req(
                        port,
                        "POST",
                        "/collections/lifecycle_vec/points/search",
                        {"vector": [0.1, 0.2, 0.3, 0.4], "limit": 1, "with_payload": True},
                    )
                    check(st == 200 and res["result"][0]["payload"]["suite"] == "lifecycle", f"search mismatch ({st}): {res}")
                    entry["searchResult"] = res["result"][0]

            with step("configuration-apikey-enable-and-prune") as entry:
                patch("mid", mid_name, {"necessary": {"apiKey": "LifecycleSecretKey!"}})
                wait(
                    "MID Available with apikey Secret",
                    lambda: (
                        available_at_generation(get("mid", mid_name), "ApplyCluster")
                        and get("mid", mid_name).get("status", {}).get("customResources", {}).get("phase") == "Running"
                        and any(
                            r.get("kind") == "Secret" and r.get("name") == f"{mid_name}-apikey"
                            for r in get("mid", mid_name).get("status", {}).get("renderedConfigurationResources", [])
                        )
                    ),
                    timeout=360,
                )
                wait_sts_ready(mid_name, 1)
                with qdrant_port_forward(ns, mid_name) as port:
                    unauth_st, _ = http_req(port, "POST", "/collections/lifecycle_vec/points/search", {"vector": [0.1, 0.2, 0.3, 0.4], "limit": 1})
                    check(unauth_st in (401, 403), f"Expected 401/403 without api-key, got {unauth_st}")
                    auth_st, auth_res = http_req(
                        port,
                        "POST",
                        "/collections/lifecycle_vec/points/search",
                        {"vector": [0.1, 0.2, 0.3, 0.4], "limit": 1, "with_payload": True},
                        headers={"api-key": "LifecycleSecretKey!"},
                    )
                    check(auth_st == 200 and auth_res["result"][0]["payload"]["suite"] == "lifecycle", f"auth search failed: {auth_res}")

                patch("mid", mid_name, {"necessary": {"apiKey": ""}})
                wait(
                    "MID Available with apikey Secret pruned",
                    lambda: (
                        available_at_generation(get("mid", mid_name), "ApplyCluster")
                        and get("mid", mid_name).get("status", {}).get("customResources", {}).get("phase") == "Running"
                        and not any(
                            r.get("kind") == "Secret" and r.get("name") == f"{mid_name}-apikey"
                            for r in get("mid", mid_name).get("status", {}).get("renderedConfigurationResources", [])
                        )
                        and not get("secret", f"{mid_name}-apikey")
                    ),
                    timeout=360,
                )
                wait_sts_ready(mid_name, 1)
                with qdrant_port_forward(ns, mid_name) as port:
                    st, res = http_req(
                        port,
                        "POST",
                        "/collections/lifecycle_vec/points/search",
                        {"vector": [0.1, 0.2, 0.3, 0.4], "limit": 1, "with_payload": True},
                    )
                    check(st == 200 and res["result"][0]["payload"]["suite"] == "lifecycle", f"unauth search after disable failed: {res}")
                entry.update(unauthenticatedStatus=unauth_st, authenticatedStatus=auth_st, prunedSecret=f"{mid_name}-apikey")

            with step("pause-resume-apply") as entry:
                sts_before = get("sts", mid_name)
                before_partition = sts_before.get("spec", {}).get("updateStrategy", {}).get("rollingUpdate", {}).get("partition", 0)
                before_tgp = sts_before["spec"]["template"]["spec"].get("terminationGracePeriodSeconds")
                snap = pause_mid(mid_name)
                patch(
                    "sts",
                    mid_name,
                    {
                        "updateStrategy": {"type": "RollingUpdate", "rollingUpdate": {"partition": 1}},
                        "template": {"spec": {"terminationGracePeriodSeconds": 77}},
                    },
                )
                sts_edited = get("sts", mid_name)
                check(sts_edited.get("spec", {}).get("updateStrategy", {}).get("rollingUpdate", {}).get("partition") == 1, "live partition edit failed")
                check(sts_edited["spec"]["template"]["spec"].get("terminationGracePeriodSeconds") == 77, "live tgp edit failed")
                resume_mid(mid_name, snap, "apply")
                mid = get("mid", mid_name)
                check(not mid.get("status", {}).get("reconcileOverridesSecret"), "apply unexpectedly left reconcileOverridesSecret")
                sts_after = get("sts", mid_name)
                after_partition = sts_after.get("spec", {}).get("updateStrategy", {}).get("rollingUpdate", {}).get("partition", 0)
                after_tgp = sts_after["spec"]["template"]["spec"].get("terminationGracePeriodSeconds")
                check(after_partition == before_partition, f"apply did not restore partition: {after_partition} vs {before_partition}")
                check(after_tgp == 77, f"field-intent did not preserve undeclared terminationGracePeriodSeconds: {after_tgp} vs 77 (before={before_tgp})")
                wait_sts_ready(mid_name, 1)
                with qdrant_port_forward(ns, mid_name) as port:
                    st, res = http_req(
                        port,
                        "POST",
                        "/collections/lifecycle_vec/points/search",
                        {"vector": [0.1, 0.2, 0.3, 0.4], "limit": 1, "with_payload": True},
                    )
                    check(st == 200 and res["result"][0]["payload"]["suite"] == "lifecycle", f"search after resume-apply failed: {res}")
                entry.update(
                    beforePartition=before_partition,
                    afterPartition=after_partition,
                    beforeTerminationGracePeriod=before_tgp,
                    afterTerminationGracePeriod=after_tgp,
                )

            with step("delete-and-uninstall") as entry:
                pvc_uid = uid(get("pvc", "qdrant-storage-qdrant-demo-0"))
                run(cli, "delete", "middleware", mid_name, "-n", ns, "--wait", "180s")
                wait("MID deleted", lambda: not get("mid", mid_name))
                check(not get("sts", mid_name) and not get("svc", mid_name) and not get("cm", mid_name), "Qdrant children still present")
                retained_pvc = get("pvc", "qdrant-storage-qdrant-demo-0")
                check(uid(retained_pvc) == pvc_uid and retained_pvc.get("status", {}).get("phase") == "Bound", "Qdrant PVC was not retained")
                run(cli, "uninstall", pkg_name, "--wait", "60s")
                check(not get("mp", pkg_name) and not get("secret", pkg_name, ops), "Package remains after uninstall")
                entry.update(cleaned=True, retainedPVC="qdrant-storage-qdrant-demo-0", retainedPVCUID=pvc_uid)
        except (Exception, SystemExit):
            if blocker.is_file():
                log["blocker"] = json.loads(blocker.read_text())
            try:
                diagnostics()
            except (RuntimeError, subprocess.SubprocessError) as error:
                log["diagnosticError"] = str(error)
            finally:
                cleanup_after_failure(mid_name, pkg_name)
            raise
        finally:
            proc.terminate()
    return 0
