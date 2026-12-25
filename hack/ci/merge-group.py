#!/usr/bin/env python3
"""Verify the PRs of a merge group, and hold a group that contains a release PR until its evidence permits the merge.

The merge_group event names the group commit and the commit before it, but not the PRs. This script takes the PR of each
commit from the branch that GitHub creates for a queue entry, `gh-readonly-queue/<target>/pr-<number>-<parent>`. GitHub
documents only the prefix. A missing branch, a changed name or an identity that moves during the check holds the group.

`members` writes the verified PRs for the CI plan. The other commands are the steps of the Release Group Gate. They run
from a trusted checkout and read the group only as Git objects:
  inspect  verifies the group and looks for a release PR
  prepare  renders the documentation preview and the test matrix without a token
  decide   collects new evidence and applies hack/ci/release-group.py
"""

import argparse
import contextlib
import importlib.util
import json
import os
from pathlib import Path
import re
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[2]
CHECKOUT = ROOT  # The tests use another repository.
REPOSITORY = "kubebao/openbao-operator"
TARGET = "ci/queue-trial-0ce3f1e"
QUEUE = re.compile(rf"refs/heads/gh-readonly-queue/{TARGET}/pr-(?P<number>[1-9]\d*)-(?P<parent>[0-9a-f]{{40}})")
REQUEST = re.compile(r"ci:(full-e2e|backup|upgrade|hardened|seal)")
GATE = "Gate Release PR Merge"
ACTIONS_APP = 15368
GROUP_WORKFLOW = ".github/workflows/release-group.yml"
PR_GATE_WORKFLOW = ".github/workflows/release-pr-gate.yml"
PAGE, LIMIT = 100, 1000  # GitHub returns at most 1000 runs of one head, so a full list can be incomplete.
TOKENS = ("GH_TOKEN", "GITHUB_TOKEN")


class Held(Exception):
    """The group is not verified or its release PR is not ready."""


def require(condition, message):
    if not condition:
        raise Held(message)


