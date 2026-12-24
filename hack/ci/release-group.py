#!/usr/bin/env python3
"""Rehearse whether a merge group may contain its release PR. This script reads two files and changes nothing.

The group record lists every PR and every commit of the group, from the target branch to the tested commit. The report is
the `readiness.json` of the release PR. See hack/ci/testdata/release-group/cases.json for complete examples.

`active` and `proposed` simulate the two cut rules. `procedure` is the hold of the release procedure, which can also stop a
PR that the active rule allows.

The script only checks that the record is consistent. It does not compare the trees, paths and PRs with Git or GitHub. A
real gate must verify them first.
"""

import argparse
from datetime import datetime
import json
from pathlib import Path
import re
import sys

REPOSITORY = "kubebao/openbao-operator"
MANIFEST = ".release-please-manifest.json"  # A change to this file starts a release after the merge.
SHA = re.compile(r"[0-9a-f]{40}")
RULES = ("active", "proposed")


def strings(value):
    """Return a list of unique, nonempty strings. Reject any other value, such as null or one string."""
    if not isinstance(value, list) or not all(isinstance(item, str) and item for item in value) or len(set(value)) != len(value):
        raise ValueError(f"expected a list of unique names, found {value!r}")
    return value


def group_problems(group):
    """Return why the record does not describe one complete group."""
    target, candidate, members, commits = (group[name] for name in ("target", "candidate", "members", "commits"))
    found = []

    def expect(condition, message):
        if not condition:
            found.append(message)

    expect(datetime.fromisoformat(group["formed_at"]).tzinfo, "the time of the group has no time zone")
    expect(re.fullmatch(r"\S+", target["ref"]), "the group has no target branch")
    history = [target["sha"], *(commit["sha"] for commit in commits)]
    expect(all(SHA.fullmatch(sha) for sha in (*history, candidate["tree"], *(member["head"] for member in members),
                                              *(commit["tree"] for commit in commits))), "the group has an invalid commit or tree")
    expect(len(set(history)) == len(history), "the group repeats a commit")
    numbers = [member["number"] for member in members]
    expect(numbers and all(type(number) is int and number > 0 for number in numbers) and len(set(numbers)) == len(numbers),
           "the group must list each PR once")
    owners = [commit["pull_request"] for commit in commits]
    expect(all(type(owner) is int for owner in owners) and owners == numbers, "the commits and the PRs of the group differ")
    for parent, commit in zip(history, commits):
        expect(commit["parent"] == parent, f"commit {commit['sha'][:12]} does not follow {parent[:12]}")
    expect(commits and (commits[-1]["sha"], commits[-1]["tree"]) == (candidate["sha"], candidate["tree"]),
           "the last commit is not the tested commit")
    for member in members:
        expect(member["base_ref"] == target["ref"], f"PR {member['number']} targets {member['base_ref']}, not {target['ref']}")
        expect(isinstance(member["head_repository"], str) and member["head_repository"], f"PR {member['number']} has no head repository")
        expect(strings(member["files"]), f"PR {member['number']} lists no files")
    # A commit can change fewer paths than its PR, or none, but only if an earlier commit of the group changed the others.
    files = {member["number"]: set(member["files"]) for member in members}
    changed, tree = set(), None  # The record does not contain the tree of the target.
    for commit in commits:
        name, paths, listed = commit["sha"][:12], set(strings(commit["paths"])), files.get(commit["pull_request"], set())
        extra, omitted = sorted(paths - listed), sorted(listed - paths - changed)
        expect(not extra, f"commit {name} changes paths that its PR does not list: {', '.join(extra)}")
        expect(not omitted, f"commit {name} omits paths of its PR that no earlier commit changed: {', '.join(omitted)}")
        expect(tree is None or bool(paths) == (commit["tree"] != tree), f"the paths and the tree of commit {name} disagree")
        changed, tree = changed | paths, commit["tree"]
    return found


