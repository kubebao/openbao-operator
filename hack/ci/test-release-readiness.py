#!/usr/bin/env python3
"""Replay the recorded 0.7.1 hold and changed copies of it without GitHub, Hugo or a published release."""

from collections import Counter
import contextlib
import copy
from datetime import timedelta
import hashlib
import importlib.util
import io
import itertools
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import textwrap
import unittest
from unittest import mock
import zipfile

sys.dont_write_bytecode = True
ROOT = Path(__file__).resolve().parents[2]
HOLD = ROOT / "hack/ci/testdata/release-readiness/0.7.1-hold.json"
GROUPS = ROOT / "hack/ci/testdata/release-group/cases.json"
AT = "2026-12-20T13:41:00Z"
LATER = "2026-12-20T14:30:00Z"
EXPECTED = {
    "version": "0.7.1", "run": 50618171922, "attempt": 1, "base_ref": "release-0.7", "base": "206e0eabd487e0cc9e92f6755d9dd6a7546940bb",
    "head": "53ab191ed7455f93f96c66b88963d95631de050c", "tree": "48b0caed80fcfebc492d7f09b4d318d9ce70fce2"}
GATEWAY = "e2e-artifacts-release-gate-kind-1.37.0-upgrade-gateway-release-gate-1"
SITE = {
    "website/data/version_lines.yaml": '"0.7.x":\n  release: "0.7.1"\n"next":\n  release: "next"\n',
    "website/hugo.toml": 'defaultContentVersion = "0.7.x"\n',
    "website/redirects/legacy_redirects.tsv": "# legacy\n",
}

# A caller such as a Git hook can set GIT_DIR or GIT_INDEX_FILE. Remove them for this process and every command that it starts,
# also in the scripts under test. The fixtures must not write to that repository, and the user configuration must not apply.
for name in subprocess.run(["git", "rev-parse", "--local-env-vars"], check=True, capture_output=True, text=True).stdout.split():
    os.environ.pop(name, None)
os.environ.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1")

spec = importlib.util.spec_from_file_location("release_readiness", ROOT / "hack/ci/release-readiness.py")
readiness = importlib.util.module_from_spec(spec)
spec.loader.exec_module(readiness)
load = readiness.load