def load(name):
    """Import a script whose name is not a module name."""
    spec = importlib.util.spec_from_file_location(name.replace("-", "_"), ROOT / f"hack/ci/{name}.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def git(*args):
    return subprocess.run(["git", *args], cwd=CHECKOUT, check=True, capture_output=True, text=True).stdout


def get(path):
    return json.loads(subprocess.run(["gh", "api", "--method", "GET", f"repos/{REPOSITORY}/{path}"],
                                     check=True, capture_output=True).stdout)


def remote_refs():
    """Read the target, the queue branches and the PR heads at one moment."""
    lines = git("ls-remote", "origin", f"refs/heads/{TARGET}", f"refs/heads/gh-readonly-queue/{TARGET}/*", "refs/pull/*/head")
    return {name: sha for sha, name in (line.split("\t") for line in lines.splitlines())}


def read_pull(number):
    pull = get(f"pulls/{number}")
    require(isinstance(pull["head"]["repo"]["full_name"], str) and pull["head"]["repo"]["full_name"], f"PR {number} has no origin")
    return {"number": pull["number"], "state": pull["state"], "base_ref": pull["base"]["ref"], "head": pull["head"]["sha"],
            "head_repository": pull["head"]["repo"]["full_name"], "labels": sorted(label["name"] for label in pull["labels"])}


def changed_paths(base, head):
    """Return the changed paths. Git does not require UTF-8, so other bytes become surrogates and stay distinct."""
    found = subprocess.run(["git", "diff", "--no-renames", "--name-only", "-z", base, head], cwd=CHECKOUT, check=True, capture_output=True)
    return set(found.stdout.decode("utf-8", "surrogateescape").split("\0")) - {""}


def queue_entry(refs, commit, parent):
    """Return the only queue branch that names this commit."""
    entries = [name for name, sha in refs.items() if sha == commit and name.startswith("refs/heads/gh-readonly-queue/")]
    entry = QUEUE.fullmatch(entries[0]) if len(entries) == 1 else None
    require(entry and entry["parent"] == parent, f"no single queue entry identifies commit {commit}")
    return entry


def verify(event):
    """Return the target and the PRs of the group that this run tests, in order."""
    group = event["merge_group"]
    head, branch = group["head_sha"], group["head_ref"]
    require(event["action"] == "checks_requested" and event["repository"]["full_name"] == REPOSITORY
            and group["base_ref"] == f"refs/heads/{TARGET}", f"the event does not request checks for {TARGET}")
    require((head, branch) == (os.environ["GITHUB_SHA"], os.environ["GITHUB_REF"]), "the event does not describe the tested commit")
    refs = remote_refs()
    target = refs[f"refs/heads/{TARGET}"]
    require(refs.get(branch) == head, "the queue replaced or removed this group")
    git("fetch", "--quiet", "--no-tags", "origin", target, head)
    members, parent = [], target
    # If an earlier entry has landed, the target already contains it. It cannot be missing from this list.
    for commit in git("rev-list", "--first-parent", "--reverse", f"{target}..{head}").split():
        tree, *parents = git("show", "-s", "--format=%T %P", commit).split()
        require(parents == [parent], f"commit {commit} is not one squash commit on {parent}")
        entry = queue_entry(refs, commit, parent)
        pull = read_pull(entry["number"])
        number = int(entry["number"])
        require((pull["number"], pull["state"], pull["base_ref"]) == (number, "open", TARGET),
                f"PR {number} is not an open PR for {TARGET}")
        require(pull["head"] == refs.get(f"refs/pull/{number}/head"), f"the head of PR {number} is moving")
        git("fetch", "--quiet", "--no-tags", "origin", pull["head"])
        merged = subprocess.run(["git", "merge-tree", "--write-tree", parent, pull["head"]], cwd=CHECKOUT, capture_output=True, text=True)
        require(merged.returncode == 0 and merged.stdout.strip() == tree, f"commit {commit} does not contain PR {number} at {pull['head']}")
        members.append({**pull, "commit": commit, "parent": parent, "tree": tree, "branch": entry[0]})
        parent = commit
    require(members and members[-1]["commit"] == head, f"{TARGET} already contains the group or does not precede it")
    require(len({member["number"] for member in members}) == len(members), "the group repeats a PR")
    last = members[-1]
    require((last["parent"], last["commit"], last["tree"]) == (
        group["base_sha"], group["head_commit"]["id"], group["head_commit"]["tree_id"]), "the event has another parent, commit or tree")
    return {"target": target, "base": group["base_sha"], "head": head, "members": members}


def confirm(group):
    """Read every identity again. A change during the check makes its result stale."""
    refs = remote_refs()
    require(refs.get(f"refs/heads/{TARGET}") == group["target"], f"{TARGET} moved during the check")
    for member in group["members"]:
        number = member["number"]
        require(queue_entry(refs, member["commit"], member["parent"])[0] == member["branch"]
                and refs.get(f"refs/pull/{number}/head") == member["head"]
                and read_pull(number).items() <= member.items(), f"PR {number} or its queue entry changed during the check")


def attempt_start():
    """Return when the job of this attempt started. GitHub does not say when the group was formed."""
    run_id, attempt = os.environ["GITHUB_RUN_ID"], int(os.environ["GITHUB_RUN_ATTEMPT"])
    run = get(f"actions/runs/{run_id}/attempts/{attempt}")
    require((run["head_sha"], run["event"], run["path"], run["run_attempt"]) == (
        os.environ["GITHUB_SHA"], "merge_group", GROUP_WORKFLOW, attempt), "the run record does not match this run")
    jobs = [job for job in get(f"actions/runs/{run_id}/attempts/{attempt}/jobs?per_page=100")["jobs"] if job["name"] == GATE]
    require(len(jobs) == 1 and jobs[0]["run_attempt"] == attempt and jobs[0]["started_at"], "this attempt has no single gate job")
    return jobs[0]["started_at"]


def release_record(group, formed_at):
    """Describe the group for release-group.py."""
    manifest = load("release-group").MANIFEST
    members, commits, changed = [], [], set()
    for member in group["members"]:
        start = git("merge-base", group["target"], member["head"]).strip()
        listed, paths = changed_paths(start, member["head"]), changed_paths(member["parent"], member["commit"])
        # The trees already prove the content. A PR can also list a path whose change is in the target, for example after
        # the merge of the PR that it is based on. Only the manifest must then stay visible.
        files = paths | listed & (changed | {manifest})
        members.append({"number": member["number"], "head": member["head"], "head_repository": member["head_repository"],
                        "base_ref": member["base_ref"], "files": sorted(files)})
        commits.append({"sha": member["commit"], "parent": member["parent"], "tree": member["tree"],
                        "pull_request": member["number"], "paths": sorted(paths)})
        member["listed"] = sorted(listed | paths)
        changed |= paths
    return {"schema_version": "1", "kind": "release-group", "formed_at": formed_at,
            "target": {"ref": TARGET, "sha": group["target"]},
            "candidate": {"sha": group["head"], "tree": group["members"][-1]["tree"]}, "members": members, "commits": commits}


def write_output(**values):
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        output.writelines(f"{name}={value}\n" for name, value in values.items())


def write_members(event, path):
    group = verify(event)
    confirm(group)
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps({name: group[name] for name in ("target", "base", "head")} | {"members": [
        {"number": member["number"], "head": member["head"], "commit": member["commit"],
         "fork": member["head_repository"] != REPOSITORY,
         "requests": sorted({label.lower() for label in member["labels"] if REQUEST.fullmatch(label.lower())})}
        for member in group["members"]]}, indent=2) + "\n")
    write_output(target=group["target"])


