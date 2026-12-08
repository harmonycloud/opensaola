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
"""Shared runner infrastructure for deep / periodic Kind runtime checks."""
import argparse
import base64
from dataclasses import dataclass
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time

REPO_ROOT = Path(__file__).resolve().parents[1]
KUBECTL_IMAGE = "ghcr.io/harmonycloud/kubectl:v1.30.14"


class BlockedError(RuntimeError):
    """Raised when required local prerequisites (images/tools/packages) are absent."""


@dataclass(frozen=True)
class PeriodicContext:
    kind_bin: str
    saola_bin: str
    cluster: str
    kubeconfig: str
    context: str
    candidate_image: str
    candidate_prefix: str
    candidate_tag: str
    packages_root: Path
    work_dir: Path


def run(*cmd, timeout=360, input_text=None, env=None):
    res = subprocess.run(cmd, input=input_text, text=True, capture_output=True, timeout=timeout, env=env)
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
        raise RuntimeError(f"Expected command to fail, but it succeeded: {' '.join(map(str, cmd))}\n{combined}")
    return combined


def kubectl(ns, *args, input_text=None, timeout=120):
    cmd = ["kubectl"]
    if ns:
        cmd += ["-n", ns]
    cmd += list(args)
    return run(*cmd, input_text=input_text, timeout=timeout)


def kubectl_json(ns, kind, name=None, label_selector=None):
    cmd = ["get", kind]
    if name:
        cmd += [name, "--ignore-not-found"]
    if label_selector:
        cmd += ["-l", label_selector]
    cmd += ["-o", "json"]
    out = kubectl(ns, *cmd)
    return json.loads(out) if out else None


def check(cond, msg):
    if not cond:
        raise RuntimeError(msg)


def wait_for(desc, observe, timeout=360, interval=2, diagnose=None):
    deadline = time.monotonic() + timeout
    last_err = None
    while True:
        try:
            val = observe()
            last_err = None
            if val:
                return val
        except Exception as exc:
            last_err = exc
        if time.monotonic() >= deadline:
            if diagnose:
                try:
                    diagnose()
                except Exception as exc:
                    print(f"Diagnostic callback error for {desc}: {exc}", file=sys.stderr, flush=True)
            if last_err is not None:
                raise RuntimeError(f"Timed out after {timeout}s waiting for {desc}; last error: {last_err}") from last_err
            raise RuntimeError(f"Timed out after {timeout}s waiting for {desc}")
        time.sleep(interval)


def available_at_generation(obj, *required_conditions):
    if not obj:
        return False
    gen = (obj.get("metadata") or {}).get("generation")
    st = obj.get("status") or {}
    if not gen or st.get("observedGeneration") != gen or st.get("state") != "Available":
        return False
    conds = {c.get("type"): c for c in st.get("conditions", [])}
    for name in required_conditions:
        cond = conds.get(name)
        if not cond or cond.get("status") != "True" or (cond.get("observedGeneration") or 0) < gen:
            return False
    return True


def pod_ready(pod):
    if not pod or (pod.get("metadata") or {}).get("deletionTimestamp"):
        return False
    return any(c.get("type") == "Ready" and c.get("status") == "True" for c in (pod.get("status") or {}).get("conditions", []))


def zookeeper_digest(username: str, password: str) -> str:
    """Return Base64(SHA-1('username:password')) for ZooKeeper DigestAuthenticationProvider."""
    digest = hashlib.sha1(f"{username}:{password}".encode("utf-8")).digest()
    return base64.b64encode(digest).decode("ascii")


def saola_cmd(ctx: PeriodicContext, *args, timeout=240):
    return run(ctx.saola_bin, "--kubeconfig", ctx.kubeconfig, "--context", ctx.context, *args, timeout=timeout)


def ensure_local_images(images):
    missing = []
    for image in images:
        res = subprocess.run(["docker", "image", "inspect", image], capture_output=True, text=True)
        if res.returncode != 0:
            missing.append(image)
    if missing:
        raise BlockedError(f"Missing required local Docker image(s): {', '.join(missing)}")


