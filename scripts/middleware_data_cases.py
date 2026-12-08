"""Business assertions for the real Redis Sentinel, PostgreSQL and MySQL fixtures."""
import gzip
import hashlib
import json
import os
import subprocess
import tempfile
import time
from pathlib import Path

from matrix_workload import available_at_generation, resource, workload


def command(*args, data=None, binary=False, timeout=45):
    result = subprocess.run(args, input=data, capture_output=True, timeout=timeout)
    if result.returncode:
        # CLI/stdin may contain credentials. Report the actual diagnostic, not argv.
        raise CommandError(result.stderr.decode(errors="replace").strip() or
                           f"{Path(args[0]).name} exited {result.returncode}")
    return result.stdout if binary else result.stdout.decode().strip()


class CommandError(RuntimeError):
    pass


def wait(description, check, seconds=240):
    end = time.monotonic() + seconds
    last = "condition still false"
    while time.monotonic() < end:
        try:
            value = check()
            if value:
                return value
        except CommandError as error:
            last = str(error)
        time.sleep(2)
    raise RuntimeError(f"{description}: {last}")


def require(value, description):
    if not value:
        raise RuntimeError(description)


class Database:
    def __init__(self, case, namespace, instance):
        self.case = case
        self.ns = namespace
        self.name = instance
        self.reader = instance + ("-repl" if case == "postgresql" else "-readonly")

    def k(self, *args, **kwargs):
        return command("kubectl", "-n", self.ns, *args, **kwargs)

    def obj(self, kind, name):
        return resource(self.ns, kind, name)

    def cli(self, *args, **kwargs):
        return command(os.environ["SAOLA_BIN"], *args, "-n", self.ns, **kwargs)

    def client(self, *args, host=None, pod=None, data=None, binary=False):
        # Use the packaged clients and in-container credentials. The public
        # write/read Services determine the backend independently of this pod.
        containers = {"redis": "redis-cluster", "mysql": "mysql", "postgresql": "postgres"}
        commands = {
            "redis": 'export REDISCLI_AUTH="$REDIS_PASS"; exec redis-cli -e --raw -h "$@"',
            "mysql": 'export MYSQL_PWD="$MYSQL_ROOT_PASSWORD"; exec mysql -N -B -u root -h "$@"',
            "postgresql": 'export PGPASSWORD="$PGPASSWORD_SUPERUSER"; exec psql -X -w -qAt -v ON_ERROR_STOP=1 -d postgres -U postgres -h "$@"',
        }
        stdin = ["-i"] if data is not None else []
        return self.k("exec", *stdin, pod or self.name + "-0", "-c", containers[self.case], "--",
                      "sh", "-ec", commands[self.case], "client", host or self.name, *args,
                      data=data, binary=binary)

    def sql(self, statement, host=None):
        flag = "-c" if self.case == "postgresql" else "-e"
        return self.client(flag, statement, host=host)

    def wait_published(self):
        def published():
            mid = self.obj("middleware", self.name)
            return available_at_generation(mid, "ApplyCluster")
        wait("MID published at current generation: " + self.name, published, 420)

    def patch_spec(self, patch):
        self.k("patch", "middleware", self.name, "--type=merge", "-p", json.dumps({"spec": patch}))
        self.wait_published()


def names(key):
    # Run-specific SQL identifiers and S3/Job names remain legal regardless of the caller's key.
    token = hashlib.sha256(key.encode()).hexdigest()[:16]
    return "osa" + token, "before" + token


def sql_table(db, name):
    return name + ".proof" if db.case == "mysql" else "public." + name


def read_marker(db, name, host):
    return db.sql(f"SELECT value FROM {sql_table(db, name)} WHERE id=1", host=host)