def qualification(readiness, head):
    """Return the run that the release procedure uses for this head, its attempt and the merge commit that it qualified."""
    run_id = readiness.selected_run(head)
    require(run_id, f"no qualification run for {head}")
    run = readiness.read_run(get(f"actions/runs/{run_id}"))
    require(tuple(run[name] for name in ("id", "path", "event", "head_sha", "head_repository", "status", "conclusion")) == (
        run_id, readiness.WORKFLOW, "pull_request", head, REPOSITORY, "completed", "success"),
        f"run {run_id} is not a completed and successful qualification of {head}")
    require(len(run["merge_commits"]) == 1, f"run {run_id} does not name one qualified merge commit")
    return {"run": run_id, "attempt": run["attempt"], "merge": run["merge_commits"][0]}


def inspect(event, directory):
    group = verify(event)
    record = release_record(group, attempt_start())
    decision = load("release-group").decide(record)
    if not decision["releases"]:
        require(not decision["problems"], "; ".join(decision["problems"]))
        confirm(group)
        print(f"No release PR in group {group['head']}: {', '.join(str(member['number']) for member in group['members'])}")
        write_output(release="false")
        return
    require(len(group["members"]) == 1, "; ".join(decision["problems"]))
    member = group["members"][0]
    require(member["head_repository"] == REPOSITORY, f"release PR {member['number']} comes from {member['head_repository']}")
    require(git("rev-parse", "HEAD").strip() == group["target"], f"the trusted checkout is not the current {TARGET}")
    # The path check reads lines of text. A line break or bytes that are not UTF-8 could hide a path from it.
    unreadable = [path for path in member["listed"] if not path.isprintable()]
    require(not unreadable, f"release PR {member['number']} changes paths that are not plain text: {', '.join(map(ascii, unreadable))}")
    subprocess.run(["bash", str(ROOT / "hack/ci/check-release-pr-files.sh")], check=True, text=True,
                   input="".join(f"{path}\n" for path in member["listed"]))
    qualified = qualification(load("release-readiness"), member["head"])
    merge = qualified["merge"]
    git("fetch", "--quiet", "--no-tags", "origin", merge)
    require(git("rev-parse", f"{merge}^{{tree}}").strip() == member["tree"], f"run {qualified['run']} qualified another tree")
    directory.mkdir(parents=True)
    (directory / "candidate.json").write_text(json.dumps({
        "number": member["number"], "head": member["head"], "base": group["target"], "tree": member["tree"],
        "version": json.loads(git("show", f"{merge}:{load('release-group').MANIFEST}"))["."], **qualified}) + "\n")
    write_output(release="true")


def prepare(directory):
    """Run the trusted planner and site generator. The site reads the Markdown of the qualified commit, not its tools."""
    require(not os.environ.keys() & TOKENS, "this step must not receive a token")
    candidate = json.loads((directory / "candidate.json").read_text())
    require(git("rev-parse", "HEAD").strip() == candidate["base"], "the trusted checkout changed")
    matrix = subprocess.run(["make", "--silent", f"E2E_SOURCE_SHA={candidate['base']}", "e2e-release-matrix"],
                            cwd=CHECKOUT, check=True, stdout=subprocess.PIPE).stdout
    (directory / "matrix.json").write_bytes(matrix)
    subprocess.run([sys.executable, str(ROOT / "hack/docs/release-docs.py"), "preview", "--version", candidate["version"],
                    "--source", candidate["merge"], "--base", candidate["base"], "--output", str(directory / "preview"),
                    "--evidence-ref", f"https://github.com/{REPOSITORY}/actions/runs/{candidate['run']}"], check=True)


@contextlib.contextmanager
def without_token():
    """Hide the token from the commands that run in this block."""
    saved = {name: os.environ.pop(name) for name in TOKENS if name in os.environ}
    try:
        yield
    finally:
        os.environ.update(saved)