def release_problems(group, report):
    """Return why the readiness report does not cover the release PR that is alone in this group."""
    member, commit = group["members"][0], group["commits"][0]
    found = []
    if member["head_repository"] != REPOSITORY:
        found.append(f"release PR {member['number']} comes from {member['head_repository']}")
    if report is None:
        return [*found, f"release PR {member['number']} has no readiness report"]
    candidate = report["candidate"]
    found += [f"the readiness report has {name} {actual}, not {wanted}" for name, actual, wanted in (
        ("PR", candidate["pull_request"], member["number"]), ("head", candidate["head"], member["head"]),
        ("target branch", candidate["base_ref"], group["target"]["ref"]), ("base", candidate["base"], group["target"]["sha"]),
        ("tree", candidate["merge_tree"], commit["tree"])) if (type(actual), actual) != (type(wanted), wanted)]
    if datetime.fromisoformat(report["observed_at"]) < datetime.fromisoformat(group["formed_at"]):
        found.append("the readiness report is older than the group")
    ready = not strings(report["blocking"])
    rules = [report["cut_rules"][rule] for rule in RULES]
    clear, step = report["procedure"]["clear_to_merge"], report["procedure"]["next"]
    if report["ready"] is not ready or any(
            rule["simulation"] is not True or rule["eligible"] is not (not strings(rule["missing"]))
            or (rule["eligible"] and not ready) for rule in rules):
        found.append("the readiness report contradicts itself")
    # The procedure is stricter than the active rule: it also rejects an approval that is older than the qualification.
    if not isinstance(step, str) or step != report["decision"]["name"] or clear is not (step == "merge") or (
            clear and not report["cut_rules"]["active"]["eligible"]):
        found.append("the procedure in the readiness report contradicts its decision or its rules")
    return found


def decide(group, report=None):
    """Decide for both cut rules. Every unreadable or missing field rejects the group."""
    missing, step = {rule: [] for rule in RULES}, None
    try:
        if (group["schema_version"], group["kind"]) != ("1", "release-group"):
            raise ValueError("not a release group")
        # Use the files of each PR. A later PR can revert the manifest, so the final diff can hide a release.
        releases = [member["number"] for member in group["members"] if MANIFEST in member["files"]]
        problems = group_problems(group)
        if releases and len(group["members"]) > 1:
            problems.append(f"release PR {', '.join(map(str, releases))} must be alone in its group")
        elif releases and not problems:
            problems = release_problems(group, report)
            if report is not None:
                missing = {rule: report["cut_rules"][rule]["missing"] for rule in RULES}
                step = report["procedure"]["next"]
    except (KeyError, TypeError, ValueError, AttributeError, IndexError) as error:
        releases, problems = [], [f"the record is incomplete: {type(error).__name__}: {error}"]
    return {"schema_version": "1", "kind": "release-group-decision", "rehearsal": True, "releases": releases, "problems": problems,
            # A group without a release has no release procedure.
            "procedure": {"clear_to_merge": not problems and step == "merge", "next": step} if releases else None,
            **{rule: {"simulation": True, "allowed": not problems and not missing[rule], "missing": missing[rule]} for rule in RULES}}


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--group", type=Path, required=True, help="record of the merge group")
    parser.add_argument("--report", type=Path, help="readiness.json of the release PR in the group")
    args = parser.parse_args(argv)
    try:
        group, report = (json.loads(path.read_text()) if path else None for path in (args.group, args.report))
    except (OSError, ValueError) as error:
        print(f"error: {type(error).__name__}: {error}", file=sys.stderr)
        return 2
    decision = decide(group, report)
    print(json.dumps(decision, indent=2))
    # A hold of the release procedure also counts, so that a simulated result alone never looks like a permission.
    return 0 if decision["active"]["allowed"] and (decision["procedure"] is None or decision["procedure"]["clear_to_merge"]) else 1


if __name__ == "__main__":
    sys.exit(main())
