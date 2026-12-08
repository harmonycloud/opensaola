"""One real-package regression. The public entry point owns the disposable Kind cluster."""
import base64
from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import time
import uuid

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "hack"))
from matrix_registry import check_pull_blocker, public_message
from matrix_workload import available_at_generation, data_resources, kubectl, resource, workload

import middleware_data_cases
import middleware_stream_cases

NS = "lifecycle"
OPS = "middleware-operator"
PREFIX = "middleware.cn/"
NO_BACKUP = {
    "kafka": "The datasecurity Action has no steps. MirrorMaker supports replication. Neither package provides snapshot restore.",
}


def run(*cmd, timeout=330):
    return subprocess.check_output(cmd, text=True, timeout=timeout).strip()


def get(kind, name, ns=NS):
    return resource(ns, kind, name)


def items(kind, ns=NS):
    return json.loads(kubectl(ns, "get", kind, "-o", "json"))["items"]


def uid(obj):
    return obj.get("metadata", {}).get("uid")


def owned(obj, owner):
    return any(ref["uid"] == uid(owner) and ref.get("controller")
               for ref in obj.get("metadata", {}).get("ownerReferences", []))


def check(ok, message):
    if not ok:
        raise RuntimeError(message)


def wait(description, observe, timeout=480, pod_selector=None, pod_name_prefix=None):
    deadline = time.monotonic() + timeout
    while True:
        value = observe()
        if value:
            return value
        if pod_selector or pod_name_prefix:
            selector = ["-l", pod_selector] if pod_selector else []
            candidates = json.loads(kubectl(NS, "get", "pods", *selector, "-o", "json"))
            check_pull_blocker(NS, [p for p in candidates["items"] if not p["metadata"].get("deletionTimestamp")
                                    and (not pod_name_prefix or p["metadata"]["name"].startswith(pod_name_prefix))])
        if time.monotonic() >= deadline:
            raise RuntimeError("Timed out waiting for " + description)
        time.sleep(2)


def bound_claims(names):
    claims = {p["metadata"]["name"]: uid(p) for p in items("pvc") if p["metadata"]["name"] in names
              and p.get("status", {}).get("phase") == "Bound" and not p["metadata"].get("deletionTimestamp")}
    check(names and claims.keys() == set(names), "Expected every mounted claim to be Bound: " + str(sorted(names)))
    return claims


def condition(obj, name):
    return next((c for c in obj.get("status", {}).get("conditions", []) if c["type"] == name), {})


def checked(kind, name, *required):
    def observe():
        obj = get(kind, name)
        status = obj.get("status", {})
        if not obj or status.get("observedGeneration") != obj["metadata"]["generation"]:
            return None
        if kind != "mp" and status.get("state") != "Available":
            return None
        if all(condition(obj, c).get("status") == "True"
               and condition(obj, c).get("observedGeneration") == obj["metadata"]["generation"]
               for c in ("Checked", *required)):
            return obj
    return wait(f"{kind}/{name} Available with {required} at current generation", observe)


def receipt(obj):
    return {"kind": obj["kind"], "name": obj["metadata"]["name"], "uid": uid(obj),
            "generation": obj["metadata"]["generation"], "observed": obj["status"].get("observedGeneration"),
            "state": obj["status"].get("state"), "phase": obj["status"].get("customResources", {}).get("phase"),
            "conditions": {c["type"]: [c["status"], c["reason"], c.get("observedGeneration")]
                           for c in obj["status"].get("conditions", [])}}


def patch(kind, name, spec):
    run("kubectl", "-n", NS, "patch", kind, name, "--type=merge", "-p", json.dumps({"spec": spec}))


def annotate(kind, name, label):
    run("kubectl", "-n", NS, "annotate", kind, name, PREFIX + label, "--overwrite")


def operator_ready(name):
    checked("mo", name, "ApplyOperator")
    def ready():
        dep = get("deploy", name)
        status = dep.get("status", {})
        mo = get("mo", name)
        if not dep or not owned(dep, mo) or not available_at_generation(mo, "ApplyOperator"):
            return False
        n = dep["spec"]["replicas"]
        if (n > 0 and status.get("observedGeneration") == dep["metadata"]["generation"]
                and all(status.get(k) == n for k in ("updatedReplicas", "readyReplicas", "availableReplicas"))
                and mo["status"].get("ready") is True):
            return dep
    labels = get("deployment", name)["spec"]["selector"]["matchLabels"]
    return wait("primary Operator Deployment rollout and MO runtime Ready", ready,
                pod_selector=",".join(f"{k}={v}" for k, v in labels.items()))


def annotations(obj):
    return obj.get("metadata", {}).get("annotations", {})