def history(path, key):
    """Return every entry of a paged list. A list that is truncated, too long or changes between two pages holds."""
    entries, total = [], None
    while total is None or len(entries) < total:
        found = get(f"{path}&per_page={PAGE}&page={len(entries) // PAGE + 1}")
        total = found["total_count"] if total is None else total
        require(type(total) is int and 0 < total < LIMIT, f"the PR gate history is empty or reaches {LIMIT} entries")
        require(found["total_count"] == total and len(found[key]) == min(PAGE, total - len(entries)),
                "the PR gate history is incomplete or changed between two pages")
        entries += found[key]
    require(len({entry["id"] for entry in entries}) == total, "the PR gate history repeats an entry")
    return entries


def pr_gate(number, head):
    """Require the current result of the trusted PR gate for this PR. An incomplete or ambiguous history holds.

    Another PR can have the same head. Its runs neither hold this PR nor count for it, also if they are not complete. Return
    the current check of this PR, every check on the head by URL as the readiness evidence records them, and the URLs that
    belong to another PR.
    """
    def owner(run):
        """Return the number of the only PR that a run of the trusted gate belongs to."""
        require((run["path"], run["head_sha"]) == (PR_GATE_WORKFLOW, head)
                and run["event"] in ("pull_request_target", "pull_request_review"), f"run {run['id']} does not come from the PR gate")
        require(len(run["pull_requests"]) == 1, f"PR gate run {run['id']} does not name one PR")
        pull = run["pull_requests"][0]
        require(type(pull["number"]) is int and (pull["url"], pull["head"]["sha"]) == (
            f"https://api.github.com/repos/{REPOSITORY}/pulls/{pull['number']}", head)
            and (pull["number"] != number or pull["base"]["ref"] == TARGET), f"PR gate run {run['id']} contradicts the PR that it names")
        return pull["number"]

    checks = history(f"commits/{head}/check-runs?check_name={GATE.replace(' ', '%20')}&filter=all", "check_runs")
    runs = {run["id"]: run for run in history(
        f"actions/workflows/{Path(PR_GATE_WORKFLOW).name}/runs?head_sha={head}", "workflow_runs")}
    # The lists come from separate requests. If one is older than the other, a newer result can be missing.
    for run in runs.values():
        direct, own = get(f"actions/runs/{run['id']}"), owner(run) == number
        require(not own or run["status"] == direct["status"] == "completed", f"PR gate run {run['id']} is not complete")
        # A run of another PR can continue between the two requests.
        same = ("id", "run_attempt", "run_started_at", "conclusion") if run["status"] == "completed" else ("id",)
        require(owner(run) == owner(direct) and all(direct[name] == run[name] for name in same),
                f"GitHub gives two states for PR gate run {run['id']}")
    origins = {}
    for check in checks:
        run_id = re.search(r"/actions/runs/(\d+)/", check["details_url"] or "")
        require(check["app"]["id"] == ACTIONS_APP and run_id, f"check {check['id']} does not come from the PR gate")
        origins[check["id"]] = int(run_id[1])
    # GitHub cancels a waiting run when another one arrives. No other complete run can lack a check. This also finds a list
    # of checks that lacks older ones, because GitHub reads them only from the last 1000 check suites of the head.
    require({run["id"] for run in runs.values() if run["status"] == "completed" and run["conclusion"] != "cancelled"}
            <= set(origins.values()) <= runs.keys(), f"the PR gate runs and checks of {head} disagree")
    known = {check["html_url"]: {"name": GATE, "conclusion": check["conclusion"], "started_at": check["started_at"],
                                 "url": check["html_url"]} for check in checks}
    require(len(known) == len(checks), f"two PR gate checks of {head} have the same address")
    runs = {run_id: run for run_id, run in runs.items() if owner(run) == number}
    checks = [check for check in checks if origins[check["id"]] in runs]
    require(checks, f"the PR gate has no result for PR {number}")
    for check in checks:
        require(check["status"] == "completed", f"PR gate check {check['id']} is not complete")
    last = max(checks, key=lambda check: (check["started_at"], check["id"]))
    run = max(runs.values(), key=lambda run: (run["run_started_at"], run["id"]))
    require(origins[last["id"]] == run["id"], f"the last PR gate check does not belong to the last run {run['id']}")
    require((last["conclusion"], run["conclusion"]) == ("success", "success"),
            f"the last PR gate check is {last['conclusion']} and its run is {run['conclusion']}")
    job = get(f"actions/jobs/{last['id']}")
    require(tuple(job[name] for name in ("id", "name", "head_sha", "run_id", "run_attempt", "status", "conclusion")) == (
        last["id"], GATE, head, run["id"], run["run_attempt"], "completed", "success"),
        f"PR gate check {last['id']} does not belong to the current attempt of run {run['id']}")
    return known[last["html_url"]], known, known.keys() - {check["html_url"] for check in checks}


