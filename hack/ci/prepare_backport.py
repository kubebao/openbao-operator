"""Rehearse a merged main patch in a bare repository, then propose a draft."""

import base64
import json
import os
import re
import subprocess
import sys
import tempfile
from pathlib import Path

REPO = "kubebao/openbao-operator"
LINE = "0.7"
TARGET = "release-" + LINE
LABEL = "backport:" + LINE
BOT = "openbao-operator-release-pr[bot]"
EMAIL = f"270663009+{BOT}@users.noreply.github.com"
SIGNOFF = f"Signed-off-by: {BOT} <{EMAIL}>"
POLICY = [".github/workflows/prepare-backport.yml", "hack/ci/prepare_backport.py"]
PLAN = Path("backport-plan.json")


class Hold(Exception):
    """Stop preparation and leave the decision to a maintainer."""


def require(condition, reason):
    if not condition:
        raise Hold(reason)


def api(endpoint, payload=None, *, pages=False):
    args = [
        "gh",
        "api",
        "graphql" if endpoint == "graphql" else f"repos/{REPO}/{endpoint}",
    ]
    if pages:
        args += ["--paginate", "--slurp"]
    if payload is not None:
        args += ["--method", "POST", "--input", "-"]
    result = json.loads(
        subprocess.check_output(
            args, input=json.dumps(payload).encode() if payload else None
        )
    )
    return [item for page in result for item in page] if pages else result


def eligible(pr, number, source):
    labels = [
        x["name"] for x in pr["labels"] if x["name"].lower().startswith("backport:")
    ]
    return (
        pr["number"] == number
        and pr["merged"]
        and pr["state"] == "closed"
        and pr["base"]["repo"]["full_name"] == REPO
        and pr["base"]["ref"] == "main"
        and (pr["head"]["repo"] or {}).get("full_name") == REPO
        and not pr["head"]["ref"].startswith(("release-", "backport/"))
        and pr["merge_commit_sha"] == source
        and labels == [LABEL]
    )


def inspect(plan):
    """Re-read mutable policy, target, proposal history and branch state before each write."""
    number, source = plan["number"], plan["source"]
    require(
        eligible(api(f"pulls/{number}"), number, source), "Source or labels changed"
    )
    releases = api("releases?per_page=100", pages=True)
    stable = [
        tuple(map(int, r["tag_name"].split(".")))
        for r in releases
        if not r["draft"]
        and not r["prerelease"]
        and re.fullmatch(r"\d+\.\d+\.\d+", r["tag_name"])
    ]
    require(
        stable and ".".join(map(str, max(stable)[:2])) == LINE,
        "Maintenance line changed",
    )
    require(
        api(f"git/ref/heads/{TARGET}")["object"]["sha"] == plan["target"],
        "Target moved",
    )
    require(api("git/ref/heads/main")["object"]["sha"] == plan["main"], "Main moved")
    prefix = f"backport/{LINE}-pr-{number}-"
    pulls = api(f"pulls?state=all&base={TARGET}&per_page=100", pages=True)
    # A maintainer may have retargeted the original draft.
    pulls = pulls + api(
        f"pulls?state=all&head={REPO.split('/')[0]}:{plan['branch']}&per_page=100",
        pages=True,
    )
    if any(
        pr["head"]["ref"].startswith(prefix)
        or f"Backport-source: {source}" in (pr["body"] or "")
        for pr in pulls
    ):
        raise Hold("An open or closed backport already exists")
    refs = api(f"git/matching-refs/heads/{prefix}", pages=True)
    if not refs:
        return None
    require(
        len(refs) == 1 and refs[0]["ref"] == "refs/heads/" + plan["branch"],
        "Another preparation owns this source",
    )
    return refs[0]["object"]["sha"]