def probe(case, namespace, instance, key, operation):
    """Seed once, read through both Services at each barrier, then prove actual recovery."""
    db = Database(case, namespace, instance)
    name, value = names(key)
    pods = workload(case, namespace, instance)
    if case == "redis":
        def role(host):
            return db.client("ROLE", host=host).splitlines()[0]
        roles = ("master", "slave")
    else:
        query = "SELECT pg_is_in_recovery()" if case == "postgresql" else "SELECT @@read_only"
        def role(host):
            return db.sql(query, host=host)
        roles = ("f", "t") if case == "postgresql" else ("0", "1")
    for service, expected in zip((instance, db.reader), roles):
        wait(f"{service} routes to the expected database role {expected}", lambda: role(service) == expected)
    topology = {}
    if case == "redis":
        sentinel = instance + "-sentinel"
        def quorum():
            # The standard Sentinel baseline monitors mymaster. This fixture selects
            # three Sentinels with sentinelAuth=false and two Redis data replicas.
            args = ["exec", instance + "-0", "-c", "redis-cluster", "--", "redis-cli", "-e", "--raw",
                    "-h", sentinel, "-p", "26379", "SENTINEL"]
            master = db.k(*args, "MASTER", "mymaster").splitlines()
            observed = dict(zip(master[::2], master[1::2]))
            if observed.get("num-other-sentinels") == "2" and observed.get("num-slaves") == "1":
                reply = db.k(*args, "CKQUORUM", "mymaster")
                if reply.startswith("OK"):
                    return {"sentinelService": sentinel, "quorum": reply, "master": observed.get("ip")}
        topology = wait("three Sentinels agree that a failover quorum is available", quorum)
    if case == "postgresql" and operation == "logical-client-restore":
        dump = db.k("exec", instance + "-0", "-c", "postgres", "--", "sh", "-ec",
                    'export PGPASSWORD="$PGPASSWORD_SUPERUSER"; exec pg_dump -w -U postgres -h "$1" '
                    '-d postgres --data-only --table="$2"', "pg_dump", instance, "public." + name, binary=True)
        restore_pg_table(db, name, value, dump, data_only=True)
        return {"method": "Service pg_dump --data-only, psql", "table": "public." + name,
                "sha256": hashlib.sha256(dump).hexdigest(), "bytes": len(dump),
                "missingBeforeRestore": True, "services": [instance, db.reader], "value": value}
    if case == "redis":
        if operation == "seed":
            require(db.client("SET", name, value, "NX") == "OK", "Redis SET NX was not acknowledged")
        elif operation == "recover":
            return recover_redis(db, name, value)
        elif operation != "verify":
            raise ValueError(operation)
        read = lambda host: db.client("GET", name, host=host)
    else:
        if operation == "seed":
            if case == "mysql":
                db.sql("CREATE DATABASE " + name)
            table = sql_table(db, name)
            db.sql(f"CREATE TABLE {table} (id INTEGER PRIMARY KEY, value VARCHAR(64) NOT NULL)")
            db.sql(f"INSERT INTO {table} (id,value) VALUES (1,'{value}')")
        elif operation == "recover":
            # In particular, a replica used by the backup job must have applied the write.
            wait("backup source has the marker on the replica", lambda: read_marker(db, name, db.reader) == value)
            if case == "postgresql":
                return recover_postgresql(db, name, value)
            return recover_mysql(db, name, value)
        elif operation != "verify":
            raise ValueError(operation)
        read = lambda host: read_marker(db, name, host)
    for service in (instance, db.reader):
        wait("read original marker through Service " + service, lambda: read(service) == value)
    return {**topology, "operation": operation, "services": [instance, db.reader], "roles": roles, "value": value,
            "readyPods": {p["metadata"]["name"]: p["metadata"]["uid"] for p in pods}}


def recover_redis(db, name, value):
    require(db.client("GET", name) == value, "Redis backup source does not contain the seeded value")
    payload = db.client("DUMP", name, binary=True)
    # --raw terminates its response with one LF. The preceding bytes are a
    # binary RDB record (including its Redis checksum), not text to strip.
    require(payload.endswith(b"\n") and len(payload) > 11, "Redis DUMP returned no RDB record")
    record = payload[:-1]
    require(db.client("DEL", name) == "1", "Redis did not acknowledge deletion before RESTORE")
    for service in (db.name, db.reader):
        wait("absent Redis key before RESTORE on " + service, lambda: db.client("EXISTS", name, host=service) == "0")
    require(db.client("-x", "RESTORE", name, "0", data=record) == "OK", "Redis RESTORE failed")
    for service in (db.name, db.reader):
        wait("restored Redis key on " + service, lambda: db.client("GET", name, host=service) == value)
    return {"method": "Redis DUMP/RESTORE", "sha256": hashlib.sha256(record).hexdigest(),
            "missingBeforeRestore": True, "value": value}