def gate_evidence(evidence, number, head):
    """Return the evidence with only the current PR gate check of this PR. The report would use the last one on the head."""
    current, known, foreign = pr_gate(number, head)
    checks = evidence["pull_request"]["checks"]
    found = [check for check in checks if check["name"] == GATE]
    # A check of another PR that was not complete can have continued since the collection. Every other check must be the same.
    require(found and all(check == known.get(check["url"]) or check["url"] in foreign and check["conclusion"] is None
                          for check in found), "the evidence and the PR gate history disagree. Collect the evidence again")
    # The evidence can omit an older result, but not one that started after its last check. A check without a start time still
    # waited at the collection.
    last = max(check["started_at"] or evidence["observed_at"] for check in found)
    unseen = known.keys() - {check["url"] for check in found}
    require(all(known[url]["started_at"] <= last for url in unseen if known[url]["conclusion"]),
            "the evidence lacks a newer PR gate result. Collect the evidence again")
    others = [check for check in checks if check["name"] != GATE]
    return evidence | {"pull_request": evidence["pull_request"] | {"checks": [*others, current]}}


def decide(event, directory):
    # Read the start first. The report must be newer, and its commands refuse to replace earlier files.
    formed_at, group = attempt_start(), verify(event)
    candidate = json.loads((directory / "candidate.json").read_text())
    record, readiness, report = release_record(group, formed_at), load("release-readiness"), directory / "report"
    member = group["members"][0]
    require((group["target"], member["number"], member["head"], member["tree"]) == tuple(
        candidate[name] for name in ("base", "number", "head", "tree")), "the group changed since its inspection")
    collect = ["collect", "--pull-request", str(candidate["number"]), "--run", str(candidate["run"]),
               "--output", str(directory / "evidence.json")]
    if candidate["version"].startswith(readiness.MIGRATION_LINE):
        nightly = get(f"actions/workflows/nightly.yml/runs?head_sha={candidate['merge']}&per_page=1")["workflow_runs"]
        collect += ["--migration-run", str(nightly[0]["id"])] if nightly else []
    require(readiness.main(collect) == 0, "the release evidence could not be collected")
    evidence = gate_evidence(json.loads((directory / "evidence.json").read_text()), candidate["number"], candidate["head"])
    (directory / "group-evidence.json").write_text(json.dumps(evidence, indent=1) + "\n")
    with without_token():  # The report renders the trusted documentation base again.
        status = readiness.main([
            "report", "--evidence", str(directory / "group-evidence.json"), "--version", candidate["version"], "--base-ref", TARGET,
            "--base", candidate["base"], "--head", candidate["head"], "--tree", candidate["tree"], "--run", str(candidate["run"]),
            "--attempt", str(candidate["attempt"]), "--matrix", str(directory / "matrix.json"),
            "--preview", str(directory / "preview/result.json"), "--docs-base", candidate["base"], "--output", str(report)])
    require(status in (0, 1), "the readiness report could not be created")
    decision = load("release-group").decide(record, json.loads((report / "readiness.json").read_text()))
    print(json.dumps(decision, indent=2))
    require(status == 0 and decision["releases"] and decision["active"]["allowed"]
            and decision["procedure"] == {"clear_to_merge": True, "next": "merge"}, "the release PR is not ready to merge")
    pr_gate(candidate["number"], candidate["head"])
    require(qualification(readiness, candidate["head"]).items() <= candidate.items(), "the qualification changed during the check")
    confirm(group)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    commands = parser.add_subparsers(dest="command", required=True)
    commands.add_parser("members", help="write the verified PRs for ci_checks").add_argument("--output", type=Path, required=True)
    for name, text in (("inspect", "verify the group and look for a release PR"),
                       ("prepare", "render the preview and the matrix without a token"),
                       ("decide", "collect new evidence and decide")):
        commands.add_parser(name, help=text).add_argument("--output", type=Path, required=True, help="directory for the evidence")
    args = parser.parse_args(argv)
    try:
        if args.command == "prepare":
            prepare(args.output)
        else:
            event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text())
            {"members": write_members, "inspect": inspect, "decide": decide}[args.command](event, args.output)
    except (Held, subprocess.CalledProcessError, OSError, KeyError, TypeError, ValueError, AttributeError, IndexError) as error:
        detail = getattr(error, "stderr", None) or ""
        detail = detail.decode(errors="replace") if isinstance(detail, bytes) else detail
        print(f"::error::Group held: {error if isinstance(error, Held) else f'{type(error).__name__}: {error}'} {detail.strip()}",
              file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
