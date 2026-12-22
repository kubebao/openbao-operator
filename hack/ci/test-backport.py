"""Local backport rehearsals. Never contact GitHub or use runner credentials."""

import copy
import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import prepare_backport as bp


class BackportTest(unittest.TestCase):
    def git(self, *args):
        return (
            subprocess.check_output(
                ["git", *args],
                cwd=self.repo,
                env={
                    "PATH": os.environ["PATH"],
                    "HOME": str(self.repo),
                    "GIT_CONFIG_NOSYSTEM": "1",
                },
            )
            .decode()
            .strip()
        )

    def commit(self, value, subject="fix(test): restore (#42)", name="file"):
        path = self.repo / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(value)
        self.git("add", ".")
        self.git("commit", "-qm", subject)
        return self.git("rev-parse", "HEAD")

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.repo = Path(directory.name)
        self.git("init", "-q", "-b", "main")
        self.git("config", "uploadpack.allowFilter", "true")
        self.git("config", "user.name", "Test")
        self.git("config", "user.email", "test@example.org")
        self.target = self.commit("old", "initial")
        self.git("branch", bp.TARGET)
        self.source = self.commit("new")
        repo = {"full_name": bp.REPO}
        self.pr = {
            "number": 42,
            "merged": True,
            "state": "closed",
            "merge_commit_sha": self.source,
            "base": {"ref": "main", "repo": repo},
            "head": {"ref": "fix/restore", "repo": repo},
            "labels": [{"name": bp.LABEL}],
        }
        self.event = {
            "action": "closed",
            "repository": repo,
            "number": 42,
            "pull_request": copy.deepcopy(self.pr),
        }
        self.stable = "0.7.1"
        self.refs, self.pulls, self.writes = [], [], []
        self.failure = None
        self.signed = True
        self.enterContext(patch.object(bp, "api", self.api))
        rehearse = bp.rehearse
        self.enterContext(
            patch.object(
                bp,
                "rehearse",
                lambda plan, directory, remote: rehearse(
                    plan, directory, self.repo.as_uri()
                ),
            )
        )

    def api(self, endpoint, payload=None, *, pages=False):
        if payload:
            self.writes.append(endpoint)
            if endpoint == "git/refs":
                self.assertFalse(self.refs)
                self.assertEqual(payload["sha"], self.target)
                self.refs.append(
                    {"ref": payload["ref"], "object": {"sha": self.target}}
                )
            elif endpoint == "graphql":
                data = payload["variables"]["input"]
                self.assertEqual(data["expectedHeadOid"], self.refs[0]["object"]["sha"])
                self.assertEqual(data["branch"]["branchName"], "backport/0.7-pr-42-9")
                self.assertIn("expectedHeadOid", data)
                self.assertEqual(
                    data["fileChanges"]["additions"],
                    [{"path": "file", "contents": "bmV3"}],
                )
                msg = data["message"]
                self.message = msg["headline"] + "\n\n" + msg["body"]
                self.refs[0]["object"]["sha"] = "b" * 40
            elif endpoint == "pulls":
                self.pulls.append(
                    {
                        "head": {"ref": payload["head"], "sha": "b" * 40},
                        "base": {"sha": self.target},
                        "number": 43,
                        **{key: payload[key] for key in ["draft", "body", "title"]},
                    }
                )
            else:
                self.fail(endpoint)
            if endpoint == self.failure:
                raise TimeoutError
            if endpoint == "graphql":
                return {"data": {"createCommitOnBranch": {"commit": {"oid": "b" * 40}}}}
            if endpoint == "pulls":
                return self.pulls[0]
            return
        if endpoint == "commits/" + self.source:
            return {"commit": {"verification": {"verified": True}}}
        if endpoint == "commits/" + "b" * 40:
            return {
                "sha": "b" * 40,
                "parents": [{"sha": self.target}],
                "author": {"login": bp.BOT},
                "commit": {
                    "verification": {"verified": self.signed},
                    "message": self.message,
                    "author": {"email": f"270663009+{bp.BOT}@users.noreply.github.com"},
                    "tree": {"sha": self.git("rev-parse", "main^{tree}")},
                },
            }
        if endpoint == "pulls/42":
            return self.pr
        if endpoint.startswith("releases?"):
            return [
                {"tag_name": tag, "prerelease": tag.endswith("rc"), "draft": False}
                for tag in [self.stable, "0.8.0-rc"]
            ]
        if endpoint == "git/ref/heads/main":
            return {"object": {"sha": self.git("rev-parse", "main")}}
        if endpoint == "git/ref/heads/" + bp.TARGET:
            return {"object": {"sha": self.target}}
        if endpoint.startswith("pulls?"):
            return self.pulls
        if endpoint.startswith("git/matching-refs/"):
            return self.refs
        self.fail(endpoint)

    def plan(self, attempt=1):
        return bp.prepare(self.event, self.source, 9, attempt)

    def test_signed_draft_and_closed_duplicate(self):
        bp.submit(self.plan())
        self.assertIn(bp.SIGNOFF, self.message)
        draft = self.pulls[0]
        self.assertTrue(draft["draft"])
        self.assertIn(self.source, draft["body"])
        self.assertIn("/review", draft["body"])
        self.assertIn(f"Backport-source: {self.source}", draft["body"])
        self.assertIn(
            "- [ ] Before marking ready for review, replace the draft title",
            draft["body"],
        )
        self.assertIn(
            "Conventional Commit title that describes the user-visible fix",
            draft["body"],
        )
        self.assertIn("Use it for the squash commit", draft["body"])
        self.assertRegex(draft["title"], r"^fix\(backport\): .+")
        template = (
            Path(__file__).resolve().parents[2] / ".github/pull_request_template.md"
        )
        for line in template.read_text().splitlines():
            if line.startswith("## "):
                self.assertIn(line, draft["body"])
        self.assertIn("- [x] ", draft["body"])
        for state in ("open", "closed"):
            draft["state"] = state
            with self.assertRaises(bp.Hold):
                self.plan(2)
        self.assertEqual(self.writes, ["git/refs", "graphql", "pulls"])

    def test_lost_responses(self):
        for endpoint in ("git/refs", "graphql", "pulls"):
            self.failure = endpoint
            with self.assertRaises(TimeoutError):
                bp.submit(self.plan(1 + len(self.writes)))
        with self.assertRaises(bp.Hold):
            self.plan(4)
        self.assertEqual(self.writes, ["git/refs", "graphql", "pulls"])

    def test_target_moves_after_seed(self):
        plan = self.plan()

        def move_target(endpoint, payload=None, *, pages=False):
            response = self.api(endpoint, payload, pages=pages)
            if endpoint == "git/refs":
                self.target = "f" * 40
            return response

        with (
            patch.object(bp, "api", move_target),
            self.assertRaisesRegex(bp.Hold, "Target moved"),
        ):
            bp.submit(plan)
        self.assertEqual(self.writes, ["git/refs"])
        self.assertEqual(self.refs[0]["object"]["sha"], plan["target"])

    def test_manual_edit_after_seed(self):
        self.failure = "git/refs"
        with self.assertRaises(TimeoutError):
            bp.submit(self.plan())
        plan = self.plan(2)
        self.refs[0]["object"]["sha"] = "d" * 40
        with self.assertRaises(bp.Hold):
            bp.submit(plan)
        self.assertEqual(self.writes, ["git/refs"])

    def test_unverified_or_manual_commit(self):
        self.signed = False
        with self.assertRaises(bp.Hold):
            bp.submit(self.plan())
        self.signed = True
        self.message += " manual edit"
        with self.assertRaises(bp.Hold):
            self.plan(2)
        self.assertFalse(self.pulls)

    def test_event_or_live_labels(self):
        for labels in [
            [],
            ["backport:consider"],
            ["backport:0.8"],
            [bp.LABEL, "backport:consider"],
        ]:
            for pr in [self.pr, self.event["pull_request"]]:
                with (
                    patch.dict(pr, labels=[{"name": name} for name in labels]),
                    self.assertRaises(bp.Hold),
                ):
                    self.plan()
        for change in [
            {"merged": False},
            {"merge_commit_sha": "a" * 40},
            {"head": {"repo": None}},
            {"base": {"repo": self.event["repository"], "ref": bp.TARGET}},
        ]:
            with patch.dict(self.pr, change), self.assertRaises(bp.Hold):
                self.plan()
        self.assertFalse(self.writes)

    def test_changed_inputs_and_concurrent_run(self):
        plan = self.plan()
        for attr, value in [
            ("target", "e" * 40),
            ("stable", "0.8.0"),
            ("refs", [{"ref": "refs/heads/backport/0.7-pr-42-8"}]),
        ]:
            with patch.object(self, attr, value), self.assertRaises(bp.Hold):
                bp.submit(plan)
        with patch.dict(self.pr, labels=[]), self.assertRaises(bp.Hold):
            bp.submit(plan)
        self.assertFalse(self.writes)
        bp.submit(plan)
        with self.assertRaises(bp.Hold):
            bp.submit(plan)
        self.assertEqual(len(self.pulls), 1)

    def test_conflict_and_already_applied(self):
        self.git("switch", "-q", bp.TARGET)
        for value in ["conflict", "new"]:
            self.git("reset", "--hard", "main^")
            self.target = self.commit(value, "manual")
            with self.assertRaises(bp.Hold):
                self.plan()
        self.assertFalse(self.writes)

    def test_policy_change_and_workflow_patch(self):
        self.commit("changed", name=bp.POLICY[0])
        with self.assertRaisesRegex(bp.Hold, "policy changed"):
            self.plan()
        self.source = self.git("rev-parse", "main")
        self.event["pull_request"]["merge_commit_sha"] = self.pr["merge_commit_sha"] = (
            self.source
        )
        with self.assertRaisesRegex(bp.Hold, "Workflow"):
            self.plan()
        self.assertFalse(self.writes)


if __name__ == "__main__":
    unittest.main()
