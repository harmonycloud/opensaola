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
"""Deep / periodic real-cluster OpenSaola scenarios executed on isolated Kind clusters."""
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import time
import uuid

from test_periodic_runtime import (  # type: ignore
    KUBECTL_IMAGE,
    PeriodicContext,
    apply_json,
    available_at_generation,
    check,
    deploy_opensaola_helm,
    dump_cluster_diagnostics,
    ensure_local_images,
    install_exported_package,
    kubectl,
    kubectl_json,
    load_kind_images,
    pod_ready,
    run,
    run_expect_fail,
    saola_cmd,
    wait_for,
    wait_package_ready,
    zookeeper_digest,
)


def _node_zone_map():
    nodes = kubectl_json(None, "nodes")["items"]
    zones = {}
    for node in nodes:
        meta = node["metadata"]
        labels = meta.get("labels", {})
        if "node-role.kubernetes.io/control-plane" in labels:
            continue
        zones[meta["name"]] = labels.get("topology.kubernetes.io/zone", "")
    return zones


def _create_namespace_wait_default_sa(ns: str):
    kubectl(None, "create", "namespace", ns)
    wait_for(f"default serviceaccount in {ns}", lambda: kubectl_json(ns, "serviceaccount", "default"), timeout=60)


def _is_setup_job_pod(pod: dict, instance: str) -> bool:
    name = (pod.get("metadata") or {}).get("name", "")
    return name.startswith(f"{instance}-setup-")


def _delete_middleware_and_wait(ctx: PeriodicContext, ns: str, name: str, cr_kind: str = ""):
    saola_cmd(ctx, "delete", "middleware", name, "-n", ns, "--wait", "5m", timeout=330)
    wait_for(f"Middleware {ns}/{name} deleted", lambda: not kubectl_json(ns, "mid", name), timeout=180, diagnose=lambda: dump_cluster_diagnostics([ns]))
    if cr_kind:
        wait_for(f"Primary {cr_kind} {ns}/{name} deleted", lambda: not kubectl_json(ns, cr_kind, name), timeout=180, diagnose=lambda: dump_cluster_diagnostics([ns]))
    wait_for(
        f"Configuration Job {name}-setup-* deleted",
        lambda: not [
            j for j in kubectl_json(ns, "jobs")["items"]
            if j["metadata"]["name"].startswith(f"{name}-setup-")
        ],
        timeout=180,
        diagnose=lambda: dump_cluster_diagnostics([ns]),
    )
    wait_for(
        f"Workload Pods for {ns}/{name} deleted",
        lambda: not [
            p for p in kubectl_json(ns, "pods")["items"]
            if p["metadata"]["name"].startswith(name + "-") and not _is_setup_job_pod(p, name)
        ],
        timeout=180,
        diagnose=lambda: dump_cluster_diagnostics([ns]),
    )
    return _setup_job_pods(ns, name)


def _setup_job_pods(ns: str, name: str):
    return sorted(
        (
            {
                "name": p["metadata"]["name"],
                "phase": (p.get("status") or {}).get("phase", ""),
            }
            for p in kubectl_json(ns, "pods")["items"]
            if _is_setup_job_pod(p, name)
        ),
        key=lambda item: item["name"],
    )


def _wait_pods_prefix(ns: str, prefix: str, expected: int, timeout=420):
    pattern = re.compile(re.escape(prefix) + r"[0-9]+$")

    def observe():
        pods = [
            p for p in kubectl_json(ns, "pods")["items"]
            if pattern.match(p["metadata"]["name"]) and pod_ready(p)
        ]
        if len(pods) == expected:
            return sorted(pods, key=lambda p: p["metadata"]["name"])
        return None

    return wait_for(f"{expected} Ready StatefulSet pods matching {prefix}<n>", observe, timeout=timeout, diagnose=lambda: dump_cluster_diagnostics([ns]))


# ---------------------------------------------------------------------------
# Case 1: Real-cluster pending-upgrade interruption & manager restart recovery
# ---------------------------------------------------------------------------
def _write_demo_package(root: Path, version: str, with_extras: bool) -> Path:
    pkg_dir = root / f"demo-{version}"
    (pkg_dir / "baselines").mkdir(parents=True, exist_ok=True)
    (pkg_dir / "metadata.yaml").write_text(
        f'name: Demo\nversion: "{version}"\napp:\n  version:\n    - "7.2.7"\n'
        "owner: HarmonyCloud\ntype: cache\ndescription: Demo upgrade publication test package\n"
    )
    pre_actions_yaml = ""
    configs_yaml = ""
    min_ready = 0
    if with_extras:
        min_ready = 7
        (pkg_dir / "actions").mkdir(parents=True, exist_ok=True)
        (pkg_dir / "configurations").mkdir(parents=True, exist_ok=True)
        (pkg_dir / "actions" / "demo-upgrade-prepare.yaml").write_text(
            """apiVersion: middleware.cn/v1
kind: MiddlewareActionBaseline
metadata:
  name: demo-upgrade-prepare
spec:
  baselineType: PreAction
  actionType: upgrade-prepare
  steps:
    - name: prepare
      output:
        expose: true
        type: string
      cmd:
        command:
          - |
            c=$(kubectl -n {{ .Globe.Namespace }} get configmap upgrade-preaction-counter -o 'jsonpath={.data.count}' 2>/dev/null || echo 0)
            c=$((c + 1))
            kubectl -n {{ .Globe.Namespace }} create configmap upgrade-preaction-counter --from-literal="count=$c" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
            printf saved
    - name: stamp
      cue: |
        parameters: resource: {
          apiversion: "middleware.cn/v1"
          kind: "Middleware"
          name: "{{ .Globe.Name }}"
          namespace: "{{ .Globe.Namespace }}"
        }
        output: spec: parameters: template: metadata: annotations: {
          "upgrade-preaction": "{{ .Step.prepare.output }}"
        }
"""
        )
        (pkg_dir / "configurations" / "demo-upgrade-extra.yaml").write_text(
            """apiVersion: middleware.cn/v1
kind: MiddlewareConfiguration
metadata:
  name: demo-upgrade-extra
spec:
  template: |
    apiVersion: v1
    kind: ConfigMap
    metadata:
      name: upgrade-extra
    data:
      setting: published
"""
        )
        pre_actions_yaml = """  preActions:
    - name: demo-upgrade-prepare
      parameters: {}
      exposed: false
"""
        configs_yaml = """  configurations:
    - name: demo-upgrade-extra
      values: {}
"""

    (pkg_dir / "baselines" / "standard.yaml").write_text(
        f"""apiVersion: middleware.cn/v1
kind: MiddlewareBaseline
metadata:
  name: demo-upgrade-std
  annotations:
    baselineName: Standard
    mode: Single
spec:
  gvk:
    group: apps
    version: v1
    kind: Deployment
  necessary:
    version: '{{"type":"version","label":"Version","required":true,"default":"7.2.7"}}'
{pre_actions_yaml}  parameters:
    replicas: 1
    minReadySeconds: {min_ready}
    selector:
      matchLabels:
        app: "{{{{ .Globe.Name }}}}"
    template:
      metadata:
        labels:
          app: "{{{{ .Globe.Name }}}}"
      spec:
        containers:
          - name: app
            image: redis:7.2.7-alpine
            imagePullPolicy: IfNotPresent
            resources:
              requests:
                cpu: 50m
                memory: 64Mi
              limits:
                cpu: 100m
                memory: 128Mi
{configs_yaml}"""
    )
    return pkg_dir


def _check_updating(mid, expected_status, expected_reason):
    conditions = [c for c in mid["status"]["conditions"] if c["type"] == "Updating"]
    check(len(conditions) == 1, f"Expected a single Updating condition, got {conditions}")
    current = conditions[0]
    check(current["status"] == expected_status and current["reason"] == expected_reason
          and current["observedGeneration"] == mid["metadata"]["generation"]
          and "from 1.0.0 to 2.0.0" in current["message"], f"Unexpected upgrade result: {current}")
    return current


