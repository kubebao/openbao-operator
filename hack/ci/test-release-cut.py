#!/usr/bin/env python3
"""Rehearse the cut offline: the merge group rule, and the tag and recovery scripts in dry-run mode on local repositories."""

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
import unittest

sys.dont_write_bytecode = True
ROOT = Path(__file__).resolve().parents[2]
DATA = json.loads((ROOT / "hack/ci/testdata/release-group/cases.json").read_text())
# A caller such as a Git hook can set GIT_DIR or GIT_INDEX_FILE. The fixtures must not write to that repository.
LOCATION = subprocess.run(["git", "rev-parse", "--local-env-vars"], check=True, capture_output=True, text=True).stdout.split()
ENV = {**{key: value for key, value in os.environ.items() if key not in LOCATION},
       "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1", "GIT_AUTHOR_NAME": "Test",
       "GIT_AUTHOR_EMAIL": "test@example.com", "GIT_COMMITTER_NAME": "Test", "GIT_COMMITTER_EMAIL": "test@example.com"}

spec = importlib.util.spec_from_file_location("release_group", ROOT / "hack/ci/release-group.py")
release_group = importlib.util.module_from_spec(spec)
spec.loader.exec_module(release_group)

# Serve one PR, one qualified run and one release. Refuse every command that is not a read.
GH = f"""#!{sys.executable}
import json, os, sys
args, state = sys.argv[1:], json.loads(os.environ["STATE"])
path = next((arg for arg in args if arg.startswith("repos/")), "").removeprefix(f"repos/{{os.environ['REPO']}}/")
head, merge = state["head"], state["merge"]
if args[:2] == ["pr", "list"]:
    print(json.dumps([{{"number": 7, "title": state["title"], "url": "u"}}]))
elif args[:2] == ["pr", "view"]:
    print(json.dumps({{"number": 7, "state": "MERGED", "body": "notes", "mergeCommit": {{"oid": merge}}}}))
elif args[:2] == ["release", "view"] and state["release"]:
    print(json.dumps({{"tagName": args[2], "name": args[2], "isDraft": state["release"] == "draft", "isPrerelease": "-" in args[2]}}))
elif args[:2] == ["release", "view"]:
    sys.exit(1)
elif "--method" in args or args[0] != "api":
    sys.exit(f"unexpected write: {{args}}")
elif path == f"commits/{{merge}}/pulls":
    print(json.dumps([{{"number": 7, "merged_at": "t", "merge_commit_sha": merge}}]))
elif path == "pulls/7":
    print(json.dumps({{"head": {{"sha": head, "repo": {{"full_name": os.environ["REPO"]}}}}}}))
elif path.startswith("actions/workflows/"):
    print(json.dumps({{"workflow_runs": [{{"id": 101, "path": ".github/workflows/release-candidate.yml", "head_sha": head,
        "event": "pull_request", "conclusion": "success", "head_repository": {{"full_name": os.environ["REPO"]}}}}]}}))
elif "/jobs?" in path:
    print(json.dumps({{"jobs": [{{"name": "Qualified Release Candidate", "conclusion": "success"}}]}}))
elif path.endswith("/approvals"):
    print(json.dumps([{{"state": "approved", "user": {{"login": "dc-tec", "type": "User"}},
                       "environments": [{{"name": "release-candidate"}}]}}]))
else:
    sys.exit(f"unexpected request: {{args}}")
"""


def git(repo, *args):
    return subprocess.run(["git", "-C", str(repo), *args], check=True, capture_output=True, text=True, env=ENV).stdout.strip()