def git(repo, *args):
    # Detached maintenance could still write to a repository while a test removes its directory.
    config = ("-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "-c", "maintenance.auto=false")
    return subprocess.run(["git", "-C", str(repo), *config, *args], check=True, capture_output=True, text=True).stdout.strip()


def lane(data, name=GATEWAY):
    return next(item for item in data["lanes"] if item["artifact"] == name)


def job(data, name):
    return next(item for item in data["jobs"] if item["name"] == name)


class Readiness(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.recorded = json.loads(HOLD.read_text())
        directory = tempfile.TemporaryDirectory()
        cls.addClassCleanup(directory.cleanup)
        # A small documentation history. Only the Hugo build is replaced, with the routes that it would return.
        cls.site = Path(directory.name)
        git(cls.site, "init", "--quiet", "-b", "main")
        for name, text in SITE.items():
            (cls.site / name).parent.mkdir(parents=True, exist_ok=True)
            (cls.site / name).write_text(text)
        git(cls.site, "add", ".")
        git(cls.site, "commit", "--quiet", "-m", "base")
        cls.base = git(cls.site, "rev-parse", "HEAD")
        git(cls.site, "commit", "--quiet", "--allow-empty", "-m", "later main")
        cls.main = git(cls.site, "rev-parse", "HEAD")
        git(cls.site, "switch", "--quiet", "--orphan", "unrelated")
        git(cls.site, "commit", "--quiet", "--allow-empty", "-m", "unrelated")
        cls.unrelated = git(cls.site, "rev-parse", "HEAD")

    def complete(self):
        """Add the two records that the runbook requires and that nobody collected for 0.7.1. Both are synthetic."""
        data = copy.deepcopy(self.recorded)
        data["migration_run"] = data["run"] | {
            "id": 1, "path": ".github/workflows/nightly.yml", "event": "workflow_dispatch", "merge_commits": [],
            "changed": False,
            "head_sha": data["commits"]["merge"]["sha"], "tree": EXPECTED["tree"], "cases": dict.fromkeys(data["source"]["migration_cases"], "success")}
        docs = load("hack/docs/release-docs.py")
        source = data["commits"]["merge"]["sha"]
        routes = [{"route": route, "expected": content, "status": "passed"} for route, content in
                  docs.expected_routes(["0.7.x", "next"], [], "0.7.1", source).items()]
        preview = {
            "schema_version": "1", "kind": "preview", "version": "0.7.1", "status": "passed", "error": None,
            "source": {"commit": source, "tree": EXPECTED["tree"]}, "base": {"commit": self.base},
            "manual": {"commit": source}, "documentation_lines": ["0.7.x", "next"], "retired_lines": [],
            "routes": routes, "route_count": len(routes), "existing_routes": {"checked": 2, "missing": []},
            "site_digest": "sha256:" + "4" * 64,
            "evidence": {"reference": f"https://github.com/kubebao/openbao-operator/actions/runs/{EXPECTED['run']}"}}
        return data, preview

    def report(self, data, preview=None, at=AT, docs_base=None, matrix=None, render=None, **expected):
        def loaded(path):
            module = load(path)
            if path.endswith("release-docs.py"):
                module.rendered_routes = render or (lambda repo, base: frozenset(("/", "/docs/")))
                reader = module.check_preview
                module.check_preview = lambda *args: reader(*args, repo=self.site)
                resolve = module.commit_of
                module.commit_of = lambda repo, ref: resolve(self.site, ref)
            return module

        with mock.patch.object(readiness, "load", loaded):
            return readiness.Report(data, EXPECTED | expected, readiness.timestamp(at), matrix, preview,
                                    docs_base or self.main).build()

    def check(self, report, name):
        return next(check for check in report["checks"] if check["id"] == name)

    def assert_blocked(self, name, status, message, change=None, **options):
        data, preview = self.complete()
        if change:
            change(data, preview)
        report = self.report(data, options.pop("preview", preview), **options)
        check = self.check(report, name)
        self.assertEqual((check["status"], check["blocks"], report["ready"]), (status, True, False), check)
        self.assertRegex("\n".join(check["details"]), message)
        self.assertIn(name, report["blocking"])
        self.assertIn(report["decision"]["name"], ("qualify", "complete-evidence"))
        return report

    def test_recorded_hold_names_the_evidence_that_nobody_collected(self):
        report = self.report(copy.deepcopy(self.recorded))
        self.assertEqual(report["blocking"], ["full-migration", "docs-preview"])
        self.assertEqual({self.check(report, name)["status"] for name in report["blocking"]}, {"unverified"})
        self.assertEqual(report["decision"]["name"], "complete-evidence")
        self.assertEqual(report["candidate"]["merge_commit"], "87ccff7cb8940cd040d014f07ba047619c516ac8")
        self.assertEqual(report["candidate"]["predecessor"], "0.7.0")
        self.assertEqual(report["candidate"]["bundle"]["artifact_id"], 17364445345)
        # The gate was waiting for a person. It had not rejected the candidate.
        gate = report["current_gate"]
        self.assertEqual((gate["conclusion"], gate["state"], len(gate["waiting_for"])), ("failure", "held", 2))
        self.assertTrue(gate["url"].endswith("/job/156189564051"))

        e2e = self.check(report, "e2e")
        self.assertEqual(e2e["summary"], "329 results for 101 cases in 47 lanes")
        self.assertEqual(sum(detail.startswith("Runtime budget") for detail in e2e["details"]), 7)
        self.assertRegex("\n".join(e2e["details"]), "Not in the release plan: .*pkcs11.*restore-cross-cluster-retain")
        self.assertRegex("\n".join(self.check(report, "performance")["details"]), "weekly performance run .*failure")
        self.assertRegex("\n".join(self.check(report, "qualification")["details"]), "approval remains on hold")
        self.assertRegex("\n".join(self.check(report, "upgrade")["details"]), "Retire HPAs")

    def test_complete_evidence_leaves_the_decision_to_the_release_manager(self):
        data, preview = self.complete()
        report = self.report(data, preview, matrix={"include": copy.deepcopy(data["plan"]["rows"])})
        self.assertEqual((report["ready"], report["blocking"], report["advisory"]), (True, [], True))
        self.assertEqual((report["decision"]["name"], report["decision"]["owner"]), ("cut", "release manager"))
        self.assertEqual(report["current_gate"]["state"], "held")
        # Advisory findings stay visible, and later evidence never looks complete.
        self.assertEqual({check["id"] for check in report["checks"] if check["status"] == "advisory"},
                         {"retries", "nightly", "performance"})
        self.assertEqual({item["status"] for item in report["later"]}, {"unverified"})
        self.assertEqual(report, self.report(*self.complete(), matrix={"include": data["plan"]["rows"]}))

    def test_rejects_evidence_for_another_candidate(self):
        other, predecessor = "1" * 40, "4099d777294b53f9854d8ded89bbf348d82e02a7"
        cases = [
            ("candidate", "source tree is", None, {"tree": other}),
            ("candidate", "PR head is", None, {"head": other}),
            ("candidate", "manifest version is 0.7.1, not 0.7.2", None, {"version": "0.7.2"}),
            ("candidate", "release-0.7 moved", lambda data, _: [
                data[name].update(base_tip=other) for name in ("pull_request", "pull_request_before")], {}),
            ("candidate", "outside release metadata", lambda data, _: data["pull_request"]["files"].append("Makefile"), {}),
            ("merge-tree", "merge tree .* differs", lambda data, _: data["commits"]["merge"].update(tree=predecessor), {}),
            ("merge-tree", "expected base and head", None, {"base": other}),
            ("merge-tree", "one qualified merge", lambda data, _: data["run"].update(merge_commits=[other]), {}),
            ("qualification", "run attempt is 1, not 2", None, {"attempt": 2}),
            ("qualification", "later attempt", lambda data, _: job(data, "Prepare").update(attempt=2), {}),
            ("qualification", "run is", None, {"run": 1}),
            ("qualification", "workflow is", lambda data, _: data["run"].update(path=".github/workflows/ci.yml"), {}),
        ]
        for name, message, change, expected in cases:
            with self.subTest(message):
                self.assert_blocked(name, "blocked", message, change, **expected)

    def test_rejects_failed_skipped_and_missing_jobs(self):
        checks = {"Qualified Release Candidate": "qualification", "Verify Byte Reproducibility": "reproducibility",
                  "Verify Image Provenance": "provenance", "Security Gate (Trivy image manager)": "scans",
                  "Operator Upgrade E2E (primary)": "upgrade", "API Migration E2E (ha)": "migration",
                  "E2E Gate (Upgrade Gateway / kind 1.37.0)": "e2e",
                  "E2E Gate (Upgrade Rolling / kind 1.37.0)": "e2e"}  # Two lanes share this name.
        for name, check in checks.items():
            for conclusion in ("skipped", "cancelled", "failure"):
                with self.subTest(name, conclusion=conclusion):
                    self.assert_blocked(check, "blocked", f"{re.escape(name)}: {conclusion}",
                                        lambda data, _: job(data, name).update(conclusion=conclusion))
            with self.subTest(name, conclusion="missing"):
                self.assert_blocked(check, "unverified", f"{re.escape(name)}: ",
                                    lambda data, _: data["jobs"].remove(job(data, name)))
        self.assert_blocked("scans", "blocked", "step Run Semgrep did not succeed", lambda data, _: job(
            data, "Security Gate (vulncheck + Semgrep)")["steps"].update({"Run Semgrep": "skipped"}))
        self.assert_blocked("qualification", "blocked", "New check: failure", lambda data, _: data["jobs"].append(
            job(data, "Prepare") | {"name": "New check", "conclusion": "failure"}))
        self.assert_blocked("head-checks", "unverified", "DCO: no result", lambda data, _: data["pull_request"].update(
            checks=[item for item in data["pull_request"]["checks"] if item["name"] != "DCO"]))
        self.assert_blocked("qualification", "unverified", "no release-candidate approval",
                            lambda data, _: data["run"].update(approvals=[]))

    def test_matches_each_planned_case_and_configuration(self):
        first, second = lane(self.recorded)["passed"]
        wrong = {
            "wrong run": ({"run_id": 1}, "run_id is 1"),
            "wrong head": ({"tested_sha": "1" * 40}, "tested_sha is"),
            "wrong minor": ({"kind_node_image": "kindest/node:v1.36.4"}, "kind_node_image is"),
            "wrong OpenBao": ({"openbao_image": "ghcr.io/openbao/openbao:2.6.5"}, "openbao_image is"),
            "wrong selector": ({"label_filter": "smoke"}, "label_filter is"),
            "same count": ({"passed": [first, first]}, f"unplanned or repeated cases: {first}"),
            "unplanned case": ({"passed": [first, "other-scenario"]}, "unplanned or repeated cases: other-scenario"),
            "failed suite": ({"suite_succeeded": False}, "suite did not succeed"),
            "skipped case": ({"passed": [first], "not_passed": [f"{second}: skipped"]}, f"{second}: skipped"),
            "wrong binary": ({"executables": lane(self.recorded)["executables"] | {"e2e.test": "0" * 64}}, "different test binaries"),
            "wrong attempt": ({"artifact": GATEWAY[:-1] + "2"}, "1 lane reported from attempt 2, but 0 jobs ran"),
        }
        for name, (change, message) in wrong.items():
            with self.subTest(name):
                self.assert_blocked("e2e", "blocked", message, lambda data, _: lane(data).update(change))
        self.assert_blocked("e2e", "unverified", f"planned cases without a pass: {second}",
                            lambda data, _: lane(data).update(passed=[first]))
        self.assert_blocked("e2e", "unverified", "1.37.0-upgrade-gateway-release-gate: no report",
                            lambda data, _: data["lanes"].remove(lane(data)))
        self.assert_blocked("e2e", "unverified", "expired before it was collected",
                            lambda data, _: lane(data).update(expired=True))
        self.assert_blocked("e2e", "unverified", "plan is missing or expired",
                            lambda data, _: data["plan"].update(rows=[]))

        # Lanes that all lack the same digest agree with each other, but they do not identify what ran.
        recorded = lane(self.recorded)["executables"]
        for name, (executables, status, message) in {
            "empty": ({}, "unverified", "no digest for e2e.test, ginkgo, e2e_report"),
            "partial": ({"e2e.test": recorded["e2e.test"]}, "unverified", "no digest for ginkgo, e2e_report"),
            "null": (recorded | {"ginkgo": None}, "blocked", "invalid digest for ginkgo"),
            "malformed": (recorded | {"ginkgo": "4d3f"}, "blocked", "invalid digest for ginkgo"),
            "unknown": (recorded | {"other": "0" * 64}, "blocked", "unknown test binary other"),
        }.items():
            with self.subTest(name):
                self.assert_blocked("e2e", status, message, lambda data, _: [
                    item.update(executables=dict(executables)) for item in data["lanes"]])

        # Artifact and job IDs identify the evidence. One record cannot stand for two results.
        other = next(item for item in self.recorded["lanes"] if item["artifact"] != GATEWAY)
        for name, (change, status, message) in {
            "no ID": ({"id": 0}, "unverified", "gateway-release-gate: no valid artifact ID"),
            "no digest": ({"digest": ""}, "unverified", "gateway-release-gate: no valid artifact digest"),
            "shared ID": ({"id": other["id"]}, "blocked", f"artifact {other['id']} appears 2 times"),
        }.items():
            with self.subTest(name):
                self.assert_blocked("e2e", status, message, lambda data, _: lane(data).update(change))
        self.assert_blocked("e2e", "unverified", "the plan has incomplete lanes: 1.37.0-upgrade-gateway-release-gate", lambda data, _: (
            next(row for row in data["plan"]["rows"] if readiness.lane_key(row) == "1.37.0-upgrade-gateway-release-gate").update(
                expected_case_ids=[]), lane(data).update(passed=[])))

        def twice(data, _):
            pair = [item for item in data["jobs"] if item["name"] == "E2E Gate (Upgrade Rolling / kind 1.37.0)"]
            pair[1].update(pair[0])

        self.assert_blocked("qualification", "blocked", "job .* appears 2 times", twice)
        self.assert_blocked("qualification", "unverified", "Prepare: no valid job ID",
                            lambda data, _: job(data, "Prepare").update(id=0))

        # Two records for one lane and attempt are ambiguous, even if they agree. So are two records for one job.
        self.assert_blocked("e2e", "blocked", "1.35.8-.*: 2 reports for attempt 1", lambda data, _: data["lanes"].append(
            copy.deepcopy(next(item for item in data["lanes"] if "-1.35.8-" in item["artifact"]))))
        self.assert_blocked("e2e", "blocked", "Upgrade Rolling .*: 3 results for 2 planned jobs in attempt 1",
                            lambda data, _: data["jobs"].append(job(data, "E2E Gate (Upgrade Rolling / kind 1.37.0)")))

        # A run that drops a case from its own plan still differs from the plan of the source.
        def drop(data, _):
            row = next(row for row in data["plan"]["rows"] if readiness.lane_key(row) == "1.37.0-upgrade-gateway-release-gate")
            row["expected_case_ids"].remove(second)
            lane(data).update(passed=[first])

        self.assert_blocked("e2e", "blocked", "differs from the reviewed base: 1.37.0-upgrade-gateway-release-gate", drop,
                            matrix={"include": copy.deepcopy(self.recorded["plan"]["rows"])})

    def rerun(self, data, *names, copies=True):
        """Run one job of each name again as attempt 2. GitHub also lists every other job again: with a new ID and the
        new attempt, but with the original completion time."""
        names = [*names, "Qualified Release Candidate"]
        earlier, again = list(data["jobs"]), []
        for name in names:
            again.append(next(item for item in earlier if item["name"] == name and item not in again))
        for number, item in enumerate(earlier):
            ran = any(item is other for other in again)
            if ran or copies:
                data["jobs"].append(copy.deepcopy(item) | {"id": number + 1, "attempt": 2} | (
                    {"completed_at": "2026-12-20T13:00:00Z", "conclusion": "success"} if ran else {}))
        data["run_after"].update(attempt=2)
        data["run"].update(attempt=2, approvals=[])  # A partial rerun can lose the review history.

    def report_again(self, data, name):
        """Add the report that a lane uploads in attempt 2."""
        data["lanes"].append(copy.deepcopy(lane(data, name + "1")) | {"artifact": name + "2", "id": len(data["lanes"]) + 1})

    def test_reruns_keep_their_history(self):
        name = "E2E Gate (Upgrade Rolling / kind 1.37.0)"
        rolling = "e2e-artifacts-release-gate-kind-1.37.0-upgrade-rolling-release-gate-"

        def rerun(data, before="failure", after="success"):
            job(data, name).update(conclusion=before)
            self.rerun(data, name)
            next(item for item in data["jobs"] if item["name"] == name and item["completed_at"] == "2026-12-20T13:00:00Z").update(
                conclusion=after)
            self.report_again(data, rolling)

        data, preview = self.complete()
        rerun(data)
        report = self.report(data, preview, attempt=2)
        self.assertEqual(report["blocking"], [])
        retries = self.check(report, "retries")
        self.assertRegex(retries["summary"], "attempt 2: 2 jobs ran again, 77 kept")
        self.assertRegex("\n".join(retries["details"]), "Upgrade Rolling .*attempt 1 failure.*attempt 2 success")
        self.assert_blocked("e2e", "blocked", "failure in attempt 2",
                            lambda data, _: rerun(data, "success", "failure"), attempt=2)
        self.assert_blocked("qualification", "blocked", "did not run in attempt 2",
                            lambda data, _: data["run"].update(attempt=2), attempt=2)

        # Like the gate, accept a lost review history only if one earlier job passed and checked the approval.
        approve, step = "Approve Candidate Publication", "Require release manager approval"
        for change in ({"conclusion": "failure"}, {"steps": {step: "skipped"}}):
            def unproven(data, _):
                job(data, approve).update(change)
                self.rerun(data, approve)
                data["jobs"][-1 - [item["name"] for item in reversed(data["jobs"])].index(approve)].update(steps={step: "success"})

            self.assert_blocked("qualification", "unverified", "no release-candidate approval", unproven, attempt=2)

    def test_requires_the_run_that_the_release_workflow_selects(self):
        self.assert_blocked("qualification", "blocked", "release workflow selects run 7, not 50618171922",
                            lambda data, _: data.update(selected_run=7))
        self.assert_blocked("qualification", "unverified", "release workflow finds no qualified run",
                            lambda data, _: data.update(selected_run=None))
        for change in ({"attempt": 2}, {"attempt": 2, "status": "in_progress", "conclusion": None}):
            self.assert_blocked("qualification", "blocked", "changed during the collection: attempt is 2, not 1",
                                lambda data, _: data["run_after"].update(change))
        for change in (lambda data, _: data.pop("run_after"), lambda data, _: data["run_after"].clear()):
            self.assert_blocked("qualification", "unverified", "evidence is incomplete", change)

    def test_requires_the_report_of_the_latest_execution(self):
        gateway, rolling, bluegreen = (f"E2E Gate ({name} / kind 1.37.0)" for name in (
            "Upgrade Gateway", "Upgrade Rolling", "Upgrade Blue/Green Core"))
        prefix = "e2e-artifacts-release-gate-kind-1.37.0-"
        for copies in (True, False):
            with self.subTest(copies=copies):
                # Only the first report exists, although the lane ran again.
                self.assert_blocked("e2e", "unverified", "Upgrade Gateway .*no report from attempt 2",
                                    lambda data, _: self.rerun(data, gateway, copies=copies), attempt=2)
                for names, lanes in {
                    (gateway,): ("upgrade-gateway-release-gate-",),
                    (rolling,): ("upgrade-rolling-upgrade-sequence-latest-",),
                    (bluegreen,): ("upgrade-bluegreen-core-release-gate-",),
                    (rolling, rolling): ("upgrade-rolling-release-gate-", "upgrade-rolling-upgrade-sequence-latest-"),
                }.items():
                    data, preview = self.complete()
                    self.rerun(data, *names, copies=copies)
                    for name in lanes[:-1]:
                        self.report_again(data, prefix + name)
                    self.assertEqual(self.report(copy.deepcopy(data), preview, attempt=2)["blocking"], ["e2e"], names)
                    self.report_again(data, prefix + lanes[-1])
                    self.assertEqual(self.report(data, preview, attempt=2)["blocking"], [], names)

        # A retried job cannot also stand for the other lane with its name, with or without the first failed report.
        for kept in (True, False):
            def missing(data, _):
                first, second = (item for item in data["jobs"] if item["name"] == rolling)
                first.update(conclusion="failure")
                self.rerun(data, rolling, copies=False)
                data["jobs"].remove(second)
                self.report_again(data, prefix + "upgrade-rolling-release-gate-")
                if not kept:
                    data["lanes"].remove(lane(data, prefix + "upgrade-rolling-release-gate-1"))

            self.assert_blocked("e2e", "blocked", "2 lanes reported from attempt 1, but 1 job ran" if kept else
                                "1 lane ended in attempt 1, but 0 jobs passed", missing, attempt=2)

        def extra(data, _):
            self.rerun(data, rolling)
            for name in ("release-gate-", "upgrade-sequence-latest-"):
                self.report_again(data, prefix + "upgrade-rolling-" + name)

        self.assert_blocked("e2e", "blocked", "2 lanes reported from attempt 2, but 1 job ran", extra, attempt=2)
        # An attempt that failed before it uploaded a report is history once the lane has a later one.
        data, preview = self.complete()
        job(data, gateway).update(conclusion="failure")
        self.rerun(data, gateway)
        lane(data).update(artifact=GATEWAY[:-1] + "2")
        self.assertEqual(self.report(data, preview, attempt=2)["blocking"], [])

    def test_requires_the_retained_bundle_and_its_contents(self):
        def bundle(change):
            return lambda data, _: change(data["bundles"][0])

        self.assert_blocked("bundle", "unverified", "no release-candidate bundle", lambda data, _: data["bundles"].clear())
        self.assert_blocked("bundle", "blocked", "2 release-candidate bundles",
                            lambda data, _: data["bundles"].append(data["bundles"][0]))
        self.assert_blocked("bundle", "blocked", "bundle expired", at="2027-01-19T11:17:28Z")
        self.assert_blocked("bundle", "blocked", "bundle expired", bundle(lambda item: item.update(expired=True)))
        for change, status, message in (
                ({"id": 0}, "unverified", "no valid artifact ID"), ({"digest": ""}, "unverified", "no valid artifact digest"),
                ({"id": self.recorded["lanes"][0]["id"]}, "blocked", "an E2E report has the same artifact ID"),
                ({"run_id": 1}, "blocked", "run is 1, not 50618171922"), ({"run_id": None}, "unverified", "names no run"),
                ({"head_sha": "1" * 40}, "blocked", "head is 1111")):
            with self.subTest(change):
                self.assert_blocked("bundle", status, message, bundle(lambda item: item.update(change)))
        chart = "openbao-operator-0.7.1.tgz"
        self.assert_blocked("bundle", "unverified", f"no valid digest for {chart}",
                            bundle(lambda item: item["files"].update({chart: ""})))
        self.assert_blocked("bundle", "unverified", "no valid digest for install.yaml", bundle(
            lambda item: [item[field].update({"install.yaml": ""}) for field in ("files", "checksums")]))
        self.assert_blocked("bundle", "unverified", "contents were not verified", bundle(lambda item: item.pop("files")))
        self.assert_blocked("bundle", "blocked", "does not match install.yaml",
                            bundle(lambda item: item["files"].update({"install.yaml": "0" * 64})))
        self.assert_blocked("bundle", "unverified", "lacks openbao-operator-0.7.1.tgz",
                            bundle(lambda item: item["files"].pop("openbao-operator-0.7.1.tgz")))
        self.assert_blocked("sbom", "unverified", "sbom-openbao-init.spdx.json is missing",
                            bundle(lambda item: item["sboms"].pop("sbom-openbao-init.spdx.json")))
        self.assert_blocked("sbom", "blocked", "describes another image", bundle(
            lambda item: item["images"].update(CONFIG_INIT_DIGEST="sha256:" + "0" * 64)))
        self.assert_blocked("cbom", "blocked", "arm64.cdx.json describes another image", bundle(
            lambda item: item["cboms"]["cbom-openbao-operator-linux-arm64.cdx.json"].update(platform=["amd64"])))

    def test_requires_upgrade_and_migration_evidence_for_this_candidate(self):
        self.assert_blocked("upgrade", "blocked", "latest stable release is 0.7.0",
                            lambda data, _: data["source"].update(upgrade_baseline="0.6.3"))
        self.assert_blocked("upgrade", "unverified", "no upgrade section",
                            lambda data, _: data["source"].update(upgrade_notes=None))
        for actions in ([], [""]):
            self.assert_blocked("upgrade", "unverified", "lists no actions",
                                lambda data, _: data["source"]["upgrade_notes"].update(actions=actions))
        self.assert_blocked("full-migration", "blocked", "ran on tree",
                            lambda data, _: data["migration_run"].update(tree="1" * 40))
        # The PR head has the same tree, but the runbook requires a run on the qualified merge commit.
        self.assert_blocked("full-migration", "blocked", "ran on commit 53ab191ed",
                            lambda data, _: data["migration_run"].update(head_sha=EXPECTED["head"]))
        self.assert_blocked("full-migration", "blocked", "workflow is", lambda data, _: data["migration_run"].update(
            path=".github/workflows/ci.yml"))
        self.assert_blocked("full-migration", "unverified", "without a result: kmip",
                            lambda data, _: data["migration_run"]["cases"].pop("kmip"))
        self.assert_blocked("full-migration", "blocked", "pkcs11: skipped",
                            lambda data, _: data["migration_run"]["cases"].update(pkcs11="skipped"))
        # Results can still change while the attempt runs, even if every migration case has already passed.
        for status in ("in_progress", "queued"):
            self.assert_blocked("full-migration", "unverified", f"provisional: attempt 1 is {status}",
                                lambda data, _: data["migration_run"].update(status=status, conclusion=None))
        self.assert_blocked("full-migration", "unverified", "cases without a result: kmip", lambda data, _: (
            data["migration_run"].update(status="in_progress", conclusion=None),
            data["migration_run"]["cases"].update(kmip=None)))
        self.assert_blocked("full-migration", "unverified", "provisional: attempt 2 started or changed during the collection",
                            lambda data, _: data["migration_run"].update(changed=True, attempt=2))
        # The policy covers the migration cases. Another failed Nightly job does not change their results.
        data, preview = self.complete()
        data["migration_run"].update(conclusion="failure")
        report = self.report(data, preview)
        self.assertEqual((self.check(report, "full-migration")["status"], report["ready"]), ("passed", True))

    def test_checks_the_preview_against_a_trusted_base(self):
        def fail(repo, base):
            raise FileNotFoundError("hugo")

        self.assert_blocked("docs-preview", "unverified", "no documentation preview", preview=None)
        self.assert_blocked("docs-preview", "blocked", "source tree does not match",
                            lambda _, preview: preview["source"].update(tree="1" * 40))
        self.assert_blocked("docs-preview", "blocked", "preview did not pass",
                            lambda _, preview: preview.update(status="failed", error="route checks failed"))
        self.assert_blocked("docs-preview", "blocked", "not in the history", docs_base=self.unrelated)
        self.assert_blocked("docs-preview", "blocked", "not in the history",
                            lambda _, preview: preview["base"].update(commit=self.unrelated))
        self.assert_blocked("docs-preview", "blocked", "expected routes exactly once",
                            lambda _, preview: preview["routes"].pop())
        self.assert_blocked("docs-preview", "blocked", "preview refers to",
                            lambda _, preview: preview["evidence"].update(reference="https://example.com/other-run"))
        # A missing tool or revision proves nothing about the preview.
        self.assert_blocked("docs-preview", "unverified", "cannot render", render=fail)
        self.assert_blocked("docs-preview", "unverified", "cannot read the trusted", docs_base="absent")
        # A preview that is already wrong is rejected before its base runs.
        self.assert_blocked("docs-preview", "blocked", "is for 0.8.0",
                            lambda _, preview: preview.update(version="0.8.0"), render=fail)

    def test_incomplete_records_block_instead_of_passing(self):
        for name, change in {
            "scans": lambda data, _: job(data, "Security Gate (Trivy image manager)").pop("steps"),
            "candidate": lambda data, _: data["source"].pop("chart"),
            "e2e": lambda data, _: lane(data).pop("passed"),
            "full-migration": lambda data, _: data["migration_run"].pop("changed"),
        }.items():
            with self.subTest(name):
                self.assert_blocked(name, "unverified", "evidence is incomplete", change)
        for name in ("nightly", "performance"):
            data, preview = self.complete()
            data[name] = None if name == "nightly" else {"weekly": None, "candidate": None}
            report = self.report(data, preview)
            self.assertEqual((self.check(report, name)["status"], report["ready"]), ("unverified", True))

    def test_names_each_later_decision(self):
        approval = {"id": 1, "user": "dc-tec", "state": "APPROVED", "commit": EXPECTED["head"], "submitted_at": "2026-12-20T14:00:16Z"}
        gate = {"name": "Gate Release PR Merge", "started_at": "2026-12-20T14:03:30Z", "url": "https://example.com/gate"}

        def decide(conclusion="success", submitted="2026-12-20T14:00:16Z", commit=EXPECTED["head"], **pull):
            data, preview = self.complete()
            data["pull_request"]["labels"].append("release:ready")
            data["pull_request"]["reviews"] = [approval | {"submitted_at": submitted, "commit": commit}]
            data["pull_request"]["checks"].append(gate | {"conclusion": conclusion})
            data["pull_request"].update(pull)
            data["pull_request_before"].update({key: pull[key] for key in ("merged", "state") if key in pull})
            return self.report(data, preview, at=LATER)

        self.assertEqual(decide()["decision"]["name"], "merge")
        # The gate orders reviews by time and then by ID.
        reviews = [approval, approval | {"id": 2, "state": "CHANGES_REQUESTED"}]
        for order in (reviews, reviews[::-1]):
            self.assertEqual(decide(reviews=order)["current_gate"]["waiting_for"], ["approval of the current head by dc-tec"])
        self.assertEqual(decide(merged=True, state="closed")["decision"]["name"], "publish")
        self.assertEqual(decide(commit="1" * 40)["decision"]["name"], "cut")
        failed = decide("failure")
        self.assertEqual((failed["decision"]["name"], failed["current_gate"]["state"]), ("check-gate", "failed"))
        early = decide(submitted="2026-12-20T12:00:00Z")
        self.assertEqual(early["decision"]["name"], "cut")
        self.assertEqual(early["current_gate"]["differences"][0], "Approval of the original head is older than the qualification")

    def test_a_group_report_uses_the_gate_of_its_release(self):
        """Another PR can have the same head. Only the group gate replaces its results with the one that it verified."""
        script = load("hack/ci/merge-group.py")
        # The evidence can omit an earlier result, but not the last one.
        for started, conclusion, only in (
                ("2026-12-20T14:28:00Z", "failure", False), ("2026-12-20T14:29:30Z", "failure", False),
                ("2026-12-20T14:29:30Z", "failure", True), (None, None, False), (None, None, True)):
            with self.subTest(started=started, only=only):
                data, preview = self.approved()
                checks = data["pull_request"]["checks"]
                own = checks.pop()
                other = own | {"conclusion": conclusion, "started_at": started, "url": "https://example.com/other"}
                known = {check["url"]: check for check in (*checks, own, other) if check["name"] == readiness.GATE}
                checks += [other] if only else [own, other]
                ordinary = self.report(data, preview, at=LATER)["decision"]["name"]
                self.assertEqual(ordinary, "check-gate" if not started or started > own["started_at"] else "merge")
                with mock.patch.object(script, "pr_gate", lambda number, head: (own, known, {other["url"]})):
                    changed = script.gate_evidence(data, data["pull_request"]["number"], EXPECTED["head"])
                report = self.report(changed, preview, at=LATER)
                self.assertEqual((report["decision"]["name"], report["procedure"]["clear_to_merge"]), ("merge", True))
                self.assertEqual(report["checks"], self.report(data, preview, at=LATER)["checks"])

    def approved(self, seconds=60, conclusion="success", labels=("release:ready",), reviews=({},), again=False, copies=True):
        """Complete evidence with a review some seconds after the qualification, and with a gate result."""
        data, preview = self.complete()
        if again:
            self.rerun(data, copies=copies)
            for item in data["jobs"]:
                if item["name"] == readiness.QUALIFIED and item["attempt"] == 2:
                    item["completed_at"] = "2026-12-20T14:00:00Z"
        finished = max(readiness.timestamp(item["completed_at"]) for item in data["jobs"] if item["name"] == readiness.QUALIFIED)
        submitted = (finished + timedelta(seconds=seconds)).isoformat().replace("+00:00", "Z")
        pull = data["pull_request"]
        pull["labels"] += labels
        pull["reviews"] = [{"id": number, "user": "dc-tec", "state": "APPROVED", "commit": EXPECTED["head"], "submitted_at": submitted}
                           | review for number, review in enumerate(reviews, 1)]
        pull["checks"].append({"name": readiness.GATE, "conclusion": conclusion, "started_at": "2026-12-20T14:29:00Z",
                               "url": "https://example.com/gate"})
        data["observed_at"] = LATER
        return data, preview

    def test_compares_the_active_and_the_proposed_cut_rule(self):
        def rules(change=None, **options):
            data, preview = self.approved(**options)
            if change:
                change(data)
            report = self.report(data, preview, at=LATER, attempt=data["run"]["attempt"])
            text = readiness.markdown(report)
            for name, rule in report["cut_rules"].items():
                self.assertEqual((rule["simulation"], rule["eligible"]), (True, not rule["missing"]))
                self.assertIn(f"\n| {name} | {'yes' if rule['eligible'] else 'no'} | ", text)
            return tuple(report["cut_rules"][name]["eligible"] for name in ("active", "proposed"))

        other = {"commit": "1" * 40}
        changes, withdrawn = {"state": "CHANGES_REQUESTED"}, {"state": "DISMISSED"}
        early = {"submitted_at": "2026-12-20T13:00:00Z"}
        for name, (expected, options) in {
            "after the qualification": ((True, True), {}),
            "first second after": ((True, True), {"seconds": 1}),
            # The recorded times have no fractions, so an equal time does not prove the order.
            "same second": ((True, False), {"seconds": 0}),
            "before the qualification": ((True, False), {"seconds": -1}),
            "same second as the observation": ((True, True), {"seconds": 3041}),
            "after the observation": ((True, False), {"seconds": 3042}),
            "no label, gate failed for it": ((False, True), {"labels": (), "conclusion": "failure"}),
            "label without review": ((False, False), {"reviews": (), "conclusion": "failure"}),
            "gate failed although the label is present": ((False, False), {"conclusion": "failure"}),
            "gate running": ((False, False), {"conclusion": None}),
            "gate running without the label": ((False, False), {"labels": (), "conclusion": None}),
            "other head": ((False, False), {"reviews": (other,)}),
            "later review of another head": ((False, False), {"reviews": ({}, other)}),
            "other reviewer": ((False, False), {"reviews": ({"user": "someone"},)}),
            "dismissed": ((False, False), {"reviews": (withdrawn,)}),
            "changes requested in the same second": ((False, False), {"reviews": ({}, changes)}),
            "older request listed last": ((True, True), {"reviews": ({}, changes | early)}),
            "replacement after a dismissal": ((True, True), {"reviews": (withdrawn | early, {})}),
            "early replacement": ((True, False), {"seconds": -1, "reviews": (withdrawn | early, {})}),
        }.items():
            with self.subTest(name):
                self.assertEqual(rules(**options), expected)

        # The release procedure holds an approval that is too old, although the active rule and the live gate accept it.
        for name, clear, options in (("current", True, {}), ("same second", True, {"seconds": 0}), ("early", False, {"seconds": -1}),
                                     ("rerun", False, {"again": True, "seconds": -5})):
            with self.subTest("procedure", approval=name):
                data, preview = self.approved(**options)
                report = self.report(data, preview, at=LATER, attempt=data["run"]["attempt"])
                self.assertTrue(report["cut_rules"]["active"]["eligible"])
                self.assertEqual(report["procedure"], {"clear_to_merge": clear, "next": "merge" if clear else "cut"})
                self.assertEqual(report["decision"]["name"], report["procedure"]["next"])
                text = readiness.markdown(report)
                self.assertIn(f"**Release procedure: {'clear to merge after the live checks' if clear else 'do not merge'}.**", text)
                self.assertEqual("The active rule does not see the reason for this hold." in text, not clear)

        # A rerun of the same run on the same head keeps the gate green, but it makes the approval too old for the proposal.
        for copies in (True, False):
            for seconds, proposed in ((-5, False), (0, False), (1, True)):
                with self.subTest(copies=copies, seconds=seconds):
                    self.assertEqual(rules(again=True, copies=copies, seconds=seconds), (True, proposed))

        def both(**fields):
            return lambda data: (data["pull_request"].update(fields), data["pull_request_before"].update(fields))
        for name, change in {
            "new head": both(head="1" * 40), "base moved": both(base_tip="1" * 40), "other base": both(base="1" * 40),
            "other target branch": both(base_ref="main"), "draft": both(draft=True), "merged": both(merged=True, state="closed"),
            "other tree": lambda data: data["commits"]["merge"].update(tree="1" * 40),
            "newer run": lambda data: data.update(selected_run=7),
            "attempt started": lambda data: data["run_after"].update(attempt=2, status="in_progress", conclusion=None),
            "bundle expired": lambda data: data["bundles"][0].update(expired=True),
            "missing check": lambda data: data["pull_request"].update(
                checks=[item for item in data["pull_request"]["checks"] if item["name"] != "DCO"]),
            "missing migration": lambda data: data.update(migration_run=None),
        }.items():
            with self.subTest(name):
                self.assertEqual(rules(change), (False, False))

    def test_a_published_version_is_not_eligible(self):
        """Another PR can release the version while this PR is still open. The active gate does not check that."""
        released = {"tag_name": EXPECTED["version"], "draft": False, "prerelease": False, "published_at": "2026-12-20T13:40:00Z"}
        for name, change, published in (
                ("published", {}, True), ("other version", {"tag_name": "0.6.9"}, False),
                ("draft", {"draft": True, "published_at": None}, False),
                ("published after the evaluation", {"published_at": "2026-12-20T14:30:01Z"}, False)):
            for options, eligible in (({}, [True, True]), ({"labels": (), "conclusion": "failure"}, [False, True])):
                with self.subTest(name, **options):
                    data, preview = self.approved(**options)
                    data["releases"].append(released | change)
                    report = self.report(data, preview, at=LATER)
                    rules = report["cut_rules"].values()
                    self.assertEqual(report["blocking"], [])
                    self.assertEqual(report["decision"]["name"] == "none", published)
                    self.assertEqual([rule["eligible"] for rule in rules], [False, False] if published else eligible)
                    self.assertEqual(["an unpublished version" in rule["missing"] for rule in rules], [published] * 2)

    def test_names_the_exception_for_a_local_migration_matrix_only_when_it_can_apply(self):
        def run(**fields):
            return lambda data, _: data["migration_run"].update(fields)

        def absent(data, _):
            data.update(migration_run=None)

        def failed(data, _):
            data["migration_run"]["cases"]["pkcs11"] = "failure"

        def and_bundle(data, preview):
            absent(data, preview)
            data["bundles"][0].update(expired=True)

        def and_preview(data, preview):
            absent(data, preview)
            preview["source"].update(tree="1" * 40)

        def merged(data, preview):
            absent(data, preview)
            for name in ("pull_request", "pull_request_before"):
                data[name].update(merged=True, state="closed")

        for name, applies, change in (
                ("no run supplied", True, absent), ("empty record", False, lambda data, _: data.update(migration_run={})),
                ("no record", False, lambda data, _: data.pop("migration_run")),
                ("malformed run", False, lambda data, _: data.update(migration_run={"id": 7})),
                ("run without cases", False, run(cases={})), ("complete", False, lambda data, _: None), ("failed case", False, failed),
                ("other commit", False, run(head_sha="1" * 40)), ("still running", False, run(status="in_progress")),
                ("missing case", False, lambda data, _: data["migration_run"]["cases"].pop("kmip")),
                ("bundle expired too", False, and_bundle), ("preview is stale too", False, and_preview), ("merged", False, merged)):
            with self.subTest(name):
                data, preview = self.approved()
                change(data, preview)
                report = self.report(data, preview, at=LATER)
                self.assertIs(report["local_migration_matrix"], applies)
                text = readiness.markdown(report)
                self.assertEqual("Record a local migration matrix" in text, applies)
                self.assertEqual("does not show whether a run on GitHub Actions exists" in text, applies)
                self.assertEqual(report["procedure"]["clear_to_merge"], name == "complete")
                self.assertEqual("full-migration" in report["blocking"], name != "complete")
        guide = (ROOT / "website/content/contribute/release.md").read_text()
        self.assertIn("\n### Record a local migration matrix\n", guide)

    def test_cut_rules_apply_to_each_release_branch(self):
        """Only the version and the target branch differ. The documentation preview has its own tests."""
        for version, branch in (("0.7.2", "release-0.7"), ("0.8.0-rc.1", "main"), ("0.8.0", "main")):
            for seconds, proposed in ((1, True), (0, False)):
                with self.subTest(version, seconds=seconds), mock.patch.object(readiness.Report, "docs_preview", lambda *_: None):
                    data, _ = self.approved(seconds)
                    data = json.loads(json.dumps(data).replace(EXPECTED["version"], version))
                    if version.startswith("0.8."):  # This line has no migrator or upgrade image, so nothing may ask for them.
                        data["jobs"] = [item for item in data["jobs"] if not item["name"].startswith("API Migration E2E")
                                        and not re.search("openbao-upgrade|upgrade-executor", item["name"])]
                        data["source"]["migration_cases"], data["migration_run"] = [], None
                        for name, field in itertools.product(readiness.MIGRATORS, ("files", "checksums")):
                            del data["bundles"][0][field][name]
                        for field in ("files", "checksums", "sboms"):
                            del data["bundles"][0][field]["sbom-openbao-upgrade.spdx.json"]
                        del data["bundles"][0]["images"]["UPGRADE_EXECUTOR_DIGEST"]
                    for name in ("pull_request", "pull_request_before"):
                        data[name]["base_ref"] = branch
                    report = self.report(data, at=LATER, version=version, base_ref=branch)
                    self.assertEqual((report["blocking"], report["candidate"]["base_ref"]), ([], branch))
                    self.assertEqual([rule["eligible"] for rule in report["cut_rules"].values()], [True, proposed])
                    self.assertFalse(self.report(data, at=LATER, version=version, base_ref="release-0.6")["cut_rules"]["active"]["eligible"])

    def test_group_examples_match_real_reports(self):
        """Merge group tests use these short reports, so they must equal the output of this script."""
        examples = json.loads(GROUPS.read_text())["reports"]
        waiting = {"labels": (), "reviews": (), "conclusion": "failure"}
        options = {
            "qualified": {}, "held": waiting, "approved without label": {"labels": (), "conclusion": "failure"},
            "approved before qualification": {"seconds": -1},
            "dismissed approval": {"reviews": ({"state": "DISMISSED"},), "conclusion": "failure"},
            "expired bundle": {}, "rerun after approval": {"again": True, "seconds": -5}, "rerun in progress": {},
            "gate pending": {"conclusion": None},
            "already published": {}, "already published without label": {"labels": (), "conclusion": "failure"}}
        released = {"tag_name": EXPECTED["version"], "draft": False, "prerelease": False, "published_at": "2026-12-20T13:40:00Z"}
        changes = {"expired bundle": lambda data: data["bundles"][0].update(expired=True),
                   "rerun in progress": lambda data: data["run_after"].update(attempt=2, status="in_progress", conclusion=None),
                   "already published": lambda data: data["releases"].append(released),
                   "already published without label": lambda data: data["releases"].append(released)}
        self.assertEqual(examples.keys(), options.keys())
        for name, example in examples.items():
            with self.subTest(name):
                data, preview = self.approved(**options[name])
                changes.get(name, lambda data: None)(data)
                report = self.report(data, preview, at=LATER, attempt=data["run"]["attempt"])
                self.assertEqual(example, {key: report[key] for key in ("observed_at", "ready", "blocking", "procedure", "cut_rules")} | {
                                           "decision": {"name": report["decision"]["name"]},
                                           "candidate": {key: report["candidate"][key] for key in example["candidate"]}})

    def test_compares_with_the_current_gate(self):
        """Run the unchanged gate lookup on the same records. The report must never accept what the gate rejects."""
        server = f"""#!{sys.executable}
import json, os, sys
data, path = json.load(open(os.environ["EVIDENCE"])), next(arg for arg in sys.argv if arg.startswith("repos/"))
run = data["run"]
record = {{**run, "head_repository": {{"full_name": run["head_repository"]}}, "run_attempt": run["attempt"]}}
if "/workflows/" in path:
    print(json.dumps({{"workflow_runs": [record] if run["head_sha"] in path else []}}))
elif path.endswith("/approvals"):
    print(json.dumps([{{"state": item["state"], "user": {{"login": item["user"], "type": item["type"]}},
                       "environments": [{{"name": name}} for name in item["environments"]]}} for item in run["approvals"]]))
elif "/jobs?filter=latest" in path:
    print(json.dumps({{"jobs": data["jobs"]}}))
elif path.endswith("/labels"):
    print("\\n".join(data["pull_request"]["labels"]))
elif path.endswith("/reviews"):
    for item in data["pull_request"]["reviews"]:
        print(json.dumps({{**item, "user": {{"login": item["user"]}}, "commit_id": item["commit"]}}))
elif "/pulls/" in path:
    print(json.dumps({{"head": {{"sha": data["pull_request"]["head"]}}}}))
else:
    print(json.dumps(record))
"""
        cases = {
            "complete": (True, True, lambda data, preview: None),
            "failed qualification": (False, False, lambda data, preview: job(
                data, "Qualified Release Candidate").update(conclusion="failure")),
            "no approval": (False, False, lambda data, preview: data["run"].update(approvals=[])),
            "stale preview": (True, False, lambda data, preview: preview["source"].update(tree="1" * 40)),
            "expired bundle": (True, False, lambda data, preview: data["bundles"][0].update(expired=True)),
            "missing case": (True, False, lambda data, preview: lane(data)["passed"].pop()),
        }
        with tempfile.TemporaryDirectory() as directory:
            gh = Path(directory) / "gh"
            gh.write_text(server)
            gh.chmod(0o755)
            for name, (accepted, ready, change) in cases.items():
                with self.subTest(name):
                    data, preview = self.complete()
                    change(data, preview)
                    evidence = Path(directory) / "evidence.json"
                    evidence.write_text(json.dumps(data))
                    environment = os.environ | {"PATH": f"{directory}:{os.environ['PATH']}", "EVIDENCE": str(evidence),
                                                "REPO": "kubebao/openbao-operator", "HEAD_SHA": EXPECTED["head"]}
                    gate = subprocess.run(["bash", str(ROOT / "hack/ci/find-release-candidate-run.sh")],
                                          env=environment, capture_output=True, text=True)
                    self.assertEqual(gate.returncode == 0, accepted, gate.stderr)
                    self.assertEqual(self.report(data, preview)["ready"], ready)

            # The active cut rule must agree with the gate step itself. That step does not compare times.
            workflow = (ROOT / ".github/workflows/release-pr-gate.yml").read_text()
            script = textwrap.dedent(workflow.split("- name: Evaluate release PR gate\n")[1].split("run: |\n")[1])
            (Path(directory) / "release-pr-files.txt").write_text(".release-please-manifest.json\n")
            for name, (accepted, options) in {
                "approved": (True, {}), "approved early": (True, {"seconds": -1}), "no label": (False, {"labels": ()}),
                "no review": (False, {"reviews": ()}), "dismissed": (False, {"reviews": ({"state": "DISMISSED"},)}),
                "other head": (False, {"reviews": ({"commit": "1" * 40},)}),
            }.items():
                with self.subTest(name):
                    data, preview = self.approved(**options)
                    evidence.write_text(json.dumps(data))
                    gate = subprocess.run(["bash", "-c", script], cwd=ROOT, capture_output=True, text=True, env=environment | {
                        "PR_NUMBER": "1002", "REQUIRED_LABEL": "release:ready", "REQUIRED_APPROVER": "dc-tec", "RUNNER_TEMP": directory})
                    self.assertEqual(gate.returncode == 0, accepted, gate.stdout + gate.stderr)
                    self.assertEqual(self.report(data, preview, at=LATER)["cut_rules"]["active"]["eligible"], accepted)

    def test_collection_verifies_archives_and_keeps_planned_skips(self):
        def scenario(case, state, attempts=1):
            return {"ContainerHierarchyLabels": [["cluster"]], "LeafNodeLabels": [f"case:{case}"], "State": state,
                    "NumAttempts": attempts, "StartTime": AT}  # Ginkgo also sets a start time on excluded scenarios.

        files = {
            "report/summary.json": {
                "kubernetesVersion": "kindest/node:v1.37.0", "openbaoVersion": "openbao", "selector": "smoke",
                "suiteSucceeded": True, "expectedCaseIds": ["passes", "retries", "skips"]},
            "report/binary-metadata.json": {"workflow": {"runId": "7", "testedSHA": "1" * 40}, "sha256": {}},
            "report/ginkgo.json": [{"SpecReports": [
                scenario("passes", "passed"), scenario("retries", "passed", 2), scenario("skips", "skipped"),
                scenario("excluded", "skipped"), scenario("unplanned", "failed")]}],
        }
        buffer = io.BytesIO()
        with zipfile.ZipFile(buffer, "w") as output:
            for name, content in files.items():
                output.writestr(name, json.dumps(content))
        artifact = {"name": GATEWAY, "id": 1, "expired": False,
                    "digest": "sha256:" + hashlib.sha256(buffer.getvalue()).hexdigest()}
        with mock.patch.object(readiness.subprocess, "run") as run:
            run.return_value.stdout = buffer.getvalue()
            result, catalog = readiness.read_lane(artifact)
            self.assertEqual(run.call_args.args[0][:4], ["gh", "api", "--method", "GET"])
            with self.assertRaisesRegex(ValueError, "does not match its digest"):
                readiness.read_lane(artifact | {"digest": "sha256:" + "0" * 64})
            self.assertEqual(readiness.read_lane(artifact | {"expired": True})[0]["expired"], True)
        self.assertEqual((result["passed"], result["not_passed"], result["retried"]),
                         (["passes", "retries"], ["skips: skipped", "unplanned: failed"], {"retries": 2}))
        self.assertEqual(catalog, {"passes", "retries", "skips", "excluded", "unplanned"})

        # A lane that failed early can upload an incomplete archive. Report it instead of stopping.
        buffer = io.BytesIO()
        with zipfile.ZipFile(buffer, "w") as output:
            output.writestr("report/kind.log", "failed")
        artifact["digest"] = "sha256:" + hashlib.sha256(buffer.getvalue()).hexdigest()
        with mock.patch.object(readiness.subprocess, "run") as run:
            run.return_value.stdout = buffer.getvalue()
            result, _ = readiness.read_lane(artifact)
        self.assertEqual(result["unreadable"], "expected one summary.json, found 0")
        self.assert_blocked("e2e", "unverified", "cannot be read: expected one summary.json",
                            lambda data, _: lane(data).update(unreadable=result["unreadable"]))

        # Only the last archive of a lane is read. The earlier ones stay in the history.
        names = [GATEWAY, GATEWAY[:-1] + "2", GATEWAY[:-1] + "10", GATEWAY.replace("gateway", "rolling")]
        artifacts = [{"name": name, "id": number, "digest": "d"} for number, name in enumerate(names, 1)]
        with mock.patch.object(readiness, "read_lane", side_effect=lambda item: (item["id"], {item["name"]})) as read:
            lanes, catalog = readiness.read_lanes(artifacts)
        self.assertEqual({call.args[0]["id"] for call in read.call_args_list}, {3, 4})
        self.assertEqual(lanes, [{"artifact": names[0], "id": 1, "digest": "d", "superseded": True},
                                 {"artifact": names[1], "id": 2, "digest": "d", "superseded": True}, 3, 4])
        self.assertEqual(catalog, {names[2], names[3]})

    def test_collection_notices_a_migration_rerun(self):
        def record(attempt, status):
            return self.recorded["run"] | {"run_attempt": attempt, "status": status, "head_repository": None}

        jobs = [{"name": "API Migration E2E (ha)", "conclusion": "success"}, {"name": "Fuzz Nightly", "conclusion": None}]
        for reads, attempt, status, changed in (
                ([record(1, "completed")] * 2, 1, "completed", False),
                ([record(1, "completed"), record(2, "in_progress")], 2, "in_progress", True),
                ([record(1, "completed"), record(2, "completed")], 2, "completed", True),
                ([record(1, "in_progress"), record(1, "completed")], 1, "completed", True)):
            with mock.patch.object(readiness, "get", side_effect=reads), mock.patch.object(
                    readiness, "pages", return_value=jobs), mock.patch.object(readiness, "commit", return_value={"tree": "t"}):
                found = readiness.read_migration(1)
            self.assertEqual((found["attempt"], found["status"], found["changed"], found["cases"]),
                             (attempt, status, changed, {"ha": "success"}))

    def collected(self, after=None, selected=EXPECTED["run"], before=None, change=None):
        """Collect from a stub of GitHub. The run, the selection and the PR change when the last archive is downloaded."""
        def packed(files):
            buffer = io.BytesIO()
            with zipfile.ZipFile(buffer, "w") as output:
                for name, content in files.items():
                    output.writestr(name, content)
            return buffer.getvalue()

        run, merge, head = EXPECTED["run"], self.recorded["commits"]["merge"]["sha"], EXPECTED["head"]
        archives = {1: ("release-candidate", packed({"image-digests.env": "MANAGER_DIGEST=x"})),
                    2: ("e2e-plan", packed({"matrix.json": '{"include": []}'})), 3: (GATEWAY, packed({"kind.log": "failed"}))}
        artifacts = [{"name": name, "id": number, "expired": False, "digest": "sha256:" + hashlib.sha256(data).hexdigest(),
                      "expires_at": AT, "created_at": AT, "workflow_run": {"id": run, "head_sha": head}}
                     for number, (name, data) in archives.items()]
        live = {"number": 1002, "state": "open", "merged": False, "draft": False, "labels": [{"name": "release:ready"}],
                "head": {"sha": head, "repo": {"full_name": "kubebao/openbao-operator"}},
                "base": {"sha": EXPECTED["base"], "ref": "release-0.7"}, "tip": EXPECTED["base"], "other tip": "2" * 40,
                "reviews": [{"id": 1, "user": {"login": "dc-tec"}, "state": "APPROVED", "commit_id": head,
                             "submitted_at": "2026-12-20T14:00:16Z"}],
                "check_runs": [item | {"html_url": item["url"]} for item in self.recorded["pull_request"]["checks"]] + [
                    {"name": "Gate Release PR Merge", "conclusion": "success", "started_at": "2026-12-20T14:03:30Z",
                     "html_url": "https://example.com/gate"}],
                "files": [{"filename": name} for name in self.recorded["pull_request"]["files"]]} | (before or {})
        sources = {".release-please-manifest.json": '{".": "0.7.1"}', "release-notes/0.7.1.md": "",
                   ".github/workflows/nightly.yml": "        case: [ha]\n"}

        waiting = set(archives)

        def gh(path, *options):
            path = path.removeprefix("repos/kubebao/openbao-operator/").split("?")[0]
            pull = live if waiting else live | (change or {})
            if path.endswith("/zip"):
                number = int(path.split("/")[2])
                waiting.discard(number)
                return archives[number][1]
            if path.startswith("contents/"):
                return sources.get(path.removeprefix("contents/"), "").encode()
            if "--slurp" in options:
                key = path.rsplit("/", 1)[-1].replace("check-runs", "check_runs")
                items = artifacts if key == "artifacts" else pull.get(key, [])
                return json.dumps([{key: items} if key in ("artifacts", "jobs", "check_runs") else items]).encode()
            if path == f"actions/runs/{run}":
                return json.dumps({
                    "id": run, "path": "p", "event": "e", "status": "completed", "conclusion": "success", "head_sha": head,
                    "created_at": AT, "run_attempt": 1, "head_repository": None, "referenced_workflows": [{"sha": merge}]}
                    | ({} if waiting else after or {})).encode()
            return json.dumps({
                "pulls/1002": pull, "branches/release-0.7": {"commit": {"sha": pull["tip"]}},
                "branches/main": {"commit": {"sha": pull["other tip"]}}, f"actions/runs/{run}/approvals": []}.get(path, {
                    "sha": path.rsplit("/", 1)[-1], "tree": {"sha": "t"}, "parents": [], "workflow_runs": []})).encode()

        args = mock.Mock(pull_request=1002, run=run, migration_run=None, at=AT)
        with mock.patch.object(readiness, "gh", gh), mock.patch.object(
                readiness, "selected_run", lambda sha: run if waiting else selected):
            return readiness.collect(args)

    def test_collection_checks_the_selected_run_after_the_downloads(self):
        # A rerun of the same run keeps the selected run ID, so only the attempt shows it.
        run, rerun = EXPECTED["run"], {"run_attempt": 2}
        for after, selected, status, message in (
                ({}, run, "passed", ""), ({}, 7, "blocked", "selects run 7, not"), ({}, None, "unverified", "finds no qualified run"),
                (rerun, run, "blocked", "attempt is 2, not 1"),
                (rerun | {"status": "in_progress", "conclusion": None}, None, "blocked", "status is in_progress, not completed")):
            with self.subTest(after=after, selected=selected):
                found = self.collected(after, selected)
                self.assertEqual(found["run"]["attempt"], 1)
                data, preview = self.complete()
                data["selected_run"] = found["selected_run"]
                data["run_after"].update({key: found["run_after"][key] for key in ("attempt", "status", "conclusion")})
                report = self.report(data, preview)
                check = self.check(report, "qualification")
                self.assertEqual((check["status"], report["ready"]), (status, status == "passed"), check["details"])
                self.assertIn(message, "\n".join(check["details"]))

    def test_collection_checks_the_pull_request_after_the_downloads(self):
        def decide(**options):
            """Pass the collected PR records through the report, with complete evidence for everything else."""
            found = self.collected(**options)
            data, preview = self.complete()
            for name in ("pull_request", "pull_request_before"):
                data.pop(name, None)
                data.update({name: found[name]} if name in found else {})
            return data, preview, self.report(data, preview, at=LATER)

        other, base = "1" * 40, EXPECTED["base"]
        approval = {"id": 1, "user": {"login": "dc-tec"}, "state": "APPROVED", "commit_id": EXPECTED["head"],
                    "submitted_at": "2026-12-20T14:00:16Z"}
        gate = {"name": "Gate Release PR Merge", "started_at": "2026-12-20T14:10:00Z", "html_url": "https://example.com/gate"}
        merged = {"merged": True, "state": "closed"}
        data, preview, report = decide()
        self.assertEqual((report["decision"]["name"], report["blocking"]), ("merge", []))
        # Two branches can share one tip, so the final check of the release manager needs the name of the target branch.
        self.assertEqual(report["candidate"]["base_ref"], "release-0.7")
        self.assertIn("\n| Expected target branch | release-0.7 |\n| Target branch | release-0.7 |\n", readiness.markdown(report))
        self.assertIn("target branch name and tip", report["decision"]["action"])
        self.assertEqual(report["pull_request"]["changed"], [])
        self.assertEqual(report["pull_request"]["original"], report["pull_request"]["final"])
        self.assertNotIn("changed during the collection", readiness.markdown(report))
        original = report

        for name, (change, message) in {
            "target tip": ({"tip": other}, "base_tip is 1111"),
            "base": ({"tip": other, "base": {"sha": other, "ref": "release-0.7"}}, "base is 1111"),
            "head": ({"head": {"sha": other, "repo": {"full_name": "kubebao/openbao-operator"}}}, "head is 1111"),
            "retargeted": ({"base": {"sha": base, "ref": "main"}}, "base_ref is main, not release-0.7"),
            "head repository": ({"head": {"sha": EXPECTED["head"], "repo": None}}, "head_repository is None"),
            "draft": ({"draft": True}, "draft is True"),
            "closed": ({"state": "closed"}, "state is closed"),
            "merged": (merged, "merged is True"),
        }.items():
            with self.subTest(name):
                _, _, report = decide(change=change)
                self.assertEqual((report["decision"]["name"], report["blocking"]), ("qualify", ["candidate"]))
                self.assertRegex("\n".join(self.check(report, "candidate")["details"]), f"changed during the collection: {message}")
                # The tree, the checks and the gate belong to the original PR, so its identity must stay next to them.
                self.assertEqual(report["candidate"], original["candidate"])
                self.assertEqual(report["current_gate"]["head"], EXPECTED["head"])
                self.assertEqual(self.check(report, "head-checks"), self.check(original, "head-checks"))
                self.assertIn(EXPECTED["head"][:12], self.check(report, "head-checks")["summary"])
                observed = report["pull_request"]
                self.assertEqual(observed["original"], original["pull_request"]["original"])
                self.assertEqual(observed["changed"], [
                    field for field, value in observed["final"].items() if value != observed["original"][field]])
                self.assertIn(message.split(" is ")[0], observed["changed"])
                text = readiness.markdown(report)
                self.assertIn(f"**The PR changed during the collection: {readiness.cell(', '.join(observed['changed']))}.**", text)
                self.assertIn(f"\n| Target branch | release-0.7 |\n| Base | {base} |\n| Head | {EXPECTED['head']} |\n", text)
                self.assertIn(f"Last observed result for original head {EXPECTED['head']}: success.", text)
                self.assertIn("- The PR changed, so this result may not apply to it now.\n", text)
                for field in observed["changed"]:
                    self.assertIn("| {} | {} | **{}** |\n".format(*map(readiness.cell, (
                        field, observed["original"][field], observed["final"][field]))), text)

        # What the PR waits for comes from the last observation. The gate result and the timing belong to the original head.
        moved = {"head": {"sha": other, "repo": {"full_name": "kubebao/openbao-operator"}}}
        missing, early = "approval of the current head by dc-tec", "Approval of the original head is older than the qualification"
        before = "2026-12-20T11:30:00Z"
        for name, (change, waiting, old) in {
            "approval of the original head": (moved, [missing], False),
            "early approval of the original head": (moved | {"reviews": [approval | {"submitted_at": before}]}, [missing], True),
            "approval of the new head": (moved | {"reviews": [approval | {"commit_id": other}]}, [], False),
            "early approval of the new head": (
                moved | {"reviews": [approval | {"commit_id": other, "submitted_at": before}]}, [], False),
            "new head without the label": (
                moved | {"labels": [], "reviews": [approval | {"commit_id": other}]}, ["release:ready label"], False),
        }.items():
            with self.subTest(name):
                _, _, report = decide(change=change)
                gate_result, text = report["current_gate"], readiness.markdown(report)
                self.assertEqual((report["decision"]["name"], report["blocking"]), ("qualify", ["candidate"]))
                self.assertEqual((gate_result["head"], gate_result["conclusion"]), (EXPECTED["head"], "success"))
                self.assertEqual((gate_result["waiting_for"], gate_result["waiting_head"]), (waiting, other))
                self.assertEqual(early in gate_result["differences"], old)
                self.assertEqual(f"\n- {early}.\n" in text, old)
                for output in (json.dumps(report), text):
                    self.assertNotIn("accepts the approval", output)
                self.assertEqual(f"After the downloads, the PR at head {other} still waited for:\n\n" in text, bool(waiting))
                for item in (missing, "release:ready label"):
                    self.assertEqual(f"\n- The {item}.\n" in text, item in waiting)

        # These changes keep the candidate, but the merge recommendation depends on them.
        for name, (change, decision) in {
            "label": ({"labels": []}, "cut"),
            "dismissed": ({"reviews": [approval | {"state": "DISMISSED"}]}, "cut"),
            "changes requested": ({"reviews": [approval, approval | {"id": 2, "state": "CHANGES_REQUESTED"}]}, "cut"),
            "gate failed": ({"check_runs": [*data["pull_request"]["checks"], gate | {"conclusion": "failure"}]}, "check-gate"),
            "gate running": ({"check_runs": [*data["pull_request"]["checks"], gate | {"conclusion": None}]}, "check-gate"),
            "gate queued": ({"check_runs": [*data["pull_request"]["checks"], gate | {"conclusion": None, "started_at": None}]},
                            "check-gate"),
        }.items():
            with self.subTest(name):
                if "check_runs" in change:
                    change = {"check_runs": [{"html_url": item.get("url")} | item for item in change["check_runs"]]}
                self.assertEqual(decide(change=change)[2]["decision"]["name"], decision)
        _, _, report = decide(change={"check_runs": []})
        self.assertEqual((report["decision"]["name"], report["blocking"]), ("qualify", ["head-checks"]))

        # A PR that was merged before the collection stays supported. Its target branch can move on.
        for change in ({}, {"tip": other}):
            _, _, report = decide(before=merged | {"tip": "3" * 40}, change=change)
            self.assertEqual((report["decision"]["name"], report["blocking"], report["pull_request"]["changed"]), ("publish", [], []))
            self.assertEqual(report["pull_request"]["final"]["base_tip"], change.get("tip", "3" * 40))
            text = readiness.markdown(report)
            self.assertNotIn("changed during the collection", text)
            self.assertIn("| base\\_tip | {} | {} |\n".format("3" * 40, change.get("tip", "3" * 40)), text)
        # Only the tip can move. Every other difference still blocks, also for a merged PR.
        _, _, report = decide(before=merged, change={"tip": other, "base": {"sha": other, "ref": "release-0.7"}})
        self.assertEqual((report["blocking"], report["pull_request"]["changed"]), (["candidate"], ["base"]))

        for change in (lambda data, _: data.pop("pull_request_before"), lambda data, _: data["pull_request_before"].clear(),
                       lambda data, _: data["pull_request_before"].pop("base_tip")):
            readiness.markdown(self.assert_blocked("candidate", "unverified", "evidence is incomplete", change))

        # Older evidence has one observation, made before the downloads. It stays readable, but cannot rule out a change.
        data, preview = self.complete()
        data.pop("pull_request_before")
        report = self.report(data, preview)
        self.assertEqual((report["candidate"]["head"], report["pull_request"]["final"]), (EXPECTED["head"], None))
        text = readiness.markdown(report)
        self.assertIn("The evidence has no observation of the PR after the downloads.", text)
        self.assertIn(f"In its only observation, the PR at head {EXPECTED['head']} still waited for:\n\n- The release:ready", text)
        self.assertNotIn("After the downloads, the PR", text)

    def test_requires_the_expected_target_branch(self):
        """Two branches with one tip give the same base and merge parents, so only the supplied name tells them apart."""
        def observed(first=None, last=None, merged=False, **expected):
            data, preview = self.complete()
            for name, branch in (("pull_request_before", first), ("pull_request", last)):
                data[name].update({"base_ref": branch} if branch else {}, merged=merged, state="closed" if merged else "open")
            return self.report(data, preview, **expected)

        on_first, on_last = ("target branch in the {} observation is main, not release-0.7".format(name) for name in ("first", "last"))
        for merged in (False, True):
            with self.subTest("same branch", merged=merged):
                report = observed(merged=merged)
                self.assertEqual((report["ready"], report["blocking"]), (True, []))
                self.assertEqual((report["expected"]["base_ref"], report["candidate"]["base_ref"]), ("release-0.7",) * 2)
            for first, last, messages in (("main", "main", {on_first, on_last}), ("main", None, {on_first}), (None, "main", {on_last})):
                with self.subTest(first=first, last=last, merged=merged):
                    report = observed(first, last, merged)
                    self.assertEqual((report["ready"], report["blocking"], report["decision"]["name"]), (
                        False, ["candidate"], "qualify"))
                    self.assertEqual({item for item in self.check(report, "candidate")["details"]
                                      if item.startswith("target branch")}, messages)
                    self.assertEqual(self.check(report, "merge-tree")["status"], "passed")
                    self.assertIn(f"\n| Expected target branch | release-0.7 |\n| Target branch | {first or 'release-0.7'} |\n",
                                  readiness.markdown(report))
        self.assertTrue(observed("main", "main", base_ref="main")["ready"])

        # Evidence with one observation shows a wrong branch. With the right branch, it still cannot rule out a change.
        for branch, status in (("main", "blocked"), ("release-0.7", "unverified")):
            data, preview = self.complete()
            data.pop("pull_request_before")
            data["pull_request"]["base_ref"] = branch
            report = self.report(data, preview)
            self.assertEqual((self.check(report, "candidate")["status"], report["ready"]), (status, False))
            self.assertIn(f"| Target branch | {branch} |", readiness.markdown(report))
        for name in ("pull_request_before", "pull_request"):
            self.assert_blocked("candidate", "unverified", "evidence is incomplete", lambda data, _: data[name].pop("base_ref"))

    def test_runbook_keeps_candidate_code_out_of_the_report(self):
        """Run the documented matrix commands on a repository whose candidate changed the planner."""
        section = (ROOT / "website/content/contribute/release.md").read_text().split("## Create the readiness report\n")[1]
        blocks = re.findall(r"^ *```sh\n(.*?)^ *```", section.split("\n### ")[0], re.M | re.S)
        report = next(block for block in blocks if "release-readiness.py report" in block)
        for option in ("version", "base-ref", "base", "head", "tree", "run", "attempt", "matrix"):
            self.assertIn(f"--{option} ", report)
        script = next(block for block in blocks if "e2e-release-matrix" in block)
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            repo, tools, snapshot, output = root / "repo", root / "tools", root / "snapshot", root / "matrix.json"
            commits = []
            tools.mkdir()
            git(root, "init", "--quiet", "-b", "main", str(repo))
            for plan in ("reviewed", "candidate"):
                (repo / "Makefile").write_text(f"e2e-release-matrix:\n\t@echo {plan} $(E2E_SOURCE_SHA)\n")
                git(repo, "add", ".")
                git(repo, "commit", "--quiet", "-m", plan)
                commits.append(git(repo, "rev-parse", "HEAD"))
            script = script.replace("<matrix file>", str(output))
            create = f'mkdir "{snapshot}" && echo "{snapshot}"'
            for name, base, stubs in (
                    ("complete", commits[0], {}), ("no directory", commits[0], {"mktemp": "exit 1"}),
                    ("no archive", "0" * 40, {}), ("no extraction", commits[0], {"tar": "exit 1"})):
                with self.subTest(name):
                    output.unlink(missing_ok=True)
                    for tool in tools.iterdir():
                        tool.unlink()
                    for tool, body in ({"mktemp": create} | stubs).items():
                        (tools / tool).write_text(f"#!/bin/sh\n{body}\n")
                        (tools / tool).chmod(0o755)
                    # Without `set -e`, like commands that a release manager pastes into a shell.
                    done = subprocess.run(["bash", "-c", script], cwd=repo, capture_output=True, text=True, env=os.environ | {
                        "base": base, "head": commits[1], "PATH": f"{tools}{os.pathsep}{os.environ['PATH']}"})
                    self.assertEqual("matrix generated" in done.stdout, name == "complete", done.stderr)
                    self.assertEqual(output.read_text() if output.exists() else None,
                                     f"reviewed {base}\n" if name == "complete" else None)
                    self.assertFalse(snapshot.exists())
                    self.assertTrue((repo / "Makefile").exists())
                    if name == "complete":
                        self.assertEqual(done.stderr, "")

    def test_expected_jobs_match_the_candidate_workflow(self):
        workflow = (ROOT / readiness.WORKFLOW).read_text()
        images = re.findall(r"- image_name: (\S+)", workflow)
        self.assertEqual([f"Security Gate (Trivy image {name})" for name in images], list(readiness.SCANS[1:]))
        targets = re.findall(r"- target: (.+)", workflow)
        self.assertEqual([f"Operator Upgrade E2E ({name})" for name in targets], list(readiness.UPGRADES))
        for name, steps in readiness.STEPS.items():
            for step in steps:
                self.assertIn(f"- name: {step}\n", workflow, name)
        names = Counter(job["name"] for job in self.recorded["jobs"])
        self.assertEqual({name for name, count in names.items() if count > 1}, {
            "E2E Gate (Upgrade Rolling / kind 1.37.0)", "E2E Gate (Upgrade Blue/Green Core / kind 1.37.0)"})

    def test_command_writes_a_report_and_refuses_unusable_input(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)

            def run(name, evidence=HOLD, at=AT, **expected):
                values = [item for key, value in (EXPECTED | expected).items() if value is not None for item in (f"--{key.replace('_', '-')}", str(value))]
                with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                    return readiness.main(["report", "--evidence", str(evidence), "--at", at,
                                           "--output", str(root / name), *values])

            self.assertEqual(run("hold"), 1)
            text = (root / "hold/readiness.md").read_text()
            for expected in ("Not ready", "grants no approval", "State: held", "## Unverified", "## Available later"):
                self.assertIn(expected, text)
            self.assertEqual(json.loads((root / "hold/readiness.json").read_text())["schema_version"], "1")
            self.assertEqual(run("early", at="2026-12-20T13:40:59Z"), 2)
            self.assertEqual(run("other-branch", base_ref="main"), 1)
            self.assertIn("is release-0.7, not main", (root / "other-branch/readiness.md").read_text())
            for name, value in (("absent", None), ("empty", ""), ("remote", "origin/release-0.7"), ("line", "release-0.7\n"),
                                ("ref", "refs/heads/release-0.7"), ("tag", "0.7.1"), ("other", "release-please--branches--main")):
                with self.subTest(name), self.assertRaises(SystemExit) as stopped:
                    run(name, base_ref=value)
                self.assertEqual(stopped.exception.code, 2)
                self.assertFalse((root / name).exists())
            (root / "bad.json").write_text("{}")
            self.assertEqual(run("bad", root / "bad.json"), 2)
            self.assertFalse((root / "bad").exists())
            with self.assertRaises(SystemExit):
                run("hold")

    def test_recorded_text_cannot_change_the_report_layout(self):
        data, preview = self.complete()
        data["run"]["approvals"][0]["comment"] = "ok |\n## Passed\n[link](https://example.com)"
        text = readiness.markdown(self.report(data, preview))
        self.assertIn(r"ok \| ## Passed \[link\](https://example.com)", text)
        self.assertEqual(text.count("\n## Passed\n"), 1)


if __name__ == "__main__":
    unittest.main()
