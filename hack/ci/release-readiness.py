#!/usr/bin/env python3
"""Collect the evidence for a release candidate and report whether a cut can be considered.

`collect` reads GitHub and writes one evidence file. `report` reads that file and compares it with the identities that
the caller supplies. The report is advisory. It approves nothing, and the Release PR Gate stays in force. See
website/content/contribute/release.md for the procedure.
"""

import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import zipfile

sys.dont_write_bytecode = True  # Loading a script must not leave files in the checkout.
ROOT = Path(__file__).resolve().parents[2]
REPOSITORY = "kubebao/openbao-operator"
GITHUB = f"https://github.com/{REPOSITORY}"
WORKFLOW = ".github/workflows/release-candidate.yml"
NIGHTLY = ".github/workflows/nightly.yml"  # Runs every API migration case on release-0.7.
MANAGER = "dc-tec"  # The release manager that the Release PR Gate requires.
SHA = re.compile(r"[0-9a-f]{40}")
BRANCH = re.compile(r"main|release-[0-9]+\.[0-9]+")  # The branches that the Release Candidate workflow accepts.
HEX = re.compile(r"[0-9a-f]{64}")
DIGEST = re.compile(r"sha256:[0-9a-f]{64}")

QUALIFIED = "Qualified Release Candidate"
GATE = "Gate Release PR Merge"
READY = "release:ready label"
PULL_STATE = ("state", "merged", "draft", "head", "head_repository", "base", "base_ref", "base_tip")
HEAD_CHECKS = ("CI Required", "CodeQL Required", "DCO")
IMAGES = {"MANAGER_DIGEST": "openbao-operator", "CONFIG_INIT_DIGEST": "openbao-init",
          "BACKUP_EXECUTOR_DIGEST": "openbao-backup"}
UPGRADE_IMAGE = {"UPGRADE_EXECUTOR_DIGEST": "openbao-upgrade"}
SCANS = ("Security Gate (vulncheck + Semgrep)", *(
    f"Security Gate (Trivy image {name})" for name in ("manager", "config-init", "backup-executor")))
UPGRADE_SCAN = "Security Gate (Trivy image upgrade-executor)"
UPGRADES = ("Operator Upgrade E2E (primary)", "Operator Upgrade E2E (Kubernetes 1.34)")
MIGRATIONS = ("commit", "rollback", "recovery", "ha", "chart", "kustomize", "hardened", "argocd-3.6", "flux-2.10",
              "flux-2.10-helmrelease")
# Only this line has the upgrade image and the migrator. It needs the full matrix during its support window.
MIGRATION_LINE = "0.7."
# A job can succeed although one of its steps was skipped.
STEPS = {
    "Approve Candidate Publication": ("Require release manager approval",),
    "Verify Byte Reproducibility": ("Verify byte reproducibility",),
    "Verify Image Provenance": ("Verify image attestations",),
    SCANS[0]: ("Run vulncheck", "Run Semgrep"),
    **{name: ("Scan image",) for name in (*SCANS[1:], UPGRADE_SCAN)},
    UPGRADES[0]: ("Upgrade previous stable operator to release candidate",),
    UPGRADES[1]: ("Upgrade previous stable operator to release candidate",),
}
SBOMS = {f"sbom-{name}.spdx.json": name for name in (IMAGES | UPGRADE_IMAGE).values()}
CBOMS = {f"cbom-openbao-operator-linux-{arch}.cdx.json": arch for arch in ("amd64", "arm64")}
PAYLOADS = {"install.yaml", "crds.yaml", "operator-policy-approval.hcl", "operator-policy-approval-with-backup.hcl",
            *CBOMS}
MIGRATORS = {"api-migration-darwin-arm64", "api-migration-linux-amd64", "api-migration-linux-arm64"}
LANE = re.compile(r"e2e-artifacts-release-gate-kind-(?P<lane>.+)-(?P<attempt>[1-9]\d*)")
LATER = (
    ("release-tag", "tag", "Signed tag that names a commit with the qualified tree"),
    ("tagged-rebuild", "publication approval", "Rebuild at the tag with the qualified image digests and payload bytes"),
    ("signatures", "publication", "Signatures and attestations of the published images, chart and checksums"),
    ("post-release", "publication", "Post-Release Verification result"),
    ("deployed-docs", "documentation deployment", "Deployed documentation routes"),
)


def timestamp(value):
    moment = datetime.fromisoformat(value)
    if moment.tzinfo is None:
        raise ValueError(f"{value} has no time zone")
    return moment.astimezone(timezone.utc)


def lane_key(row):
    return f"{row['k8s']}-{row['id']}-{row['coverage']}"


def matrix_values(workflow, key):
    """Read one flow-style list of job matrix values from a workflow."""
    found = re.search(rf"^ +{key}: \[([^\]]+)\]", workflow, re.M)
    return re.split(r",\s*", found[1].strip()) if found else []


# Collection. Every request is a GET.

def gh(path, *options):
    return subprocess.run(["gh", "api", "--method", "GET", *options, path], check=True, capture_output=True).stdout


def get(path):
    return json.loads(gh(f"repos/{REPOSITORY}/{path}"))


def pages(path, key=None):
    found = json.loads(gh(f"repos/{REPOSITORY}/{path}{'&' if '?' in path else '?'}per_page=100", "--paginate", "--slurp"))
    return [item for page in found for item in (page[key] if key else page)]


def commit(sha):
    found = get(f"git/commits/{sha}")
    return {"sha": found["sha"], "tree": found["tree"]["sha"], "parents": [parent["sha"] for parent in found["parents"]]}


def source_file(path, ref):
    return gh(f"repos/{REPOSITORY}/contents/{path}?ref={ref}", "-H", "Accept: application/vnd.github.raw").decode()


def archive(artifact):
    """Download an artifact, and return its files if the bytes match the digest that GitHub recorded."""
    if artifact["expired"]:
        return None
    data = gh(f"repos/{REPOSITORY}/actions/artifacts/{artifact['id']}/zip")
    if f"sha256:{hashlib.sha256(data).hexdigest()}" != artifact["digest"]:
        raise ValueError(f"artifact {artifact['name']} does not match its digest")
    with zipfile.ZipFile(io.BytesIO(data)) as files:
        return {name: files.read(name) for name in files.namelist() if not name.endswith("/")}


def only(files, name):
    found = [data for path, data in files.items() if path.rsplit("/", 1)[-1] == name]
    if len(found) != 1:
        raise ValueError(f"expected one {name}, found {len(found)}")
    return json.loads(found[0])


def read_lane(artifact):
    """Reduce an E2E report to its configuration and the result of each selected scenario."""
    lane = {"artifact": artifact["name"], "id": artifact["id"], "digest": artifact["digest"]}
    files = archive(artifact)
    if files is None:
        return lane | {"expired": True}, set()
    try:
        result, catalog = read_report(files)
    except (KeyError, TypeError, ValueError) as error:  # A lane that fails early can upload an incomplete archive.
        return lane | {"unreadable": str(error)}, set()
    return lane | result, catalog


def read_lanes(artifacts):
    """Read the last archive of each lane. Keep only the identity of the earlier ones."""
    found = [(LANE.fullmatch(item["name"]), item) for item in artifacts]
    last = {}
    for match, _ in found:
        last[match["lane"]] = max(last.get(match["lane"], 0), int(match["attempt"]))
    with ThreadPoolExecutor(8) as pool:
        results = list(pool.map(lambda entry: read_lane(entry[1]) if int(entry[0]["attempt"]) == last[entry[0]["lane"]] else (
            {"artifact": entry[1]["name"], "id": entry[1]["id"], "digest": entry[1]["digest"], "superseded": True}, set()), found))
    return [lane for lane, _ in results], set().union(*(cases for _, cases in results))