class Groups(unittest.TestCase):
    def test_examples(self):
        for case in DATA["cases"]:
            with self.subTest(case["name"]):
                report = DATA["reports"][case["report"]] if case["report"] else None
                decision = release_group.decide(DATA["groups"][case["group"]], report)
                self.assertEqual((decision["releases"], decision["active"]["allowed"], decision["proposed"]["allowed"]),
                                 (case["releases"], case["active"], case["proposed"]), decision)
                self.assertEqual(decision["procedure"] and decision["procedure"]["clear_to_merge"], case["clear_to_merge"], decision)
                self.assertTrue(decision["active"]["simulation"] and decision["proposed"]["simulation"])
                self.assertEqual(bool(decision["problems"]), bool(case["problem"]), decision)
                self.assertIn(case["problem"] or "", " ".join(decision["problems"]))

    def test_missing_fields_reject_the_group(self):
        def fields(value, path=()):
            for key, item in value.items() if isinstance(value, dict) else enumerate(value):
                if isinstance(value, dict):
                    yield *path, key
                if isinstance(item, (dict, list)):
                    yield from fields(item, (*path, key))

        records = {"group": DATA["groups"]["release"], "report": DATA["reports"]["qualified"]}
        ordinary = {"group": DATA["groups"]["ordinary"], "report": None}
        for original, path in [(records, path) for path in fields(records)] + [(ordinary, path) for path in fields(ordinary)]:
            if len(path) == 1:
                continue
            with self.subTest(path, ordinary=original is ordinary):
                changed = copy.deepcopy(original)
                record = changed
                for key in path[:-1]:
                    record = record[key]
                del record[path[-1]]
                decision = release_group.decide(changed["group"], changed["report"])
                self.assertFalse(decision["active"]["allowed"] or decision["proposed"]["allowed"], decision)

    def test_inconsistent_records_reject_the_group(self):
        rules = {name: {"simulation": True, "eligible": True, "missing": []} for name in release_group.RULES}
        for name, record, change in (
                ("no repository", "members", {"head_repository": None}), ("empty repository", "members", {"head_repository": ""}),
                ("no number", "members", {"number": None}), ("repeated file", "members", {"files": [release_group.MANIFEST] * 2}),
                ("repeated path", "commits", {"paths": [*DATA["groups"]["release"]["commits"][0]["paths"], release_group.MANIFEST]}),
                ("number of another type", "commits", {"pull_request": 1002.0}),
                ("paths are null", "commits", {"paths": None}), ("empty commit", "commits", {"sha": ""}),
                ("report number of another type", "report", {"candidate": {**DATA["reports"]["qualified"]["candidate"], "pull_request": 1002.0}}),
                ("not ready", "report", {"ready": False, "blocking": ["qualification"]}), ("ready is null", "report", {"ready": None}),
                ("ready with a blocker", "report", {"blocking": ["qualification"]}), ("blocking is null", "report", {"blocking": None}),
                ("missing is null", "report", {"cut_rules": {**rules, "active": {**rules["active"], "missing": None}}}),
                ("eligible is text", "report", {"cut_rules": {**rules, "active": {**rules["active"], "eligible": "true"}}}),
                ("eligible with a gap", "report", {"cut_rules": {**rules, "proposed": {**rules["proposed"], "missing": ["x"]}}}),
                ("not eligible without a gap", "report", {"cut_rules": {**rules, "active": {**rules["active"], "eligible": False}}}),
                ("not a simulation", "report", {"cut_rules": {**rules, "active": {**rules["active"], "simulation": False}}}),
                ("clear without the merge step", "report", {"procedure": {"clear_to_merge": True, "next": "cut"}}),
                ("merge step without clearance", "report", {"procedure": {"clear_to_merge": False, "next": "merge"}}),
                ("stale approval with a merge procedure", "report", {"decision": {"name": "cut"}}),
                ("clear is text", "report", {"procedure": {"clear_to_merge": "true", "next": "merge"}}),
                ("clear against the active rule", "report", {"cut_rules": {**rules, "active": {**rules["active"], "eligible": False, "missing": ["x"]}}})):
            with self.subTest(name):
                group, report = copy.deepcopy((DATA["groups"]["release"], DATA["reports"]["qualified"]))
                (report if record == "report" else group[record][0]).update(change)
                decision = release_group.decide(group, report)
                self.assertTrue(decision["problems"])
                self.assertFalse(decision["active"]["allowed"] or decision["proposed"]["allowed"], decision)
        # An ordinary group needs no report, but it must also name each head repository.
        group = copy.deepcopy(DATA["groups"]["ordinary"])
        group["members"][1]["head_repository"] = None
        self.assertFalse(release_group.decide(group)["active"]["allowed"])

    def test_time_of_the_group_needs_a_time_zone(self):
        for formed in ("", None, "2026-12-20", "2026-12-20T14:15:00"):
            with self.subTest(formed):
                self.assertFalse(release_group.decide(DATA["groups"]["ordinary"] | {"formed_at": formed})["active"]["allowed"])

    def test_target_branch_needs_a_name(self):
        for ref in ("", " ", None):
            with self.subTest(ref):
                group = copy.deepcopy(DATA["groups"]["ordinary"])
                for record in (group["target"], *group["members"]):
                    record["ref" if record is group["target"] else "base_ref"] = ref
                self.assertFalse(release_group.decide(group)["active"]["allowed"])

    def test_paths_and_trees_must_agree(self):
        """The first PR changes docs/one.md. A later commit may omit only a path that the group already changed."""
        one, two, same, new = "docs/one.md", "docs/two.md", "6" * 40, "7" * 40
        for name, first, files, paths, tree, allowed in (
                ("separate changes", [one], [two], [two], new, True), ("same change", [one], [one], [], same, True),
                ("same path, other change", [one], [one], [one], new, True), ("partial overlap", [one], [one, two], [two], new, True),
                ("empty with new path and tree", [one], [one, two], [], new, False), ("empty with new tree", [one], [one], [], new, False),
                ("empty with new path", [one], [one, two], [], same, False), ("new path omitted", [one], [one, two], [one], new, False),
                ("paths without new tree", [one], [two], [two], same, False), ("first commit is empty", [], [two], [two], new, False)):
            with self.subTest(name):
                group = copy.deepcopy(DATA["groups"]["ordinary"])
                group["commits"][0]["paths"] = first
                group["members"][1]["files"] = files
                group["commits"][1].update(paths=paths, tree=tree)
                group["candidate"]["tree"] = tree
                decision = release_group.decide(group)
                self.assertEqual((decision["active"]["allowed"], decision["proposed"]["allowed"]), (allowed, allowed), decision)

    def test_command(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "group.json").write_text(json.dumps(DATA["groups"]["release"]))
            # The active rule allows an approval that is too old, but the release procedure does not.
            for name, status in (("qualified", 0), ("approved before qualification", 1), ("rerun after approval", 1), ("approved without label", 1), ("held", 1)):
                (root / "report.json").write_text(json.dumps(DATA["reports"][name]))
                with self.subTest(name), contextlib.redirect_stdout(io.StringIO()) as output:
                    self.assertEqual(release_group.main(["--group", str(root / "group.json"), "--report", str(root / "report.json")]), status)
                self.assertTrue(json.loads(output.getvalue())["rehearsal"])
            # A changed procedure must not hide the decision of the same report.
            stale = DATA["reports"]["rerun after approval"] | {"procedure": {"clear_to_merge": True, "next": "merge"}}
            (root / "report.json").write_text(json.dumps(stale))
            with contextlib.redirect_stdout(io.StringIO()) as output:
                self.assertEqual(release_group.main(["--group", str(root / "group.json"), "--report", str(root / "report.json")]), 1)
            decision = json.loads(output.getvalue())
            self.assertIn("contradicts its decision", " ".join(decision["problems"]))
            self.assertFalse(decision["procedure"]["clear_to_merge"] or decision["active"]["allowed"])
            with contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(release_group.main(["--group", str(root / "absent.json")]), 2)


