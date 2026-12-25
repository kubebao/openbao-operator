#!/usr/bin/env python3
"""Test the merge group checks with local Git repositories, recorded API answers and no network."""

import contextlib
import copy
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import types
import unittest
from unittest import mock

sys.dont_write_bytecode = True
ROOT = Path(__file__).resolve().parents[2]
REPORTS = json.loads((ROOT / "hack/ci/testdata/release-group/cases.json").read_text())["reports"]
MANIFEST = ".release-please-manifest.json"
START = "2026-12-20T14:15:00Z"
# A caller such as a Git hook can set GIT_DIR or GIT_INDEX_FILE. The fixtures must not write to that repository.
for name in subprocess.run(["git", "rev-parse", "--local-env-vars"], check=True, capture_output=True, text=True).stdout.split():
    os.environ.pop(name, None)
os.environ.update({"GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1"} | {
    f"GIT_{role}_{field}": value for role in ("AUTHOR", "COMMITTER") for field, value in (("NAME", "Test"), ("EMAIL", "test@example.com"))})

spec = importlib.util.spec_from_file_location("merge_group", ROOT / "hack/ci/merge-group.py")
merge_group = importlib.util.module_from_spec(spec)
spec.loader.exec_module(merge_group)
TARGET = merge_group.TARGET
TARGET_REF = f"refs/heads/{TARGET}"


def git(repo, *args):
    return subprocess.run(["git", "-C", str(repo), "-c", "maintenance.auto=false", *args], check=True, capture_output=True,
                          text=True).stdout.strip()


class Queue:
    """A repository with a merge queue. Every PR starts at the first commit of main."""

    def __init__(self, root):
        self.origin, self.work, self.checkout, self.output = root / "origin", root / "work", root / "checkout", root / "output"
        self.release = root / "release"
        git(root, "init", "--quiet", "--bare", "-b", TARGET, str(self.origin))
        git(self.origin, "config", "uploadpack.allowAnySHA1InWant", "true")
        git(root, "init", "--quiet", "-b", TARGET, str(self.work))
        self.target = self.commit({MANIFEST: '{".": "0.7.1"}\n', "docs/a.md": "a\n", "docs/b.md": "b\n"})
        self.push(TARGET_REF, self.target)
        git(root, "clone", "--quiet", str(self.origin), str(self.checkout))
        self.pulls, self.members, self.tip = {}, [], self.target
        self.gates, self.gate_runs, self.jobs = [], {}, {}
        self.listing = lambda runs: runs  # Changes only the list of the PR gate runs.
        self.paged = lambda key, number, reply: reply  # Changes one page of the PR gate history.
        self.collected = lambda checks: checks  # Changes only the PR gate checks in the readiness evidence.
        self.candidates, self.selected = {}, 101  # The runs that qualify PR 7.
        self.nightly, self.attempt = [], 1
        self.on_read = lambda path: None

    def commit(self, files, message="change"):
        for name, text in files.items():
            path = self.work / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text) if text is not None else path.unlink()
        git(self.work, "add", "--all")
        git(self.work, "commit", "--quiet", "--allow-empty", "-m", message)
        return git(self.work, "rev-parse", "HEAD")

    def push(self, name, sha):
        git(self.work, "push", "--quiet", "--force", str(self.origin), f"{sha}:{name}")

    def delete(self, name):
        git(self.origin, "update-ref", "-d", name)

    def add(self, number, files, fork=False, labels=(), start=None, head=None):
        """Open a PR and append the squash commit that the queue creates for it."""
        if not head:
            git(self.work, "checkout", "--quiet", "--detach", start or self.target)
            head = self.commit(files, f"pr {number}")
        self.push(f"refs/pull/{number}/head", head)
        self.pulls[number] = {"number": number, "state": "open", "base": {"ref": TARGET}, "labels": [{"name": label} for label in labels],
                              "head": {"sha": head, "repo": {"full_name": "fork/repo" if fork else merge_group.REPOSITORY}}}
        tree = git(self.work, "merge-tree", "--write-tree", self.tip, head)
        self.enqueue(number, git(self.work, "commit-tree", tree, "-p", self.tip, "-m", f"squash (#{number})"))

    def enqueue(self, number, commit, parent=None):
        parent = parent or self.tip
        branch = f"refs/heads/gh-readonly-queue/{TARGET}/pr-{number}-{parent}"
        self.push(branch, commit)
        self.members.append({"number": number, "commit": commit, "parent": parent, "branch": branch})
        self.tip = commit

    def add_gate(self, check, run, attempt=1, conclusion="success", status="completed", started=START, job=True, pull=7):
        """Record one attempt of the PR gate on the head of PR 7 as GitHub shows it. A waiting run has no job."""
        head = self.pulls[7]["head"]["sha"]
        result = {"status": status, "conclusion": conclusion, "head_sha": head}
        self.gate_runs[run] = result | {
            "id": run, "path": merge_group.PR_GATE_WORKFLOW, "event": "pull_request_target", "run_attempt": attempt,
            "run_started_at": started or START,
            "pull_requests": [{"number": pull, "url": f"https://api.github.com/repos/{merge_group.REPOSITORY}/pulls/{pull}",
                               "base": {"ref": TARGET}, "head": {"sha": head}}]}
        if job:
            self.gates.append(result | {"id": check, "app": {"id": 15368}, "started_at": started,
                                        "html_url": f"https://github.com/o/r/actions/runs/{run}/job/{check}",
                                        "details_url": f"https://github.com/o/r/actions/runs/{run}/job/{check}"})
            self.jobs[check] = result | {"id": check, "name": merge_group.GATE, "run_id": run, "run_attempt": attempt}

    def event(self):
        last = self.members[-1]
        return {"action": "checks_requested", "repository": {"full_name": merge_group.REPOSITORY}, "merge_group": {
            "base_ref": TARGET_REF, "base_sha": last["parent"], "head_ref": last["branch"], "head_sha": last["commit"],
            "head_commit": {"id": last["commit"], "tree_id": git(self.work, "rev-parse", f"{last['commit']}^{{tree}}")}}}

    def page(self, path, key, entries):
        size, number = (int(re.search(rf"[?&]{name}=(\d+)", path)[1]) for name in ("per_page", "page"))
        return self.paged(key, number, {"total_count": len(entries), key: copy.deepcopy(entries[(number - 1) * size:number * size])})

    def get(self, path):
        self.on_read(path)
        run = {"head_sha": self.members[-1]["commit"], "event": "merge_group", "path": merge_group.GROUP_WORKFLOW,
               "run_attempt": self.attempt}
        if path.startswith("pulls/"):
            return copy.deepcopy(self.pulls[int(path[6:])])
        if path == f"actions/runs/1/attempts/{self.attempt}":
            return run
        if path == f"actions/runs/1/attempts/{self.attempt}/jobs?per_page=100":
            return {"jobs": [{"name": merge_group.GATE, "run_attempt": self.attempt, "started_at": START}]}
        if path.startswith("commits/"):
            return self.page(path, "check_runs", self.gates)
        if path.startswith("actions/workflows/release-pr-gate.yml/"):
            return self.page(path, "workflow_runs", self.listing(list(self.gate_runs.values())))
        if path.startswith("actions/jobs/"):
            return copy.deepcopy(self.jobs[int(path[13:])])
        if path.startswith("actions/runs/") and path[13:].isdigit():
            return copy.deepcopy((self.gate_runs | self.candidates)[int(path[13:])])
        if path.startswith("actions/workflows/nightly.yml/"):
            return {"workflow_runs": self.nightly}
        raise ValueError(f"unexpected request {path}")

    def run(self, command, event=None, output=None, **variables):
        """Run one command as its workflow step does. Return the status, the errors and the step outputs."""
        event = event or self.event()
        (self.output.parent / "event.json").write_text(json.dumps(event))
        self.output.write_text("")
        environment = {"GITHUB_EVENT_PATH": str(self.output.parent / "event.json"), "GITHUB_SHA": event["merge_group"]["head_sha"],
                       "GITHUB_REF": event["merge_group"]["head_ref"], "GITHUB_OUTPUT": str(self.output), "GITHUB_RUN_ID": "1",
                       "GITHUB_RUN_ATTEMPT": str(self.attempt)} | variables
        errors = io.StringIO()
        with mock.patch.dict(os.environ, environment), mock.patch.object(merge_group, "CHECKOUT", self.checkout), \
                mock.patch.object(merge_group, "get", self.get), contextlib.redirect_stderr(errors), \
                contextlib.redirect_stdout(io.StringIO()):
            status = merge_group.main([command, "--output", str(output or self.release)])
        return status, errors.getvalue(), self.output.read_text()