def configuration(case, namespace, instance, key):
    """Change one documented parameter and observe it via the package and database."""
    db = Database(case, namespace, instance)
    if case == "postgresql":
        before = db.sql("SHOW work_mem")
        desired = "8MB" if before != "8MB" else "6MB"
        mid = db.obj("middleware", instance)
        pre_actions = mid["spec"].get("preActions", [])
        action = next((act for act in pre_actions if act["name"] == "pre-pgsql-parameters"), None)
        if action is None:
            action = {"name": "pre-pgsql-parameters"}
            pre_actions.append(action)
        action.setdefault("parameters", {}).setdefault("args", {})["work_mem"] = desired
        db.patch_spec({"preActions": pre_actions})
        cr = db.obj("postgresqls.acid.zalan.do", instance)
        require(cr["spec"]["postgresql"]["parameters"]["work_mem"] == desired,
                "PostgreSQL CR did not receive work_mem")
        for host in (instance, db.reader):
            wait("SHOW work_mem on " + host, lambda: db.sql("SHOW work_mem", host) == desired)
        return {"field": "work_mem", "before": before, "current": desired,
                "generation": db.obj("middleware", instance)["metadata"]["generation"]}

    parameter = "timeout" if case == "redis" else "wait_timeout"
    def runtime(host=None, pod=None):
        if case == "redis":
            return db.client("CONFIG", "GET", parameter, host=host, pod=pod).splitlines()[-1]
        return db.client("-e", "SELECT @@GLOBAL.wait_timeout", host=host, pod=pod)
    before = runtime()
    desired = "137" if before != "137" else "138"
    replicas = db.obj("statefulset", instance)["spec"]["replicas"]
    require(replicas >= 2, "expected the database fixture to include a replica")
    pod_names = {f"{instance}-{i}" for i in range(replicas)}
    def action_targets_known():
        included = db.obj("middleware", instance).get("status", {}).get("customResources", {}).get("include", {})
        return pod_names <= {p["name"] for p in included.get("pods", [])}
    wait("all database Pods in the MID runtime inventory required by the action", action_targets_known)
    baseline = case + "-set-parameters"
    manifest = {"apiVersion": "middleware.cn/v1", "kind": "MiddlewareAction",
                "metadata": {"generateName": baseline + "-", "namespace": namespace,
                             "labels": db.obj("middleware", instance)["metadata"]["labels"]},
                "spec": {"middlewareName": instance, "baseline": baseline,
                         "necessary": {"parameters": [{"key": parameter, "value": desired}]}}}
    submitted = json.loads(db.k("create", "-f", "-", "-o", "json", data=json.dumps(manifest).encode()))["metadata"]
    def completed():
        action = db.obj("middlewareaction", submitted["name"])
        require(action.get("metadata", {}).get("uid") == submitted["uid"], "submitted parameter Action disappeared")
        require(action["metadata"]["generation"] == submitted["generation"], "parameter Action spec changed")
        state = action.get("status", {}).get("state")
        require(state != "Unavailable", f"parameter Action {submitted['name']} is Unavailable")
        return action if state == "Available" else None
    action = wait("parameter Action " + submitted["name"], completed, 300)
    conditions = {c["type"] for c in action["status"].get("conditions", [])
                  if c["status"] == "True" and c.get("observedGeneration") == action["metadata"]["generation"]}
    steps = db.obj("middlewareactionbaseline", baseline)["spec"]["steps"]
    expected = {"Checked", *("STEP-" + step["name"] for step in steps)}
    require("STEP-setParameters" in expected and expected <= conditions,
            f"parameter Action is missing successful current Conditions: {sorted(expected - conditions)}")
    for pod in sorted(pod_names):
        wait("live setting in " + pod, lambda: runtime(host="127.0.0.1", pod=pod) == desired)
    require(runtime() == desired, "write Service still exposes the old parameter")
    db.k("delete", "ma", action["metadata"]["name"], "--wait=true", "--timeout=60s")
    return {"field": parameter, "before": before, "current": desired, "action": submitted["name"], "uid": submitted["uid"],
            "conditions": sorted(conditions), "pods": sorted(pod_names)}


def mc(db, *args, data=None, binary=False):
    # Private fixture credentials only exist on this disposable backup store.
    stdin = ["-i"] if data is not None else []
    return db.k("exec", *stdin, "backup-store", "-c", "minio", "--", "sh", "-ec",
                'export MC_HOST_local="http://${MINIO_ROOT_USER}:${MINIO_ROOT_PASSWORD}@backup-store:9000"; exec mc "$@"',
                "mc", *args, data=data, binary=binary)


def prepare_bucket(db, key):
    db.k("wait", "--for=condition=Ready", "pod/backup-store", "--timeout=180s", timeout=195)
    mc(db, "mb", "--ignore-existing", "local/lifecycle")
    path = "local/lifecycle/" + key + "-preflight"
    mc(db, "pipe", path, data=key.encode())
    require(mc(db, "cat", path) == key, "backup store failed signed write/read before backup")
    mc(db, "rm", path)