class Isolation(unittest.TestCase):
    def test_fixtures_do_not_write_to_the_repository_of_the_caller(self):
        """A Git hook can call these tests with variables that point to its own repository."""
        def files(caller):
            return {path.relative_to(caller): path.read_bytes() for path in caller.rglob("*") if path.is_file()}

        with tempfile.TemporaryDirectory() as directory:
            runs = []
            for number, (script, test) in enumerate((
                    ("test-release-readiness.py", "Readiness.test_runbook_keeps_candidate_code_out_of_the_report"),
                    ("test-release-cut.py", "Procedure"), ("test-release-candidate.sh", "--shell-only"))):
                for names in (("GIT_INDEX_FILE",), ("GIT_DIR",), ("GIT_DIR", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_WORK_TREE")):
                    caller = Path(directory) / f"{number}-{len(names)}-{names[0]}"
                    git(directory, "init", "--quiet", str(caller))
                    (caller / "sentinel").write_text("staged\n")
                    git(caller, "add", "sentinel")
                    locations = {"GIT_INDEX_FILE": ".git/index", "GIT_OBJECT_DIRECTORY": ".git/objects", "GIT_WORK_TREE": "."}
                    before = files(caller)
                    runs.append((script, names, caller, before, subprocess.Popen(
                        ["bash" if script.endswith(".sh") else sys.executable, str(ROOT / "hack/ci" / script), test],
                        stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
                        env=ENV | {name: str(caller / locations.get(name, ".git")) for name in names})))
            for script, names, caller, before, run in runs:
                with self.subTest(script, names=names):
                    output, _ = run.communicate()
                    self.assertEqual(run.returncode, 0, output)
                    after = files(caller)
                    self.assertEqual([str(path) for path in before.keys() | after.keys() if before.get(path) != after.get(path)], [])


class Procedure(unittest.TestCase):
    def test_tag_and_recovery_keep_the_qualified_commit(self):
        for branch, version in (("release-0.7", "0.7.2"), ("main", "0.8.0-rc.1"), ("main", "0.8.0")):
            with self.subTest(version), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                repo, origin = root / "repo", root / "origin.git"
                git(root, "init", "--quiet", "-b", branch, str(repo))
                git(root, "init", "--quiet", "--bare", str(origin))
                # Detached maintenance could still write to a repository while the test removes its directory.
                git(repo, "config", "--local", "maintenance.auto", "false")
                git(origin, "config", "--local", "receive.autogc", "false")
                git(repo, "remote", "add", "origin", str(origin))
                chart = repo / "charts/openbao-operator/Chart.yaml"
                chart.parent.mkdir(parents=True)

                def commit(name, message):
                    (repo / ".release-please-manifest.json").write_text(json.dumps({".": name}))
                    chart.write_text(f"version: {name}\nappVersion: {name}\n")
                    git(repo, "add", ".")
                    git(repo, "commit", "--quiet", "--allow-empty", "-m", message)
                    return git(repo, "rev-parse", "HEAD")

                commit("0.7.1", "base")
                git(repo, "switch", "--quiet", "-c", "release")
                head = commit(version, "release")
                git(repo, "switch", "--quiet", branch)
                merge = commit(version, f"chore({branch}): release {version} (#7)")
                git(repo, "push", "--quiet", "origin", branch, "release:refs/pull/7/head")
                # The branch can move on before the tag exists. The tag must still name the merge commit.
                later = commit(version, "later")
                (root / "gh").write_text(GH)
                (root / "gh").chmod(0o755)

                def run(script, release=None, **variables):
                    state = {"title": f"chore({branch}): release {version}", "head": head, "merge": merge, "release": release}
                    return subprocess.run(["bash", str(ROOT / "hack/ci" / script)], cwd=repo, capture_output=True, text=True, env=ENV | {
                        "PATH": f"{root}{os.pathsep}{ENV['PATH']}", "STATE": json.dumps(state), "REPO": "kubebao/openbao-operator",
                        "GH_TOKEN": "none", "GITHUB_OUTPUT": "/dev/stdout"} | variables)

                def tag(release=None):
                    done = run("create-release-tag-and-draft.sh", release, DRY_RUN="1", BASE_BRANCH=branch)
                    self.assertEqual(done.returncode, 0, done.stderr)
                    return done.stdout + done.stderr

                new_tag, new_draft = f"would create signed annotated tag {version} at {merge}", f"would create draft release {version}"
                output = tag()
                self.assertIn(new_tag, output)
                self.assertIn(new_draft, output)
                self.assertEqual(git(repo, "tag", "--list") + git(origin, "tag", "--list"), "")

                # The workflow stopped after it pushed the tag. A new run keeps the tag and creates only the draft.
                git(repo, "tag", "-a", version, "-m", version, merge)
                git(repo, "push", "--quiet", "origin", f"refs/tags/{version}")
                pushed = git(origin, "rev-parse", f"refs/tags/{version}")
                git(repo, "tag", "--delete", version)
                output = tag()
                self.assertNotIn(new_tag, output)
                self.assertIn(new_draft, output)
                self.assertIn(f"would refresh draft release {version}", tag("draft"))
                self.assertIn("is published; leaving it unchanged", tag("published"))
                self.assertEqual(git(origin, "rev-parse", f"refs/tags/{version}"), pushed)

                # Publication starts from the qualification of the exact PR head, on the first run and on each rerun.
                for _ in range(2):
                    done = run("resolve-release-candidate.sh", TAG_SHA=merge)
                    self.assertEqual(done.returncode, 0, done.stderr)
                    self.assertIn(f"head_sha={head}\ncandidate_run_id=101\n", done.stdout)

                # A tag on another commit stops the recovery.
                git(repo, "tag", "--force", "-a", version, "-m", version, later)
                done = run("create-release-tag-and-draft.sh", DRY_RUN="1", BASE_BRANCH=branch)
                self.assertNotEqual(done.returncode, 0)
                self.assertIn(f"local tag {version} points at {later}, expected {merge}", done.stderr)


if __name__ == "__main__":
    unittest.main()