def run_pending_upgrade(ctx: PeriodicContext):
    ensure_local_images([ctx.candidate_image, KUBECTL_IMAGE, "redis:7.2.7-alpine"])
    load_kind_images(ctx, [ctx.candidate_image, KUBECTL_IMAGE, "redis:7.2.7-alpine"])
    deploy_opensaola_helm(ctx)

    ns = "periodic-upgrade"
    _create_namespace_wait_default_sa(ns)

    pkg1 = _write_demo_package(ctx.work_dir, "1.0.0", with_extras=False)
    pkg2 = _write_demo_package(ctx.work_dir, "2.0.0", with_extras=True)
    saola_cmd(ctx, "validate", str(pkg1))
    saola_cmd(ctx, "validate", str(pkg2))

    saola_cmd(ctx, "install", str(pkg1), "--name", "demo-1.0.0", "--pkg-namespace", "middleware-operator", "--wait", "3m")
    wait_package_ready("demo-1.0.0")

    mid_file = ctx.work_dir / "upgrade-app.json"
    mid_file.write_text(json.dumps({
        "apiVersion": "middleware.cn/v1",
        "kind": "Middleware",
        "metadata": {"name": "upgrade-app", "namespace": ns},
        "spec": {"baseline": "demo-upgrade-std", "necessary": {"version": "7.2.7"}},
    }))
    saola_cmd(ctx, "create", "-f", str(mid_file), "-n", ns)
    wait_for(
        "MID upgrade-app Available at v1.0.0",
        lambda: available_at_generation(kubectl_json(ns, "mid", "upgrade-app"), "ApplyCluster"),
        timeout=240,
        diagnose=lambda: dump_cluster_diagnostics([ns]),
    )
    kubectl(ns, "rollout", "status", "deploy/upgrade-app", "--timeout=120s", timeout=135)
    mid_v1 = kubectl_json(ns, "mid", "upgrade-app")
    dep_v1 = kubectl_json(ns, "deploy", "upgrade-app")
    mid_gen = mid_v1["metadata"]["generation"]
    dep_uid = dep_v1["metadata"]["uid"]

    saola_cmd(ctx, "install", str(pkg2), "--name", "demo-2.0.0", "--pkg-namespace", "middleware-operator", "--wait", "3m")
    wait_package_ready("demo-2.0.0")

    vap_name = "opensaola-periodic-block-upgrade-deploy"
    denial = "injected transient Deployment write failure"
    vap = {
        "apiVersion": "admissionregistration.k8s.io/v1",
        "kind": "ValidatingAdmissionPolicy",
        "metadata": {"name": vap_name},
        "spec": {
            "failurePolicy": "Fail",
            "matchConstraints": {
                "resourceRules": [{
                    "apiGroups": ["apps"],
                    "apiVersions": ["v1"],
                    "operations": ["UPDATE"],
                    "resources": ["deployments"],
                    "scope": "Namespaced",
                }]
            },
            "validations": [{
                "expression": "object.metadata.name != 'upgrade-app'",
                "message": denial,
            }],
        },
    }
    binding = {
        "apiVersion": "admissionregistration.k8s.io/v1",
        "kind": "ValidatingAdmissionPolicyBinding",
        "metadata": {"name": vap_name},
        "spec": {
            "policyName": vap_name,
            "validationActions": ["Deny"],
            "matchResources": {
                "namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": ns}}
            },
        },
    }

    try:
        apply_json(vap)
        apply_json(binding)

        # Creating the binding does not mean admission is enforcing it yet.
        # Prove that this Deployment update is denied before starting the upgrade.
        wait_for(
            "injected Deployment admission denial",
            lambda: denial in run_expect_fail(
                "kubectl", "-n", ns, "patch", "deployment/upgrade-app",
                "--dry-run=server", "--type=merge", "-p", '{"spec":{"minReadySeconds":7}}',
                timeout=10,
            ),
            timeout=60,
            interval=1,
        )
        kubectl(ns, "annotate", "mid", "upgrade-app", "middleware.cn/update=2.0.0")

        def observe_interrupted():
            m = kubectl_json(ns, "mid", "upgrade-app")
            if not m:
                return None
            ann = (m.get("metadata") or {}).get("annotations", {})
            st = m.get("status") or {}
            if (
                st.get("state") == "Unavailable"
                and denial in st.get("reason", "")
                and ann.get("middleware.cn/pending-upgrade")
                and "middleware.cn/update" not in ann
                and kubectl_json(ns, "cm", "upgrade-extra")
                and kubectl_json(ns, "cm", "upgrade-preaction-counter")
            ):
                return m
            return None

        mid_interrupted = wait_for(
            "MID upgrade-app interrupted with pending-upgrade receipt",
            observe_interrupted,
            timeout=180,
            diagnose=lambda: dump_cluster_diagnostics([ns]),
        )
        check(mid_interrupted["metadata"]["generation"] == mid_gen, f"Unexpected generation change on MID: {mid_interrupted['metadata']['generation']} vs {mid_gen}")
        receipt = json.loads(mid_interrupted["metadata"]["annotations"]["middleware.cn/pending-upgrade"])
        check(bool(receipt.get("id")) and receipt.get("primaryGeneration") == mid_gen, f"Unexpected pending-upgrade receipt: {receipt}")

        failure = _check_updating(mid_interrupted, "False", "UpdatingFailed")
        check("injected transient Deployment write failure" in failure["message"], f"Lost failure cause: {failure}")
        counter_cm = kubectl_json(ns, "cm", "upgrade-preaction-counter")
        check((counter_cm.get("data") or {}).get("count") == "1", f"Expected preAction count 1, got {counter_cm}")
        extra_cm = kubectl_json(ns, "cm", "upgrade-extra")
        check((extra_cm.get("data") or {}).get("setting") == "published", f"Unexpected upgrade-extra CM: {extra_cm}")
        dep_blocked = kubectl_json(ns, "deploy", "upgrade-app")
        check((dep_blocked["spec"].get("minReadySeconds") or 0) == 0, f"Deployment unexpectedly updated while blocked: {dep_blocked['spec'].get('minReadySeconds')}")

        kubectl(ns, "patch", "cm", "upgrade-extra", "--type=merge", "-p", json.dumps({"data": {"setting": "external"}}))
        extra_rv = kubectl_json(ns, "cm", "upgrade-extra")["metadata"]["resourceVersion"]

        mgr_selector = "app.kubernetes.io/name=opensaola,app.kubernetes.io/instance=opensaola"
        old_mgr = kubectl_json("opensaola-system", "pods", label_selector=mgr_selector)["items"]
        check(len(old_mgr) >= 1, "Expected manager pod")
        old_mgr_uid = old_mgr[0]["metadata"]["uid"]
        kubectl("opensaola-system", "delete", "pod", "-l", mgr_selector)
        wait_for("replacement manager pod Ready", lambda: (
            any(p["metadata"]["uid"] != old_mgr_uid and pod_ready(p) for p in kubectl_json("opensaola-system", "pods", label_selector=mgr_selector)["items"])
        ), timeout=180)

        # Wait briefly while blocker still active so restarted manager hits at least one blocked retry.
        time.sleep(5)
        mid_after_mgr_restart = kubectl_json(ns, "mid", "upgrade-app")
        check(_check_updating(mid_after_mgr_restart, "False", "UpdatingFailed")["lastTransitionTime"] == failure["lastTransitionTime"],
              "Blocked retries should not reset the failure transition time")
        check(bool((mid_after_mgr_restart.get("metadata") or {}).get("annotations", {}).get("middleware.cn/pending-upgrade")),
              f"pending-upgrade lost across manager restart: {mid_after_mgr_restart}")
    finally:
        run("kubectl", "delete", "validatingadmissionpolicybinding", vap_name, "--ignore-not-found")
        run("kubectl", "delete", "validatingadmissionpolicy", vap_name, "--ignore-not-found")

    wait_for(
        "MID upgrade-app converged on SAME generation after unblocking",
        lambda: (
            (m := kubectl_json(ns, "mid", "upgrade-app"))
            and available_at_generation(m, "ApplyCluster")
            and "middleware.cn/pending-upgrade" not in (m.get("metadata") or {}).get("annotations", {})
            and (m.get("metadata") or {}).get("labels", {}).get("middleware.cn/packageversion") == "2.0.0"
        ),
        timeout=240,
        diagnose=lambda: dump_cluster_diagnostics([ns]),
    )
    kubectl(ns, "rollout", "status", "deploy/upgrade-app", "--timeout=120s", timeout=135)

    mid_final = kubectl_json(ns, "mid", "upgrade-app")
    success = _check_updating(mid_final, "True", "UpdatingSuccess")
    dep_final = kubectl_json(ns, "deploy", "upgrade-app")
    check(mid_final["metadata"]["generation"] == mid_gen, f"MID generation changed after resume: {mid_final['metadata']['generation']} != {mid_gen}")
    check(dep_final["metadata"]["uid"] == dep_uid, f"Deployment UID changed: {dep_final['metadata']['uid']} != {dep_uid}")
    check(dep_final["spec"].get("minReadySeconds") == 7, f"Expected minReadySeconds=7 after resume, got {dep_final['spec'].get('minReadySeconds')}")
    tpl_ann = dep_final["spec"]["template"]["metadata"].get("annotations", {})
    check(tpl_ann.get("upgrade-preaction") == "saved", f"Expected stamped annotation upgrade-preaction=saved, got {tpl_ann}")
    check("middleware.cn/pending-upgrade" not in (dep_final["metadata"].get("annotations") or {}), "Deployment leaked pending-upgrade annotation")

    extra_after = kubectl_json(ns, "cm", "upgrade-extra")
    check((extra_after.get("data") or {}).get("setting") == "external", f"External Configuration edit overwritten: {extra_after}")
    check(extra_after["metadata"]["resourceVersion"] == extra_rv, f"Configuration RV changed during same-gen resume: {extra_after['metadata']['resourceVersion']} != {extra_rv}")

    counter_after = kubectl_json(ns, "cm", "upgrade-preaction-counter")
    check((counter_after.get("data") or {}).get("count") == "1", f"PreAction re-executed across retry/restart! count={counter_after}")

    steady_rv = dep_final["metadata"]["resourceVersion"]
    time.sleep(10)
    check(_check_updating(kubectl_json(ns, "mid", "upgrade-app"), "True", "UpdatingSuccess") == success,
          "Steady reconciliation changed the upgrade result")
    dep_steady = kubectl_json(ns, "deploy", "upgrade-app")
    check(dep_steady["metadata"]["resourceVersion"] == steady_rv, f"Unexpected Deployment write during steady state: {dep_steady['metadata']['resourceVersion']} != {steady_rv}")

    _delete_middleware_and_wait(ctx, ns, "upgrade-app", "deployment")
    saola_cmd(ctx, "uninstall", "demo-1.0.0", "--wait", "3m", timeout=210)
    saola_cmd(ctx, "uninstall", "demo-2.0.0", "--wait", "3m", timeout=210)
    return {
        "midGeneration": mid_gen,
        "updatingFailed": failure,
        "updatingSuccess": success,
        "deploymentUID": dep_uid,
        "minReadySecondsAfter": dep_final["spec"]["minReadySeconds"],
        "preActionExecutions": 1,
        "configMapPreservedRV": extra_rv,
        "steadyResourceVersion": steady_rv,
    }