def read_report(files):
    summary, binary = only(files, "summary.json"), only(files, "binary-metadata.json")
    results, retried, catalog = [], {}, set()
    for suite in only(files, "ginkgo.json"):
        for spec in suite["SpecReports"]:
            labels = [label for group in [*(spec.get("ContainerHierarchyLabels") or []), spec.get("LeafNodeLabels")]
                      for label in group or []]
            cases = {label.removeprefix("case:") for label in labels if label.startswith("case:")}
            catalog |= cases
            case = ",".join(sorted(cases))
            # Ginkgo also reports every scenario that the label filter excludes. Keep a skip only for a planned case.
            if not case or (spec["State"] == "skipped" and case not in summary["expectedCaseIds"]):
                continue
            results.append([case, spec["State"]])
            if spec.get("NumAttempts", 1) > 1:
                retried[case] = spec["NumAttempts"]
    return {
        "run_id": int(binary["workflow"]["runId"]), "tested_sha": binary["workflow"]["testedSHA"],
        "executables": binary["sha256"], "kind_node_image": summary["kubernetesVersion"],
        "openbao_image": summary["openbaoVersion"], "label_filter": summary["selector"],
        "suite_succeeded": summary["suiteSucceeded"], "selection_errors": summary.get("selectionErrors") or [],
        "passed": sorted(case for case, state in results if state == "passed"),
        "not_passed": sorted(f"{case}: {state}" for case, state in results if state != "passed"),
        "retried": retried, "warnings": [warning["message"] for warning in summary.get("budgetWarnings") or []],
    }, catalog


def read_bundle(artifact):
    bundle = {key: artifact[key] for key in ("id", "digest", "expired", "expires_at", "created_at")} | {
        "run_id": artifact["workflow_run"]["id"], "head_sha": artifact["workflow_run"]["head_sha"]}
    files = archive(artifact)
    if files is None:
        return bundle
    payloads = {name.removeprefix("payloads/"): data for name, data in files.items() if name.startswith("payloads/")}
    checksums = [line.split() for line in payloads.pop("checksums.txt", b"").decode().splitlines()]
    sboms, cboms = {}, {}
    for name in SBOMS.keys() & payloads.keys():
        packages = json.loads(payloads[name])["packages"]
        sboms[name] = [[package["name"], package.get("versionInfo")] for package in packages
                       if package["SPDXID"].startswith("SPDXRef-DocumentRoot-")]
    for name in CBOMS.keys() & payloads.keys():
        component = json.loads(payloads[name])["metadata"]["component"]
        cboms[name] = {"subject": component["name"], "platform": re.findall(r"[?&]arch=(\w+)", component["bom-ref"])}
    return bundle | {
        "images": dict(line.split("=", 1) for line in files["image-digests.env"].decode().split()),
        "files": {name: hashlib.sha256(data).hexdigest() for name, data in sorted(payloads.items())},
        "checksums": {name: digest for digest, name in checksums}, "sboms": sboms, "cboms": cboms,
    }


def read_run(run):
    # The called workflow names the merge commit that the run checked out. The run itself names only the PR head.
    merges = sorted({called["sha"] for called in run.get("referenced_workflows") or []})
    return {key: run[key] for key in ("id", "path", "event", "status", "conclusion", "head_sha", "created_at")} | {
        "attempt": run["run_attempt"], "head_repository": (run["head_repository"] or {}).get("full_name"),
        "merge_commits": merges}


def read_job(job):
    return {key: job[key] for key in ("id", "name", "conclusion", "completed_at")} | {
        "attempt": job["run_attempt"],
        "steps": {step["name"]: step["conclusion"] for step in job.get("steps") or []
                  if step["name"] in STEPS.get(job["name"], ())}}


def selected_run(head):
    """Ask the finder of the Release PR Gate and the Release workflow which run it uses for this head."""
    found = subprocess.run(["bash", str(ROOT / "hack/ci/find-release-candidate-run.sh")], text=True, capture_output=True,
                           env=os.environ | {"REPO": REPOSITORY, "HEAD_SHA": head})
    if found.returncode:
        print(f"release-readiness: {found.stderr.strip()}", file=sys.stderr)
        return None
    return int(found.stdout)


def latest(workflow, query):
    found = get(f"actions/workflows/{workflow}/runs?{query}&status=completed&per_page=1")["workflow_runs"]
    return read_run(found[0]) if found else None


def read_migration(run_id):
    before = read_run(get(f"actions/runs/{run_id}"))
    jobs = pages(f"actions/runs/{run_id}/jobs?filter=latest", "jobs")
    run = read_run(get(f"actions/runs/{run_id}"))  # A rerun can start while the jobs are read.
    return run | {"changed": run != before, "tree": commit(run["head_sha"])["tree"], "cases": {
        match[1]: job["conclusion"] for job in jobs if (match := re.fullmatch(r"API Migration E2E \((.+)\)", job["name"]))}}


def read_pull(number):
    """Read the identity and state of a PR, and the tip of its target branch."""
    pull = get(f"pulls/{number}")
    return {"state": pull["state"], "merged": pull["merged"], "draft": pull["draft"], "head": pull["head"]["sha"],
            "head_repository": (pull["head"]["repo"] or {}).get("full_name"), "base": pull["base"]["sha"],
            "base_ref": pull["base"]["ref"], "base_tip": get(f"branches/{pull['base']['ref']}")["commit"]["sha"],
            }, [label["name"] for label in pull["labels"]]