class Lifecycle:
    def __init__(self, case, stage, report):
        self.case, self.stage, self.report = case, stage, report
        self.fixtures = ROOT / "hack/fixtures/lifecycle" / case
        self.mid, self.mo = [json.loads((self.fixtures / (name + ".json")).read_text()) for name in ("mid", "mo")]
        self.name, self.op = [obj["metadata"]["name"] for obj in (self.mid, self.mo)]
        self.adapter = middleware_stream_cases if case in ("kafka", "nacos") else middleware_data_cases
        self.key = "osa" + uuid.uuid4().hex[:12]
        self.cli = os.environ["SAOLA_BIN"]
        self.log = {"package": case, "key": self.key, "cluster": os.environ["KIND_CLUSTER"],
                    "scope": os.environ.get("LIFECYCLE_TEST_SCOPE", "lifecycle"),
                    "revisions": json.loads((stage / "revisions.json").read_text()), "stages": []}
        if case in NO_BACKUP:
            self.log["notApplicable"] = {"backup-and-restore": NO_BACKUP[case]}
        if case == "nacos":
            self.log["notApplicable"] = {"full-instance-backup": "Nacos exports configuration data. The selected package provides no archive/restore of naming registrations or the whole instance."}
        self.primary_kind = None

    @contextmanager
    def step(self, name):
        print("TEST", self.case, name, flush=True)
        entry = {"stage": name, "status": "running"}
        self.log["stages"].append(entry)
        self.save()
        try:
            yield entry
        except BaseException as err:
            entry.update(status="blocked" if isinstance(err, SystemExit) and err.code == 76 else "failed",
                         error=str(err))
            raise
        else:
            entry["status"] = "passed"
        finally:
            self.save()

    def save(self):
        pending = self.report.with_suffix(".tmp")
        pending.write_text(json.dumps(self.log, indent=2, ensure_ascii=False) + "\n")
        pending.replace(self.report)

    def parse(self, version):
        directory = self.stage / version
        run(self.cli, "validate", directory)
        archive = self.stage / (version + ".pkg")
        run(self.cli, "build", directory, "-o", archive)
        return hashlib.sha256(archive.read_bytes()).hexdigest()

    def install(self, version, digest):
        # Names are independent of the package version. Always read the actual version from the parsed MP.
        name = self.case + "-" + version
        run(self.cli, "install" if version == "source" else "upgrade", self.stage / version,
            "--name", name, "--wait", "4m")
        mp = checked("mp", name)
        secret = get("secret", name, OPS)
        check(secret["metadata"]["labels"].get(PREFIX + "enabled") == "true", "Package was not enabled")
        live = hashlib.sha256(base64.b64decode(secret["data"]["package"], validate=True)).hexdigest()
        check(live == digest, f"Built and installed archives differ for {name}")
        check(mp["spec"]["name"].lower() == self.case, "Unexpected parsed component")
        catalog = mp["spec"]["catalog"]
        for folder, entry in (("baselines", "definitions"), ("actions", "actions"),
                              ("configurations", "configurations"), ("crds", "crds")):
            directory = self.stage / version / folder
            expected = sorted(str(p.relative_to(directory)) for p in directory.rglob("*")
                              if p.suffix in (".yaml", ".yml") and p.is_file())
            check(sorted(catalog.get(entry, [])) == expected, f"MP {entry} differs from original {folder}/")
        mb, mob = [checked(kind, manifest["spec"]["baseline"]) for kind, manifest in (("middlewarebaseline", self.mid), ("middlewareoperatorbaseline", self.mo))]
        check(owned(mb, mp) and owned(mob, mp), "MB/MOB are not published by the active package")
        ref = mb["spec"]["operatorBaseline"]
        check(ref["name"] == mob["metadata"]["name"], "MB/MOB reference mismatch")
        gvk, = [g for g in mob["spec"]["gvks"] if g["name"] == ref["gvkName"]]
        self.primary_kind = gvk["kind"].lower() + "." + gvk["group"]
        actions = {a["metadata"]["name"]: [step["name"] for step in a["spec"].get("steps") or []]
                   for a in items("middlewareactionbaselines") if owned(a, mp)
                   and a["spec"].get("baselineType") != "PreAction"}
        if self.case == "nacos":
            check(actions.get("nacos-restart") and not any(steps for action, steps in actions.items()
                  if any(word in action for word in ("backup", "restore", "datasecurity"))),
                  "Review the Nacos backup contract for this package revision")
        else:
            check(actions.get(self.case + "-datasecurity") == [],
                  f"Review backup coverage for {self.case}: datasecurity is no longer an empty action")
        return {"name": name, "version": mp["spec"]["version"], "sha256": live, "mb": receipt(mb), "mob": receipt(mob),
                "runtimeActions": actions,
                "mp": receipt(mp), "operatorBaseline": ref, "primaryKind": self.primary_kind}

    def selection(self, obj, pkg):
        labels = obj["metadata"]["labels"]
        check(labels[PREFIX + "packagename"] == pkg["name"] and labels[PREFIX + "packageversion"] == pkg["version"],
              "Instance selected the wrong package")
        instance = obj["kind"] == "Middleware"
        check(obj["spec"]["baseline"] == pkg["mb" if instance else "mob"]["name"], "Wrong instance or Operator baseline")
        if instance:
            check(obj["spec"]["operatorBaseline"] == pkg["operatorBaseline"], "MID selected the wrong MOB or GVK")

    def activate_target(self, source, digest):
        target = self.install("target", digest)
        check(target["version"] != source["version"], "Duplicate package version")
        old = get("secret", source["name"], OPS)
        check(old and old["metadata"]["labels"].get(PREFIX + "enabled") != "true", "Old archive not retired")
        return target

    def request_upgrade(self, kind, name, target, entry):
        result = subprocess.run([self.cli, "upgrade", kind, name, "-n", NS, "--to-version", target["version"],
                                 "--wait", "4m"], text=True, capture_output=True, timeout=260)
        entry["cliExit"] = result.returncode
        if result.returncode:
            message = public_message(result.stderr.strip())
            obj = get(kind if kind == "middleware" else "mo", name)
            entry.update(cliDiagnostic=message, statusOnReturn=receipt(obj))
            requested = annotations(obj).get(PREFIX + "update") == target["version"]
            switched = obj["metadata"]["labels"].get(PREFIX + "packageversion") == target["version"]
            # Older CLI builds can report the previous generation's retryable
            # error after the request has been accepted. Observe this same
            # request; never issue a second upgrade or change its status.
            if "Configuration owner changed; retry" not in message or not (requested or switched):
                raise RuntimeError(message or f"Upgrade command exited {result.returncode}")
            self.save()
        def applied():
            obj = get(kind if kind == "middleware" else "mo", name)
            return (not annotations(obj).get(PREFIX + "update")
                    and obj["metadata"]["labels"].get(PREFIX + "packageversion") == target["version"]
                    and obj.get("status", {}).get("observedGeneration") == obj["metadata"]["generation"]
                    and obj["status"].get("state") == "Available")
        wait("accepted upgrade published at its latest generation", applied, timeout=240)

    def converged(self):
        def running():
            mid = get("mid", self.name)
            if (not available_at_generation(mid, "ApplyCluster")
                    or mid["status"].get("customResources", {}).get("phase") != "Running"):
                return None
            primary = get(self.primary_kind, self.name)
            check(owned(primary, mid), f"Expected {self.primary_kind}/{self.name} owned by MID")
            native = primary.get("status", {})
            return {"mid": receipt(mid), "primaryUID": uid(primary), "primaryKind": primary["kind"],
                    "primaryGeneration": primary["metadata"]["generation"],
                    "primaryStatus": {k: native[k] for k in ("phase", "state", "PostgresClusterStatus",
                                                            "replicas", "readyReplicas", "phaseMysql") if k in native}}
        wait("current MID published and running with its owned primary", running,
             timeout=1200 if self.case == "kafka" else 480,
             pod_name_prefix=self.name + ("-broker-" if self.case == "kafka" else "-"))
        pods = workload(self.case, NS, self.name)
        observed = wait("current MID still running after data Pods converged", running)
        observed["readyPods"] = {p["metadata"]["name"]: {"uid": uid(p), "revision": p["metadata"]["labels"]["controller-revision-hash"]}
                                 for p in pods}
        observed["mountedClaims"] = bound_claims({v["persistentVolumeClaim"]["claimName"] for p in pods
                                                 for v in p["spec"]["volumes"] if "persistentVolumeClaim" in v})
        return observed

    def probe(self, operation):
        return self.adapter.probe(self.case, NS, self.name, self.key, operation)

    def pause_snapshot(self):
        before = get(self.primary_kind, self.name)
        annotate("mid", self.name, "suspend-reconcile=true")
        def snapshot():
            mid = get("mid", self.name)
            pause = mid["status"].get("reconcilePause", {})
            paused = condition(mid, "ReconcilePaused")
            if (paused.get("status") != "True" or paused.get("observedGeneration") != mid["metadata"]["generation"]
                    or condition(mid, "ReconcileAdoption").get("status") == "False"
                    or pause.get("resourceUID") != uid(before) or not pause.get("snapshotSecret")):
                return None
            secret = get("secret", pause["snapshotSecret"])
            if secret.get("immutable") and secret.get("data") and owned(secret, mid):
                return pause["snapshotSecret"]
        return wait("durable MID pause snapshot", snapshot)

    def pause(self):
        secret = self.pause_snapshot()

        def live_cpu():
            primary = get(self.primary_kind, self.name)
            return str(data_resources(self.case, primary["spec"])["requests"]["cpu"])

        old = live_cpu()
        target = "2" if self.case == "nacos" else ("200m" if old != "200m" else "300m")
        patch("mid", self.name, {"necessary": {"resource": {self.case: {"requests": {"cpu": target}}}}})
        def ack():
            obj = get("mid", self.name)
            c = condition(obj, "ReconcilePaused")
            if c.get("status") == "True" and c.get("observedGeneration") == obj["metadata"]["generation"]:
                return receipt(obj)
        paused = wait("pause acknowledgement for queued CPU edit", ack)
        check(live_cpu() == old, "Paused MID already wrote the queued CPU request")
        held = self.probe("verify")
        missing_policy = {}
        if self.case == "nacos":
            # A user removes the switch before choosing how to resume.
            annotate("mid", self.name, "suspend-reconcile-")
            def rejected():
                mid = get("mid", self.name)
                c = condition(mid, "ReconcileAdoption")
                if (c.get("status") == "False" and c.get("reason") == "ReconcileAdoptionFailed"
                        and c.get("observedGeneration") == mid["metadata"]["generation"]
                        and "resume-policy" in c.get("message", "") and condition(mid, "ReconcilePaused").get("status") == "True"):
                    return receipt(mid)
            missing_policy = wait("explicit recovery policy required", rejected)
            check(get("mid", self.name)["status"]["reconcilePause"]["snapshotSecret"] == secret
                  and get("secret", secret) and live_cpu() == old, "Missing policy released the queued write or snapshot")
        annotate("mid", self.name, "resume-policy=apply")
        def resumed():
            mid = get("mid", self.name)
            return (not condition(mid, "ReconcilePaused") and PREFIX + "resume-policy" not in annotations(mid)
                    and not mid["status"].get("reconcilePause") and live_cpu() == target)
        wait("resumed desired CPU", resumed)
        wait("pause snapshot cleanup", lambda: not get("secret", secret))
        return {**({"withoutPolicy": missing_policy} if missing_policy else {}),
                "snapshot": secret, "pausedMID": paused, "cpuWhilePaused": old, "cpuAfterResume": target, "readWhilePaused": held,
                **self.converged(), "readAfterResume": self.probe("verify")}

    def merge_pg_configuration(self, entry):
        snapshot = self.pause_snapshot()
        db = middleware_data_cases.Database(self.case, NS, self.name)
        value = "12MB"
        for host in (self.name, db.reader):
            check(db.sql("SHOW work_mem", host) != value, f"{host} already has maintenance work_mem")
        patch(self.primary_kind, self.name, {"postgresql": {"parameters": {"work_mem": value}}})
        for host in (self.name, db.reader):
            middleware_data_cases.wait("paused PostgreSQL settings on " + host,
                                       lambda: db.sql("SHOW work_mem", host) == value)
        entry["readWhilePaused"] = self.probe("verify")
        annotate("mid", self.name, "resume-policy=merge")
        def adopted():
            mid = get("mid", self.name)
            status = mid["status"]
            if (status.get("reconcilePause") or condition(mid, "ReconcilePaused")
                    or PREFIX + "resume-policy" in annotations(mid)):
                return None
            name = status.get("reconcileOverridesSecret")
            record = get("secret", name) if name else {}
            return name if record.get("immutable") and record.get("data") and owned(record, mid) else None
        entry["adoptedOverridesSecret"] = wait("durable PostgreSQL maintenance settings", adopted)
        wait("merged pause snapshot cleanup", lambda: not get("secret", snapshot))
        entry.update(self.converged())
        check(get(self.primary_kind, self.name)["spec"]["postgresql"]["parameters"]["work_mem"] == value,
              "merge reverted the native PostgreSQL parameter")
        for host in (self.name, db.reader):
            check(db.sql("SHOW work_mem", host) == value, f"merge reverted work_mem on {host}")
        entry.update(snapshot=snapshot, work_mem=value, readAfterMerge=self.probe("verify"))

    def pause_operator(self):
        deploy = operator_ready(self.op)
        old = deploy["spec"].get("minReadySeconds", 0)
        def ack():
            mo = get("mo", self.op)
            c = condition(mo, "ReconcilePaused")
            if c.get("status") == "True" and c.get("observedGeneration") == mo["metadata"]["generation"]:
                return receipt(mo)
        annotate("mo", self.op, "suspend-reconcile=true")
        wait("MO pause", ack)
        patch("mo", self.op, {"deployment": {"spec": {"minReadySeconds": old + 1}}})
        paused = wait("MO acknowledgement for queued edit", ack)
        check(get("deploy", self.op)["spec"].get("minReadySeconds", 0) == old, "Paused MO wrote its Deployment")
        held = self.probe("verify")
        annotate("mo", self.op, "suspend-reconcile-")
        wait("resumed primary Deployment", lambda: get("deploy", self.op)["spec"].get("minReadySeconds") == old + 1)
        check(uid(operator_ready(self.op)) == uid(deploy), "MO resume replaced Deployment")
        check(not condition(get("mo", self.op), "ReconcilePaused"), "MO still paused")
        return {"deploymentUID": uid(deploy), "before": old, "after": old + 1, "pausedMO": paused,
                "readWhilePaused": held, "mo": receipt(get("mo", self.op)), "readAfterResume": self.probe("verify")}

    def lifecycle(self):
        with self.step("parse-both-archives") as entry:
            digests = {name: self.parse(name) for name in ("source", "target")}
            check(digests["source"] != digests["target"], "Upgrade requires two different archives")
            entry["sha256"] = digests
        with self.step("install-and-select-baselines") as entry:
            source = self.install("source", digests["source"])
            self.source = source
            entry.update(source)
        with self.step("reject-operator-name-as-baseline") as entry:
            check(self.op != self.mo["spec"]["baseline"] and not get("middlewareoperatorbaseline", self.op)
                  and not get("mo", self.op), "Expected an unused operator name with no matching baseline")
            invalid = dict(self.mo, spec=dict(self.mo["spec"], baseline=self.op))
            path = self.stage / "wrong-baseline.json"
            path.write_text(json.dumps(invalid))
            result = subprocess.run([self.cli, "create", "-f", path], capture_output=True, text=True, timeout=60)
            diagnostic = public_message(result.stderr.strip())
            check(result.returncode and f'MiddlewareOperatorBaseline "{self.op}"' in diagnostic
                  and not get("mo", self.op), "Expected an unknown operator baseline diagnostic and no published MO: " + diagnostic)
            entry.update(cliExit=result.returncode, diagnostic=diagnostic, availableBaseline=self.mo["spec"]["baseline"])
        if self.log["scope"] == "catalog":
            with self.step("upgrade-unused-package") as entry:
                check(not items("mo,mid"), "Expected a catalog with no consumers")
                target = self.activate_target(source, digests["target"])
                entry.update(target)
            self.uninstall(source, target)
            return
        with self.step("operator-create") as entry:
            run(self.cli, "create", "-f", self.fixtures / "mo.json")
            mo = checked("mo", self.op, "ApplyOperator")
            self.selection(mo, source)
            entry["mo"] = receipt(mo)
            deployment = operator_ready(self.op)
            entry["deploymentUID"] = uid(deployment)
            entry["images"] = {c["name"]: c["image"] for c in deployment["spec"]["template"]["spec"]["containers"]}
            entry["rbac"] = self.operator_rbac(mo)
        dependencies = self.fixtures / "dependencies.yaml"
        if dependencies.is_file():
            with self.step("runtime-dependencies") as entry:
                run("kubectl", "-n", NS, "apply", "-f", dependencies)
                if self.case == "kafka":
                    entry["dependency"] = self.adapter.wait_dependencies(self.case, NS)
        self.preexisting = {(o["kind"], o["metadata"]["name"]) for o in items("deployment,statefulset,service,pod")}
        with self.step("instance-create-and-converge") as entry:
            run(self.cli, "create", "-f", self.fixtures / "mid.json")
            mid = checked("mid", self.name, "ApplyCluster")
            self.selection(mid, source)
            original = self.converged()
            entry.update(original)
        with self.step("service-write-read") as entry:
            entry["service"] = self.probe("seed")
        with self.step("in-use-package-uninstall") as entry:
            attempt = subprocess.run([self.cli, "uninstall", source["name"]], capture_output=True, text=True, timeout=60)
            msg = attempt.stdout + attempt.stderr
            check(attempt.returncode and "still used by" in msg and NS + "/" + self.name in msg
                  and NS + "/" + self.op in msg, "Expected in-use rejection naming both live users")
            check(get("secret", source["name"], OPS)["metadata"]["labels"][PREFIX + "enabled"] == "true",
                  "In-use package was disabled")
            entry["exit"] = attempt.returncode
            entry["service"] = self.probe("verify")
        with self.step("configuration") as entry:
            entry["change"] = self.adapter.configuration(self.case, NS, self.name, self.key)
            entry.update(self.converged())
            entry["service"] = self.probe("verify")
        with self.step("pause-resume-operator") as entry:
            entry.update(self.pause_operator())
        with self.step("pause-resume-instance") as entry:
            entry.update(self.pause())
        if self.case == "postgresql":
            with self.step("pause-merge-native-configuration") as entry:
                self.merge_pg_configuration(entry)
        if self.case == "redis":
            with self.step("backup-and-restore") as entry:
                entry["proof"] = self.probe("recover")
                entry.update(self.converged())
        with self.step("upgrade-package") as entry:
            target = self.activate_target(source, digests["target"])
            self.target = target
            self.selection(get("mo", self.op), source)
            self.selection(get("mid", self.name), source)
            entry.update(target)
            entry["sourceService"] = self.probe("verify")
        with self.step("upgrade-operator") as entry:
            self.request_upgrade("operator", self.op, target, entry)
            deployment = operator_ready(self.op)
            entry["deploymentUID"] = uid(deployment)
            entry["images"] = {c["name"]: c["image"] for c in deployment["spec"]["template"]["spec"]["containers"]}
            after = checked("mo", self.op, "ApplyOperator")
            self.selection(after, target)
            check(uid(after) == uid(mo) and PREFIX + "update" not in annotations(after), "Operator upgrade unfinished")
            entry["mo"] = receipt(after)
            self.selection(get("mid", self.name), source)
            entry["sourceService"] = self.probe("verify")
        with self.step("upgrade-instance-and-read") as entry:
            self.request_upgrade("middleware", self.name, target, entry)
            entry.update(self.converged())
            after = get("mid", self.name)
            self.selection(after, target)
            check(uid(after) == uid(mid) and entry["primaryUID"] == original["primaryUID"]
                  and PREFIX + "update" not in annotations(after), "MID upgrade replaced the instance or stayed pending")
            check(original["mountedClaims"].items() <= entry["mountedClaims"].items(),
                  "Upgrade lost or replaced an original mounted data claim")
            entry["service"] = self.probe("verify")
        if self.case == "postgresql":
            with self.step("backup-client-roundtrip") as entry:
                entry["proof"] = self.probe("logical-client-restore")
                entry.update(self.converged())
        if self.case in ("mysql", "postgresql", "nacos"):
            with self.step("backup-and-restore") as entry:
                entry["proof"] = self.probe("recover")
                entry.update(self.converged())
        elif self.case in NO_BACKUP:
            self.log["stages"].append({"stage": "backup-and-restore", "status": "not-applicable",
                                       "reason": NO_BACKUP[self.case]})
        self.delete(source, target)

    def operator_rbac(self, mo):
        # An MO can inherit all permissions from its MOB. The Deployment and
        # owned accounts expose the rendered names after template resolution.
        baseline = get("middlewareoperatorbaseline", mo["spec"]["baseline"])["spec"]
        scope = mo["spec"].get("permissionScope") or baseline["permissionScope"]
        role = {"Cluster": "ClusterRole", "Namespace": "Role"}[scope]
        accounts = {o["metadata"]["name"]: o for o in items("serviceaccount") if owned(o, mo)}
        primary = get("deployment", self.op)["spec"]["template"]["spec"]["serviceAccountName"]
        resources, bound = [], set()
        for binding in items(role + "Binding"):
            name = binding["metadata"]["name"]
            if name not in accounts or binding["roleRef"]["name"] != name or binding["roleRef"]["kind"] != role:
                continue
            check(any(s["kind"] == "ServiceAccount" and s["name"] == name and s.get("namespace") == NS
                      for s in binding.get("subjects", [])), f"Missing subject {NS}/{name}")
            policy = get(role, name)
            check(uid(policy), f"Missing {role}/{name}")
            resources.extend({"kind": obj["kind"], "name": name, "uid": uid(obj)}
                             for obj in (accounts[name], binding, policy))
            bound.add(name)
        check(primary in bound and len(bound) >= len(baseline.get("permissions", [])),
              f"Missing operator permissions for {NS}/{primary}")
        return resources

    def instance_children(self):
        # Match this MID's workload names and Service selectors. Exclude the
        # separately installed operator and external ZooKeeper/S3 dependency.
        kinds = "deployment,statefulset,service,pod"
        candidates = [o for o in items(kinds) if (o["kind"], o["metadata"]["name"]) not in self.preexisting]
        def instance_name(obj):
            name = obj["metadata"]["name"]
            return (name == self.name or name.startswith(self.name + "-")) and not (
                name == self.op or name.startswith(self.op + "-"))
        pods = [o for o in candidates if o["kind"] == "Pod" and instance_name(o)]
        def serves_instance(obj):
            selector = obj["spec"].get("selector", {})
            return obj["kind"] == "Service" and selector and any(
                all(p["metadata"]["labels"].get(k) == v for k, v in selector.items()) for p in pods)
        children = [{"kind": o["kind"], "name": o["metadata"]["name"], "uid": uid(o)}
                    for o in candidates if instance_name(o) or serves_instance(o)]
        check(pods and any(o["kind"] == "StatefulSet" for o in children)
              and any(o["kind"] == "Service" for o in children), "Missing instance Pods, StatefulSet or Services")
        # These fixtures mount StatefulSet data claims. Read the expected deletion policy
        # before removing the owner, so a missing retained volume cannot pass the test.
        sets = {uid(o): o for o in candidates if o["kind"] == "StatefulSet" and instance_name(o)}
        policies = {}
        for pod in pods:
            refs = pod["metadata"].get("ownerReferences", [])
            sts = next((sets[r["uid"]] for r in refs if r.get("controller") and r["uid"] in sets), {})
            spec = sts.get("spec", {})
            templates = {claim["metadata"]["name"] for claim in spec.get("volumeClaimTemplates", [])}
            when_deleted = spec.get("persistentVolumeClaimRetentionPolicy", {}).get("whenDeleted", "Retain")
            for volume in pod["spec"]["volumes"]:
                if "persistentVolumeClaim" in volume:
                    claim = volume["persistentVolumeClaim"]["claimName"]
                    policies[claim] = when_deleted if volume["name"] in templates else "Retain"
        return children, bound_claims(policies), policies

    def delete(self, source, target):
        # Capture identities before deletion; in this isolated namespace the only other
        # resources are the package operator and explicitly provisioned dependencies.
        for kind, name, primary in (("middleware", self.name, self.primary_kind),
                                    ("middlewareoperator", self.op, "deployment")):
            with self.step("delete-" + kind) as entry:
                obj = get(kind, name)
                children, claims, policies = self.instance_children() if kind == "middleware" else (self.operator_rbac(obj), {}, {})
                entry["childrenBeforeDeletion"] = children
                entry["claimsBeforeDeletion"] = claims
                inventory = []
                for r in obj["status"].get("renderedConfigurationResources", []):
                    resource = r["kind"].lower() + ("." + r["group"] if r.get("group") else "")
                    namespace = r.get("namespace") or NS
                    live = get(resource, r["name"], namespace)
                    check(uid(live) == r["resourceUID"], "Inventory no longer matches " + r["name"])
                    cfg = get("middlewareconfiguration", r["configurationName"])
                    key = PREFIX + "configurationDeletePolicy"
                    policy = annotations(live).get(key) or annotations(cfg).get(key) or r.get("disablePolicy")
                    inventory.append((resource, r["name"], namespace, uid(live), policy == "orphan"))
                records = {s["metadata"]["name"]: uid(s) for s in items("secret") if owned(s, obj)
                           and any(s["metadata"].get("labels", {}).get(PREFIX + key) == uid(obj)
                                   for key in ("resource-intent-record", "reconcile-overrides-for"))}
                entry["controllerRecordsBeforeDeletion"] = records
                run(self.cli, "delete", "middleware" if kind == "middleware" else "operator", name,
                    "-n", NS, "--wait", "4m")
                wait("owner and primary deleted", lambda: not get(kind, name) and not get(primary, name))
                for resource, objname, ns, original, keep in inventory:
                    if keep:
                        retained = get(resource, objname, ns)
                        check(uid(retained) == original and not any(
                            ref["uid"] == uid(obj) for ref in retained["metadata"].get("ownerReferences", [])),
                            "Expected retained resource detached from owner: " + objname)
                    else:
                        wait("deleted configuration " + objname, lambda: not get(resource, objname, ns))
                for record in records:
                    wait("removed owner history Secret " + record, lambda: not get("secret", record))
                for child in children:
                    wait("removed " + child["kind"] + "/" + child["name"],
                         lambda: not get(child["kind"], child["name"]))
                entry["claimDeletionPolicies"] = policies
                for claim, policy in policies.items():
                    if policy == "Delete":
                        wait("deleted data claim " + claim, lambda: not get("pvc", claim))
                    else:
                        retained = get("pvc", claim)
                        check(policy == "Retain" and uid(retained) == claims[claim]
                              and not retained["metadata"].get("deletionTimestamp")
                              and retained["status"].get("phase") == "Bound",
                              "Retained claim is missing, terminating, replaced or unbound: " + claim)
                remaining = {p["metadata"]["name"]: uid(p) for p in items("pvc")}
                entry.update(removed=name, deletedConfigurations=[r[1] for r in inventory if not r[4]],
                             retainedConfigurations=[r[1] for r in inventory if r[4]],
                             configurationInventory=[{"kind": r, "name": n, "namespace": ns, "uid": ident,
                                                      "policy": "orphan" if keep else "delete"}
                                                     for r, n, ns, ident, keep in inventory],
                             remainingPVCs=remaining)
        self.uninstall(source, target)

    def uninstall(self, source, target):
        with self.step("uninstall-packages") as entry:
            kinds = "middlewarebaselines,middlewareoperatorbaselines,middlewareactionbaselines,middlewareconfigurations"
            active = get("mp", target["name"])
            def active_definitions():
                return {(o["kind"], o["metadata"]["name"]): uid(o) for o in items(kinds) if owned(o, active)}
            definitions = active_definitions()
            check(definitions.get(("MiddlewareBaseline", self.mid["spec"]["baseline"])) == target["mb"]["uid"]
                  and definitions.get(("MiddlewareOperatorBaseline", self.mo["spec"]["baseline"])) == target["mob"]["uid"],
                  "Missing active instance or operator baseline before uninstall")
            run(self.cli, "uninstall", source["name"], "--wait", "4m")
            check(active_definitions() == definitions, "Uninstalling the inactive archive changed active definitions")
            entry["preservedTargetDefinitions"] = len(definitions)
            run(self.cli, "uninstall", target["name"], "--wait", "4m")
            for pkg in (source, target):
                check(not get("mp", pkg["name"]) and not get("secret", pkg["name"], OPS), "Package remains after uninstall")
            wait("uninstalled definitions removed", lambda: not items(kinds))
            entry["uninstalled"] = [source["name"], target["name"]]

    def diagnostics(self):
        result = {}
        for kind in ("mp", "mo", "mid"):
            result[kind] = [receipt(o) | {"failures": [
                c["message"][:600] for c in o.get("status", {}).get("conditions", [])
                if c.get("status") == "False" and c.get("message")]} for o in items(kind) if o.get("status")]
        result["pods"] = [{"name": p["metadata"]["name"], "phase": p["status"].get("phase"),
                           "containers": [{"image": c["image"], "imageID": c.get("imageID"), "ready": c["ready"],
                                           "restartCount": c.get("restartCount"),
                                           "lastTermination": {k: v for k, v in c.get("lastState", {}).get("terminated", {}).items()
                                                               if k in ("reason", "exitCode", "finishedAt")},
                                           "waiting": {k: public_message(v) for k, v in
                                                       c.get("state", {}).get("waiting", {}).items()}}
                                          for c in p["status"].get("initContainerStatuses", [])
                                          + p["status"].get("containerStatuses", [])]} for p in items("pod")]
        if self.case == "postgresql" and any(s["stage"] == "backup-and-restore" for s in self.log["stages"]):
            native = get(self.primary_kind, self.name).get("spec", {})
            config = get("operatorconfigurations.acid.zalan.do", self.op + "-postgresql-operator")
            backup = config.get("configuration", {}).get("logical_backup", {})
            result["logicalBackup"] = {"enabled": native.get("enableLogicalBackup"),
                                       "schedule": native.get("logicalBackupSchedule"),
                                       "bucket": backup.get("logical_backup_s3_bucket"),
                                       "endpoint": backup.get("logical_backup_s3_endpoint"),
                                       "cronJobs": [o["metadata"]["name"] for o in items("cronjob")],
                                       "jobs": [o["metadata"]["name"] for o in items("job")]}
        self.log["diagnostics"] = result
        self.save()

    def cleanup_after_failure(self):
        # A failed prerequisite stops the scenario. Teardown is reported separately
        # so deleting a failed deployment never counts as a successful lifecycle.
        cleanup = self.log["teardownAfterFailure"] = []
        try:
            # On PostgreSQL the scheduled backup is independent of deleting a
            # fully upgraded, readable instance. Exercise normal cleanup even
            # if the external backup operator cannot produce its Job.
            if self.case == "postgresql" and self.log["stages"][-1]["stage"] == "backup-and-restore":
                self.delete(self.source, self.target)
                cleanup.append({"verified": ["delete-middleware", "delete-middlewareoperator", "uninstall-packages"]})
                return
            for kind, noun, name in (("mid", "middleware", self.name), ("mo", "operator", self.op)):
                obj = get(kind, name)
                if obj:
                    run(self.cli, "delete", noun, name, "-n", NS, "--wait", "60s", timeout=70)
                    check(not get(kind, name), "Still present after delete: " + name)
                    cleanup.append({"deleted": name, "uid": uid(obj)})
            for version in ("source", "target"):
                name = self.case + "-" + version
                if get("secret", name, OPS):
                    run(self.cli, "uninstall", name, "--wait", "60s", timeout=70)
                    check(not get("mp", name) and not get("secret", name, OPS), "Still installed: " + name)
                    cleanup.append({"uninstalled": name})
        except (RuntimeError, subprocess.SubprocessError) as error:
            cleanup.append({"error": str(error)})
        finally:
            self.save()