def load_kind_images(ctx: PeriodicContext, images):
    nodes_raw = run(ctx.kind_bin, "get", "nodes", "--name", ctx.cluster)
    nodes = [line.strip() for line in nodes_raw.splitlines() if line.strip()]
    check(bool(nodes), f"No Kind nodes found for cluster {ctx.cluster}")
    uname_arch = run("docker", "exec", nodes[0], "uname", "-m")
    node_arch = {"aarch64": "arm64", "x86_64": "amd64"}.get(uname_arch, uname_arch)
    node_platform = f"linux/{node_arch}"

    for image in images:
        platform = run("docker", "image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", image)
        print(f"Loading image {image} ({platform}) into {ctx.cluster} ({len(nodes)} node(s))...", flush=True)
        ctr_flag = ["--platform", platform] if platform == node_platform else ["--all-platforms"]
        save_proc = subprocess.Popen(
            ["docker", "save", "--platform", platform, image],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        )
        importers = [
            (
                node,
                subprocess.Popen(
                    ["docker", "exec", "-i", node, "ctr", "-n", "k8s.io", "images", "import", "--local", *ctr_flag, "-"],
                    stdin=subprocess.PIPE,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.PIPE,
                ),
            )
            for node in nodes
        ]
        try:
            while True:
                chunk = save_proc.stdout.read(1 << 20)
                if not chunk:
                    break
                for node, imp in importers:
                    imp.stdin.write(chunk)
            save_proc.stdout.close()
            for _, imp in importers:
                imp.stdin.close()

            save_stderr = save_proc.stderr.read().decode(errors="replace").strip()
            save_rc = save_proc.wait(timeout=120)
            if save_rc != 0:
                raise RuntimeError(f"docker save failed for {image} ({platform}): exit={save_rc} ({save_stderr})")
            for node, imp in importers:
                imp_stderr = imp.stderr.read().decode(errors="replace").strip()
                imp_rc = imp.wait(timeout=600)
                if imp_rc != 0:
                    raise RuntimeError(f"Image import failed for {image} ({platform}) on {node}: exit={imp_rc} ({imp_stderr})")
        finally:
            if save_proc.stdout and not save_proc.stdout.closed:
                save_proc.stdout.close()
            if save_proc.poll() is None:
                save_proc.kill()
                save_proc.wait()
            for _, imp in importers:
                if imp.stdin and not imp.stdin.closed:
                    try:
                        imp.stdin.close()
                    except OSError:
                        pass
                if imp.poll() is None:
                    imp.kill()
                    imp.wait()