def collect(args):
    (before, _), run = read_pull(args.pull_request), read_run(get(f"actions/runs/{args.run}"))
    head = before["head"]
    if len(run["merge_commits"]) != 1:
        raise ValueError(f"run {args.run} does not name one qualified merge commit")
    merge = run["merge_commits"][0]
    prefix = f"actions/runs/{args.run}"
    with ThreadPoolExecutor(8) as pool:
        later = {name: pool.submit(*call) for name, call in {
            "head": (commit, head), "merge": (commit, merge),
            "jobs": (pages, f"{prefix}/jobs?filter=all", "jobs"), "artifacts": (pages, f"{prefix}/artifacts", "artifacts"),
            "approvals": (get, f"{prefix}/approvals"), "releases": (pages, "releases"),
            "nightly": (latest, "nightly.yml", "branch=main&event=schedule"),
            "weekly": (latest, "perf-weekly.yml", "branch=main&event=schedule"),
            "comparison": (latest, "perf-baseline-capture.yml", f"head_sha={head}"),
            "manifest": (source_file, ".release-please-manifest.json", merge),
            "chart": (source_file, "charts/openbao-operator/Chart.yaml", merge),
            "baseline": (source_file, "test/fixtures/operator-upgrade/versions.env", merge),
            "nightly_workflow": (source_file, NIGHTLY, merge),
        }.items()}
        found = {name: result.result() for name, result in later.items()}
        version = json.loads(found["manifest"])["."]
        artifacts = {name: [item for item in found["artifacts"] if item["name"] == name]
                     for name in ("release-candidate", "e2e-plan")}
        reading = pool.submit(lambda: [read_bundle(item) for item in artifacts["release-candidate"]])
        lanes, catalog = read_lanes([item for item in found["artifacts"] if LANE.fullmatch(item["name"])])
        plans = [archive(item) for item in artifacts["e2e-plan"]]
        notes = source_file(f"release-notes/{version}.md", merge)
        bundles = reading.result()
    # The downloads take time. Another run can qualify, or a run can start again, before they finish. A rerun keeps the
    # run ID, so read the attempt last.
    migration = read_migration(args.migration_run) if args.migration_run else None
    selected = selected_run(head)
    after = read_run(get(f"actions/runs/{args.run}"))
    # The PR can change too. Read what the gate uses now, and the PR itself last.
    files, reviews = pages(f"pulls/{args.pull_request}/files"), pages(f"pulls/{args.pull_request}/reviews")
    checks = pages(f"commits/{head}/check-runs", "check_runs")
    pull, labels = read_pull(args.pull_request)

    rows = only(plans[0], "matrix.json")["include"] if len(plans) == 1 and plans[0] else []
    planned = {case for row in rows for case in row["expected_case_ids"]}
    fields = ("id", "name", "k8s", "coverage", "kind_node_image", "openbao_image", "label_filter", "expected_case_ids")
    upgrade = re.search(r"^## ((?:Before upgrading|Upgrad).*)\n((?:(?!## ).*\n?)*)", notes, re.M | re.I)
    return {
        "schema_version": "1", "kind": "release-evidence", "repository": REPOSITORY, "observed_at": args.at,
        "pull_request": {"number": args.pull_request} | pull | {
            "labels": labels,
            "files": sorted({name for item in files
                             for name in (item["filename"], item.get("previous_filename")) if name}),
            "reviews": [{"id": item["id"], "user": (item["user"] or {}).get("login"), "state": item["state"], "commit": item["commit_id"],
                         "submitted_at": item["submitted_at"]} for item in reviews if item.get("submitted_at")],
            "checks": [{"name": item["name"], "conclusion": item["conclusion"], "started_at": item["started_at"],
                        "url": item["html_url"]} for item in checks if item["name"] in (*HEAD_CHECKS, GATE)]},
        "pull_request_before": before,
        "commits": {"head": found["head"], "merge": found["merge"]},
        "source": {
            "version": version,
            "chart": dict(re.findall(r"^(version|appVersion):\s*[\"']?([^\"'\s]+)", found["chart"], re.M)),
            "upgrade_baseline": dict(re.findall(r"^(\w+)=(.*)$", found["baseline"], re.M)).get("OPERATOR_UPGRADE_BASELINE"),
            "upgrade_notes": {"heading": upgrade[1], "actions": [" ".join(item.split()) for item in re.findall(
                r"^(?:\d+\.|-) +(.+(?:\n +.+)*)", upgrade[2], re.M)]} if upgrade else None,
            "migration_cases": matrix_values(found["nightly_workflow"], "case")},
        "run": run | {"approvals": [{"user": item["user"]["login"], "type": item["user"]["type"], "state": item["state"],
                                     "comment": item["comment"],
                                     "environments": [environment["name"] for environment in item["environments"]]}
                                    for item in found["approvals"]]},
        "selected_run": selected, "run_after": after,
        "jobs": [read_job(job) for job in found["jobs"]],
        "plan": {"rows": [{key: row[key] for key in fields} for row in rows], "excluded": sorted(catalog - planned)},
        "lanes": lanes,
        "bundles": bundles,
        "releases": [{"tag_name": item["tag_name"], "draft": item["draft"], "prerelease": item["prerelease"],
                      "published_at": item["published_at"]} for item in found["releases"]],
        "migration_run": migration,
        "nightly": found["nightly"],
        "performance": {"weekly": found["weekly"], "candidate": found["comparison"]},
    }


# Reporting. This part reads no network.

class Check:
    """One result. A wrong record is blocked, an absent one is unverified, and either blocks when it is required."""

    def __init__(self, name, title, required=True):
        self.name, self.title, self.required = name, title, required
        self.summary, self.wrong, self.absent, self.notes, self.evidence = "", [], [], [], []

    def expect(self, condition, message):
        if not condition:
            self.wrong.append(message)
        return bool(condition)

    def need(self, condition, message):
        if not condition:
            self.absent.append(message)
        return bool(condition)

    def artifact(self, record, label):
        valid = isinstance(record.get("id"), int) and record["id"] > 0
        self.need(valid, f"{label}: no valid artifact ID")
        self.need(DIGEST.fullmatch(record.get("digest") or ""), f"{label}: no valid artifact digest")

    @property
    def status(self):
        if self.wrong:
            return "blocked" if self.required else "advisory"
        if self.absent:
            return "unverified"
        return "passed" if self.required else "advisory"

    def result(self):
        blocks = self.required and self.status in ("blocked", "unverified")
        problems = [*self.wrong, *self.absent]
        summary = f"{problems[0]}{f' (and {len(problems) - 1} more)' if len(problems) > 1 else ''}" if problems else self.summary
        return {"id": self.name, "title": self.title, "required": self.required, "status": self.status, "blocks": blocks,
                "summary": summary, "details": [*problems, *self.notes], "evidence": self.evidence}


def executions(records):
    """Leave out the copies in the records of one job name.

    After a partial rerun, GitHub lists every job under the new attempt. A job that did not run again gets a new ID, but
    keeps its completion time."""
    ran = []
    for attempt in sorted({job["attempt"] for job in records}):
        earlier = Counter((job["completed_at"], job["conclusion"]) for job in ran)
        for job in [job for job in records if job["attempt"] == attempt]:
            key = (job["completed_at"], job["conclusion"])
            if job["completed_at"] and earlier[key]:
                earlier[key] -= 1
            else:
                ran.append(job)
    return ran