def wait_job(db, name, timeout):
    from matrix_registry import check_pull_blocker

    def complete():
        job = db.obj("job", name)
        for c in job.get("status", {}).get("conditions", []):
            if c["status"] == "True":
                if c["type"] == "Failed":
                    raise RuntimeError(f"backup Job {name} failed: {c.get('reason')} {c.get('message', '')}")
                if c["type"] == "Complete":
                    return job
        selector = job.get("spec", {}).get("selector", {}).get("matchLabels", {})
        if selector:
            labels = ",".join(f"{k}={v}" for k, v in selector.items())
            pods = json.loads(db.k("get", "pods", "-l", labels, "-o", "json"))["items"]
            check_pull_blocker(db.ns, [p for p in pods if not p["metadata"].get("deletionTimestamp") and
                                      any(r.get("uid") == job["metadata"]["uid"] and r.get("controller")
                                          for r in p["metadata"].get("ownerReferences", []))])
    return wait("backup Job complete: " + name, complete, timeout)


def table_copy(dump, table):
    """Select exactly this fixture's COPY block from the operator's plain pg_dumpall archive."""
    header = f"COPY public.{table} (id, value) FROM stdin;\n".encode()
    start = dump.find(header)
    require(start >= 0 and dump.find(header, start + len(header)) == -1,
            "logical backup does not contain exactly one COPY of " + table)
    end = dump.find(b"\n\\.\n", start + len(header))
    require(end >= 0, "incomplete COPY payload in PostgreSQL logical backup")
    return dump[start:end + 4]


def restore_pg_table(db, name, value, dump, data_only=False):
    block = table_copy(dump, name)
    require(block.splitlines()[1:-1] == [f"1\t{value}".encode()], "backup does not contain the exact seeded row")
    db.sql(f"DELETE FROM public.{name} WHERE id=1")
    for service in (db.name, db.reader):
        wait("absent PostgreSQL row before restore on " + service,
             lambda: db.sql(f"SELECT count(*) FROM public.{name}", host=service) == "0")
    db.client(data=dump if data_only else block)
    for service in (db.name, db.reader):
        wait("read restored PostgreSQL row through " + service, lambda: read_marker(db, name, service) == value)


def configure_pg_backup(db):
    # A package upgrade selects the new MO configuration defaults. Submit the
    # S3 settings as the user would on the upgraded operator.
    fixture = Path(__file__).resolve().parents[1] / "hack/fixtures/lifecycle/postgresql/mo.json"
    mo = json.loads(fixture.read_text())
    op = mo["metadata"]["name"]
    current = db.obj("mo", op)
    require(current["spec"]["baseline"] == db.obj("mid", db.name)["spec"]["operatorBaseline"]["name"],
            "backup settings target the wrong PG operator")
    requested, = mo["spec"]["configurations"]
    expected = requested["values"]["configLogicalBackup"]
    configs = [c for c in current["spec"].get("configurations", []) if c["name"] != requested["name"]]
    configs.append(requested)
    db.k("patch", "mo", op, "--type=merge", "-p", json.dumps({"spec": {"configurations": configs}}))
    def configured():
        cfg = db.obj("operatorconfigurations.acid.zalan.do", op + "-postgresql-operator")
        live = cfg.get("configuration", {}).get("logical_backup", {})
        return cfg if all(live.get(k) == v for k, v in expected.items()) else None
    cfg = wait("PG OperatorConfiguration for the disposable S3 bucket", configured)
    # This operator reads OperatorConfiguration at process startup. Roll its
    # Deployment via the MO and wait before enabling backup on the database.
    annotation = "e2e.opensaola.io/backup-config-version"
    mark = cfg["metadata"]["resourceVersion"]
    spec = {"deployment": {"spec": {"template": {"metadata": {"annotations": {annotation: mark}}}}}}
    db.k("patch", "mo", op, "--type=merge", "-p", json.dumps({"spec": spec}))
    wait("PG operator deployment template reloaded", lambda:
         db.obj("deployment", op)["spec"]["template"]["metadata"].get("annotations", {}).get(annotation) == mark)
    db.k("rollout", "status", "deployment/" + op, "--timeout=180s", timeout=195)
    def active():
        lines = db.k("logs", "deployment/" + op, "--since=5m").splitlines()
        return all(any(label in line and val in line for line in lines) for label, val in (
            ("LogicalBackupS3Bucket", expected["logical_backup_s3_bucket"]),
            ("LogicalBackupS3Endpoint", expected["logical_backup_s3_endpoint"])))
    wait("PG operator loaded the fixture bucket and endpoint", active, 90)
    return op