# ---------------------------------------------------------------------------
# Case 2: ZooKeeper 3-worker leader failover + restart MiddlewareAction
# ---------------------------------------------------------------------------
def _zk_srvr(ns: str, pod_name: str):
    out = kubectl(
        ns, "exec", pod_name, "--", "sh", "-ec",
        "out=$(echo srvr | nc -w 5 127.0.0.1 2181 2>/dev/null || true); "
        "if [ -n \"$out\" ]; then printf '%s\\n' \"$out\"; "
        "else /apache-zookeeper-3.9.4-bin/bin/zkServer.sh status; fi",
        timeout=30,
    )
    mode_match = re.search(r"Mode:\s*(\S+)", out)
    if not mode_match:
        raise RuntimeError(f"Could not parse ZooKeeper mode from {pod_name}: {out}")
    return mode_match.group(1).lower()


def _zk_proc_token(ns: str, pod_name: str):
    return kubectl(
        ns, "exec", pod_name, "--", "sh", "-ec",
        "awk '{print $22}' /proc/1/stat 2>/dev/null || ps -o pid=,lstart= | head -n 1",
        timeout=30,
    ).strip()


def run_zookeeper(ctx: PeriodicContext):
    ensure_local_images([
        ctx.candidate_image,
        KUBECTL_IMAGE,
        "harbor.middleware.com/middleware/zookeeper-operator:v1.3.3",
        "harbor.middleware.com/middleware/zookeeper:v3.9.4-1.0.0-zk",
    ])
    load_kind_images(ctx, [
        ctx.candidate_image,
        KUBECTL_IMAGE,
        "harbor.middleware.com/middleware/zookeeper-operator:v1.3.3",
        "harbor.middleware.com/middleware/zookeeper:v3.9.4-1.0.0-zk",
    ])
    deploy_opensaola_helm(ctx)

    pkg_commit, _ = install_exported_package(ctx, "zookeeper", "1.3.4-1.0.0", "zookeeper-source")

    ns = "periodic-zk"
    _create_namespace_wait_default_sa(ns)

    mo_file = ctx.work_dir / "zk-mo.json"
    mo_file.write_text(json.dumps({
        "apiVersion": "middleware.cn/v1",
        "kind": "MiddlewareOperator",
        "metadata": {"name": "zk-op", "namespace": ns},
        "spec": {
            "baseline": "zookeeper-operator-standard",
            "globe": {"repository": "harbor.middleware.com", "project": "middleware"},
        },
    }))
    saola_cmd(ctx, "create", "-f", str(mo_file), "-n", ns)
    wait_for("ZooKeeper MO Available", lambda: available_at_generation(kubectl_json(ns, "mo", "zk-op"), "ApplyOperator"), timeout=240)
    kubectl(ns, "rollout", "status", "deploy/zk-op", "--timeout=240s", timeout=255)

    mid_name = "zk-ha"
    mid_file = ctx.work_dir / "zk-mid.json"
    mid_file.write_text(json.dumps({
        "apiVersion": "middleware.cn/v1",
        "kind": "Middleware",
        "metadata": {"name": mid_name, "namespace": ns},
        "spec": {
            "baseline": "zookeeper-cluster",
            "necessary": {
                "repository": "harbor.middleware.com/middleware",
                "version": "3.9.4",
                "resource": {
                    "zookeeper": {
                        "replicas": 3,
                        "requests": {"cpu": "200m", "memory": "256Mi"},
                        "limits": {"cpu": "500m", "memory": "1Gi"},
                        "volume": {"size": "1Gi", "storageClass": "standard"},
                    }
                },
            },
            "preActions": [{
                "name": "pre-zookeeper-affinity",
                "parameters": {
                    "podAntiAffinityTopologKey": "kubernetes.io/hostname",
                    "podAntiAffinity": "hard",
                    "nodeAffinity": {},
                },
            }],
            # Ensure label app=<name> exists so topologySpreadConstraints selector matches all members.
            "parameters": {
                "pod": {
                    "labels": {"app": mid_name},
                    "env": [
                        {"name": "TZ", "value": "Asia/Shanghai"},
                        {"name": "ZK_SERVER_HEAP", "value": "256"},
                    ],
                }
            },
        },
    }))
    saola_cmd(ctx, "create", "-f", str(mid_file), "-n", ns)
    wait_for(
        "ZooKeeper MID Available",
        lambda: available_at_generation(kubectl_json(ns, "mid", mid_name), "ApplyCluster"),
        timeout=420,
        diagnose=lambda: dump_cluster_diagnostics([ns]),
    )
    pods = _wait_pods_prefix(ns, f"{mid_name}-", 3, timeout=420)
    node_set = {p["spec"]["nodeName"] for p in pods}
    check(len(node_set) == 3, f"Expected 3 ZK pods across 3 distinct nodes, got nodes {[p['spec']['nodeName'] for p in pods]}")

    pvcs = sorted(kubectl_json(ns, "pvc")["items"], key=lambda c: c["metadata"]["name"])
    check(len(pvcs) == 3 and all(c["status"].get("phase") == "Bound" for c in pvcs), f"Expected 3 Bound PVCs, got {pvcs}")
    pvc_uids_before = {c["metadata"]["name"]: c["metadata"]["uid"] for c in pvcs}

    def collect_roles(pod_names):
        roles = {}
        for pn in pod_names:
            try:
                roles[pn] = _zk_srvr(ns, pn)
            except Exception:
                roles[pn] = "unavailable"
        return roles

    pod_names = [p["metadata"]["name"] for p in pods]
    roles_initial = wait_for(
        "ZooKeeper initial quorum (1 leader + 2 followers)",
        lambda: (
            (r := collect_roles(pod_names))
            and list(r.values()).count("leader") == 1
            and list(r.values()).count("follower") == 2
            and r
        ),
        timeout=180,
    )
    leader_pod = next(k for k, v in roles_initial.items() if v == "leader")
    leader_obj = next(p for p in pods if p["metadata"]["name"] == leader_pod)
    leader_uid_before = leader_obj["metadata"]["uid"]
    leader_node = leader_obj["spec"]["nodeName"]

    tok = uuid.uuid4().hex[:8]
    znode1 = f"/periodic-zk-{tok}-1"
    val1 = f"value-1-{tok}"
    znode2 = f"/periodic-zk-{tok}-2"
    val2 = f"value-2-{tok}"
    zk_cli = "CLIENT_JVMFLAGS='-Xmx128m -Dzookeeper.fips-mode=false' /apache-zookeeper-3.9.4-bin/bin/zkCli.sh -waitforconnection -timeout 10000"

    svcs = kubectl_json(ns, "services")["items"]
    client_svcs = [
        s["metadata"]["name"]
        for s in svcs
        if (s.get("spec") or {}).get("clusterIP") not in (None, "", "None")
        and any(p.get("port") == 2181 for p in (s.get("spec") or {}).get("ports", []))
    ]
    check(bool(client_svcs), f"Could not find ZooKeeper client Service in {svcs}")
    zk_svc = f"{mid_name}-client" if f"{mid_name}-client" in client_svcs else client_svcs[0]
    zk_fqdn = f"{zk_svc}.{ns}.svc.cluster.local:2181"
    cred_secret = kubectl_json(ns, "secret", f"{mid_name}-credential") or {}
    cred_raw = ((cred_secret.get("data") or {}).get("endpoint")) or ""
    cred_ep = base64.b64decode(cred_raw).decode("utf-8", errors="replace") if cred_raw else ""
    cred_observation = {
        "credentialEndpoint": cred_ep,
        "actualClientService": zk_svc,
        "matchesActualService": cred_ep.startswith(f"{zk_svc}."),
    }

    kubectl(ns, "exec", pod_names[0], "--", "sh", "-ec", f"{zk_cli} -server {zk_fqdn} create {znode1} {val1}")
    for pn in pod_names:
        out = kubectl(ns, "exec", pn, "--", "sh", "-ec", f"{zk_cli} -server 127.0.0.1:2181 get {znode1}")
        check(val1 in out, f"{pn} failed to read {znode1}: {out}")

    uncordoned = False
    try:
        run("kubectl", "cordon", leader_node)
        kubectl(ns, "delete", "pod", leader_pod)
        wait_for(
            f"leader pod {leader_pod} replacement Pending on cordoned node",
            lambda: (
                (p := kubectl_json(ns, "pod", leader_pod))
                and p["metadata"]["uid"] != leader_uid_before
                and p.get("status", {}).get("phase") == "Pending"
            ),
            timeout=120,
        )
        remaining = [pn for pn in pod_names if pn != leader_pod]
        roles_degraded = wait_for(
            "remaining 2 ZooKeeper members form quorum (1 leader + 1 follower)",
            lambda: (
                (r := collect_roles(remaining))
                and list(r.values()).count("leader") == 1
                and list(r.values()).count("follower") == 1
                and r
            ),
            timeout=180,
        )
        kubectl(ns, "exec", remaining[0], "--", "sh", "-ec", f"{zk_cli} -server {zk_fqdn} create {znode2} {val2}")
        for pn in remaining:
            out = kubectl(ns, "exec", pn, "--", "sh", "-ec", f"{zk_cli} -server 127.0.0.1:2181 get {znode2}")
            check(val2 in out, f"Degraded member {pn} failed to read {znode2}: {out}")
    finally:
        run("kubectl", "uncordon", leader_node)
        uncordoned = True
    check(uncordoned, "Expected node uncordon")

    pods_rejoined = _wait_pods_prefix(ns, f"{mid_name}-", 3, timeout=300)
    roles_rejoined = wait_for(
        "ZooKeeper restored 3-member quorum (1 leader + 2 followers)",
        lambda: (
            (r := collect_roles(pod_names))
            and list(r.values()).count("leader") == 1
            and list(r.values()).count("follower") == 2
            and r
        ),
        timeout=180,
    )
    for pn in pod_names:
        out1 = kubectl(ns, "exec", pn, "--", "sh", "-ec", f"{zk_cli} -server 127.0.0.1:2181 get {znode1}")
        out2 = kubectl(ns, "exec", pn, "--", "sh", "-ec", f"{zk_cli} -server 127.0.0.1:2181 get {znode2}")
        check(val1 in out1 and val2 in out2, f"Rejoined {pn} data mismatch: znode1={out1!r} znode2={out2!r}")

    pvcs_after_failover = {c["metadata"]["name"]: c["metadata"]["uid"] for c in kubectl_json(ns, "pvc")["items"]}
    check(pvcs_after_failover == pvc_uids_before, f"PVC UIDs changed across leader failover: {pvcs_after_failover} != {pvc_uids_before}")

    # Phase 2: restart Action observation window
    baseline_procs = {}
    for p in pods_rejoined:
        pn = p["metadata"]["name"]
        c_status = (p.get("status") or {}).get("containerStatuses", [{}])[0]
        started_at = ((c_status.get("state") or {}).get("running") or {}).get("startedAt", "")
        baseline_procs[pn] = {
            "uid": p["metadata"]["uid"],
            "restartCount": c_status.get("restartCount", 0),
            "startedAt": started_at,
            "procToken": _zk_proc_token(ns, pn),
        }

    saola_cmd(ctx, "run", "zookeeper-restart", "--middleware", mid_name, "-n", ns, "--wait", "3m", timeout=210)
    zk_cr = kubectl_json(ns, "zookeepercluster", mid_name)
    zk_ann = (zk_cr.get("metadata") or {}).get("annotations", {})
    ma_list = [
        a for a in kubectl_json(ns, "middlewareaction")["items"]
        if (a.get("spec") or {}).get("middlewareName") == mid_name
    ]
    check(bool(ma_list), "Expected MiddlewareAction record for zookeeper-restart")
    action_receipt = {
        "actionName": ma_list[-1]["metadata"]["name"],
        "actionState": (ma_list[-1].get("status") or {}).get("state"),
        "maintenanceLock": zk_ann.get("middleware.maintenance.lock"),
        "maintenanceStep": zk_ann.get("middleware.maintenance.step"),
    }
    check(action_receipt["actionState"] == "Available", f"Unexpected restart action state: {action_receipt}")
    check(action_receipt["maintenanceLock"] == "graceful-restart", f"Expected maintenance lock annotation, got {zk_ann}")

    observe_seconds = int(os.environ.get("PERIODIC_ZK_RESTART_OBSERVE_SECONDS", "60"))
    deadline = time.monotonic() + observe_seconds
    restarted_members = {}
    while time.monotonic() < deadline and len(restarted_members) < 3:
        for pn in pod_names:
            if pn in restarted_members:
                continue
            p = kubectl_json(ns, "pod", pn)
            if not pod_ready(p):
                continue
            c_status = (p.get("status") or {}).get("containerStatuses", [{}])[0]
            started_at = ((c_status.get("state") or {}).get("running") or {}).get("startedAt", "")
            before = baseline_procs[pn]
            try:
                proc_tok = _zk_proc_token(ns, pn)
            except Exception:
                proc_tok = before["procToken"]
            if (
                p["metadata"]["uid"] != before["uid"]
                or started_at != before["startedAt"]
                or c_status.get("restartCount", 0) != before["restartCount"]
                or proc_tok != before["procToken"]
            ):
                restarted_members[pn] = {
                    "uidChanged": p["metadata"]["uid"] != before["uid"],
                    "startedAt": started_at,
                    "restartCount": c_status.get("restartCount", 0),
                    "procTokenChanged": proc_tok != before["procToken"],
                }
        if len(restarted_members) == 3:
            break
        time.sleep(5)

    restart_observation = {
        "observeSeconds": observe_seconds,
        "restartedCount": len(restarted_members),
        "restartedMembers": restarted_members,
        "outcome": "restarted" if len(restarted_members) == 3 else "not-realized-by-operator",
        "attribution": "business-operator-does-not-consume-maintenance-annotations" if len(restarted_members) < 3 else "ok",
    }

    _wait_pods_prefix(ns, f"{mid_name}-", 3, timeout=180)
    roles_after_restart = wait_for(
        "ZooKeeper healthy quorum after restart",
        lambda: (
            (r := collect_roles(pod_names))
            and list(r.values()).count("leader") == 1
            and list(r.values()).count("follower") == 2
            and r
        ),
        timeout=180,
    )
    for pn in pod_names:
        out1 = kubectl(ns, "exec", pn, "--", "sh", "-ec", f"{zk_cli} -server 127.0.0.1:2181 get {znode1}")
        out2 = kubectl(ns, "exec", pn, "--", "sh", "-ec", f"{zk_cli} -server 127.0.0.1:2181 get {znode2}")
        check(val1 in out1 and val2 in out2, f"Post-restart {pn} data mismatch")

    _delete_middleware_and_wait(ctx, ns, mid_name, "zookeepercluster")
    saola_cmd(ctx, "delete", "operator", "zk-op", "-n", ns, "--wait", "5m", timeout=330)
    saola_cmd(ctx, "uninstall", "zookeeper-source", "--wait", "5m", timeout=330)
    return {
        "packageCommit": pkg_commit,
        "credentialEndpointObservation": cred_observation,
        "initialRoles": roles_initial,
        "degradedRoles": roles_degraded,
        "rejoinedRoles": roles_rejoined,
        "actionSubmitted": action_receipt,
        "restartObservation": restart_observation,
        "postRestartRoles": roles_after_restart,
    }