def rehearse(plan, directory, remote):
    # No checkout, filters or hooks from the source or maintenance tree.
    def git(*args):
        return subprocess.check_output(
            ["git", *args],
            cwd=directory,
            env={
                "PATH": os.environ["PATH"],
                "HOME": directory,
                "GIT_CONFIG_NOSYSTEM": "1",
                "GIT_TERMINAL_PROMPT": "0",
            },
        )

    git("init", "--quiet", "--bare")
    git("remote", "add", "origin", remote)
    git(
        "fetch",
        "--quiet",
        "--no-tags",
        "--filter=blob:none",
        "origin",
        "refs/heads/main:refs/source",
        f"refs/heads/{TARGET}:refs/target",
    )
    source, target = plan["source"], plan["target"]
    for ref, sha in [("refs/source", plan["main"]), ("refs/target", target)]:
        require(
            git("rev-parse", ref).decode().strip() == sha,
            "Branch advanced during fetch",
        )
    require(
        not git("diff", "--name-only", plan["policy"], plan["main"], "--", *POLICY),
        "Backport policy changed since the event",
    )
    require(
        source.encode()
        in git("rev-list", "--first-parent", "refs/source").splitlines(),
        "Source is outside main history",
    )
    parents = git("show", "-s", "--format=%P", source).split()
    subject = git("show", "-s", "--format=%s", source).decode().strip()
    require(
        len(parents) == 1
        and re.match(r"(fix|revert)(\([^)]*\))?: ", subject)
        and subject.endswith(f" (#{plan['number']})"),
        "Expected the numbered main squash commit",
    )
    parent = parents[0].decode()
    names = git("diff", "--no-renames", "--name-only", "-z", parent, source).split(
        b"\0"
    )[:-1]
    require(names and len(names) <= 100, "Empty or oversized change")
    for raw in names:
        name = raw.decode()
        require(
            not name.startswith(
                (".github/", "release-notes/", ".release-please", "release-please-")
            )
            and name
            not in ("CHANGELOG.md", "charts/openbao-operator/Chart.yaml", ".gitmodules")
            and not any(ord(c) < 32 for c in name),
            "Workflow or release metadata needs manual review",
        )
    require(
        git("cherry", target, source, parent).strip() == b"+ " + source.encode(),
        "Patch already applied or source already reachable",
    )
    require(
        not git(
            "log", "-1", "--format=%H", "--fixed-strings", "--grep=" + source, target
        ),
        "Source already recorded on target",
    )
    try:
        tree = (
            git("merge-tree", "--write-tree", "--merge-base=" + parent, target, source)
            .decode()
            .strip()
        )
    except subprocess.CalledProcessError as error:
        raise Hold("Patch conflict or incompatible target") from error
    require(re.fullmatch("[0-9a-f]{40}", tree), "Unexpected merge result")
    delta = git(
        "diff", "--raw", "--no-abbrev", "--no-renames", "-z", target, tree
    ).split(b"\0")[:-1]
    require(delta, "Empty backport")
    changes = {"additions": [], "deletions": []}
    for meta, raw in zip(delta[::2], delta[1::2]):
        old, new, _, oid, status = meta.split()
        require(
            raw in names
            and old in (b":100644", b":000000")
            and new in (b"100644", b"000000"),
            "Renamed target, executable, symlink or submodule needs manual review",
        )
        name = raw.decode()
        if status == b"D":
            changes["deletions"].append({"path": name})
        else:
            blob = git("cat-file", "blob", oid.decode())
            changes["additions"].append(
                {"path": name, "contents": base64.b64encode(blob).decode()}
            )
    plan.update(tree=tree, changes=changes)


def message(plan):
    return {
        "headline": f"fix(backport): apply #{plan['number']} to {LINE}",
        "body": f"Backport-source: {plan['source']}\n\n{SIGNOFF}",
    }


def draft(plan):
    return {
        "head": plan["branch"],
        "base": TARGET,
        "draft": True,
        "title": message(plan)["headline"],
        "body": f"""## Summary

Apply the main squash commit to {TARGET}.

## Related Issues

Source PR #{plan["number"]} at https://github.com/{REPO}/commit/{plan["source"]}
Backport-source: {plan["source"]}

## Type of Change

- [x] Bug fix

## Risk and Compatibility

Confirm urgency and compatibility with {LINE} before marking ready.

## Verification

Applied to {plan["target"]}. Record target CI and regression test results here.

## Reviewer Notes

Compare the patch with the source. A maintainer must post /review on each revision.
This draft does not qualify a release.

## Checklist

- [ ] Before marking ready for review, replace the draft title with a Conventional Commit title that describes the user-visible fix. Use it for the squash commit.
- [ ] Verify the fix on the maintenance line and complete independent review.
""",
    }


