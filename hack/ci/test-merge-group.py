#!/usr/bin/env python3
"""Test the merge group checks with local Git repositories, recorded API answers and no network."""

import contextlib
import copy
import importlib.util
import io
import json
import os
from pathlib import Path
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


def git(repo, *args):
    return subprocess.run(["git", "-C", str(repo), "-c", "maintenance.auto=false", *args], check=True, capture_output=True,
                          text=True).stdout.strip()


class Queue:
    """A repository with a merge queue. Every PR starts at the first commit of main."""

    def __init__(self, root):
        self.origin, self.work, self.checkout, self.output = root / "origin", root / "work", root / "checkout", root / "output"
        self.release = root / "release"
        git(root, "init", "--quiet", "--bare", "-b", "main", str(self.origin))
        git(self.origin, "config", "uploadpack.allowAnySHA1InWant", "true")
        git(root, "init", "--quiet", "-b", "main", str(self.work))
        self.target = self.commit({MANIFEST: '{".": "0.7.1"}\n', "docs/a.md": "a\n", "docs/b.md": "b\n"})
        self.push("refs/heads/main", self.target)
        git(root, "clone", "--quiet", str(self.origin), str(self.checkout))
        self.pulls, self.members, self.tip = {}, [], self.target
        self.gate = {"id": 5, "app": {"id": 15368}, "details_url": "https://github.com/o/r/actions/runs/2/job/5",
                     "started_at": START, "conclusion": "success"}
        self.gate_run = {"path": merge_group.PR_GATE_WORKFLOW, "event": "pull_request_target"}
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

    def add(self, number, files, fork=False, labels=(), start=None):
        """Open a PR and append the squash commit that the queue creates for it."""
        git(self.work, "checkout", "--quiet", "--detach", start or self.target)
        head = self.commit(files, f"pr {number}")
        self.push(f"refs/pull/{number}/head", head)
        self.pulls[number] = {"number": number, "state": "open", "base": {"ref": "main"}, "labels": [{"name": label} for label in labels],
                              "head": {"sha": head, "repo": {"full_name": "fork/repo" if fork else merge_group.REPOSITORY}}}
        tree = git(self.work, "merge-tree", "--write-tree", self.tip, head)
        self.enqueue(number, git(self.work, "commit-tree", tree, "-p", self.tip, "-m", f"squash (#{number})"))

    def enqueue(self, number, commit, parent=None):
        parent = parent or self.tip
        branch = f"refs/heads/gh-readonly-queue/main/pr-{number}-{parent}"
        self.push(branch, commit)
        self.members.append({"number": number, "commit": commit, "parent": parent, "branch": branch})
        self.tip = commit

    def event(self):
        last = self.members[-1]
        return {"action": "checks_requested", "repository": {"full_name": merge_group.REPOSITORY}, "merge_group": {
            "base_ref": "refs/heads/main", "base_sha": last["parent"], "head_ref": last["branch"], "head_sha": last["commit"],
            "head_commit": {"id": last["commit"], "tree_id": git(self.work, "rev-parse", f"{last['commit']}^{{tree}}")}}}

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
            return {"check_runs": [self.gate]}
        if path == "actions/runs/2":
            return {"head_sha": self.pulls[7]["head"]["sha"]} | self.gate_run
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
        self.queue.push("refs/heads/main", first["commit"])
        self.queue.delete(first["branch"])
        status, errors, _, group = self.members()
        self.assertEqual(status, 0, errors)
        self.assertEqual((group["target"], [member["number"] for member in group["members"]]), (first["commit"], [4]))
        self.queue.push("refs/heads/main", second["commit"])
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
                "refs/heads/main", queue.pulls[3]["head"]["sha"])),
        ):
            with self.subTest(name), tempfile.TemporaryDirectory() as directory:
                self.queue = Queue(Path(directory))
                self.two()
                change(self.queue)
                self.held(reason)

    def test_the_event_must_describe_the_tested_commit(self):
        self.two()
        valid = self.queue.event()
        for field, value, reason in (("base_sha", self.queue.target, "another parent"), ("base_ref", "refs/heads/release-0.7", "for main"),
                                     ("head_commit", valid["merge_group"]["head_commit"] | {"tree_id": "0" * 40}, "commit or tree"),
                                     ("head_commit", valid["merge_group"]["head_commit"] | {"id": "0" * 40}, "commit or tree")):
            with self.subTest(field):
                event = copy.deepcopy(valid)
                event["merge_group"][field] = value
                self.held(reason, event=event)
        self.held("tested commit", GITHUB_SHA=self.queue.target)
        self.held("tested commit", GITHUB_REF="refs/heads/main")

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
            ("target", "main moved", lambda queue: queue.push("refs/heads/main", queue.members[0]["commit"])),
            ("queue entry", "PR 3", lambda queue: queue.delete(queue.members[0]["branch"])),
        ):
            with self.subTest(name), tempfile.TemporaryDirectory() as directory:
                self.queue = queue = Queue(Path(directory))
                self.two()
                # PR 4 is the last one that the first check reads.
                queue.on_read = lambda path: (change(queue), setattr(queue, "on_read", lambda path: None)) if path == "pulls/4" else None
                self.held(f"{reason}")

    def test_ordinary_groups_need_no_release_evidence(self):
        self.two()
        self.assertEqual(self.queue.run("inspect")[::2], (0, "release=false\n"))
        self.assertFalse(self.queue.release.exists())

    def test_a_path_that_already_landed_does_not_hold_an_ordinary_group(self):
        # PR 4 is based on PR 3. After the squash merge of PR 3, PR 4 still lists the path of PR 3.
        self.queue.add(3, {"docs/a.md": "a3\n"})
        landed = self.queue.tip
        self.queue.push("refs/heads/main", landed)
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
            output = Path(arguments[arguments.index("--output") + 1])
            if arguments[0] == "collect":
                self.assertFalse(output.exists(), "an earlier report must not count")
                output.write_text("{}")
                return 0
            report = copy.deepcopy(REPORTS[name]) | {"observed_at": observed}
            report["candidate"].update(pull_request=7, head=queue.pulls[7]["head"]["sha"], base_ref="main", base=queue.target,
                                       merge_tree=tree or git(queue.work, "rev-parse", f"{member['commit']}^{{tree}}"))
            output.mkdir()
            (output / "readiness.json").write_text(json.dumps(report))
            return 0 if report["ready"] else 1

        script = types.SimpleNamespace(MIGRATION_LINE="0.7.", main=main, selected_run=lambda head: 101, calls=calls,
                                       read_run=lambda run: {"merge_commits": [self.merge], "attempt": 2})
        load = merge_group.load
        patch = mock.patch.object(merge_group, "load", lambda name: script if name == "release-readiness" else load(name))
        patch.start()
        self.addCleanup(patch.stop)
        return script

    def inspect_release(self, **options):
        # GitHub qualifies the merge of the PR into main, not the commit of the queue.
        head, commit = self.queue.pulls[7]["head"]["sha"], self.queue.members[0]["commit"]
        self.merge = git(self.queue.work, "commit-tree", f"{commit}^{{tree}}", "-p", self.queue.target, "-p", head, "-m", "merge")
        self.queue.push("refs/pull/7/merge", self.merge)
        script = self.readiness(**options)
        real, original = subprocess.run, self.queue.get
        self.queue.get = lambda path: {} if path == "actions/runs/101" else original(path)
        status = self.queue.run("inspect")
        self.assertIs(subprocess.run, real)
        return status, script

    def decide(self, change=None, **options):
        self.add_release()
        (status, errors, output), script = self.inspect_release(**options)
        self.assertEqual((status, output), (0, "release=true\n"), errors)
        candidate = json.loads((self.queue.release / "candidate.json").read_text())
        self.assertEqual((candidate["version"], candidate["run"], candidate["attempt"], candidate["merge"]), ("0.8.0", 101, 2, self.merge))
        if change:
            change(self.queue)
        return self.queue.run("decide"), script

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
                self.assertNotIn("--migration-run", collect)
                self.assertEqual(report[report.index("--base") + 1], self.queue.target)
                self.assertEqual(report[report.index("--docs-base") + 1], self.queue.target)

    def test_a_release_with_open_evidence_is_held(self):
        for name in sorted(REPORTS.keys() - {"qualified"}):
            with self.subTest(name):
                self.reset()
                self.assertEqual(self.decide(name=name)[0][0], 1)

    def test_stale_or_foreign_release_evidence_is_held(self):
        def other_gate(queue):
            queue.gate_run = queue.gate_run | {"path": ".github/workflows/ci.yml", "event": "pull_request"}

        def replaced(queue):
            queue.members.clear()
            queue.tip = queue.target
            queue.add(7, {MANIFEST: '{".": "0.8.0"}\n', "CHANGELOG.md": "other\n"})

        for name, reason, change, options in (
            ("older than the job", "not ready", None, {"observed": "2026-12-20T14:14:59Z"}),
            ("other tree", "not ready", None, {"tree": "1" * 40}),
            ("gate of another workflow", "does not come from the PR gate", other_gate, {}),
            ("gate of another app", "does not come from the PR gate", lambda queue: queue.gate.update(app={"id": 1}), {}),
            ("failed gate", "last PR gate result", lambda queue: queue.gate.update(conclusion="failure"), {}),
            ("another candidate", "changed since its inspection", replaced, {}),
            ("target moved", "not one squash commit", lambda queue: queue.push("refs/heads/main", queue.pulls[7]["head"]["sha"]), {}),
        ):
            with self.subTest(name):
                self.reset()
                (status, errors, _), _ = self.decide(change, **options)
                self.assertEqual(status, 1)
                self.assertIn(reason, errors)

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