# ---------------------------------------------------------------------------
# Case 3: MinIO 4-member degraded R/W + rejoin + Dual-AZ Dual-StorageClass check
# ---------------------------------------------------------------------------
def _mc_exec(client_ns: str, script: str, timeout=90):
    return kubectl(client_ns, "exec", "minio-client", "--", "/bin/sh", "-ec", script, timeout=timeout)


def _mc_put_and_sha(client_ns: str, endpoint: str, password: str, bucket: str, key: str, size_kib: int = 64):
    out = _mc_exec(
        client_ns,
        f"""
        set -eu
        dd if=/dev/urandom bs=1024 count={size_kib} of=/tmp/{key} 2>/dev/null
        sum=$(sha256sum /tmp/{key})
        sum=${{sum%% *}}
        mc --config-dir=/tmp/mc alias set target "{endpoint}" minio "{password}" >/dev/null
        mc --config-dir=/tmp/mc cp /tmp/{key} "target/{bucket}/{key}" >/dev/null
        rm -f /tmp/{key}
        printf '%s' "$sum"
        """,
    )
    return out.strip()


def _mc_get_sha(client_ns: str, endpoint: str, password: str, bucket: str, key: str):
    out = _mc_exec(
        client_ns,
        f"""
        set -eu
        mc --config-dir=/tmp/mc alias set target "{endpoint}" minio "{password}" >/dev/null
        mc --config-dir=/tmp/mc cp "target/{bucket}/{key}" /tmp/dl-{key} >/dev/null
        sum=$(sha256sum /tmp/dl-{key})
        sum=${{sum%% *}}
        rm -f /tmp/dl-{key}
        printf '%s' "$sum"
        """,
    )
    return out.strip()