class Report:
    def __init__(self, evidence, expected, now, matrix=None, preview=None, docs_base=None):
        self.data, self.expected, self.now = evidence, expected, now
        self.migrator = expected["version"].startswith(MIGRATION_LINE)
        self.images = IMAGES | (UPGRADE_IMAGE if self.migrator else {})
        self.sboms = {file: name for file, name in SBOMS.items() if name in self.images.values()}
        self.matrix, self.preview, self.docs_base = matrix, preview, docs_base
        self.run, self.pull = evidence["run"], evidence["pull_request"]
        # The source, the checks and the gate were read for the head of the first observation. Labels and reviews come
        # from the last one. Older evidence has a single observation, made before the downloads.
        self.original = evidence.get("pull_request_before", self.pull)
        self.changed = [field for field in PULL_STATE if self.differs(field)]
        self.url = f"{GITHUB}/actions/runs/{self.run['id']}"
        self.listed = {}
        for job in evidence["jobs"]:
            self.listed.setdefault(job["name"], []).append(job)
        self.jobs = {name: executions(records) for name, records in self.listed.items()}

    def differs(self, field):
        # The target branch of a merged PR moves on. That does not change what was merged.
        moved_on = field == "base_tip" and self.original.get("merged") and self.pull.get("merged")
        return self.original.get(field) != self.pull.get(field) and not moved_on

    def job(self, check, name, count=1):
        """Require the last execution of a job to succeed. Two lanes can share one name, so `count` can exceed one."""
        found, listed = self.jobs.get(name, []), self.listed.get(name, [])
        if not check.need(found, f"{name}: no result"):
            return []
        for attempt, results in sorted(Counter(job["attempt"] for job in listed).items()):
            check.expect(results <= count, f"{name}: {results} results for {count} planned jobs in attempt {attempt}")
        # The last list includes the jobs that did not run again, so it also shows a failure that nobody retried.
        last = max(job["attempt"] for job in listed)
        for job in listed:
            if job["attempt"] == last:
                check.expect(job["conclusion"] == "success", f"{name}: {job['conclusion']} in attempt {last}")
        last = max(job["attempt"] for job in found)
        passed = [job for job in found if job["conclusion"] == "success"]
        check.need(len(passed) >= count, f"{name}: {len(passed)} of {count} planned jobs passed")
        for step in STEPS.get(name, ()):
            check.expect(all(job["steps"].get(step) == "success" for job in passed if job["attempt"] == last),
                         f"{name}: step {step} did not succeed")
        check.evidence += [f"{self.url}/job/{job['id']}" for job in passed]
        return passed

    def candidate(self, check):
        want, source = self.expected, self.data["source"]
        check.summary = f"{want['version']} for {want['base_ref']} at PR head {want['head'][:12]}"
        # Two branches can share one tip, and the run records only the base commit. So only the caller can name the target.
        check.expect(self.pull["base_ref"] == want["base_ref"],
                     f"target branch in the last observation is {self.pull['base_ref']}, not {want['base_ref']}")
        original = self.data["pull_request_before"]
        check.expect(self.data["repository"] == REPOSITORY, f"evidence is for {self.data['repository']}")
        for label, actual, wanted in (
                ("target branch in the first observation", original["base_ref"], want["base_ref"]),
                ("PR head", original["head"], want["head"]), ("PR base", original["base"], want["base"]),
                ("source tree", self.data["commits"]["head"]["tree"], want["tree"]),
                ("manifest version", source["version"], want["version"]),
                ("chart version", source["chart"].get("version"), want["version"]),
                ("chart appVersion", source["chart"].get("appVersion"), want["version"])):
            check.expect(actual == wanted, f"{label} is {actual}, not {wanted}")
        check.expect(self.data["commits"]["head"]["sha"] == want["head"], "source commit is not the PR head")
        check.expect(original["head_repository"] == REPOSITORY, "PR head is not a branch of this repository")
        check.expect(original["merged"] or original["state"] == "open", "PR is closed without a merge")
        check.expect(not original["draft"], "PR is a draft")
        check.expect(original["merged"] or original["base_tip"] == want["base"],
                     f"{original['base_ref']} moved to {original['base_tip']}; qualify the updated PR")
        for field in self.changed:
            check.expect(False, f"the PR changed during the collection: {field} is {self.pull[field]}, not {original[field]}")
        paths = subprocess.run(["bash", str(ROOT / "hack/ci/check-release-pr-files.sh")], text=True, capture_output=True,
                               input="".join(f"{path}\n" for path in self.pull["files"]))
        check.expect(paths.returncode == 0, paths.stderr.strip().split("\n")[0])
        check.evidence.append(f"{GITHUB}/pull/{self.pull['number']}")

    def merge_tree(self, check):
        want, merge = self.expected, self.data["commits"]["merge"]
        check.summary = f"merge commit {merge['sha'][:12]} has the source tree"
        check.expect(self.run["merge_commits"] == [merge["sha"]], "the run does not name one qualified merge commit")
        check.expect(merge["parents"] == [want["base"], want["head"]], "merge commit does not join the expected base and head")
        check.expect(merge["tree"] == want["tree"], f"merge tree {merge['tree']} differs from source tree {want['tree']}")
        check.evidence.append(f"{GITHUB}/commit/{merge['sha']}")

    def qualification(self, check):
        want, run = self.expected, self.run
        check.summary = f"run {run['id']} attempt {run['attempt']}"
        for label, actual, wanted in (
                ("run", run["id"], want["run"]), ("run attempt", run["attempt"], want["attempt"]),
                ("run head", run["head_sha"], want["head"]), ("run repository", run["head_repository"], REPOSITORY),
                ("workflow", run["path"], WORKFLOW), ("event", run["event"], "pull_request"),
                ("run status", run["status"], "completed"), ("run conclusion", run["conclusion"], "success")):
            check.expect(actual == wanted, f"{label} is {actual}, not {wanted}")
        selected = self.data["selected_run"]
        if check.need(selected, "the release workflow finds no qualified run for this head"):
            check.expect(selected == want["run"], f"the release workflow selects run {selected}, not {want['run']}")
        for field in [field for field in run if field != "approvals"]:
            after = self.data["run_after"][field]
            check.expect(after == run[field], f"the run changed during the collection: {field} is {after}, not {run[field]}")
        newer = sorted({job["attempt"] for job in self.data["jobs"] if job["attempt"] > want["attempt"]})
        check.expect(not newer, f"evidence contains jobs from later attempt {newer}")
        for name in ("Prepare", "API Contract Gate", "Approve Candidate Publication"):
            self.job(check, name)
        final = self.job(check, QUALIFIED)
        check.expect(not final or max(job["attempt"] for job in final) == want["attempt"],
                     f"{QUALIFIED} did not run in attempt {want['attempt']}")
        approved = [item for item in run["approvals"] if item["state"] == "approved" and item["user"] == MANAGER
                    and item["type"] == "User" and "release-candidate" in item["environments"]]
        # A partial rerun can lose the review history. The approval job in an earlier attempt then keeps the proof.
        if not approved:
            name, = STEPS["Approve Candidate Publication"]
            retained = any(job["attempt"] < want["attempt"] and job["conclusion"] == "success" and job["steps"].get(name) == "success"
                           for job in self.jobs.get("Approve Candidate Publication", []))
            check.need(retained and not run["approvals"], f"no release-candidate approval from {MANAGER}")
        check.notes += [f"Approval comment: {item['comment']}" for item in approved if item["comment"]]
        ids = Counter(job["id"] for job in self.data["jobs"])
        for name in sorted({job["name"] for job in self.data["jobs"] if not job["id"]}):
            check.need(False, f"{name}: no valid job ID")
        for number, count in ids.items():
            check.expect(count == 1 or not number, f"job {number} appears {count} times")
        # Every job counts, including one that this script does not know.
        for name, jobs in sorted(self.listed.items()):
            last = max(job["attempt"] for job in jobs)
            bad = sorted({str(job["conclusion"]) for job in jobs if job["attempt"] == last} - {"success"})
            check.expect(not bad, f"{name}: {', '.join(bad)}")

    def head_checks(self, check):
        check.summary = f"{', '.join(HEAD_CHECKS)} on {str(self.original.get('head'))[:12]}"
        for name in HEAD_CHECKS:
            found = [item for item in self.pull["checks"] if item["name"] == name]
            if check.need(found, f"{name}: no result"):
                last = max(found, key=lambda item: item["started_at"])
                check.expect(last["conclusion"] == "success", f"{name}: {last['conclusion']}")
                check.evidence.append(last["url"])

    def bundle(self, check):
        bundles = self.data["bundles"]
        if not check.need(bundles, "the run has no release-candidate bundle"):
            return
        if not check.expect(len(bundles) == 1, f"the run has {len(bundles)} release-candidate bundles"):
            return
        bundle = bundles[0]
        expires = timestamp(bundle["expires_at"])
        check.summary = f"artifact {bundle['id']} until {bundle['expires_at']}"
        check.artifact(bundle, "bundle")
        check.expect(bundle["id"] not in {lane["id"] for lane in self.data["lanes"]}, "an E2E report has the same artifact ID")
        for label, field, wanted in (("run", "run_id", self.expected["run"]), ("head", "head_sha", self.expected["head"])):
            if check.need(bundle.get(field), f"the bundle names no {label}"):
                check.expect(bundle[field] == wanted, f"the bundle {label} is {bundle[field]}, not {wanted}")
        check.expect(not bundle["expired"] and expires > self.now, f"the bundle expired at {bundle['expires_at']}")
        check.evidence.append(f"{self.url}/artifacts/{bundle['id']}")
        if expires - self.now < timedelta(days=3):
            check.notes.append("The Release workflow needs this bundle after the merge. Less than three days remain.")
        if not check.need("files" in bundle, "the bundle contents were not verified"):
            return
        chart = f"openbao-operator-{self.expected['version']}.tgz"
        files, checksums = bundle["files"], bundle["checksums"]
        payloads = PAYLOADS | self.sboms.keys() | (MIGRATORS if self.migrator else set())
        check.need(not (missing := (payloads | {chart}) - files.keys()), f"the bundle lacks {', '.join(sorted(missing))}")
        invalid = sorted(name for name, digest in files.items() if not HEX.fullmatch(digest or ""))
        check.need(not invalid, f"the bundle has no valid digest for {', '.join(invalid)}")
        check.expect(checksums.keys() == payloads, "checksums.txt does not list the expected payloads")
        wrong = sorted(name for name in checksums if files.get(name) != checksums[name])
        check.expect(not wrong, f"checksums.txt does not match {', '.join(wrong)}")
        check.expect(bundle["images"].keys() == self.images.keys() and all(map(DIGEST.fullmatch, bundle["images"].values())),
                     "the bundle does not record one digest for each image")
        check.notes.append(f"checksums.txt does not cover {chart}. Its digest is sha256:{files.get(chart)}.")

    def reproducibility(self, check):
        check.summary = "two independent builds produced the same images and payloads"
        for build in ("Build Images", "Independent Rebuild Images"):
            for name in (*(f"Build {image}" for image in self.images.values()), "Collect Image Digests"):
                self.job(check, f"{build} / {name}")
        self.job(check, "Verify Byte Reproducibility")

    def provenance(self, check):
        check.summary = f"attestations of the {len(self.images)} candidate images verified"
        self.job(check, "Verify Image Provenance")

    def scans(self, check):
        check.summary = f"govulncheck, Semgrep and {len(self.images)} image scans"
        for name in (*SCANS, UPGRADE_SCAN) if self.migrator else SCANS:
            self.job(check, name)
        check.notes.append("The image scans fail only for HIGH and CRITICAL findings that have a fix.")

    def materials(self, check, field, expected, agrees):
        """Require each bill of materials to describe an image of this bundle."""
        bundles = self.data["bundles"]
        found = bundles[0].get(field, {}) if len(bundles) == 1 else {}
        check.summary = f"{len(expected)} files describe the candidate images"
        for name, subject in expected.items():
            if check.need(name in found, f"{name} is missing"):
                check.expect(agrees(found[name], subject, bundles[0]["images"]), f"{name} describes another image")

    def sbom(self, check):
        digests = {name: key for key, name in self.images.items()}
        self.materials(check, "sboms", self.sboms, lambda found, name, images: found == [
            [f"ghcr.io/{REPOSITORY.split('/')[0]}/{name}", images[digests[name]]]])

    def cbom(self, check):
        self.materials(check, "cboms", CBOMS, lambda found, arch, images: found == {
            "subject": f"ghcr.io/{REPOSITORY}@{images['MANAGER_DIGEST']}", "platform": [arch]})
        check.notes.append("The findings in these files are advisory. Review them separately.")

    def e2e(self, check):
        plan, want = self.data["plan"], self.expected
        self.job(check, "Generate Release E2E Matrix")
        rows = {lane_key(row): row for row in plan["rows"]}
        if not check.need(rows, "the E2E plan is missing or expired"):
            return
        check.expect(len(rows) == len(plan["rows"]), "the plan repeats a lane")
        partial = sorted(key for key, row in rows.items() if not all(row.values()))
        check.need(not partial, f"the plan has incomplete lanes: {', '.join(partial)}")
        if self.matrix is None:
            check.notes.append("The plan comes from the run. Use --matrix to compare it with a plan from the reviewed base.")
        else:
            wanted = {lane_key(row): {key: row[key] for key in next(iter(rows.values()))} for row in self.matrix["include"]}
            different = sorted(key for key in rows.keys() | wanted.keys() if rows.get(key) != wanted.get(key))
            check.expect(not different, f"the plan of the run differs from the reviewed base: {', '.join(different)}")
        lanes = {}
        for lane in self.data["lanes"]:
            match = LANE.fullmatch(lane["artifact"])
            lanes.setdefault(match["lane"], []).append((int(match["attempt"]), lane))
        check.expect(not (extra := sorted(lanes.keys() - rows.keys())), f"unplanned lanes: {', '.join(extra)}")
        for number, count in Counter(lane["id"] for lane in self.data["lanes"]).items():
            check.expect(count == 1, f"artifact {number} appears {count} times")
        names = {}
        for key, row in rows.items():
            names.setdefault(f"E2E Gate ({row['name']} / kind {row['k8s']})", []).append(key)
        for name, keys in names.items():
            self.job(check, name, len(keys))
            if len(self.jobs.get(name, [])) >= len(keys):  # Otherwise a job record is missing, which is already reported.
                self.lane_attempts(check, name, {key: {attempt for attempt, _ in lanes[key]}
                                                 for key in keys if key in lanes})
        binaries = load("hack/ci/e2e-binaries.py").BINARIES
        executables, cases, warnings, retried = [], 0, [], []
        for key, row in rows.items():
            if not check.need(key in lanes, f"{key}: no report"):
                continue
            # An earlier attempt is history. Two reports for one attempt leave no way to choose.
            for attempt, reports in sorted(Counter(attempt for attempt, _ in lanes[key]).items()):
                check.expect(reports == 1, f"{key}: {reports} reports for attempt {attempt}")
            _, lane = max(lanes[key], key=lambda item: item[0])
            check.artifact(lane, key)
            if not check.need(not lane.get("expired"), f"{key}: the report expired before it was collected"):
                continue
            if not check.need("unreadable" not in lane, f"{key}: the report cannot be read: {lane.get('unreadable')}"):
                continue
            for field, wanted in (("run_id", want["run"]), ("tested_sha", self.data["commits"]["merge"]["sha"]),
                                  *((name, row[name]) for name in ("kind_node_image", "openbao_image", "label_filter"))):
                check.expect(lane[field] == wanted, f"{key}: {field} is {lane[field]}, not {wanted}")
            check.expect(lane["suite_succeeded"] is True, f"{key}: the suite did not succeed")
            check.expect(not lane["selection_errors"], f"{key}: {'; '.join(lane['selection_errors'])}")
            planned, passed = Counter(row["expected_case_ids"]), Counter(lane["passed"])
            check.need(not (missing := planned - passed), f"{key}: planned cases without a pass: {', '.join(sorted(missing))}")
            check.expect(not (extra := passed - planned), f"{key}: unplanned or repeated cases: {', '.join(sorted(extra))}")
            check.expect(not lane["not_passed"], f"{key}: {', '.join(lane['not_passed'])}")
            digests = lane["executables"]
            check.need(not (missing := [name for name in binaries if name not in digests]),
                       f"{key}: no digest for {', '.join(missing)}")
            check.expect(not (unknown := sorted(digests.keys() - set(binaries))), f"{key}: unknown test binary {', '.join(unknown)}")
            invalid = [name for name in binaries if name in digests and not HEX.fullmatch(str(digests[name]))]
            check.expect(not invalid, f"{key}: invalid digest for {', '.join(invalid)}")
            executables.append(digests)
            cases += len(lane["passed"])
            warnings += [f"Runtime budget on {key}: {message}" for message in lane["warnings"]]
            retried += [f"{key}: {case} needed {count} attempts" for case, count in lane["retried"].items()]
        check.expect(all(item == executables[0] for item in executables), "the lanes ran different test binaries")
        distinct = {case for row in rows.values() for case in row["expected_case_ids"]}
        check.summary = f"{cases} results for {len(distinct)} cases in {len(rows)} lanes"
        check.notes += [f"Not in the release plan: {', '.join(plan['excluded'])}"] if plan["excluded"] else []
        check.notes += [*warnings, *retried]

    def lane_attempts(self, check, name, reported):
        """Require a report from the last execution of each lane that uses this job name.

        A job record does not say which of two lanes with one name it ran. Compare the counts for each attempt instead."""
        def number(count, noun):
            return f"{count} {noun}{'' if count == 1 else 's'}"

        jobs = self.jobs[name]
        for attempt in sorted({job["attempt"] for job in jobs}.union(*reported.values())):
            ran = [job for job in jobs if job["attempt"] == attempt]
            lanes = [key for key, attempts in reported.items() if attempt in attempts]
            check.expect(len(lanes) <= len(ran), f"{name}: {number(len(lanes), 'lane')} reported from attempt {attempt}, "
                                                 f"but {number(len(ran), 'job')} ran")
            final = [key for key in lanes if max(reported[key]) == attempt]
            passed = sum(job["conclusion"] == "success" for job in ran)
            check.expect(len(final) <= passed or not ran, f"{name}: {number(len(final), 'lane')} ended in attempt {attempt}, "
                                                          f"but {number(passed, 'job')} passed")
            # A failed job can lack a report. That matters only if it could be newer than the last report of a lane.
            older = [key for key, attempts in reported.items() if max(attempts) < attempt]
            check.need(len(lanes) >= len(ran) or not older,
                       f"{name}: no report from attempt {attempt}, so the last result of {', '.join(older)} is unknown")

    def upgrade(self, check):
        source = self.data["source"]
        releases = [item for item in self.data["releases"]
                    if item["published_at"] and timestamp(item["published_at"]) <= self.now]
        predecessor = load("hack/ci/operator-upgrade-baseline.py").previous_stable(releases, self.expected["version"])
        check.summary = f"from {predecessor}"
        check.expect(source["upgrade_baseline"] == predecessor,
                     f"the tests upgrade from {source['upgrade_baseline']}, but the latest stable release is {predecessor}")
        for name in UPGRADES:
            self.job(check, name)
        if check.need(source["upgrade_notes"], "the release notes have no upgrade section"):
            actions = source["upgrade_notes"]["actions"]
            check.need(actions and all(actions), "the upgrade section lists no actions")
            check.notes += [f"{source['upgrade_notes']['heading']}: {action}" for action in actions]
        return predecessor

    def migration(self, check):
        check.summary = f"{len(MIGRATIONS)} core cases"
        for case in MIGRATIONS:
            self.job(check, f"API Migration E2E ({case})")
        cases = self.data["source"]["migration_cases"]
        if check.need(cases, "the source has no list of migration cases"):
            check.notes.append(f"Not in qualification: {', '.join(sorted(set(cases) - set(MIGRATIONS)))}")

    def full_migration(self, check):
        run, cases = self.data["migration_run"], self.data["source"]["migration_cases"]
        if not check.need(run, "no usable run of the full migration matrix was supplied"):
            return
        merge = self.data["commits"]["merge"]["sha"]
        check.summary = f"{len(cases)} cases on merge commit {merge[:12]}"
        check.evidence.append(f"{GITHUB}/actions/runs/{run['id']}")
        check.expect(run["path"] == NIGHTLY, f"workflow is {run['path']}, not {NIGHTLY}")
        # The runbook requires the qualified merge commit. Another commit with the same tree is not enough.
        check.expect(run["head_sha"] == merge, f"the full matrix ran on commit {run['head_sha']}, not {merge}")
        check.expect(run["tree"] == self.expected["tree"], f"the full matrix ran on tree {run['tree']}")
        # Only the migration cases count. The conclusion of the run also covers unrelated Nightly jobs.
        check.need(run["status"] == "completed", f"the results are provisional: attempt {run['attempt']} is {run['status']}")
        check.need(not run["changed"], f"the results are provisional: attempt {run['attempt']} started or changed during the "
                                       "collection. Collect the evidence again")
        finished = {case: conclusion for case, conclusion in run["cases"].items() if conclusion}
        check.need(not (missing := sorted(set(cases) - finished.keys())), f"cases without a result: {', '.join(missing)}")
        for case, conclusion in sorted(finished.items()):
            check.expect(conclusion == "success", f"{case}: {conclusion}")

    def docs_preview(self, check):
        if not check.need(self.preview is not None, "no documentation preview"):
            return
        if not check.need(self.docs_base, "no trusted documentation base"):
            return
        docs = load("hack/docs/release-docs.py")
        render = docs.rendered_routes

        class Unavailable(Exception):
            pass

        def rendered_routes(repo, base):
            try:
                return render(repo, base)
            except (docs.Rejected, OSError) as error:
                raise Unavailable(f"cannot render the documentation base: {error}") from error

        # A failed render says nothing about the preview. Report it separately from a rejected preview.
        docs.rendered_routes = rendered_routes
        try:
            base = docs.commit_of(ROOT, self.docs_base)
        except docs.Rejected as error:
            check.need(False, f"cannot read the trusted documentation base: {error}")
            return
        try:
            docs.check_preview(self.preview, self.expected["version"], self.expected["tree"], base)
            check.summary = f"{self.preview['route_count']} routes on documentation base {self.preview['base']['commit'][:12]}"
            check.notes.append(f"Site digest {self.preview['site_digest']}")
            reference = self.preview["evidence"]["reference"]
            check.expect(reference == self.url, f"the preview refers to {reference}, not {self.url}")
        except docs.Rejected as error:
            check.expect(False, str(error))
        except Unavailable as error:
            check.need(False, str(error))

    def retries(self, check):
        again = {name: jobs for name, jobs in self.jobs.items() if len({job["attempt"] for job in jobs}) > 1}
        kept = [name for name, jobs in self.jobs.items() if max(job["attempt"] for job in jobs) < self.run["attempt"]]
        check.summary = (f"attempt {self.run['attempt']}: {len(again)} jobs ran again, {len(kept)} kept an earlier result"
                         if self.run["attempt"] > 1 else "the run passed without a rerun")
        for name, jobs in sorted(again.items()):
            ran = sorted((job["attempt"], str(job["conclusion"])) for job in jobs)
            check.notes.append(f"{name}: " + ", ".join(f"attempt {number} {result}" for number, result in ran))

    def observed(self, check, label, run):
        """Describe a run on another revision. It never counts as evidence for the candidate tree."""
        if check.need(run, f"no completed {label}"):
            check.expect(run["conclusion"] == "success", f"{label} {run['id']}: {run['conclusion']}")
            check.notes.append(f"{label} {run['id']} on {run['head_sha'][:12]} at {run['created_at']}: {run['conclusion']}")
            check.evidence.append(f"{GITHUB}/actions/runs/{run['id']}")

    def nightly(self, check):
        check.summary = "passed on main, which is not the candidate"
        self.observed(check, "scheduled Nightly", self.data["nightly"])

    def performance(self, check):
        check.summary = "weekly run and candidate measurements need a review"
        self.observed(check, "weekly performance run", self.data["performance"]["weekly"])
        self.observed(check, "candidate measurement", self.data["performance"]["candidate"])

    def gate(self):
        """Return the last gate result for the original head, and what the PR still waited for when it was last observed."""
        found = [item for item in self.pull["checks"] if item["name"] == GATE]
        # A queued check has no start time yet. It is newer than every check that started.
        last = max(found, key=lambda item: item["started_at"] or "9") if found else {"conclusion": None, "url": None}
        review, finished = self.approval()
        approved = review and review["commit"]
        waiting = [name for name, present in (
            (READY, "release:ready" in self.pull["labels"]),
            (f"approval of the current head by {MANAGER}", approved and approved == self.pull["head"])) if not present]
        # The qualification ran for the original head, so only an approval of that head can be too early.
        early = bool(approved and finished) and approved == self.original.get("head") and (
            timestamp(review["submitted_at"]) < finished)
        return last, waiting, early

    def approval(self):
        """Return the last review of the release manager if it approves, and the time when the qualification last passed."""
        reviews = [item for item in self.pull["reviews"] if item["user"] == MANAGER]
        review = max(reviews, key=lambda item: (item["submitted_at"], item["id"])) if reviews else None
        finished = [timestamp(job["completed_at"]) for job in self.jobs.get(QUALIFIED, []) if job["conclusion"] == "success"]
        return review if review and review["state"] == "APPROVED" else None, max(finished) if finished else None

    def cut_rules(self, blocking, last, waiting, published):
        """Simulate the active merge rule, and a proposed rule that does not use the release:ready label.

        The proposal needs an approval that is newer than the qualification. An eligible result does not permit a merge: see
        `procedure` for the hold that the release manager follows. This comparison changes no gate."""
        review, finished = self.approval()
        common = [f"evidence for {name}" for name in blocking] + ["an open PR"] * bool(self.pull["merged"])
        common += ["an unpublished version"] * published
        passed = last["conclusion"] == "success"
        active = [*common, *waiting, *["a passed Release PR Gate"] * (not passed)]
        proposed = [*common, *(item for item in waiting if item != READY)]
        if review and not (finished and timestamp(review["submitted_at"]) > finished):
            proposed.append("an approval after the qualification")
        if review and timestamp(review["submitted_at"]) > timestamp(self.data["observed_at"]):
            proposed.append("evidence collected after the approval")
        # Without the label, the active gate must fail. That failure says nothing about the proposal.
        if not passed and not (READY in waiting and last["conclusion"] == "failure"):
            proposed.append("a completed Release PR Gate without another failure")
        return {name: {"simulation": True, "eligible": not missing, "missing": missing}
                for name, missing in (("active", active), ("proposed", proposed))}

    def build(self):
        specs = [("candidate", "Candidate identity"), ("merge_tree", "Qualified merge tree"),
                 ("qualification", "Qualification run"), ("head_checks", "Required PR checks"), ("bundle", "Candidate bundle"),
                 ("e2e", "Planned E2E cases"), ("upgrade", "Upgrade from the previous stable release")]
        if self.migrator:
            specs += [("migration", "Core API migration"), ("full_migration", "Full API migration matrix")]
        specs += [("scans", "Security scans"), ("reproducibility", "Byte reproducibility"), ("provenance", "Image provenance"),
                  ("sbom", "SBOMs"), ("cbom", "CBOMs"), ("docs_preview", "Documentation preview")]
        advisory = [("retries", "Reruns"), ("nightly", "Nightly"), ("performance", "Performance")]
        checks, predecessor = [], None
        for name, title in [*specs, *advisory]:
            check = Check(name.replace("_", "-"), title, (name, title) not in advisory)
            try:
                returned = getattr(self, name)(check)
                predecessor = returned if name == "upgrade" else predecessor
            except (KeyError, TypeError, ValueError, AttributeError, IndexError) as error:
                check.need(False, f"the evidence is incomplete: {type(error).__name__}: {error}")
            checks.append(check.result())
        blocking = [check["id"] for check in checks if check["blocks"]]
        last, waiting, early = self.gate()
        published = any(item["tag_name"] == self.expected["version"] and item["published_at"]
                        and timestamp(item["published_at"]) <= self.now for item in self.data["releases"])
        bundle = self.data["bundles"][0] if len(self.data["bundles"]) == 1 else {}
        commits = self.data["commits"]
        decision = self.decision(blocking, last, waiting, early, published)
        # `collect` records null only if no run was supplied. An empty, malformed or failed run is not a reason for the exception.
        local_matrix = blocking == ["full-migration"] and decision["name"] == "complete-evidence" and (
            self.data.get("migration_run", False) is None and not self.pull["merged"])
        return {
            "schema_version": "1", "kind": "release-readiness", "advisory": True,
            "observed_at": self.data["observed_at"], "evaluated_at": self.now.isoformat().replace("+00:00", "Z"),
            "expected": self.expected,
            "candidate": {
                "version": self.data["source"]["version"], "pull_request": self.pull["number"],
                "base_ref": self.original.get("base_ref"), "base": self.original.get("base"),
                "head": self.original.get("head"), "source_tree": commits["head"]["tree"], "merge_commit": commits["merge"]["sha"],
                "merge_tree": commits["merge"]["tree"], "predecessor": predecessor,
                "run": {"id": self.run["id"], "attempt": self.run["attempt"], "url": self.url},
                "bundle": {"artifact_id": bundle.get("id"), "digest": bundle.get("digest"),
                           "expires_at": bundle.get("expires_at")}},
            "pull_request": {
                "changed": self.changed, "original": {field: self.original.get(field) for field in PULL_STATE},
                "final": {field: self.pull.get(field) for field in PULL_STATE} if "pull_request_before" in self.data else None},
            "ready": not blocking, "blocking": blocking,
            "decision": decision, "checks": checks,
            "later": [{"id": name, "status": "unverified", "after": after, "evidence_needed": needed}
                      for name, after, needed in LATER],
            "procedure": {"clear_to_merge": decision["name"] == "merge", "next": decision["name"]},
            "local_migration_matrix": local_matrix,
            "cut_rules": self.cut_rules(blocking, last, waiting, published),
            "current_gate": {
                "head": self.original.get("head"), "conclusion": last["conclusion"], "url": last["url"],
                "waiting_for": waiting, "waiting_head": self.pull["head"],
                "state": self.gate_state(blocking, last, waiting),
                "differences": ["The PR changed, so this result may not apply to it now"] * bool(self.changed)
                + self.differences(blocking, last, early)}}

    @staticmethod
    def gate_state(blocking, last, waiting):
        """Separate a deliberate hold, which a release manager ends, from a gate that rejects the candidate."""
        if last["conclusion"] in (None, "success"):
            return "passed" if last["conclusion"] else "not observed"
        return "held" if waiting and not {"candidate", "qualification"} & set(blocking) else "failed"

    @staticmethod
    def differences(blocking, last, early):
        found = [f"The gate passed, but this report has unresolved required evidence: {', '.join(blocking)}"] \
            if last["conclusion"] == "success" and blocking else []
        if early:
            found.append("Approval of the original head is older than the qualification")
        return found

    def decision(self, blocking, last, waiting, early, published):
        def step(name, action, owner="release manager"):
            return {"name": name, "owner": owner, "action": action}
        if published:
            return step("none", "The release is published. Use the post-release evidence.")
        if self.changed:
            return step("qualify", f"Do not cut. The PR changed during the collection. Resolve {', '.join(blocking)}. Collect the "
                                   "evidence again, and qualify the PR again if its head or base changed.")
        if blocking:
            if set(blocking) <= {"docs-preview", "full-migration"}:
                return step("complete-evidence", f"Keep the hold. Supply {', '.join(blocking)} for this candidate.")
            return step("qualify", f"Do not cut. Resolve {', '.join(blocking)}, then qualify again if the candidate changed.")
        if self.pull["merged"]:
            return step("publish", "Check the tag, then decide on the release-publish environment.")
        if waiting or early:
            return step("cut", "Review the advisory results. Approve this head and add release:ready, or keep the hold.")
        if last["conclusion"] != "success":
            return step("check-gate", "The label and the approval are present, but the gate did not pass. Read its log.")
        return step("merge", "Confirm the live PR head, target branch name and tip, label, approval and gate now, "
                             "then decide on the merge.")