def pg_backup_error(db, operator):
    # The PG operator can exit while building the CronJob. Both incarnations
    # of the same container are relevant; only report this cluster's backup.
    target = "cluster-name=" + db.ns + "/" + db.name
    for flags in ([], ["--previous"]):
        try:
            lines = db.k("logs", "deployment/" + operator, "--since=5m", *flags).splitlines()
        except CommandError:
            continue
        events = [line for line in lines if target in line.split() and "logical backup" in line]
        for line in events:
            if "level=error" in line and "could not create" in line:
                message = line.partition("could not create")[2].partition('"')[0]
                return "PG operator could not create" + message[:240]
        panic = next((line for line in lines if line.startswith("panic: runtime error:")), None)
        if events and panic and any(").generateLogicalBackupJob(" in line for line in lines):
            # Keep the identifying stack frames. This operator also logs S3 configuration.
            frames = ["generateLogicalBackupJob"]
            if any(").getPatroniPort(" in line for line in lines):
                frames.append("getPatroniPort")
            return f"PG operator for {db.name} failed before creating its CronJob: {' -> '.join(frames)}: {panic[:160]}"
    return None


def recover_postgresql(db, name, value):
    prepare_bucket(db, name)
    op = configure_pg_backup(db)
    before = set(mc(db, "find", "local/lifecycle").splitlines())
    # Launch the real generated template once, without waiting for a wall-clock schedule.
    params = db.obj("middleware", db.name)["spec"].get("parameters", {})
    schedule = "0 0 29 2 *"
    db.patch_spec({"parameters": {"enableLogicalBackup": True, "logicalBackupSchedule": schedule}})
    cron = "logical-backup-" + db.name
    def scheduled_template():
        obj = db.obj("cronjob", cron)
        if obj.get("spec", {}).get("schedule") == schedule:
            return obj
        # Emit only the resource/API error. Operator debug logs also contain
        # credentials, so never return a config dump or entire log in reports.
        error = pg_backup_error(db, op)
        if error:
            raise RuntimeError(error)
    template = wait("scheduled logical backup template", scheduled_template)
    job_name = name + "-logical"
    db.k("create", "job", job_name, "--from=cronjob/" + cron)
    job = wait_job(db, job_name, 600)
    require(any(r["uid"] == template["metadata"]["uid"] for r in job["metadata"].get("ownerReferences", [])),
            "completed logical backup Job does not reference this CronJob")
    new_objects = set(mc(db, "find", "local/lifecycle").splitlines()) - before
    archives = [obj for obj in new_objects if obj.endswith(".gz")]
    require(len(archives) == 1, f"expected one new compressed pg_dumpall archive, found {len(archives)}")
    compressed = mc(db, "cat", archives[0], binary=True)
    restore_pg_table(db, name, value, gzip.decompress(compressed))
    db.k("delete", "job", job_name, "--wait=true", "--timeout=60s")
    db.patch_spec({"parameters": {key: params.get(key) for key in ("enableLogicalBackup", "logicalBackupSchedule")}})
    if not params.get("enableLogicalBackup"):
        wait("unused logical backup CronJob removed", lambda: not db.obj("cronjob", cron))
    mc(db, "rm", archives[0])
    return {"method": "logical-backup CronJob, S3 pg_dumpall, psql COPY", "job": job_name,
            "archive": archives[0], "sha256": hashlib.sha256(compressed).hexdigest(),
            "missingBeforeRestore": True, "value": value}