def verify(plan, oid):
    result = api(f"commits/{oid}")
    commit = result["commit"]
    expected = message(plan)
    require(
        result["sha"] == oid
        and [p["sha"] for p in result["parents"]] == [plan["target"]]
        and commit["tree"]["sha"] == plan["tree"]
        and commit["verification"]["verified"]
        and (result["author"] or {}).get("login") == BOT
        and commit["author"]["email"] == EMAIL
        and commit["message"].rstrip()
        == expected["headline"] + "\n\n" + expected["body"],
        "Unexpected or unsigned proposal commit",
    )


def prepare(event, policy, run, attempt):
    pr = event["pull_request"]
    number, source = event["number"], pr["merge_commit_sha"]
    require(
        event["action"] == "closed"
        and event["repository"]["full_name"] == REPO
        and type(number) is int
        and number > 0
        and eligible(pr, number, source)
        and re.fullmatch("[0-9a-f]{40}", source)
        and re.fullmatch("[0-9a-f]{40}", policy),
        "Ineligible event",
    )
    require(
        api(f"commits/{source}")["commit"]["verification"]["verified"],
        "Unverified source",
    )
    plan = {
        "number": number,
        "source": source,
        "policy": policy,
        "branch": f"backport/{LINE}-pr-{number}-{int(run)}",
        "main": api("git/ref/heads/main")["object"]["sha"],
        "target": api(f"git/ref/heads/{TARGET}")["object"]["sha"],
    }
    plan["seed"] = inspect(plan)
    with tempfile.TemporaryDirectory() as directory:
        rehearse(plan, directory, f"https://github.com/{REPO}.git")
    if plan["seed"]:
        require(int(attempt) > 1, "Existing branch requires inspection")
        if plan["seed"] != plan["target"]:
            verify(plan, plan["seed"])
    require(inspect(plan) == plan["seed"], "Proposal changed during rehearsal")
    return plan


def submit(plan):
    # A run owns one ref. Only append to its exact seed, never reset it.
    oid = plan["seed"]
    require(inspect(plan) == oid, "Proposal changed")
    if not oid:
        api("git/refs", {"ref": "refs/heads/" + plan["branch"], "sha": plan["target"]})
        oid = plan["target"]
    if oid == plan["target"]:
        require(inspect(plan) == oid, "Seed changed")
        result = api(
            "graphql",
            {
                "query": """mutation($input: CreateCommitOnBranchInput!) {
                createCommitOnBranch(input: $input) { commit { oid } }
            }""",
                "variables": {
                    "input": {
                        "branch": {
                            "repositoryNameWithOwner": REPO,
                            "branchName": plan["branch"],
                        },
                        "expectedHeadOid": oid,
                        "message": message(plan),
                        "fileChanges": plan["changes"],
                    }
                },
            },
        )
        oid = result["data"]["createCommitOnBranch"]["commit"]["oid"]
    verify(plan, oid)
    require(inspect(plan) == oid, "Proposal changed before draft creation")
    result = api("pulls", draft(plan))
    require(
        result["head"]["sha"] == oid
        and result["base"]["sha"] == plan["target"]
        and result["draft"],
        "Draft changed during creation. Inspect it manually",
    )
    print(f"Prepared draft #{result['number']}")


def main():
    if sys.argv[1] == "plan":
        plan = prepare(
            json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text()),
            os.environ["GITHUB_SHA"],
            os.environ["GITHUB_RUN_ID"],
            os.environ["GITHUB_RUN_ATTEMPT"],
        )
        PLAN.write_text(json.dumps(plan))
        with open(os.environ["GITHUB_OUTPUT"], "a") as output:
            print("ready=true", file=output)
    elif sys.argv[1] == "submit":
        require(os.environ.get("GH_TOKEN"), "Missing App token")
        submit(json.loads(PLAN.read_text()))


if __name__ == "__main__":
    try:
        main()
    except Hold as error:
        sys.exit(
            f"Backport stopped. {error}. Inspect the source and target before retrying."
        )