def load(path):
    """Import a script whose name is not a module name."""
    spec = importlib.util.spec_from_file_location(Path(path).stem.replace("-", "_"), ROOT / path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def cell(value):
    """Keep recorded text, such as a review comment, inside one table cell."""
    return re.sub(r"([\\`*_\[\]<>|])", r"\\\1", " ".join(str(value).split()))


def markdown(report):
    candidate, gate, decision, pull = (report[name] for name in ("candidate", "current_gate", "decision", "pull_request"))
    lines = [f"# Release readiness for {cell(report['expected']['version'])}", "",
             "This report is advisory. It grants no approval, and the Release PR Gate stays in force.", "",
             f"**{'Ready for a decision' if report['ready'] else 'Not ready'}.** Next decision: {decision['name']}, "
             f"by the {decision['owner']}. {cell(decision['action'])}", "",
             *([f"**The PR changed during the collection: {cell(', '.join(pull['changed']))}.** The identities, the required "
                "checks and the gate result below belong to the original PR.", ""] if pull["changed"] else []),
             f"Evidence observed at {report['observed_at']} and evaluated at {report['evaluated_at']}.", "",
             "| Identity | Value |", "| --- | --- |"]
    lines += [f"| {name} | {cell(value)} |" for name, value in (
        ("Pull request", f"#{candidate['pull_request']}"), ("Expected target branch", report["expected"]["base_ref"]),
        ("Target branch", candidate["base_ref"]),
        ("Base", candidate["base"]), ("Head", candidate["head"]),
        ("Source tree", candidate["source_tree"]), ("Merge commit", candidate["merge_commit"]),
        ("Merge tree", candidate["merge_tree"]),
        ("Run", f"{candidate['run']['id']} attempt {candidate['run']['attempt']}"),
        ("Bundle", f"{candidate['bundle']['artifact_id']} {candidate['bundle']['digest']}"),
        ("Bundle expiry", candidate["bundle"]["expires_at"]), ("Predecessor", candidate["predecessor"]))]
    lines += ["", "## Pull request observations", ""]
    if pull["final"]:
        lines += ["| Field | Before the downloads | After the downloads |", "| --- | --- | --- |"]
        lines += [f"| {cell(field)} | {cell(value)} | {f'**{cell(final)}**' if field in pull['changed'] else cell(final)} |"
                  for field, value in pull["original"].items() for final in [pull["final"][field]]]
    else:
        lines.append("The evidence has no observation of the PR after the downloads.")
    for status in ("blocked", "unverified", "advisory", "passed"):
        checks = [check for check in report["checks"] if check["status"] == status]
        if checks:
            lines += ["", f"## {status.capitalize()}", "", "| Check | Required | Result |", "| --- | --- | --- |"]
            lines += [f"| {check['title']} | {'yes' if check['required'] else 'no'} | {cell(check['summary'])} |"
                      for check in checks]
            lines += [""] * any(check["details"] for check in checks)
            lines += [f"- {check['title']}: {cell(detail)}" for check in checks for detail in check["details"]]
    lines += ["", "## Available later", "", "| Evidence | After |", "| --- | --- |"]
    lines += [f"| {item['evidence_needed']} | {item['after']} |" for item in report["later"]]
    lines += ["", "## Current gate", "", f"Last observed result for original head {gate['head']}: "
              f"{gate['conclusion'] or 'none'}. State: {gate['state']}.", ""]
    if gate["waiting_for"]:
        when = "After the downloads" if pull["final"] else "In its only observation"
        lines += [f"{when}, the PR at head {gate['waiting_head']} still waited for:", ""]
        lines += [*(f"- The {item}." for item in gate["waiting_for"]), ""]
    lines += [f"- {cell(item)}." for item in gate["differences"]]
    procedure = report["procedure"]
    lines += ["", "## Cut rules", "", "Both rules are simulations. They do not permit a merge, and the live gate stays in force.", "",
              f"**Release procedure: {'clear to merge after the live checks' if procedure['clear_to_merge'] else 'do not merge'}.** "
              f"Next decision: {procedure['next']}.", ""]
    if report["cut_rules"]["active"]["eligible"] and not procedure["clear_to_merge"]:
        lines += ["The active rule does not see the reason for this hold. Follow the procedure.", ""]
    if report["local_migration_matrix"]:
        lines += ["No run of the full migration matrix was supplied. This does not show whether a run on GitHub Actions exists. If "
                  "one exists, collect the evidence again with `--migration-run`. If the matrix passed outside GitHub Actions, the "
                  "release guide has an exception under \"Record a local migration matrix\". This report cannot check that record "
                  "and keeps the hold. The record, the review, `release:ready` and the live gate stay mandatory.", ""]
    lines += ["| Simulated rule | Eligible | Missing |", "| --- | --- | --- |"]
    lines += [f"| {name} | {'yes' if rule['eligible'] else 'no'} | {cell('; '.join(rule['missing'])) or '-'} |"
              for name, rule in report["cut_rules"].items()]
    return "\n".join(lines).rstrip() + "\n"


def full_sha(value):
    if not SHA.fullmatch(value):
        raise argparse.ArgumentTypeError("expected a full lowercase SHA")
    return value


def target_branch(value):
    if not BRANCH.fullmatch(value):
        raise argparse.ArgumentTypeError("expected main or release-X.Y, without a remote or refs/heads/")
    return value


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    commands = parser.add_subparsers(dest="command", required=True)
    command = commands.add_parser("collect", help="read the evidence from GitHub")
    command.add_argument("--pull-request", type=int, required=True)
    command.add_argument("--run", type=int, required=True, help="Release Candidate run")
    command.add_argument("--migration-run", type=int, help="Nightly run of the full migration matrix on the qualified merge commit")
    command.add_argument("--output", type=Path, required=True, help="new evidence file")
    command = commands.add_parser("report", help="evaluate collected evidence offline")
    command.add_argument("--evidence", type=Path, required=True)
    command.add_argument("--version", required=True)
    command.add_argument("--base-ref", type=target_branch, required=True,
                         help="expected target branch, main or release-X.Y; the evidence cannot supply it")
    for name, text in (("base", "base branch commit"), ("head", "PR head commit"), ("tree", "tree of the PR head")):
        command.add_argument(f"--{name}", type=full_sha, required=True, help=f"expected {text}")
    command.add_argument("--run", type=int, required=True, help="expected Release Candidate run")
    command.add_argument("--attempt", type=int, required=True, help="expected attempt of that run")
    command.add_argument("--matrix", type=Path, help="output of make e2e-release-matrix in a snapshot of the reviewed base commit")
    command.add_argument("--preview", type=Path, help="result.json of the documentation preview")
    command.add_argument("--docs-base", help="trusted documentation revision, such as the reviewed head of main")
    command.add_argument("--at", type=timestamp, help="evaluation time for recorded evidence (default: now)")
    command.add_argument("--output", type=Path, required=True, help="new directory for readiness.json and readiness.md")
    args = parser.parse_args(argv)
    if args.output.exists():
        parser.error(f"output already exists: {args.output}")
    now = datetime.now(timezone.utc).replace(microsecond=0)
    if args.command == "collect":
        args.at = now.isoformat().replace("+00:00", "Z")
        try:
            evidence = collect(args)
        except (subprocess.CalledProcessError, OSError, ValueError, KeyError, TypeError, zipfile.BadZipFile) as error:
            detail = getattr(error, "stderr", None) or b""
            print(f"error: {type(error).__name__}: {error} {detail.decode().strip()}", file=sys.stderr)
            return 2
        args.output.write_text(json.dumps(evidence, indent=1) + "\n")
        print(f"collected run {args.run} in {args.output}")
        return 0

    try:
        evidence = json.loads(args.evidence.read_text())
        if evidence.get("schema_version") != "1" or evidence.get("kind") != "release-evidence":
            raise ValueError("input is not release evidence")
        at = args.at or now
        if timestamp(evidence["observed_at"]) > at:
            raise ValueError("the evidence is newer than the evaluation time")
        expected = {name: getattr(args, name) for name in ("version", "base_ref", "base", "head", "tree", "run", "attempt")}
        inputs = [json.loads(path.read_text()) if path else None for path in (args.matrix, args.preview)]
        report = Report(evidence, expected, at, *inputs, args.docs_base).build()
    except (OSError, ValueError, KeyError, TypeError, AttributeError) as error:
        print(f"error: {type(error).__name__}: {error}", file=sys.stderr)
        return 2
    args.output.mkdir(parents=True)
    (args.output / "readiness.json").write_text(json.dumps(report, indent=2) + "\n")
    (args.output / "readiness.md").write_text(markdown(report))
    print(f"{args.version}: {'ready for a decision' if report['ready'] else 'not ready: ' + ', '.join(report['blocking'])}")
    print(f"next decision: {report['decision']['name']} ({args.output / 'readiness.md'})")
    return 0 if report["ready"] else 1


if __name__ == "__main__":
    sys.exit(main())