def recover_mysql(db, name, value):
    prepare_bucket(db, name)
    backup_name = name + "-physical"
    storage = {"endpoint": "http://backup-store:9000", "bucketName": "lifecycle",
               "accessKeyId": "lifecycle", "secretAccessKey": "LifecycleStore42"}
    api = "mysql.middleware.harmonycloud.cn"
    kind = "mysqlbackups." + api
    backup = {"apiVersion": api + "/v1alpha1", "kind": "MysqlBackup",
              "metadata": {"name": backup_name, "namespace": db.ns},
              "spec": {"clusterName": db.name, "selector": {"type": "master"}, "storageProvider": {"minio": storage}}}
    db.k("create", "-f", "-", data=json.dumps(backup).encode())
    job = wait_job(db, backup_name, 900)
    def completed_backup():
        obj = db.obj(kind, backup_name)
        status = obj.get("status", {})
        if status.get("phase") == "Failed":
            raise RuntimeError("MysqlBackup reported Failed: " + backup_name)
        return obj if status.get("phase") == "Complete" and status.get("backupFileName") else None
    completed = wait("MysqlBackup Complete with archive reference", completed_backup)
    require(any(ref.get("uid") == completed["metadata"]["uid"] for ref in job["metadata"].get("ownerReferences", [])),
            "completed Job does not belong to this MysqlBackup")
    filename = completed["status"]["backupFileName"]
    require(mc(db, "find", "local/lifecycle/" + filename), "MysqlBackup completed without any S3 objects")
    db.sql(f"INSERT INTO {name}.proof (id,value) VALUES (2,'after')")
    require(db.sql(f"SELECT COUNT(*) FROM {name}.proof") == "2", "post-backup control row missing on source")

    # Starting a new MID with empty claims is the restore entry point. Select
    # explicitly the source's current package if several versions are installed.
    source = db.obj("middleware", db.name)
    clone = Database("mysql", db.ns, name + "-restored")
    spec = {k: source["spec"][k] for k in ("baseline", "operatorBaseline", "necessary", "parameters",
                                            "preActions", "configurations") if k in source["spec"]}
    spec.setdefault("parameters", {})["storageProvider"] = {"minio": dict(storage, backupFileName=filename)}
    manifest = {"apiVersion": source["apiVersion"], "kind": "Middleware",
                "metadata": {"name": clone.name, "namespace": clone.ns, "labels": source["metadata"]["labels"]}, "spec": spec}
    with tempfile.TemporaryDirectory() as temp_dir:
        path = Path(temp_dir) / "restore.json"
        path.write_text(json.dumps(manifest))
        clone.cli("create", "-f", str(path))
    clone.wait_published()
    target = clone.obj("mysqlclusters." + api, clone.name)
    require(target.get("spec", {}).get("storageProvider", {}).get("minio", {}).get("backupFileName") == filename,
            "restored MysqlCluster did not receive the selected archive")
    wait("restored MysqlCluster Running", lambda: clone.obj("mysqlclusters." + api, clone.name)
         .get("status", {}).get("phase") == "Running", 900)
    wait("restored MID Running at the current generation",
         lambda: (mid := clone.obj("middleware", clone.name)) and available_at_generation(mid, "ApplyCluster")
         and mid["status"].get("customResources", {}).get("phase") == "Running", 900)
    workload("mysql", clone.ns, clone.name)

    def bound_claims(owner):
        claims = {}
        for ordinal in range(owner.obj("statefulset", owner.name)["spec"]["replicas"]):
            pod = owner.obj("pod", f"{owner.name}-{ordinal}")
            volumes = [v["persistentVolumeClaim"]["claimName"] for v in pod["spec"]["volumes"]
                       if "persistentVolumeClaim" in v]
            require(volumes, f"no persistent storage on {pod['metadata']['name']}")
            for volume in volumes:
                claim = owner.obj("pvc", volume)
                require(claim.get("status", {}).get("phase") == "Bound", "unbound claim " + volume)
                claims[volume] = claim["metadata"]["uid"]
        return claims
    source_claims, clone_claims = bound_claims(db), bound_claims(clone)
    require(set(source_claims.values()).isdisjoint(clone_claims.values()),
            "restored MySQL instance reused a source claim")
    for service, read_only in ((clone.name, "0"), (clone.reader, "1")):
        wait("restored server role on " + service, lambda: clone.sql("SELECT @@read_only", host=service) == read_only)
        wait("restored pre-backup row on " + service, lambda: read_marker(clone, name, service) == value)
        require(clone.sql(f"SELECT count(*) FROM {name}.proof", host=service) == "1",
                "post-backup control row present in restored instance")
    clone.cli("delete", "middleware", clone.name, "--wait", "5m", timeout=320)
    for resource in ("mysqlclusters." + api, "statefulset", "service"):
        wait("removed restored " + resource, lambda: not clone.obj(resource, clone.name))
    db.k("delete", kind, backup_name, "--wait=true", "--timeout=180s", timeout=195)
    wait("owned physical backup Job removed", lambda: not db.obj("job", backup_name))
    return {"method": "MysqlBackup Job, S3, fresh MID storageProvider.minio", "job": backup_name,
            "archive": filename, "restoredInstance": clone.name, "sourceClaims": source_claims,
            "restoredClaims": clone_claims, "sourceRows": 2, "restoredRows": 1, "value": value}