class MergeGroup(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.queue = Queue(Path(directory.name))

    def two(self):
        self.queue.add(3, {"docs/a.md": "a3\n"}, labels=["CI:backup", "size/s"])
        self.queue.add(4, {"docs/b.md": "b4\n"}, fork=True, labels=["ci:seal", "ci:backup"])

    def members(self, **options):
        path = self.queue.output.parent / "group.json"
        path.unlink(missing_ok=True)
        status, errors, output = self.queue.run("members", output=path, **options)
        self.assertEqual(path.exists(), status == 0)
        return status, errors, output, json.loads(path.read_text()) if status == 0 else None

    def held(self, reason, **options):
        status, errors, output, _ = self.members(**options)
        self.assertEqual((status, output), (1, ""), errors)
        self.assertIn(reason, errors)

    def test_lists_every_member_from_the_original_target(self):
        self.two()
        first, second = self.queue.members
        status, errors, output, group = self.members()
        self.assertEqual(status, 0, errors)
        self.assertEqual(output, f"target={self.queue.target}\n")
        self.assertEqual(group, {"target": self.queue.target, "base": first["commit"], "head": second["commit"], "members": [
            {"number": 3, "head": self.queue.pulls[3]["head"]["sha"], "commit": first["commit"], "fork": False, "requests": ["ci:backup"]},
            {"number": 4, "head": self.queue.pulls[4]["head"]["sha"], "commit": second["commit"], "fork": True,
             "requests": ["ci:backup", "ci:seal"]}]})

    def test_a_landed_predecessor_belongs_to_the_target(self):
        self.two()
        first, second = self.queue.members
        self.queue.push(TARGET_REF, first["commit"])
        self.queue.delete(first["branch"])
        status, errors, _, group = self.members()
        self.assertEqual(status, 0, errors)
        self.assertEqual((group["target"], [member["number"] for member in group["members"]]), (first["commit"], [4]))
        self.queue.push(TARGET_REF, second["commit"])
        self.held("already contains the group")

    def test_unproved_identities_hold_the_group(self):
        def moved_head(queue):
            git(queue.work, "checkout", "--quiet", "--detach", queue.pulls[3]["head"]["sha"])
            head = queue.commit({"docs/a.md": "later\n"})
            queue.push("refs/pull/3/head", head)
            return head

        def stale_head(queue):
            queue.pulls[3]["head"]["sha"] = moved_head(queue)

        def renamed(queue):
            branch = queue.members[0]["branch"]
            queue.push(branch.replace("pr-3-", "entry-3-"), queue.members[0]["commit"])
            queue.delete(branch)

        def swapped(queue):
            queue.pulls[3], queue.pulls[4] = queue.pulls[4] | {"number": 3}, queue.pulls[3] | {"number": 4}
            for number in (3, 4):
                queue.push(f"refs/pull/{number}/head", queue.pulls[number]["head"]["sha"])

        for name, reason, change in (
            ("missing member", "no single queue entry", lambda queue: queue.delete(queue.members[0]["branch"])),
            ("changed branch name", "no single queue entry", renamed),
            ("two entries for one commit", "no single queue entry", lambda queue: queue.push(
                queue.members[0]["branch"].replace("pr-3-", "pr-5-"), queue.members[0]["commit"])),
            ("replaced group", "replaced or removed", lambda queue: queue.push(queue.members[1]["branch"], queue.target)),
            ("removed group", "replaced or removed", lambda queue: queue.delete(queue.members[1]["branch"])),
            ("head differs from the API", "is moving", moved_head),
            ("new head", "does not contain PR 3", stale_head),
            ("swapped PRs", "does not contain PR 3", swapped),
            ("closed PR", "not an open PR", lambda queue: queue.pulls[4].update(state="closed")),
            ("other target", "not an open PR", lambda queue: queue.pulls[4].update(base={"ref": "release-0.7"})),
            ("deleted fork", "TypeError", lambda queue: queue.pulls[4]["head"].update(repo=None)),
            ("empty origin", "has no origin", lambda queue: queue.pulls[4]["head"].update(repo={"full_name": ""})),
            ("unknown origin", "KeyError", lambda queue: queue.pulls[4]["head"].update(repo={})),
            ("unreadable PR", "KeyError", lambda queue: queue.pulls.pop(3)),
            ("target without the first member", "not one squash commit", lambda queue: queue.push(
                TARGET_REF, queue.pulls[3]["head"]["sha"])),
        ):
            with self.subTest(name), tempfile.TemporaryDirectory() as directory:
                self.queue = Queue(Path(directory))
                self.two()
                change(self.queue)
                self.held(reason)

    def test_the_event_must_describe_the_tested_commit(self):
        self.two()
        valid = self.queue.event()
        for field, value, reason in (("base_sha", self.queue.target, "another parent"),
                                     ("base_ref", "refs/heads/release-0.7", f"for {TARGET}"),
                                     ("head_commit", valid["merge_group"]["head_commit"] | {"tree_id": "0" * 40}, "commit or tree"),
                                     ("head_commit", valid["merge_group"]["head_commit"] | {"id": "0" * 40}, "commit or tree")):
            with self.subTest(field):
                event = copy.deepcopy(valid)
                event["merge_group"][field] = value
                self.held(reason, event=event)
        self.held("tested commit", GITHUB_SHA=self.queue.target)
        self.held("tested commit", GITHUB_REF=TARGET_REF)

    def test_only_squash_commits_are_verified(self):
        self.queue.add(3, {"docs/a.md": "a3\n"})
        head = self.queue.pulls[3]["head"]["sha"]
        self.queue.members.clear()
        self.queue.tip = self.queue.target
        self.queue.enqueue(3, git(self.queue.work, "commit-tree", f"{head}^{{tree}}", "-p", self.queue.target, "-p", head, "-m", "merge"))
        self.held("not one squash commit")

    def test_a_change_during_the_check_holds_the_group(self):
        for name, reason, change in (
            ("label", "PR 3", lambda queue: queue.pulls[3]["labels"].append({"name": "ci:full-e2e"})),
            ("head", "PR 3", lambda queue: queue.push("refs/pull/3/head", queue.target)),
            ("target", f"{TARGET} moved", lambda queue: queue.push(TARGET_REF, queue.members[0]["commit"])),
            ("queue entry", "no single queue entry", lambda queue: queue.delete(queue.members[0]["branch"])),
        ):
            with self.subTest(name), tempfile.TemporaryDirectory() as directory:
                self.queue = queue = Queue(Path(directory))
                self.two()
                # PR 4 is the last one that the first check reads.
                queue.on_read = lambda path: (change(queue), setattr(queue, "on_read", lambda path: None)) if path == "pulls/4" else None
                self.held(reason)

    def test_a_second_entry_during_the_check_holds_the_group(self):
        for position in (0, 1):
            with self.subTest(position):
                self.reset()
                self.two()
                queue, member = self.queue, self.queue.members[position]
                branch = member["branch"].replace(f"pr-{member['number']}-", "pr-9-")
                queue.on_read = lambda path: queue.push(branch, member["commit"]) if path == "pulls/4" else None
                self.held(f"no single queue entry identifies commit {member['commit']}")

    def commit_paths(self, names, parent):
        """Commit a file for each name. Not every file system can hold these names."""
        blob = git(self.queue.work, "rev-parse", f"{self.queue.target}:docs/a.md")
        git(self.queue.work, "read-tree", parent)
        for name in names:
            git(self.queue.work, "update-index", "--add", "--cacheinfo", f"100644,{blob},{name}")
        commit = git(self.queue.work, "commit-tree", git(self.queue.work, "write-tree"), "-p", parent, "-m", "paths")
        git(self.queue.work, "read-tree", "HEAD")
        return commit

    def test_paths_need_not_be_utf_8(self):
        names = [os.fsdecode(name) for name in (b"docs/\xff.md", b"docs/\xfe.md", b"docs/\xc3\xa9.md")]
        self.queue.add(3, {}, head=self.commit_paths(names, self.queue.target))
        self.queue.add(4, {"docs/b.md": "b4\n"})
        self.assertEqual(self.queue.run("inspect")[::2], (0, "release=false\n"))
        with mock.patch.object(merge_group, "CHECKOUT", self.queue.checkout):
            paths = merge_group.changed_paths(self.queue.target, self.queue.members[0]["commit"])
        self.assertEqual({os.fsencode(path) for path in paths}, {os.fsencode(name) for name in names})

    def test_other_paths_do_not_hide_a_release(self):
        self.add_release()
        self.queue.pulls[7]["labels"].clear()
        reverted = self.queue.commit({MANIFEST: '{".": "0.7.1"}\n', "CHANGELOG.md": None})
        self.queue.add(8, {}, head=self.commit_paths([os.fsdecode(b"docs/\xff.md")], reverted))
        status, errors, output = self.queue.run("inspect")
        self.assertEqual((status, output), (1, ""))
        self.assertIn("must be alone", errors)

    def test_a_release_changes_only_plain_paths(self):
        # The path check reads lines, so each line of the second name looks like an approved path.
        for name in (b"website/content/\xff.md", b"CHANGELOG.md\nCHANGELOG.md"):
            with self.subTest(name):
                self.reset()
                release = self.queue.commit({MANIFEST: '{".": "0.8.0"}\n', "CHANGELOG.md": "0.8.0\n"})
                self.queue.add(7, {}, head=self.commit_paths([os.fsdecode(name)], release))
                status, errors, output = self.queue.run("inspect")
                self.assertEqual((status, output), (1, ""))
                self.assertIn("not plain text", errors)
                self.assertTrue(errors.isascii())

    def test_ordinary_groups_need_no_release_evidence(self):
        self.two()
        self.assertEqual(self.queue.run("inspect")[::2], (0, "release=false\n"))
        self.assertFalse(self.queue.release.exists())

    def test_a_path_that_already_landed_does_not_hold_an_ordinary_group(self):
        # PR 4 is based on PR 3. After the squash merge of PR 3, PR 4 still lists the path of PR 3.
        self.queue.add(3, {"docs/a.md": "a3\n"})
        landed = self.queue.tip
        self.queue.push(TARGET_REF, landed)
        self.queue.add(4, {"docs/b.md": "b4\n"}, start=self.queue.pulls[3]["head"]["sha"])
        self.assertEqual(self.queue.run("inspect")[::2], (0, "release=false\n"))

    # Release groups.

    def add_release(self, extra=None, **options):
        self.queue.add(7, {MANIFEST: '{".": "0.8.0"}\n', "CHANGELOG.md": "0.8.0\n"} | (extra or {}), labels=["release:ready"], **options)

    def readiness(self, name="qualified", observed="2026-12-20T14:30:00Z", tree=None):
        """Replace only the script that reads GitHub. It answers with one of the reports of the rehearsal."""
        queue, calls = self.queue, []
        member = queue.members[0]

        def main(arguments):
            calls.append(arguments)
            tokens.append(os.environ.get("GH_TOKEN"))
            output = Path(arguments[arguments.index("--output") + 1])
            if arguments[0] == "collect":
                self.assertFalse(output.exists(), "an earlier report must not count")
                gates = [{"name": merge_group.GATE, "url": check["html_url"]} | {
                    key: check[key] for key in ("conclusion", "started_at")} for check in queue.gates]
                output.write_text(json.dumps({"observed_at": "2026-12-20T14:18:00Z", "pull_request": {"number": 7, "checks": [
                    {"name": "DCO", "conclusion": "success"}, *queue.collected(gates)]}}))
                return 0
            pull = json.loads(Path(arguments[arguments.index("--evidence") + 1]).read_text())["pull_request"]
            self.assertEqual((pull["number"], pull["checks"][0]["name"]), (7, "DCO"))
            report = copy.deepcopy(REPORTS[name]) | {"observed_at": observed}
            report["candidate"].update(pull_request=7, head=queue.pulls[7]["head"]["sha"], base_ref=TARGET, base=queue.target,
                                       merge_tree=tree or git(queue.work, "rev-parse", f"{member['commit']}^{{tree}}"))
            # The real report selects the gate result.
            last, _, _ = real.Report.gate(types.SimpleNamespace(pull=pull | {"labels": [], "head": None}, original={},
                                                                approval=lambda: (None, None)))
            if last["conclusion"] != "success":
                report["decision"]["name"] = report["procedure"]["next"] = "check-gate"
                report["procedure"]["clear_to_merge"] = False
            output.mkdir()
            (output / "readiness.json").write_text(json.dumps(report))
            self.late(queue)
            return 0 if report["ready"] else 1

        load, tokens = merge_group.load, []

        def selected_run(head):
            tokens.append(os.environ.get("GH_TOKEN"))
            return queue.selected

        real = load("release-readiness")
        script = types.SimpleNamespace(MIGRATION_LINE="0.7.", WORKFLOW=real.WORKFLOW, read_run=real.read_run, Report=real.Report, main=main,
                                       selected_run=selected_run, calls=calls, tokens=tokens)
        patch = mock.patch.object(merge_group, "load", lambda name: script if name == "release-readiness" else load(name))
        patch.start()
        self.addCleanup(patch.stop)
        return script

    def inspect_release(self, **options):
        # GitHub qualifies the merge of the PR into main, not the commit of the queue.
        head, commit = self.queue.pulls[7]["head"]["sha"], self.queue.members[0]["commit"]
        self.merge = git(self.queue.work, "commit-tree", f"{commit}^{{tree}}", "-p", self.queue.target, "-p", head, "-m", "merge")
        self.queue.push("refs/pull/7/merge", self.merge)
        self.queue.candidates[101] = {
            "id": 101, "path": ".github/workflows/release-candidate.yml", "event": "pull_request", "status": "completed",
            "conclusion": "success", "head_sha": head, "created_at": START, "run_attempt": 2,
            "head_repository": {"full_name": merge_group.REPOSITORY}, "referenced_workflows": [{"sha": self.merge}, {"sha": self.merge}]}
        self.queue.add_gate(5, 2)
        script = self.readiness(**options)
        return self.queue.run("inspect"), script

    def decide(self, change=None, late=lambda queue: None, **options):
        """Decide about a qualified release. The changes happen before this step or directly after its report."""
        self.late = late
        self.add_release()
        (status, errors, output), script = self.inspect_release(**options)
        self.assertEqual((status, output), (0, "release=true\n"), errors)
        candidate = json.loads((self.queue.release / "candidate.json").read_text())
        self.assertEqual((candidate["version"], candidate["run"], candidate["attempt"], candidate["merge"]), ("0.8.0", 101, 2, self.merge))
        if change:
            change(self.queue)
        return self.queue.run("decide", GH_TOKEN="token", GITHUB_TOKEN="token"), script

    def reset(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.queue = Queue(Path(directory.name))

    def test_a_qualified_release_can_merge(self):
        # The evidence may carry the same second as the start of the job, because the job collects it afterwards.
        for observed in ("2026-12-20T14:30:00Z", START):
            with self.subTest(observed):
                self.reset()
                (status, errors, _), script = self.decide(observed=observed)
                self.assertEqual(status, 0, errors)
                collect, report = script.calls
                # Only the report runs without the token. The inspection was the first caller.
                self.assertEqual(script.tokens, [None, "token", None, "token"])
                self.assertNotIn("--migration-run", collect)
                self.assertEqual(report[report.index("--base") + 1], self.queue.target)
                self.assertEqual(report[report.index("--docs-base") + 1], self.queue.target)

    def test_a_release_with_open_evidence_is_held(self):
        for name in sorted(REPORTS.keys() - {"qualified"}):
            with self.subTest(name):
                self.reset()
                self.assertEqual(self.decide(name=name)[0][0], 1)

    def test_stale_or_foreign_release_evidence_is_held(self):
        def replaced(queue):
            queue.members.clear()
            queue.tip = queue.target
            queue.add(7, {MANIFEST: '{".": "0.8.0"}\n', "CHANGELOG.md": "other\n"})

        for name, reason, change, options in (
            ("older than the job", "not ready", None, {"observed": "2026-12-20T14:14:59Z"}),
            ("other tree", "not ready", None, {"tree": "1" * 40}),
            ("another candidate", "changed since its inspection", replaced, {}),
            ("target moved", "not one squash commit", lambda queue: queue.push(TARGET_REF, queue.pulls[7]["head"]["sha"]), {}),
        ):
            with self.subTest(name):
                self.reset()
                (status, errors, _), _ = self.decide(change, **options)
                self.assertEqual(status, 1)
                self.assertIn(reason, errors)

    def test_a_qualification_that_changes_during_the_report_is_held(self):
        def update(**values):
            return lambda queue: queue.candidates[101].update(values)

        def superseded(queue):
            queue.candidates[102], queue.selected = queue.candidates[101] | {"id": 102}, 102

        incomplete, changed = "not a completed and successful qualification", "the qualification changed"
        for name, reason, late in (
            ("new attempt", changed, update(run_attempt=3)),
            ("rerun in progress", incomplete, update(run_attempt=3, status="in_progress", conclusion=None)),
            ("failed rerun", incomplete, update(run_attempt=3, conclusion="failure")),
            ("superseded", changed, superseded),
            ("no selected run", "no qualification run", lambda queue: setattr(queue, "selected", None)),
            ("other merge", changed, update(referenced_workflows=[{"sha": "1" * 40}])),
            ("two merges", "does not name one", update(referenced_workflows=[{"sha": "1" * 40}, {"sha": "2" * 40}])),
            ("other workflow", incomplete, update(path=".github/workflows/ci.yml")),
            ("other head", incomplete, update(head_sha="1" * 40)),
            ("other repository", incomplete, update(head_repository={"full_name": "fork/repo"})),
        ):
            with self.subTest(name):
                self.reset()
                (status, errors, _), _ = self.decide(late=late)
                self.assertEqual(status, 1)
                self.assertIn(reason, errors)

    def test_the_pr_gate_must_be_current_and_belong_to_the_pr(self):
        later = "2026-12-20T14:20:00Z"

        def run(**values):
            return lambda queue: queue.gate_runs[2].update(values)

        def listed(change):
            return lambda queue: setattr(queue, "listing", change)

        def named(change, **values):
            """Change the PR that a run names. Other runs of PR 7 do not exist."""
            return lambda queue: queue.gate_runs[2].update(pull_requests=change(queue.gate_runs[2]["pull_requests"][0] | values))

        def foreign(conclusion="success", **options):
            """Add a run of PR 8 on the same head."""
            return lambda queue: queue.add_gate(6, 3, conclusion=conclusion, pull=8, **options)

        def failed_first(queue):
            queue.gates[0].update(conclusion="failure")
            queue.gate_runs[2].update(conclusion="failure")

        def one(pull):
            return [pull]

        other = {"number": 8, "url": f"https://api.github.com/repos/{merge_group.REPOSITORY}/pulls/8"}

        for name, reason, change in (
            ("other workflow", "does not come from the PR gate", run(path=".github/workflows/ci.yml")),
            ("other event", "does not come from the PR gate", run(event="pull_request")),
            ("failed run with a passed check", "check is success and its run is failure", run(conclusion="failure")),
            ("conflicting records of a run", "repeats an entry", listed(
                lambda runs: [runs[0] | {"run_attempt": 2, "conclusion": "failure"}, *runs])),
            ("conflicting records of a check", "repeats an entry", lambda queue: queue.gates.insert(
                0, queue.gates[0] | {"conclusion": "failure"})),
            ("newer failure without a check", "disagree", lambda queue: queue.add_gate(
                6, 3, conclusion="failure", started=later, job=False)),
            ("newer cancelled run", "does not belong to the last run", lambda queue: queue.add_gate(
                6, 3, conclusion="cancelled", started=later, job=False)),
            ("check of an unlisted run", "disagree", lambda queue: (
                queue.add_gate(6, 3, started=later), listed(lambda runs: runs[:1])(queue))),
            ("newer attempt only in the list", "two states", listed(lambda runs: [runs[0] | {"run_attempt": 2}])),
            ("newer attempt not in the list", "two states", lambda queue: (
                queue.add_gate(6, 2, 2, started=later), listed(lambda runs: [runs[0] | {"run_attempt": 1}])(queue))),
            ("other result in the list", "two states", listed(lambda runs: [runs[0] | {"conclusion": "failure"}])),
            ("other app", "does not come from the PR gate", lambda queue: queue.gates[0].update(app={"id": 1})),
            ("no PR", "does not name one PR", run(pull_requests=[])),
            ("two PRs", "does not name one PR", named(lambda pull: [pull, pull | other])),
            ("other number", "contradicts", named(one, number=8)),
            ("other address", "contradicts", named(one, url=other["url"])),
            ("other repository", "contradicts", named(one, url="https://api.github.com/repos/fork/repo/pulls/7")),
            ("PR for another branch", "contradicts", named(one, base={"ref": "release-0.7"})),
            ("PR with another head", "contradicts", named(one, head={"sha": "1" * 40})),
            ("only another PR", "no result for PR 7", named(one, **other)),
            ("another PR only in the list", "two states", listed(
                lambda runs: [runs[0] | {"pull_requests": [runs[0]["pull_requests"][0] | other]}])),
            ("another PR passes after a failure", "check is failure", lambda queue: (
                failed_first(queue), foreign(started=later)(queue))),
            ("another PR passes and this one has no check", "no result for PR 7", lambda queue: (
                queue.gate_runs[2].update(conclusion="cancelled"), queue.gates.clear(), foreign(started=later)(queue))),
            ("another PR lacks its check", "disagree", foreign(job=False)),
            ("failed", "check is failure and its run is failure", lambda queue: queue.add_gate(
                6, 3, conclusion="failure", started=later)),
            ("failed rerun", "check is failure and its run is failure", lambda queue: queue.add_gate(
                6, 2, 2, conclusion="failure", started=later)),
            ("queued rerun", "is not complete", lambda queue: queue.add_gate(6, 2, 2, None, "queued", later)),
            ("rerun without a job", "is not complete", lambda queue: queue.add_gate(6, 2, 2, None, "queued", job=False)),
            ("waiting run", "is not complete", lambda queue: queue.add_gate(6, 3, 1, None, "pending", job=False)),
            ("running check", "is not complete", lambda queue: queue.gates[0].update(status="in_progress", conclusion=None)),
            ("job of an earlier attempt", "current attempt", run(run_attempt=2)),
            ("job of another run", "current attempt", lambda queue: queue.jobs[5].update(run_id=9)),
            ("no check", "empty", lambda queue: queue.gates.clear()),
        ):
            with self.subTest(name):
                self.reset()
                (status, errors, _), _ = self.decide(late=change)
                self.assertEqual(status, 1)
                self.assertIn(reason, errors)

        for name, change in (
            ("earlier failure of another PR", foreign("failure", started="2026-12-20T14:10:00Z")),
            ("later failure of another PR", foreign("failure", started=later)),
            ("later success of another PR", foreign(started=later)),
            ("another PR completes between the requests", lambda queue: (
                foreign(started=later)(queue), listed(lambda runs: [runs[0], runs[1] | {
                    "status": "in_progress", "conclusion": None}])(queue))),
            ("cancelled run of another PR", foreign("cancelled", started=later, job=False)),
            ("new run", lambda queue: (failed_first(queue), queue.add_gate(6, 3, started=later))),
            ("new attempt", lambda queue: (failed_first(queue), queue.add_gate(6, 2, 2, started=later))),
            ("cancelled while it waited", lambda queue: (
                queue.add_gate(6, 3, conclusion="cancelled", job=False), queue.add_gate(7, 4, started=later))),
        ):
            with self.subTest(name):
                self.reset()
                (status, errors, _), _ = self.decide(late=change)
                self.assertEqual(status, 0, errors)

    def test_the_report_uses_the_pr_gate_of_the_release(self):
        earlier, later = "2026-12-20T14:10:00Z", "2026-12-20T14:20:00Z"

        def add(*gates, collected=lambda checks: checks):
            """Add PR gate runs before the collection. The evidence can show only some of the checks."""
            def change(queue):
                for number, (conclusion, started, options) in enumerate(gates, 6):
                    queue.add_gate(number, number, conclusion=conclusion, started=started, **options)
                queue.collected = collected
            return change

        other, unknown, newer = {"pull": 8}, "the evidence and the PR gate history disagree", "lacks a newer PR gate result"
        for name, reason, change in (
            ("earlier failure of another PR", None, add(("failure", earlier, other))),
            ("later failure of another PR", None, add(("failure", later, other))),
            ("only the failure of another PR is in the evidence", None, add(
                ("failure", later, other), collected=lambda checks: checks[1:])),
            ("failure of this PR, then a success", None, add(("failure", earlier, {}))),
            ("later failure of this PR", "check is failure", add(("failure", later, {}))),
            ("later failure of this PR that the evidence lacks", "check is failure", add(
                ("failure", later, {}), collected=lambda checks: checks[:1])),
            ("failure of this PR, then a success of another PR", "check is failure", add(
                ("failure", later, {}), ("success", "2026-12-20T14:25:00Z", other))),
            ("waiting run of this PR", "is not complete", add((None, later, {"status": "pending", "job": False}))),
            ("run without a PR", "does not name one PR", lambda queue: (
                queue.add_gate(6, 3, started=later), queue.gate_runs[3].update(pull_requests=[]))),
            ("result that the history lacks", unknown, add(collected=lambda checks: [
                *checks, checks[0] | {"conclusion": "failure", "url": "https://github.com/o/r/actions/runs/9/job/9"}])),
            ("other result of the same check", unknown, add(collected=lambda checks: [checks[0] | {"conclusion": "failure"}])),
            ("check that was still running", unknown, add(collected=lambda checks: [checks[0] | {"conclusion": None}])),
            ("later success that the evidence lacks", newer, add(("success", later, {}), collected=lambda checks: checks[:1])),
            ("later result of another PR that the evidence lacks", newer, add(
                ("failure", later, other), collected=lambda checks: checks[:1])),
            ("no result in the evidence", unknown, add(collected=lambda checks: [])),
        ):
            with self.subTest(name):
                self.reset()
                (status, errors, _), script = self.decide(change)
                self.assertEqual(status, 1 if reason else 0, errors)
                self.assertIn(reason or "", errors)
                # Without a verified gate result, no report exists.
                self.assertEqual([call[0] for call in script.calls], ["collect"] if reason else ["collect", "report"])

    def test_an_incomplete_gate_of_another_pr_does_not_count(self):
        later, only = "2026-12-20T14:20:00Z", {"collected": lambda checks: checks[1:]}
        unknown, newer = "the evidence and the PR gate history disagree", "lacks a newer PR gate result"

        def add(status, started=later, collected=lambda checks: checks, then=lambda queue: None, **options):
            def change(queue):
                queue.add_gate(6, 3, conclusion=None, status=status, started=started, pull=8, **options)
                queue.collected = collected
                then(queue)
            return change

        def finished(queue):
            queue.gates[1].update(status="completed", conclusion="failure", started_at=later)
            queue.gate_runs[3].update(status="completed", conclusion="failure")

        def finish(checks):
            """The evidence still shows the check of PR 8 as it was at the collection."""
            finished(self.queue)
            return checks[1:]

        def unnamed(queue):
            queue.gate_runs[3].update(pull_requests=[])

        for name, change in (
            ("queued", add("queued", None)), ("queued with a start time", add("queued")), ("running", add("in_progress")),
            ("waiting without a check", add("pending", job=False)),
        ):
            for when, options in (("before", {"change": change}), ("after", {"late": change})):
                with self.subTest(name, when=when):
                    self.reset()
                    (status, errors, _), _ = self.decide(**options)
                    self.assertEqual(status, 0, errors)
        for name, reason, change in (
            ("only the queued check is in the evidence", None, add("queued", None, **only)),
            ("only the running check is in the evidence", None, add("in_progress", **only)),
            ("finished since the collection", None, add("in_progress", collected=finish)),
            ("queued at the collection and finished since", None, add("queued", None, collected=finish)),
            ("unseen success of this PR", newer, add("queued", None, collected=lambda checks: checks[1:2],
                then=lambda queue: queue.add_gate(7, 4, started=later))),
            ("finished only in the evidence", unknown, add("in_progress", collected=lambda checks: [
                checks[0], checks[1] | {"conclusion": "success"}])),
            ("failure of this PR", "check is failure", add("queued", None, then=lambda queue: queue.add_gate(
                7, 4, conclusion="failure", started=later))),
            ("no result of this PR", "no result for PR 7", add("in_progress", then=lambda queue: (
                queue.gates.pop(0), queue.gate_runs.pop(2)))),
            ("no PR", "does not name one PR", add("queued", None, then=unnamed)),
        ):
            with self.subTest(name):
                self.reset()
                (status, errors, _), _ = self.decide(change)
                self.assertEqual(status, 1 if reason else 0, errors)
                self.assertIn(reason or "", errors)

    def long_history(self, total, **own):
        """Give the head of PR 7 a history whose last page ends with the only run of this PR, as the oldest entry."""
        self.reset()
        self.add_release()
        for number in range(1000, 999 + total):
            self.queue.add_gate(number, number, pull=8, started="2026-12-20T14:20:00Z")
        self.queue.add_gate(5, 2, **own)

    def pr_gate(self):
        with mock.patch.object(merge_group, "get", self.queue.get):
            return merge_group.pr_gate(7, self.queue.pulls[7]["head"]["sha"])

    def test_reads_every_page_of_the_pr_gate_history(self):
        for total in (99, 100, 101, 200, 201):
            with self.subTest(total):
                self.long_history(total)
                current, known, foreign = self.pr_gate()
                self.assertEqual((current["url"], len(known), len(foreign)), (self.queue.gates[-1]["html_url"], total, total - 1))
        self.long_history(101, conclusion="failure")
        with self.assertRaisesRegex(merge_group.Held, "check is failure"):
            self.pr_gate()

    def test_a_release_with_a_long_history_can_merge(self):
        def fill(queue):
            for number in range(1000, 1100):
                queue.add_gate(number, number, pull=8, started="2026-12-20T14:16:00Z")

        for when, options in (("before", {"change": fill}), ("after", {"late": fill})):
            with self.subTest(when):
                self.reset()
                (status, errors, _), _ = self.decide(**options)
                self.assertEqual(status, 0, errors)

    def test_a_corrupt_page_holds_the_release(self):
        self.long_history(101)
        incomplete, length = "incomplete or changed", "empty or reaches"
        for key in ("check_runs", "workflow_runs"):
            entries = self.queue.gates if key == "check_runs" else list(self.queue.gate_runs.values())
            for name, reason, page, change in (
                ("larger total on the second page", incomplete, 2, {"total_count": 102}),
                ("smaller total on the second page", incomplete, 2, {"total_count": 100}),
                ("empty second page", incomplete, 2, {key: []}),
                ("too many entries", incomplete, 2, {key: entries[99:]}),
                ("short first page", incomplete, 1, {key: entries[:99]}),
                ("repeated entry", "repeats an entry", 2, {key: entries[:1]}),
                ("total without its entry", incomplete, 1, {"total_count": 102}),
                ("total that hides the second page", "disagree", 1, {"total_count": 100}),
                ("no entries", length, 1, {"total_count": 0, key: []}),
                ("full list", length, 1, {"total_count": 1000}),
                ("longer list", length, 1, {"total_count": 1001}),
                ("total that is no number", length, 1, {"total_count": "101"}),
            ):
                with self.subTest(name, key=key):
                    self.queue.paged = lambda found, number, reply: reply | (change if (found, number) == (key, page) else {})
                    with self.assertRaisesRegex(merge_group.Held, reason):
                        self.pr_gate()

    def test_a_second_entry_for_the_release_is_held(self):
        (status, errors, _), _ = self.decide(late=lambda queue: queue.push(
            queue.members[0]["branch"].replace("pr-7-", "pr-9-"), queue.members[0]["commit"]))
        self.assertEqual(status, 1)
        self.assertIn("no single queue entry", errors)

    def test_each_attempt_collects_its_own_evidence(self):
        self.assertEqual(self.decide()[0][0], 0)
        # The files of the first attempt remain only if both attempts share a directory. The next attempt refuses them.
        self.queue.attempt = 2
        with self.assertRaisesRegex(AssertionError, "earlier report"):
            self.queue.run("decide")
        # The run record of another attempt cannot supply the start time.
        self.assertEqual(self.queue.run("decide", GITHUB_RUN_ATTEMPT="1")[0], 1)

    def test_a_release_must_be_alone_and_unchanged(self):
        def with_ordinary(queue):
            self.add_release()
            queue.add(8, {"docs/a.md": "a8\n"})

        def reverted(queue):
            self.add_release()
            queue.pulls[7]["labels"].clear()
            queue.add(8, {MANIFEST: '{".": "0.7.1"}\n', "CHANGELOG.md": None}, start=queue.pulls[7]["head"]["sha"])

        for name, reason, change in (
            ("ordinary PR", "must be alone", with_ordinary),
            ("reverted release", "must be alone", reverted),
            ("fork", "comes from fork/repo", lambda queue: self.add_release(fork=True)),
            ("code change", "check-release-pr-files.sh", lambda queue: self.add_release({"cmd/main.go": "package main\n"})),
        ):
            with self.subTest(name):
                self.reset()
                change(self.queue)
                status, errors, output = self.queue.run("inspect")
                self.assertEqual((status, output), (1, ""), errors)
                self.assertIn(reason, errors)

    def test_release_scripts_must_come_from_the_target(self):
        self.add_release()
        git(self.queue.checkout, "checkout", "--quiet", "--detach", "HEAD")
        git(self.queue.checkout, "commit", "--quiet", "--allow-empty", "-m", "other")
        status, errors, _ = self.queue.run("inspect")
        self.assertEqual(status, 1)
        self.assertIn("trusted checkout", errors)

    def test_the_migration_line_uses_a_nightly_run_of_the_qualified_commit(self):
        for runs, found in (([{"id": 55}], True), ([], False)):
            with self.subTest(found):
                self.reset()
                self.queue.nightly = runs
                self.queue.add(7, {MANIFEST: '{".": "0.7.2"}\n', "CHANGELOG.md": "0.7.2\n"})
                (status, errors, _), script = self.inspect_release()
                self.assertEqual(status, 0, errors)
                self.queue.run("decide")
                self.assertEqual("--migration-run" in script.calls[0], found)

    def test_preparation_refuses_a_token(self):
        for name in ("GH_TOKEN", "GITHUB_TOKEN"):
            status, errors, _ = Queue.run(self.with_member(), "prepare", **{name: "none"})
            self.assertEqual(status, 1)
            self.assertIn("must not receive a token", errors)

    def with_member(self):
        self.reset()
        self.queue.add(3, {"docs/a.md": "a3\n"})
        return self.queue


if __name__ == "__main__":
    unittest.main()
