#!/usr/bin/env python3
"""Test two real package revisions per middleware against the controller in this checkout."""
import argparse
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
# Standard package versions, independent of the caller's checkout (which may be a customer line).
PACKAGES = {
    "redis": ("2.20.4-1.1.0", "2.21.0-1.0.0"),
    "postgresql": ("2.9.1-1.0.1", "13137bbc8b6f7f3a51b8fbdf9fcadb23d97d8475"),  # standard dev, package 2.9.1-1.0.3
    "mysql": ("1.15.3-1.0.1", "1.16.2-1.0.0"),
    "kafka": ("1.16.2-1.0.1", "1.17.0-1.0.0"),
    "nacos": ("1.6.1-1.0.0", "1.6.1-1.1.0"),
}
DIRECT_PACKAGES = {
    "qdrant": ("1.20.0-1.0.0",),
}
ALL_PACKAGES = {**PACKAGES, **DIRECT_PACKAGES}


def run_case(case, revisions, source, report, images, tools, work):
    env = dict(os.environ, **tools, PYTHONDONTWRITEBYTECODE="1")
    with tempfile.TemporaryDirectory(dir=work, prefix=case + "-") as path:
        stage = Path(path)
        refs = {}
        repository = (source / case).resolve()
        git = ["git", "-C", str(repository)]
        top = subprocess.check_output([*git, "rev-parse", "--show-toplevel"], text=True).strip()
        if Path(top).resolve() != repository:
            raise ValueError(f"Expected a separate {case} repository at {repository}, found {top}")
        for name, ref in zip(("source", "target"), revisions):
            commit = subprocess.check_output([*git, "rev-parse", "--verify", ref + "^{commit}"], text=True).strip()
            directory = stage / name
            directory.mkdir()
            archive = stage / "package.tar"
            subprocess.run([*git, "archive", "-o", archive, commit], check=True)
            subprocess.run(["tar", "-xf", archive, "-C", directory], check=True)
            refs[name] = {"ref": ref, "commit": commit}
        (stage / "revisions.json").write_text(json.dumps(refs))
        cmd = ["bash", "hack/with-test-kind.sh", sys.executable, "scripts/middleware_lifecycle_case.py",
               case, stage, report, work / "manager"]
        if images:
            cmd.append(images / case)
        return subprocess.run(cmd, env=env, cwd=ROOT).returncode


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--case", choices=ALL_PACKAGES, action="append", dest="cases")
    parser.add_argument("--catalog-only", action="store_true",
                        help="independently verify install, activation and uninstall in an empty package catalog")
    parser.add_argument("--packages", type=Path, default=ROOT.parent / "dataservice-baseline",
                        help="directory containing the five original Git repositories")
    parser.add_argument("--images", type=Path, help="optional offline image archives in <dir>/<case>/*.tar")
    parser.add_argument("--report-dir", type=Path, help="new directory for phase evidence (default: a new test-reports subdirectory)")
    parser.add_argument("--revisions", nargs=2, metavar=("SOURCE", "TARGET"),
                        help="test an alternative compatible package pair with a single --case")
    args = parser.parse_args()
    if args.revisions and len(args.cases or []) != 1:
        parser.error("--revisions requires exactly one --case")
    tools = {"LIFECYCLE_TEST_SCOPE": "catalog" if args.catalog_only else "lifecycle"}
    for key, command in {"KIND_BIN": "kind", "SAOLA_BIN": "saola"}.items():
        found = shutil.which(os.environ.get(key, command))
        if not found:
            parser.error(f"set {key} to the {command} executable")
        tools[key] = str(Path(found).resolve())
    stamp = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%S%fZ")
    report = (args.report_dir or ROOT / "test-reports" / ("lifecycle-" + stamp)).resolve()
    report.mkdir(parents=True, exist_ok=False)
    print(f"Phase evidence: {report}", flush=True)
    summary = {}
    with tempfile.TemporaryDirectory(prefix="osa-lifecycle-") as tmp:
        work = Path(tmp)
        subprocess.run(["go", "build", "-mod=readonly", "-o", work / "manager", "./cmd"], cwd=ROOT, check=True)
        for case in dict.fromkeys(args.cases or PACKAGES):
            print(f"=== {case} ===", flush=True)
            case_report = report / (case + ".json")
            try:
                images = args.images.resolve() if args.images and not args.catalog_only else None
                rc = run_case(case, args.revisions or ALL_PACKAGES[case], args.packages.resolve(), case_report,
                              images, tools, work)
            except (OSError, ValueError, subprocess.SubprocessError) as err:
                print(err, file=sys.stderr)
                rc = 1
                case_report.write_text(json.dumps({"package": case, "stages": [
                    {"stage": "prepare-packages", "status": "failed", "error": str(err)}]}, indent=2) + "\n")
            if not case_report.exists():
                case_report.write_text(json.dumps({"package": case, "stages": [
                    {"stage": "environment", "status": "failed", "error": f"Kind exited {rc} before the case started"}]},
                    indent=2) + "\n")
            if rc in (130, 143):
                return rc
            summary[case] = "passed" if rc == 0 else "blocked" if rc == 76 else "failed"
            (report / "summary.json").write_text(json.dumps(summary, indent=2) + "\n")
    return 1 if "failed" in summary.values() else 2 if "blocked" in summary.values() else 0


if __name__ == "__main__":
    sys.exit(main())