def run_minio(ctx: PeriodicContext):
    setup_at_deletion = {}

    def delete_minio(ns, name):
        # Background deletion removes the Job before its Pods. Verify collection
        # before deleting the namespace, keeping the initial observation too.
        remaining = _delete_middleware_and_wait(ctx, ns, name, "statefulset")
        setup_at_deletion[name] = remaining

        def collected():
            nonlocal remaining
            remaining = _setup_job_pods(ns, name)
            return not remaining

        if remaining:
            wait_for(
                f"MinIO setup Pods for {ns}/{name} deleted",
                collected, timeout=180, interval=1,
                diagnose=lambda: dump_cluster_diagnostics([ns]),
            )
        return remaining

    images = [
        ctx.candidate_image,
        KUBECTL_IMAGE,
        "harbor.middleware.com/middleware/minio:RELEASE.2025-04-03T14-56-28Z",
        "harbor.middleware.com/middleware/minio-mc:RELEASE.2025-08-13T08-35-41Z",
        "harbor.middleware.com/middleware/alpine:3.20-base",
    ]
    ensure_local_images(images)
    load_kind_images(ctx, images)
    deploy_opensaola_helm(ctx)

    pkg_commit, _ = install_exported_package(ctx, "minio", "1.7.0-1.0.0", "minio-source")

    client_ns = "periodic-minio-client"
    _create_namespace_wait_default_sa(client_ns)
    apply_json({
        "apiVersion": "v1",
        "kind": "Pod",
        "metadata": {"name": "minio-client", "namespace": client_ns},
        "spec": {
            "containers": [{
                "name": "mc",
                "image": "harbor.middleware.com/middleware/minio-mc:RELEASE.2025-08-13T08-35-41Z",
                "imagePullPolicy": "IfNotPresent",
                "command": ["/bin/sh", "-c", "sleep 3600"],
                "resources": {"requests": {"cpu": "50m", "memory": "64Mi"}, "limits": {"cpu": "200m", "memory": "256Mi"}},
            }],
        },
    })
    kubectl(client_ns, "wait", "--for=condition=Ready", "pod/minio-client", "--timeout=120s")

    zones = _node_zone_map()
    check(len(zones) == 4, f"Expected 4 worker nodes, got {zones}")

    # Part A: 4-member distributed degraded R/W + rejoin
    ns = "periodic-minio"
    _create_namespace_wait_default_sa(ns)
    password = "PeriodicMinio42"
    mid_name = "minio-ha"
    mid_file = ctx.work_dir / "minio-ha.json"
    mid_file.write_text(json.dumps({
        "apiVersion": "middleware.cn/v1",
        "kind": "Middleware",
        "metadata": {"name": mid_name, "namespace": ns},
        "spec": {
            "baseline": "minio-highly-available",
            "necessary": {
                "version": "RELEASE.2025-04-03T14-56-28Z",
                "repository": "harbor.middleware.com/middleware",
                "password": password,
                "resource": {
                    "minio": {
                        "replicas": 4,
                        "requests": {"cpu": "100m", "memory": "256Mi"},
                        "limits": {"cpu": "500m", "memory": "512Mi"},
                        "volume": {"size": "1Gi", "storageClass": "standard"},
                    }
                },
            },
            "preActions": [{
                "name": "pre-minio-affinity",
                "parameters": {
                    "podAntiAffinityTopologKey": "kubernetes.io/hostname",
                    "podAntiAffinity": "hard",
                    "nodeAffinity": {},
                },
            }],
        },
    }))
    saola_cmd(ctx, "create", "-f", str(mid_file), "-n", ns)
    wait_for(
        "MinIO MID minio-ha Available",
        lambda: available_at_generation(kubectl_json(ns, "mid", mid_name), "ApplyCluster"),
        timeout=420,
        diagnose=lambda: dump_cluster_diagnostics([ns]),
    )
    pods = _wait_pods_prefix(ns, f"{mid_name}-", 4, timeout=420)
    pod_nodes = {p["metadata"]["name"]: p["spec"]["nodeName"] for p in pods}
    check(len(set(pod_nodes.values())) == 4, f"Expected 4 MinIO pods on 4 distinct nodes, got {pod_nodes}")
    pvcs = wait_for(
        "4 Bound MinIO PVCs",
        lambda: (
            (cs := sorted(kubectl_json(ns, "pvc")["items"], key=lambda c: c["metadata"]["name"]))
            and len(cs) == 4
            and all((c.get("status") or {}).get("phase") == "Bound" for c in cs)
            and cs
        ),
        timeout=120,
        diagnose=lambda: dump_cluster_diagnostics([ns]),
    )
    pvc_uids = {c["metadata"]["name"]: c["metadata"]["uid"] for c in pvcs}

    wait_for(
        "minio-setup Job Succeeded",
        lambda: any(
            j["metadata"]["name"].startswith(f"{mid_name}-setup-") and (j.get("status") or {}).get("succeeded", 0) >= 1
            for j in kubectl_json(ns, "jobs")["items"]
        ),
        timeout=180,
    )

    svc_ep = f"http://{mid_name}-svc.{ns}.svc.cluster.local:9000"
    peer_eps = {i: f"http://{mid_name}-{i}-peer.{ns}.svc.cluster.local:9000" for i in range(4)}

    sha1 = _mc_put_and_sha(client_ns, svc_ep, password, "minio-test", "obj-1.bin")
    for idx, ep in peer_eps.items():
        got = _mc_get_sha(client_ns, ep, password, "minio-test", "obj-1.bin")
        check(got == sha1, f"Peer {idx} returned wrong SHA-256 for obj-1.bin: {got} != {sha1}")

    victim = f"{mid_name}-3"
    victim_uid = next(p["metadata"]["uid"] for p in pods if p["metadata"]["name"] == victim)
    apply_json({
        "apiVersion": "v1",
        "kind": "ResourceQuota",
        "metadata": {"name": "limit-pods", "namespace": ns},
        "spec": {"hard": {"pods": "100"}},
    })
    try:
        used_before = int(
            wait_for(
                "ResourceQuota baseline used.pods count",
                lambda: (kubectl_json(ns, "resourcequota", "limit-pods").get("status") or {}).get("used", {}).get("pods"),
                timeout=30,
            )
        )
        check(used_before >= 4, f"Expected at least 4 pods accounted in ResourceQuota, got {used_before}")
        quota_cap = str(used_before - 1)
        kubectl(ns, "patch", "resourcequota", "limit-pods", "--type=merge", "-p", json.dumps({"spec": {"hard": {"pods": quota_cap}}}))
        wait_for(
            f"ResourceQuota hard.pods synced to {quota_cap}",
            lambda: (kubectl_json(ns, "resourcequota", "limit-pods").get("status") or {}).get("hard", {}).get("pods") == quota_cap,
            timeout=30,
        )
        kubectl(ns, "delete", "pod", victim)
        member_re = re.compile(re.escape(f"{mid_name}-") + r"[0-9]+$")
        wait_for(f"{victim} deleted and blocked at 3 members by ResourceQuota", lambda: (
            not kubectl_json(ns, "pod", victim)
            and len([p for p in kubectl_json(ns, "pods")["items"] if member_re.match(p["metadata"]["name"])]) == 3
        ), timeout=120)

        # Wait briefly and verify StatefulSet remains unable to recreate the 4th pod under quota.
        time.sleep(5)
        check(not kubectl_json(ns, "pod", victim), f"{victim} unexpectedly recreated despite ResourceQuota pods={quota_cap}")

        sha2 = _mc_put_and_sha(client_ns, svc_ep, password, "minio-test", "obj-2.bin")
        for ep in [svc_ep, peer_eps[0], peer_eps[1], peer_eps[2]]:
            check(_mc_get_sha(client_ns, ep, password, "minio-test", "obj-1.bin") == sha1, f"Degraded obj-1 mismatch at {ep}")
            check(_mc_get_sha(client_ns, ep, password, "minio-test", "obj-2.bin") == sha2, f"Degraded obj-2 mismatch at {ep}")
    finally:
        run("kubectl", "-n", ns, "delete", "resourcequota", "limit-pods", "--ignore-not-found")

    rejoined_pods = _wait_pods_prefix(ns, f"{mid_name}-", 4, timeout=300)
    rejoined_uid = next(p["metadata"]["uid"] for p in rejoined_pods if p["metadata"]["name"] == victim)
    check(rejoined_uid != victim_uid, f"Expected new UID for rejoined {victim}")

    t_start = time.monotonic()
    transient_errors = []
    for ep in [svc_ep, *peer_eps.values()]:
        deadline = time.monotonic() + 90
        while True:
            try:
                g1 = _mc_get_sha(client_ns, ep, password, "minio-test", "obj-1.bin")
                g2 = _mc_get_sha(client_ns, ep, password, "minio-test", "obj-2.bin")
                check(g1 == sha1 and g2 == sha2, f"SHA mismatch after rejoin at {ep}: {(g1, sha1, g2, sha2)}")
                break
            except Exception as exc:
                transient_errors.append(f"{ep}: {exc}")
                if time.monotonic() >= deadline:
                    raise
                time.sleep(2)
    rejoin_readable_s = round(time.monotonic() - t_start, 2)
    pvcs_after = {c["metadata"]["name"]: c["metadata"]["uid"] for c in kubectl_json(ns, "pvc")["items"]}
    check(pvcs_after == pvc_uids, f"MinIO PVC UIDs changed across member rejoin: {pvcs_after} != {pvc_uids}")

    orphaned_ha = delete_minio(ns, mid_name)

    # Part B: Dual-AZ control (single valid SC) + dual-SC check
    apply_json({
        "apiVersion": "storage.k8s.io/v1",
        "kind": "StorageClass",
        "metadata": {"name": "standard-b"},
        "provisioner": "rancher.io/local-path",
        "volumeBindingMode": "WaitForFirstConsumer",
        "reclaimPolicy": "Delete",
    })
    probe_ns = "periodic-minio-aa"
    _create_namespace_wait_default_sa(probe_ns)

    try:
        # Independently verify standard & standard-b dynamic provisioning.
        for sc in ("standard", "standard-b"):
            apply_json({
                "apiVersion": "v1",
                "kind": "PersistentVolumeClaim",
                "metadata": {"name": f"probe-{sc}", "namespace": probe_ns},
                "spec": {"accessModes": ["ReadWriteOnce"], "storageClassName": sc, "resources": {"requests": {"storage": "128Mi"}}},
            })
        apply_json({
            "apiVersion": "v1",
            "kind": "Pod",
            "metadata": {"name": "sc-probe", "namespace": probe_ns},
            "spec": {
                "containers": [{
                    "name": "probe",
                    "image": "harbor.middleware.com/middleware/alpine:3.20-base",
                    "imagePullPolicy": "IfNotPresent",
                    "command": ["/bin/sh", "-c", "sleep 300"],
                    "volumeMounts": [
                        {"name": "v1", "mountPath": "/m1"},
                        {"name": "v2", "mountPath": "/m2"},
                    ],
                }],
                "volumes": [
                    {"name": "v1", "persistentVolumeClaim": {"claimName": "probe-standard"}},
                    {"name": "v2", "persistentVolumeClaim": {"claimName": "probe-standard-b"}},
                ],
            },
        })
        kubectl(probe_ns, "wait", "--for=condition=Ready", "pod/sc-probe", "--timeout=120s")
        for sc in ("standard", "standard-b"):
            pvc = kubectl_json(probe_ns, "pvc", f"probe-{sc}")
            check((pvc.get("status") or {}).get("phase") == "Bound", f"Probe PVC for {sc} not Bound: {pvc}")
        kubectl(probe_ns, "delete", "pod", "sc-probe")
        kubectl(probe_ns, "delete", "pvc", "probe-standard", "probe-standard-b")

        single_mid = "minio-aa-single"
        single_file = ctx.work_dir / "minio-aa-single.json"
        single_file.write_text(json.dumps({
            "apiVersion": "middleware.cn/v1",
            "kind": "Middleware",
            "metadata": {"name": single_mid, "namespace": probe_ns},
            "spec": {
                "baseline": "minio-highly-available-active",
                "necessary": {
                    "version": "RELEASE.2025-04-03T14-56-28Z",
                    "repository": "harbor.middleware.com/middleware",
                    "password": password,
                    "resource": {
                        "minio": {
                            "replicas": 4,
                            "requests": {"cpu": "100m", "memory": "256Mi"},
                            "limits": {"cpu": "500m", "memory": "512Mi"},
                            "volumes": [{"size": "1Gi", "storageClass": "standard"}],
                        }
                    },
                },
            },
        }))
        saola_cmd(ctx, "create", "-f", str(single_file), "-n", probe_ns)
        wait_for(
            f"MinIO {single_mid} Available",
            lambda: available_at_generation(kubectl_json(probe_ns, "mid", single_mid), "ApplyCluster"),
            timeout=420,
            diagnose=lambda: dump_cluster_diagnostics([probe_ns]),
        )
        aa_pods = _wait_pods_prefix(probe_ns, f"{single_mid}-", 4, timeout=420)
        zone_counts = {}
        for p in aa_pods:
            z = zones.get(p["spec"]["nodeName"], "unknown")
            zone_counts[z] = zone_counts.get(z, 0) + 1
        check(zone_counts == {"zone-a": 2, "zone-b": 2}, f"Expected 2/2 AZ spread for {single_mid}, got {zone_counts}")

        aa_svc_ep = f"http://{single_mid}-svc.{probe_ns}.svc.cluster.local:9000"
        wait_for(
            f"{single_mid} setup Job Succeeded",
            lambda: any(
                j["metadata"]["name"].startswith(f"{single_mid}-setup-") and (j.get("status") or {}).get("succeeded", 0) >= 1
                for j in kubectl_json(probe_ns, "jobs")["items"]
            ),
            timeout=180,
        )
        aa_sha = _mc_put_and_sha(client_ns, aa_svc_ep, password, "minio-test", "aa-check.bin", size_kib=32)
        check(_mc_get_sha(client_ns, aa_svc_ep, password, "minio-test", "aa-check.bin") == aa_sha, "AA control S3 readback mismatch")
        _mc_exec(client_ns, f'mc --config-dir=/tmp/mc alias set target "{aa_svc_ep}" minio "{password}" >/dev/null && mc --config-dir=/tmp/mc rm "target/minio-test/aa-check.bin" >/dev/null')
        orphaned_aa = delete_minio(probe_ns, single_mid)

        dual_mid = "minio-aa-dual"
        dual_file = ctx.work_dir / "minio-aa-dual.json"
        dual_file.write_text(json.dumps({
            "apiVersion": "middleware.cn/v1",
            "kind": "Middleware",
            "metadata": {"name": dual_mid, "namespace": probe_ns},
            "spec": {
                "baseline": "minio-highly-available-active",
                "necessary": {
                    "version": "RELEASE.2025-04-03T14-56-28Z",
                    "repository": "harbor.middleware.com/middleware",
                    "password": password,
                    "resource": {
                        "minio": {
                            "replicas": 4,
                            "requests": {"cpu": "100m", "memory": "256Mi"},
                            "limits": {"cpu": "500m", "memory": "512Mi"},
                            "volumes": [
                                {"size": "1Gi", "storageClass": "standard"},
                                {"size": "1Gi", "storageClass": "standard-b"},
                            ],
                        }
                    },
                },
            },
        }))
        saola_cmd(ctx, "create", "-f", str(dual_file), "-n", probe_ns)

        def observe_dual():
            m = kubectl_json(probe_ns, "mid", dual_mid)
            if not m:
                return None
            st = m.get("status") or {}
            reason = st.get("reason", "")
            if st.get("state") == "Unavailable" and "standard,standard-b" in reason:
                return {"outcome": "rejected", "reason": reason}
            sts = kubectl_json(probe_ns, "sts", dual_mid)
            if sts:
                vcts = sts.get("spec", {}).get("volumeClaimTemplates") or []
                sc_name = ((vcts[0].get("spec") or {}).get("storageClassName") if vcts else "") or ""
                if sc_name == "standard,standard-b":
                    return {"outcome": "rendered-comma-joined", "renderedStorageClassName": sc_name, "midState": st.get("state")}
                if available_at_generation(m, "ApplyCluster"):
                    return {"outcome": "available", "state": "Available"}
            return None

        dual_result = wait_for(
            f"MinIO dual-SC {dual_mid} outcome",
            observe_dual,
            timeout=240,
            diagnose=lambda: dump_cluster_diagnostics([probe_ns]),
        )
        if dual_result["outcome"] == "rejected":
            check(not kubectl_json(probe_ns, "sts", dual_mid), "Expected no StatefulSet when comma-joined storageClassName is rejected")
            dual_result.update({
                "apiFieldPath": "spec.volumeClaimTemplates[0].spec.storageClassName",
                "renderedStorageClassName": "standard,standard-b",
                "classification": "package-storage-modeling",
            })
        elif dual_result["outcome"] == "rendered-comma-joined":
            dual_result.update({
                "apiFieldPath": "spec.volumeClaimTemplates[0].spec.storageClassName",
                "classification": "package-storage-modeling",
            })
        else:
            dual_pvcs = kubectl_json(probe_ns, "pvc")["items"]
            dual_result["pvcClasses"] = sorted({p["spec"].get("storageClassName") for p in dual_pvcs})

        orphaned_dual = delete_minio(probe_ns, dual_mid)
    finally:
        run("kubectl", "delete", "storageclass", "standard-b", "--ignore-not-found")
        kubectl(None, "delete", "namespace", probe_ns, "--ignore-not-found", "--wait=true", "--timeout=120s")
        kubectl(None, "delete", "namespace", client_ns, "--ignore-not-found", "--wait=true", "--timeout=120s")

    saola_cmd(ctx, "uninstall", "minio-source", "--wait", "5m", timeout=330)
    orphaned_setup = {
        "minioHa": orphaned_ha,
        "minioAaSingle": orphaned_aa,
        "minioAaDual": orphaned_dual,
    }
    return {
        "packageCommit": pkg_commit,
        "degradedReadWrite": {"obj1SHA": sha1, "obj2SHA": sha2, "rejoinReadableSeconds": rejoin_readable_s, "transientErrors": len(transient_errors)},
        "aaSingleControlZoneCounts": zone_counts,
        "dualStorageClassResult": dual_result,
        "setupPodsAtJobDeletion": setup_at_deletion,
        "orphanedSetupJobPods": orphaned_setup,
    }