def main():
    case, stage, report, manager, *images = sys.argv[1:]
    stage, manager = Path(stage).resolve(), Path(manager).resolve()
    cluster = os.environ["KIND_CLUSTER"]
    check(cluster.startswith("opensaola-e2e-") and os.environ.get("KUBECONFIG")
          and run("kubectl", "config", "current-context") == "kind-" + cluster, "Expected isolated Kind cluster")
    if case == "qdrant":
        import middleware_direct_cases
        return middleware_direct_cases.run_qdrant_lifecycle(stage, Path(report).resolve(), manager, images)
    suite = Lifecycle(case, stage, Path(report).resolve())
    with suite.step("environment") as entry:
        entry.update(controllerCommit=run("git", "rev-parse", "HEAD"), managerSHA256=hashlib.sha256(manager.read_bytes()).hexdigest(),
                     cli=run(suite.cli, "version"), cliSHA256=hashlib.sha256(Path(suite.cli).read_bytes()).hexdigest(),
                     kube=json.loads(run("kubectl", "version", "-o", "json"))["serverVersion"]["gitVersion"])
        entry["nodes"] = {n["metadata"]["name"]: n["status"]["nodeInfo"]["architecture"] for n in items("nodes")}
        run("kubectl", "apply", "--server-side", "-f", "config/crd/bases")
        run("kubectl", "wait", "--for=condition=Established", "--timeout=90s", "-f", "config/crd/bases")
        for namespace in (NS, OPS):
            run("kubectl", "create", "ns", namespace)
        for path in images:
            for archive in sorted(Path(path).glob("*.tar")):
                for node in run(os.environ["KIND_BIN"], "get", "nodes", "--name", cluster).splitlines():
                    with archive.open("rb") as data:
                        subprocess.run(["docker", "exec", "-i", node, "ctr", "-n", "k8s.io", "images", "import",
                                        "--local", "--all-platforms", "-"], stdin=data, stdout=subprocess.DEVNULL,
                                       check=True, timeout=1200)
    (stage / "pkg/config").mkdir(parents=True)
    shutil.copy(ROOT / "pkg/config/config.yaml", stage / "pkg/config/config.yaml")
    blocker = stage / "registry-blocker.json"
    os.environ["MATRIX_BLOCKER"] = str(blocker)
    with (stage / "manager.log").open("w") as log, subprocess.Popen(
            [manager, "--leader-elect=false", "--metrics-bind-address=0", "--health-probe-bind-address=0"],
            env={k: v for k, v in os.environ.items() if k != "opensaola_env"},
            cwd=stage, stdout=log, stderr=log) as proc:
        try:
            suite.lifecycle()
        except (Exception, SystemExit):
            if blocker.is_file():
                suite.log["blocker"] = json.loads(blocker.read_text())
            try:
                suite.diagnostics()
            except (RuntimeError, subprocess.SubprocessError) as error:
                suite.log["diagnosticError"] = str(error)
            finally:
                suite.cleanup_after_failure()
            raise
        finally:
            proc.terminate()


if __name__ == "__main__":
    main()