def export_package_tag(ctx: PeriodicContext, component: str, tag: str, dest: Path) -> str:
    pkg_repo = ctx.packages_root / component
    commit = run("git", "-C", str(pkg_repo), "rev-parse", f"{tag}^{{commit}}")
    if dest.exists():
        shutil.rmtree(dest)
    dest.mkdir(parents=True, exist_ok=True)
    archive = subprocess.Popen(["git", "-C", str(pkg_repo), "archive", tag], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    try:
        extract = subprocess.run(["tar", "-xf", "-", "-C", str(dest)], stdin=archive.stdout, capture_output=True, timeout=120)
        archive.stdout.close()
        arc_err = archive.stderr.read().decode(errors="replace").strip()
        arc_rc = archive.wait(timeout=30)
        if arc_rc != 0 or extract.returncode != 0:
            raise RuntimeError(
                f"Failed to export {component}@{tag}: git_rc={arc_rc} ({arc_err}), tar_rc={extract.returncode} ({extract.stderr.decode(errors='replace').strip()})"
            )
    finally:
        if archive.poll() is None:
            archive.kill()
            archive.wait()
    return commit


def wait_package_ready(pkg_name: str, timeout=180):
    def observe():
        obj = kubectl_json(None, "middlewarepackage", pkg_name)
        if not obj:
            return None
        gen = (obj.get("metadata") or {}).get("generation")
        st = obj.get("status") or {}
        if not gen or st.get("observedGeneration") != gen:
            return None
        cond = next((c for c in st.get("conditions", []) if c.get("type") == "Checked"), {})
        if cond.get("status") == "True" and (cond.get("observedGeneration") or 0) >= gen:
            return obj
        return None

    return wait_for(
        f"MiddlewarePackage {pkg_name} Checked",
        observe,
        timeout=timeout,
        diagnose=lambda: dump_cluster_diagnostics(["middleware-operator"]),
    )


def install_exported_package(ctx: PeriodicContext, component: str, tag: str, pkg_name: str):
    pkg_dir = ctx.work_dir / f"{component}-{tag}"
    commit = export_package_tag(ctx, component, tag, pkg_dir)
    saola_cmd(ctx, "validate", str(pkg_dir))
    saola_cmd(ctx, "install", str(pkg_dir), "--name", pkg_name, "--pkg-namespace", "middleware-operator", "--wait", "4m", timeout=270)
    wait_package_ready(pkg_name)
    return commit, pkg_dir


def deploy_opensaola_helm(ctx: PeriodicContext):
    run(
        "helm", "upgrade", "--install", "opensaola", str(REPO_ROOT / "chart/opensaola"),
        "--namespace", "opensaola-system", "--create-namespace",
        "--set", "replicas=1",
        "--set-string", "config.dataNamespace=middleware-operator",
        "--set", "config.createDataNamespace=true",
        "--set-string", f"image.registry={ctx.candidate_prefix}",
        "--set-string", "global.repository=",
        "--set-string", f"image.tag={ctx.candidate_tag}",
        "--set-string", "image.pullPolicy=IfNotPresent",
        "--set-string", "kubectl.image.registry=ghcr.io",
        "--set-string", "kubectl.image.repository=harmonycloud",
        "--wait", "--timeout", "4m",
        timeout=270,
    )
    kubectl("opensaola-system", "rollout", "status", "deploy/opensaola", "--timeout=180s", timeout=195)
    kubectl(
        None,
        "wait",
        "--for=condition=Established",
        "--timeout=90s",
        "crd/middlewares.middleware.cn",
        "crd/middlewareoperators.middleware.cn",
        "crd/middlewarebaselines.middleware.cn",
        "crd/middlewareconfigurations.middleware.cn",
        "crd/middlewareactions.middleware.cn",
        "crd/middlewareactionbaselines.middleware.cn",
        "crd/middlewareoperatorbaselines.middleware.cn",
        "crd/middlewarepackages.middleware.cn",
    )


def apply_json(obj, ns=None):
    return kubectl(ns, "apply", "-f", "-", input_text=json.dumps(obj))


def dump_cluster_diagnostics(namespaces):
    for ns in ["opensaola-system", *namespaces]:
        try:
            print(f"--- Diagnostics namespace={ns} ---", file=sys.stderr, flush=True)
            print(kubectl(ns, "get", "pods,pvc,middleware,middlewareoperator,middlewareaction", "-o", "wide"), file=sys.stderr, flush=True)
        except Exception:
            pass


def main():
    parser = argparse.ArgumentParser(description="Run one periodic OpenSaola real-cluster test case.")
    parser.add_argument("--case", required=True, choices=["pending-upgrade", "zookeeper", "minio", "kafka"])
    parser.add_argument("--report", default="")
    args = parser.parse_args()

    ctx_name = run("kubectl", "config", "current-context").strip()
    if not ctx_name.startswith("kind-opensaola-periodic-"):
        raise RuntimeError(f"Periodic runner requires an isolated opensaola-periodic-* Kind context, got {ctx_name!r}")

    sys.modules.setdefault("test_periodic_runtime", sys.modules[__name__])
    import periodic_runtime_cases as cases

    with tempfile.TemporaryDirectory(prefix=f"opensaola-periodic-{args.case}-") as tmp:
        ctx = PeriodicContext(
            kind_bin=os.environ.get("KIND_BIN", "kind"),
            saola_bin=os.environ.get("SAOLA_BIN", "saola"),
            cluster=os.environ["KIND_CLUSTER"],
            kubeconfig=os.environ["KUBECONFIG"],
            context=ctx_name,
            candidate_image=os.environ["HELM_CANDIDATE_IMAGE"],
            candidate_prefix=os.environ["HELM_CANDIDATE_PREFIX"],
            candidate_tag=os.environ["HELM_CANDIDATE_TAG"],
            packages_root=Path(os.environ.get("PERIODIC_PACKAGES_ROOT", str(REPO_ROOT.parent / "dataservice-baseline"))),
            work_dir=Path(tmp),
        )
        handlers = {
            "pending-upgrade": cases.run_pending_upgrade,
            "zookeeper": cases.run_zookeeper,
            "minio": cases.run_minio,
            "kafka": cases.run_kafka,
        }
        report = {"case": args.case, "candidateImage": ctx.candidate_image, "status": "unknown"}
        try:
            details = handlers[args.case](ctx)
            report.update({"status": "passed", "details": details})
        except BlockedError as exc:
            report.update({"status": "blocked", "reason": str(exc)})
            print(f"BLOCKED: {exc}", file=sys.stderr, flush=True)
            if args.report:
                Path(args.report).write_text(json.dumps(report, indent=2, sort_keys=True) + "\n")
            return 77
        except Exception as exc:
            report.update({"status": "failed", "reason": str(exc)})
            if args.report:
                Path(args.report).write_text(json.dumps(report, indent=2, sort_keys=True) + "\n")
            raise
        if args.report:
            Path(args.report).write_text(json.dumps(report, indent=2, sort_keys=True) + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
