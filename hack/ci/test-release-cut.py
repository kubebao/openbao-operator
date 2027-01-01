#!/usr/bin/env python3
"""Rehearse the cut offline: the check of the merge queue, and the tag and recovery scripts in dry-run mode."""

import json
import os
from pathlib import Path
import runpy
import subprocess
import sys
import tempfile
import unittest

sys.dont_write_bytecode = True
ROOT = Path(__file__).resolve().parents[2]
# A caller such as a Git hook can set GIT_DIR or GIT_INDEX_FILE. The fixtures must not write to that repository.
LOCATION = subprocess.run(["git", "rev-parse", "--local-env-vars"], check=True, capture_output=True, text=True).stdout.split()
ENV = {**{key: value for key, value in os.environ.items() if key not in LOCATION},
       "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1", "GIT_AUTHOR_NAME": "Test",
       "GIT_AUTHOR_EMAIL": "test@example.com", "GIT_COMMITTER_NAME": "Test", "GIT_COMMITTER_EMAIL": "test@example.com"}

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
elif path == "issues/7/labels":
    print("release:ready")
elif path == "pulls/7/reviews":
    print(json.dumps({{"user": {{"login": "dc-tec"}}, "state": "APPROVED", "commit_id": state["approved"]}}))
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


class Queue(unittest.TestCase):
    def test_only_a_qualified_release_can_merge(self):
        """Run the check on the squash commits that a merge queue builds."""
        check = runpy.run_path(str(ROOT / "hack/ci/test-release-authorization.py"))["step"]("release-group.yml", "Check a release PR again")
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            repo, origin, trusted = root / "repo", root / "origin.git", root / "trusted"
            git(root, "init", "--quiet", "-b", "main", str(repo))
            git(root, "init", "--quiet", "--bare", "-b", "main", str(origin))
            for path in (repo, origin):
                # Detached maintenance could still write to a repository while the test removes its directory.
                git(path, "config", "--local", "maintenance.auto", "false")
                git(path, "config", "--local", "receive.autogc", "false")

            def commit(parent, *names):
                if parent:
                    git(repo, "switch", "--quiet", "--detach", parent)
                for name in names:
                    (repo / name).write_text(f"{name} of the change\n")
                git(repo, "add", ".")
                git(repo, "commit", "--quiet", "-m", " ".join(names))
                sha = git(repo, "rev-parse", "HEAD")
                git(repo, "push", "--quiet", str(origin), f"{sha}:refs/heads/{sha}")
                return sha

            release = (".release-please-manifest.json", "CHANGELOG.md")
            old = commit(None, "old.go")
            main = commit(old, "main.go")
            git(repo, "push", "--quiet", str(origin), f"{main}:refs/heads/main")
            git(root, "clone", "--quiet", str(origin), str(trusted))
            (trusted / "hack").symlink_to(ROOT / "hack")
            (root / "gh").write_text(GH)
            (root / "gh").chmod(0o755)
            head, stale, code = commit(main, *release), commit(old, *release), commit(main, *release, "go.mod")
            normal, first = commit(main, "one.go"), commit(main, *release)
            for name, pull, base, group, passes, message in (
                    ("normal PR", {}, main, normal, True, "Not a release PR"),
                    ("release PR", {}, main, first, True, f"can release {head}"),
                    ("normal PR behind a release", {}, first, commit(first, "one.go"), True, "Not a release PR"),
                    ("release behind a normal PR", {}, normal, commit(normal, *release), False, "alone in the queue"),
                    ("release without the newest main", {"head": stale}, main, first, False, "does not contain the newest main"),
                    ("release with code", {"head": code}, main, commit(main, *release, "go.mod"), False, "not ready to release"),
                    ("approval of another head", {"approved": stale}, main, first, False, "not ready to release"),
                    ("unknown queue branch", {"ref": "refs/heads/gh-readonly-queue/main/7"}, main, first, False, "No PR number")):
                with self.subTest(name):
                    state = {"head": head, "merge": None, "approved": pull.get("head", head)} | pull
                    done = subprocess.run(["bash", "-c", check], cwd=trusted, capture_output=True, text=True, env=ENV | {
                        "PATH": f"{root}{os.pathsep}{ENV['PATH']}", "STATE": json.dumps(state), "REPO": "kubebao/openbao-operator",
                        "BASE_SHA": base, "GROUP_SHA": group,
                        "GROUP_REF": pull.get("ref", f"refs/heads/gh-readonly-queue/main/pr-7-{base}")})
                    self.assertEqual(done.returncode == 0, passes, done.stdout + done.stderr)
                    self.assertIn(message, done.stdout)


class Isolation(unittest.TestCase):
    def test_fixtures_do_not_write_to_the_repository_of_the_caller(self):
        """A Git hook can call these tests with variables that point to its own repository."""
        def files(caller):
            return {path.relative_to(caller): path.read_bytes() for path in caller.rglob("*") if path.is_file()}

        with tempfile.TemporaryDirectory() as directory:
            runs = []
            for number, (script, test) in enumerate((
                    ("test-release-cut.py", "Queue"), ("test-release-cut.py", "Procedure"),
                    ("test-release-candidate.sh", "--shell-only"))):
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