# ---------------------------------------------------------------------------
# Case 4: Kafka strict ZooKeeper SASL/digest ACL + post-rollout exporter metrics
# ---------------------------------------------------------------------------
def _assert_zk_denied(err_output: str, identity: str):
    denied = any(tok in err_output for tok in ("Insufficient permission", "NoAuth", "Authentication"))
    check(denied, f"Expected {identity} ZK ACL denial, got: {err_output}")


def _zk_acl_exec(ns: str, jaas_name: str, *zk_args: str, expect_fail=False):
    flags = f"-Xms64m -Xmx128m -Dzookeeper.fips-mode=false -Djava.security.auth.login.config=/auth/{jaas_name}"
    cmd = ["zkCli.sh", "-waitforconnection", "-timeout", "10000", "-server", "127.0.0.1:2181", *zk_args]
    if expect_fail:
        return run_expect_fail("kubectl", "-n", ns, "exec", "kafka-zk-0", "--", "env", f"JVMFLAGS={flags}", *cmd)
    return kubectl(ns, "exec", "kafka-zk-0", "--", "env", f"JVMFLAGS={flags}", *cmd, timeout=60)


def _kafka_scram_roundtrip(ns: str, pod: dict, instance: str, topic: str, payload: str, operation: str):
    init = next(c for c in pod["spec"]["initContainers"] if c["name"] == "init")
    env = {v["name"]: v.get("value") for v in init["env"]}
    client_cfg = (
        "security.protocol=SASL_PLAINTEXT\n"
        "sasl.mechanism=SCRAM-SHA-256\n"
        f'sasl.jaas.config=org.apache.kafka.common.security.scram.ScramLoginModule required username="{env["BrokerUser"]}" password="{env["BrokerPwd"]}";\n'
    )
    endpoint = f"{instance}-headless-svc.{ns}.svc.cluster.local:9092"
    script = r"""
set -euo pipefail
umask 077
cfg=$(mktemp)
trap 'rm -f "$cfg"' EXIT
cat > "$cfg"
unset KAFKA_OPTS JMX_PORT
export KAFKA_HEAP_OPTS='-Xms64m -Xmx192m'
cd /opt/kafka/bin
if [ "$4" = produce ]; then
  ./kafka-topics.sh --bootstrap-server "$1" --command-config "$cfg" --create --if-not-exists --topic "$2" --partitions 1 --replication-factor 1
  printf '%s\n' "$3" | ./kafka-console-producer.sh --bootstrap-server "$1" --producer.config "$cfg" --producer-property acks=all --topic "$2"
elif [ "$4" = consume ]; then
  ./kafka-console-consumer.sh --bootstrap-server "$1" --consumer.config "$cfg" --topic "$2" --partition 0 --offset 0 --max-messages 1 --timeout-ms 30000
elif [ "$4" = delete ]; then
  ./kafka-topics.sh --bootstrap-server "$1" --command-config "$cfg" --delete --topic "$2"
fi
"""
    out = kubectl(
        ns, "exec", "-i", pod["metadata"]["name"], "-c", "broker", "--",
        "bash", "-c", script, "_", endpoint, topic, payload, operation,
        input_text=client_cfg, timeout=180,
    )
    if operation == "consume":
        check(payload in out.splitlines(), f"Expected payload {payload!r} on {topic}, got {out!r}")
    return out


def run_kafka(ctx: PeriodicContext):
    images = [
        ctx.candidate_image,
        KUBECTL_IMAGE,
        "harbor.middleware.com/middleware/kafka-operator:v1.16.1",
        "harbor.middleware.com/middleware/kafka:3.9.1",
        "harbor.middleware.com/middleware/kafka-manager:1.1.0",
        "harbor.middleware.com/middleware/kafka-exporter:v1.3.1",
        "harbor.middleware.com/middleware/kafka-init:v1.3.0-init",
        "harbor.middleware.com/middleware/busybox:1.0",
        "docker.io/library/zookeeper:3.8.4",
    ]
    ensure_local_images(images)
    load_kind_images(ctx, images)
    deploy_opensaola_helm(ctx)

    pkg_commit, _ = install_exported_package(ctx, "kafka", "1.16.2-1.0.1", "kafka-source")

    ns = "periodic-kafka"
    _create_namespace_wait_default_sa(ns)
    zk_user, zk_pass = "kafkaacl", "PeriodicZk42"
    digest_b64 = zookeeper_digest(zk_user, zk_pass)

    for obj in [
        {
            "apiVersion": "v1",
            "kind": "ConfigMap",
            "metadata": {"name": "kafka-zk-config", "namespace": ns},
            "data": {
                "zoo.cfg": (
                    "tickTime=2000\ninitLimit=5\nsyncLimit=2\ndataDir=/data\ndataLogDir=/datalog\n"
                    "clientPort=2181\nstandaloneEnabled=true\nadmin.enableServer=false\n"
                    "authProvider.1=org.apache.zookeeper.server.auth.SASLAuthenticationProvider\n"
                )
            },
        },
        {
            "apiVersion": "v1",
            "kind": "Secret",
            "metadata": {"name": "kafka-zk-jaas", "namespace": ns},
            "stringData": {
                "server.jaas": (
                    "Server {\n  org.apache.zookeeper.server.auth.DigestLoginModule required\n"
                    f'  user_{zk_user}="{zk_pass}"\n'
                    '  user_otheruser="OtherZk42";\n};\n'
                    "Client {\n  org.apache.zookeeper.server.auth.DigestLoginModule required\n"
                    f'  username="{zk_user}"\n  password="{zk_pass}";\n}};\n'
                ),
                "other.jaas": (
                    "Client {\n  org.apache.zookeeper.server.auth.DigestLoginModule required\n"
                    '  username="otheruser"\n  password="OtherZk42";\n};\n'
                ),
                "anon.jaas": "Client {\n};\n",
            },
        },
        {
            "apiVersion": "v1",
            "kind": "Service",
            "metadata": {"name": "kafka-zk", "namespace": ns},
            "spec": {"selector": {"app": "kafka-zk"}, "ports": [{"name": "client", "port": 2181}]},
        },
        {
            "apiVersion": "apps/v1",
            "kind": "StatefulSet",
            "metadata": {"name": "kafka-zk", "namespace": ns},
            "spec": {
                "serviceName": "kafka-zk",
                "replicas": 1,
                "selector": {"matchLabels": {"app": "kafka-zk"}},
                "template": {
                    "metadata": {"labels": {"app": "kafka-zk"}},
                    "spec": {
                        "containers": [{
                            "name": "zookeeper",
                            "image": "docker.io/library/zookeeper:3.8.4",
                            "imagePullPolicy": "IfNotPresent",
                            "env": [{"name": "JVMFLAGS", "value": "-Xms128m -Xmx256m -Dzookeeper.fips-mode=false -Djava.security.auth.login.config=/auth/server.jaas"}],
                            "ports": [{"containerPort": 2181}],
                            "readinessProbe": {"tcpSocket": {"port": 2181}},
                            "volumeMounts": [
                                {"name": "config", "mountPath": "/conf"},
                                {"name": "auth", "mountPath": "/auth", "readOnly": True},
                                {"name": "data", "mountPath": "/data"},
                                {"name": "data", "mountPath": "/datalog", "subPath": "logs"},
                            ],
                        }],
                        "volumes": [
                            {"name": "config", "configMap": {"name": "kafka-zk-config"}},
                            {"name": "auth", "secret": {"secretName": "kafka-zk-jaas"}},
                        ],
                    },
                },
                "volumeClaimTemplates": [{
                    "metadata": {"name": "data"},
                    "spec": {"accessModes": ["ReadWriteOnce"], "storageClassName": "standard", "resources": {"requests": {"storage": "1Gi"}}},
                }],
            },
        },
    ]:
        apply_json(obj, ns)
    kubectl(ns, "rollout", "status", "sts/kafka-zk", "--timeout=180s", timeout=195)

    # Create chroot and enforce strict sasl:kafkaacl:cdrwa ACL, then verify read/write/delete + deny anon/otheruser.
    _zk_acl_exec(ns, "server.jaas", "create", "/periodic-kafka", "periodic-init", f"sasl:{zk_user}:cdrwa")
    _zk_acl_exec(ns, "server.jaas", "create", "/periodic-kafka/acl-probe", "ok")
    probe_val = _zk_acl_exec(ns, "server.jaas", "get", "/periodic-kafka/acl-probe")
    check("ok" in probe_val, f"Expected acl-probe readback 'ok', got: {probe_val}")
    _zk_acl_exec(ns, "server.jaas", "delete", "/periodic-kafka/acl-probe")
    anon_err = run_expect_fail(
        "kubectl", "-n", ns, "exec", "kafka-zk-0", "--",
        "env", "JVMFLAGS=-Xms64m -Xmx128m -Dzookeeper.fips-mode=false",
        "zkCli.sh", "-waitforconnection", "-timeout", "10000", "-server", "127.0.0.1:2181",
        "create", "/periodic-kafka/anon", "x",
    )
    _assert_zk_denied(anon_err, "anonymous")
    other_err = _zk_acl_exec(ns, "other.jaas", "create", "/periodic-kafka/other", "x", expect_fail=True)
    _assert_zk_denied(other_err, "otheruser")

    mo_file = ctx.work_dir / "kafka-mo.json"
    mo_file.write_text(json.dumps({
        "apiVersion": "middleware.cn/v1",
        "kind": "MiddlewareOperator",
        "metadata": {"name": "kafka-op", "namespace": ns},
        "spec": {"baseline": "kafka-operator-standard", "globe": {"repository": "harbor.middleware.com", "project": "middleware"}},
    }))
    saola_cmd(ctx, "create", "-f", str(mo_file), "-n", ns)
    wait_for("Kafka MO Available", lambda: available_at_generation(kubectl_json(ns, "mo", "kafka-op"), "ApplyOperator"), timeout=240)
    kubectl(ns, "rollout", "status", "deploy/kafka-op", "--timeout=240s", timeout=255)

    instance = "kafka-acl"
    mid_file = ctx.work_dir / "kafka-mid.json"
    mid_file.write_text(json.dumps({
        "apiVersion": "middleware.cn/v1",
        "kind": "Middleware",
        "metadata": {"name": instance, "namespace": ns},
        "spec": {
            "baseline": "kafka-cluster",
            "necessary": {
                "repository": "harbor.middleware.com/middleware",
                "version": "3.9.1",
                "resource": {
                    "kafka": {
                        "replicas": 1,
                        "requests": {"cpu": "500m", "memory": "1Gi"},
                        "limits": {"cpu": "1", "memory": "2Gi"},
                        "volume": {"size": "1Gi", "storageClass": "standard"},
                    }
                },
                "zookeeper": {"address": f"kafka-zk.{ns}.svc.cluster.local", "port": 2181, "path": "/periodic-kafka"},
            },
            "preActions": [
                {
                    "name": "pre-kafka-zookeeper-acl",
                    "parameters": {
                        "enable": True,
                        "zookeeper": {"acl": {"user": zk_user, "password": zk_pass, "encodePassword": ""}},
                    },
                },
                {
                    "name": "pre-kafka-sasl",
                    "parameters": {
                        "mechanisms": "SCRAM-SHA-256",
                        "clientAccount": {"user": "kafka", "password": zk_pass, "encodePassword": ""},
                        "brokerAccount": {"user": "admin", "password": zk_pass, "encodePassword": ""},
                    },
                },
            ],
            "parameters": {"managerResourceMem": "512Mi"},
        },
    }))
    saola_cmd(ctx, "create", "-f", str(mid_file), "-n", ns)
    wait_for(
        "Kafka MID Published with KafkaCluster CR",
        lambda: available_at_generation(kubectl_json(ns, "mid", instance), "ApplyCluster") and kubectl_json(ns, "kafkacluster", instance),
        timeout=240,
        diagnose=lambda: dump_cluster_diagnostics([ns]),
    )
    mid_uid = kubectl_json(ns, "mid", instance)["metadata"]["uid"]
    cr_uid = kubectl_json(ns, "kafkacluster", instance)["metadata"]["uid"]

    # Phase 1: Observe strict sasl-only ACL behavior
    sasl_only_seconds = int(os.environ.get("PERIODIC_KAFKA_SASL_ONLY_SECONDS", "120"))
    sasl_deadline = time.monotonic() + sasl_only_seconds
    phase1 = {"acl": f"sasl:{zk_user}:cdrwa", "brokerReady": False}
    while time.monotonic() < sasl_deadline:
        bp = kubectl_json(ns, "pod", f"{instance}-broker-0")
        if pod_ready(bp):
            phase1["brokerReady"] = True
            break
        time.sleep(3)
    cr_p1 = kubectl_json(ns, "kafkacluster", instance)
    phase1["kafkaClusterStatus"] = cr_p1.get("status", {})
    phase1["operatorLogTail"] = kubectl(ns, "logs", "deploy/kafka-op", "--tail=25")[-1500:]
    if phase1["brokerReady"]:
        t1 = f"periodic-acl-s1-{uuid.uuid4().hex[:8]}"
        _kafka_scram_roundtrip(ns, kubectl_json(ns, "pod", f"{instance}-broker-0"), instance, t1, t1, "produce")
        _kafka_scram_roundtrip(ns, kubectl_json(ns, "pod", f"{instance}-broker-0"), instance, t1, t1, "consume")
        _kafka_scram_roundtrip(ns, kubectl_json(ns, "pod", f"{instance}-broker-0"), instance, t1, t1, "delete")
        phase1["scramRoundtrip"] = "passed"
    else:
        phase1["scramRoundtrip"] = "not-ready-under-sasl-only"

    # Phase 2: Control on SAME MID & CR UID appending digest:<user>:<sha1-b64>:cdrwa (still no world:anyone)
    _zk_acl_exec(ns, "server.jaas", "setAcl", "/periodic-kafka", f"sasl:{zk_user}:cdrwa,digest:{zk_user}:{digest_b64}:cdrwa")
    anon_err2 = run_expect_fail(
        "kubectl", "-n", ns, "exec", "kafka-zk-0", "--",
        "env", "JVMFLAGS=-Xms64m -Xmx128m -Dzookeeper.fips-mode=false",
        "zkCli.sh", "-waitforconnection", "-timeout", "10000", "-server", "127.0.0.1:2181",
        "create", "/periodic-kafka/anon2", "x",
    )
    _assert_zk_denied(anon_err2, "anonymous (Phase 2)")
    other_err2 = _zk_acl_exec(ns, "other.jaas", "create", "/periodic-kafka/other2", "x", expect_fail=True)
    _assert_zk_denied(other_err2, "otheruser (Phase 2)")

    if not phase1["brokerReady"]:
        bp = kubectl_json(ns, "pod", f"{instance}-broker-0")
        if bp and not pod_ready(bp):
            kubectl(ns, "delete", "pod", f"{instance}-broker-0", "--ignore-not-found")

    broker_pod = wait_for(
        "Kafka broker-0 Ready under digest+sasl ACL",
        lambda: (p := kubectl_json(ns, "pod", f"{instance}-broker-0")) and pod_ready(p) and p,
        timeout=300,
        diagnose=lambda: dump_cluster_diagnostics([ns]),
    )
    check(kubectl_json(ns, "mid", instance)["metadata"]["uid"] == mid_uid, "MID UID changed in Phase 2")
    check(kubectl_json(ns, "kafkacluster", instance)["metadata"]["uid"] == cr_uid, "KafkaCluster UID changed in Phase 2")

    topic = f"periodic-acl-{uuid.uuid4().hex[:8]}"
    payload = f"msg-{uuid.uuid4().hex[:12]}"
    _kafka_scram_roundtrip(ns, broker_pod, instance, topic, payload, "produce")
    _kafka_scram_roundtrip(ns, broker_pod, instance, topic, payload, "consume")

    # Phase 3: Broker rolling update + kafka-exporter post-rollout /metrics check
    uid_before_roll = broker_pod["metadata"]["uid"]
    mid_obj = kubectl_json(ns, "mid", instance)
    params = mid_obj["spec"].get("parameters", {})
    params.setdefault("statefulsetComponent", {}).setdefault("broker", {}).setdefault("spec", {}).setdefault("template", {}).setdefault("metadata", {}).setdefault("annotations", {})["periodic-rollout"] = "v2"
    kubectl(ns, "patch", "mid", instance, "--type=merge", "-p", json.dumps({"spec": {"parameters": params}}))

    broker_after = wait_for(
        "Kafka broker-0 rotated and Ready after rollout",
        lambda: (p := kubectl_json(ns, "pod", f"{instance}-broker-0")) and p["metadata"]["uid"] != uid_before_roll and pod_ready(p) and p,
        timeout=360,
        diagnose=lambda: dump_cluster_diagnostics([ns]),
    )
    _kafka_scram_roundtrip(ns, broker_after, instance, topic, payload, "consume")
    _kafka_scram_roundtrip(ns, broker_after, instance, topic, payload, "delete")

    exp_pod = wait_for(
        "kafka-exporter Pod Ready",
        lambda: next((p for p in kubectl_json(ns, "pods")["items"] if "exporter" in p["metadata"]["name"] and pod_ready(p)), None),
        timeout=240,
        diagnose=lambda: dump_cluster_diagnostics([ns]),
    )
    exp_cs = (exp_pod.get("status") or {}).get("containerStatuses", [{}])[0]
    exp_svc = next((s for s in kubectl_json(ns, "services")["items"] if "exporter" in s["metadata"]["name"]), None)
    check(bool(exp_svc), f"Could not find kafka-exporter Service in {kubectl_json(ns, 'services')['items']}")
    exp_port = (exp_svc["spec"].get("ports") or [{"port": 9308}])[0]["port"]
    exp_url = f"http://{exp_svc['metadata']['name']}.{ns}.svc.cluster.local:{exp_port}/metrics"

    apply_json({
        "apiVersion": "v1",
        "kind": "Pod",
        "metadata": {"name": "metrics-probe", "namespace": ns},
        "spec": {
            "restartPolicy": "Never",
            "containers": [{
                "name": "probe",
                "image": "harbor.middleware.com/middleware/busybox:1.0",
                "imagePullPolicy": "IfNotPresent",
                "command": ["/bin/sh", "-c", "sleep 120"],
            }],
        },
    })
    kubectl(ns, "wait", "--for=condition=Ready", "pod/metrics-probe", "--timeout=90s")
    metrics_body = kubectl(ns, "exec", "metrics-probe", "--", "wget", "-qO-", exp_url, timeout=30)
    check("kafka_brokers" in metrics_body or "kafka_topic_partitions" in metrics_body, f"Unexpected exporter metrics output:\n{metrics_body[:400]}")
    kubectl(ns, "delete", "pod", "metrics-probe")

    exporter_info = {
        "pod": exp_pod["metadata"]["name"],
        "service": exp_svc["metadata"]["name"],
        "port": exp_port,
        "ready": True,
        "restartCount": exp_cs.get("restartCount", 0),
        "lastTerminationReason": ((exp_cs.get("lastState") or {}).get("terminated") or {}).get("reason"),
        "sampledAtUTC": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
    }

    pvcs_before_del = [c["metadata"]["name"] for c in kubectl_json(ns, "pvc")["items"] if c["metadata"]["name"].startswith("kafka-message-data-volume-")]
    check(len(pvcs_before_del) == 1, f"Expected 1 Kafka PVC, got {pvcs_before_del}")

    _delete_middleware_and_wait(ctx, ns, instance, "kafkacluster")
    saola_cmd(ctx, "delete", "operator", "kafka-op", "-n", ns, "--wait", "5m", timeout=330)
    saola_cmd(ctx, "uninstall", "kafka-source", "--wait", "5m", timeout=330)
    wait_for("kafka-source MiddlewarePackage removed", lambda: not kubectl_json(None, "mp", "kafka-source"), timeout=120)
    pvcs_retained = [c["metadata"]["name"] for c in kubectl_json(ns, "pvc")["items"] if c["metadata"]["name"].startswith("kafka-message-data-volume-")]
    check(pvcs_retained == pvcs_before_del, f"Expected Kafka PVC retained after delete: {pvcs_retained}")

    return {
        "packageCommit": pkg_commit,
        "digestSHA1Base64": digest_b64,
        "phase1SaslOnly": phase1,
        "brokerUIDTransition": f"{uid_before_roll} -> {broker_after['metadata']['uid']}",
        "exporter": exporter_info,
        "retainedPVCs": pvcs_retained,
    }
