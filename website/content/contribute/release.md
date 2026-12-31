---
title: Prepare a release
description: Maintainer runbook for qualifying, publishing, and verifying an OpenBao Operator release.
weight: 7
verifiedBy:
  - .github/workflows/prepare-backport.yml
  - hack/ci/prepare_backport.py
  - .github/workflows/prepare-release.yml
  - hack/ci/run-release-please-exact.js
  - hack/ci/release-please/proposal.cjs
  - .github/workflows/release-pr-gate.yml
  - .github/workflows/release-candidate.yml
  - .github/workflows/release-tag.yml
  - .github/workflows/release.yml
  - .github/workflows/reproducibility.yml
  - .github/workflows/post-release-verification.yml
  - hack/ci/check-release-pr-files.sh
  - hack/ci/check-release-artifact.sh
  - hack/ci/find-release-candidate-run.sh
  - hack/ci/resolve-release-candidate.sh
  - hack/ci/release-readiness.py
  - hack/ci/merge-group.py
  - hack/ci/release-group.py
  - hack/ci/create-release-tag-and-draft.sh
  - hack/ci/remove-unpublished-release.sh
  - hack/ci/verify-post-release.sh
  - test/fixtures/operator-upgrade/versions.env
  - hack/docs/release-docs.py
---

A release is qualified before it merges. The release-please PR runs the full release profile against its merge
commit. After merge, the tag workflow rebuilds the tagged commit, requires the qualified image digests and payload
bytes, and promotes the images by digest. No tests run after the tag.

## Choose the source branch

| Release | Source branch |
| --- | --- |
| Minor release candidate or first stable `X.Y.0` | Frozen `main` |
| Patch `X.Y.Z` or its candidate | `release-X.Y`, created from the published `X.Y.0` commit |

Create `release-X.Y` only after `X.Y.0` is published. The new branch becomes the only regular
maintenance line.

Plan 0.8.0 on `main`. Aim for three weeks of development and one week of stabilization. Publish a release candidate
(RC) publicly for each minor release and for meaningful runtime, security or lifecycle changes. Review RC feedback
before promotion. Run the full release profile for every stable release, even if the code matches the RC.
If a gate fails, delay publication and keep the current maintenance line.

| Change | Maintainer action |
| --- | --- |
| Urgent restore regression before 0.8.0 | Consider a narrow patch on `release-0.7`. No 0.7.2 release is scheduled. |
| Routine dependency update | Merge to `main` for the next minor. |
| Failed 0.8.0 qualification | Hold 0.8.0. Keep `release-0.7` as the regular maintenance line. |
| Migrator correctness fix during the exception | Qualify the fix on `release-0.7` without unrelated changes. |

Until 0.8.0 ships, reserve `release-0.7` for urgent security or data integrity fixes, regressions and broken
backup, restore or upgrade paths.

### Prepare a backport

Before rollout, provision `backport:consider` and `backport:0.7` in the repository. Confirm that the existing
release PR GitHub App can write contents and pull requests in this repository. If access is missing, stop
and request a separate permissions decision. Do not substitute a personal token.

1. Before merging on `main`, check the urgency and search for earlier attempts on `release-0.7`.
   Leave routine fixes unlabelled. Use `backport:consider` for an undecided fix. Replace it with
   `backport:0.7` only when you want the merge to start **Prepare Backport**. Applying a label after
   merge does not trigger the workflow.
2. Squash-merge the approved same-repository fix. Keep the numbered `fix` or `revert` subject.
   The workflow checks the signed commit, the labels at merge and at execution, and the latest stable
   release line. It rehearses a three-way merge in a bare repository before requesting an App token.
   A clean result can still differ from the fix the maintenance branch needs.
3. Open the draft against `release-0.7`. Check the source PR, squash SHA, target SHA, signed commit and
   sign-off. Compare the diff with the source and record urgency, compatibility and regression tests.
   Post `/review` on each revision. Require the draft's own DCO, CI Required, CodeQL Required and
   Gate Release PR Merge checks.
4. Before marking the PR ready for review, resolve findings and replace the generated title with a
   Conventional Commit title that describes the user-visible fix. Use that title for the squash commit
   because it becomes the changelog entry. Keep the `Backport-source` marker in the PR description.

Preparation never merges, tags, qualifies or publishes a release.

If a run stops, check open and closed PRs and the `backport/0.7-pr-<number>-<run>` branch first.
If a response was lost, rerun the same workflow run only after checking the target. It can resume at the
unchanged target or reuse its verified commit. It never resets an edited branch. If the target advanced,
compare the new base and any draft before proceeding. GitHub can move a branch while it creates a PR.

For an empty patch, link the earlier fix and stop. For conflicts, workflow edits, fork contributions or
unsupported changes, prepare a separate signed and signed-off fix manually if still needed. Include the
source PR and `Backport-source: <full squash SHA>` in the description. Apply the same review and CI rules.
For a release-only correction, link a follow-up issue or PR on `main` or document why it does not apply.

After publishing 0.8.0 and creating `release-0.8`, provision `backport:0.8`. Update the workflow filter,
tool line, fixtures and guidance together. Retire `backport:0.7` from regular use and reassess pending
requests individually. The stable release check stops automatic 0.7 preparation at publication.
Handle eligible migrator exceptions manually during the announced window.

### Support the 0.7.x migrator

Support for the 0.7.x API migrator ends on 30 April 2027. `main` no longer contains the migrator. Fix its security and
correctness problems on `release-0.7`, and accept no other changes there after publishing 0.8.0. Keep the published
0.7.x binaries, charts, images, checksums, signatures, attestations and migration guide available. Follow the
[migrator retirement policy](https://github.com/kubebao/openbao-operator/blob/release-0.7/cmd/api-migration/README.md#retirement-policy).

Before you publish 0.8.0, verify both parts of the upgrade path. Record the commits and link the passing results in the
release PR.

1. Run the full migration matrix on the `release-0.7` commit for the latest supported 0.7.x release.
2. Use the matching 0.7.x binary to migrate an installation from 0.6.3 and finish `commit`. Upgrade that
   installation to the 0.8.0 candidate. Verify existing data, workload ownership and controller authentication.
   `make test-e2e-operator-upgrade` follows this path.

Keep the full matrix available on `release-0.7` until support ends. Run it for each change that affects the migrator and
for every 0.7.x release. Link the passing results before you merge.

## Prepare before the release PR

A release PR can change only release metadata and documentation content: `.release-please-manifest.json`,
`CHANGELOG.md`, `charts/openbao-operator/Chart.yaml`, `release-notes/`, `website/content/`, `website/data/`,
`website/hugo.toml`, and `website/README.md`. Merge everything else, including code, CI, tests, fixtures, and docs
tooling, in a normal PR first.

Do these in normal PRs before the release PR:

- Refresh the operator upgrade baseline to the latest published stable release:

  ```sh
  make update-operator-upgrade-baseline BASELINE_VERSION=X.Y.Z
  ```

  Review the chart, manager, init, and migration CLI pins it writes to `test/fixtures/operator-upgrade/versions.env`
  and the Hardened fixture. Qualification fails when the pins do not match the latest stable release below the
  candidate. `OPERATOR_UPGRADE_TARGET_RELEASE` in the same file sets the version that ordinary CI upgrades to;
  qualification supplies the candidate version instead.
- Add or update API migration fixtures only when a manifest migration needs coverage, and wire each fixture into a test.
- Make sure the documentation on the source branch describes the release. A minor release's documentation is the
  `website/content/docs/` tree on `main` at the release commit. Update the documentation lines in
  `docs/reference/release-lifecycle.md` for the routes that the new minor release adds and retires. Replace links to
  the retiring line.

Review current `main`, Nightly, and performance results before you start.

## Write the release content

- Let release-please generate `CHANGELOG.md`. For a patch, describe the user-visible fix in the squash title.
  The title becomes the changelog entry.
- Put the human summary, upgrade notes, and migration callouts in `release-notes/X.Y.Z.md`. Release candidates use their
  exact version, such as `release-notes/X.Y.Z-rc.1.md`. The tag workflow puts this file at the top of the GitHub
  Release body.
- For 0.8.0, check that the stable section compares `0.7.0...0.8.0` and retains each RC and archived patch
  section below it. Prepare Release uses the previous minor release on `main` even when the last RC contains
  all the changes. On a maintenance branch, promotion uses the latest stable release on that line.
- While preparing, mark unpublished content and unfinished qualification as pending. Replace those notices with the
  final status before you authorize publication. Do not write pass claims in advance.

## Preview and refresh a proposal

Run **Prepare Release** from `main`. Specify the exact version. The default `preview` operation writes a changelog
preview to the run summary with read-only permissions. It does not create a branch, PR or tag.

```sh
gh workflow run prepare-release.yml --ref main -f version=0.8.0-rc.1 -f operation=preview
```

The workflow reads the manifest on the selected source branch. It prepares 0.8.0 RCs and stable on `main`.
Until stable 0.8.0 is published, including during RC testing, 0.7.x patches use `release-0.7`. After publication,
regular patches use `release-0.8`. For a 0.7.x migrator fix after that transition, confirm `migration_only=true`.
The exception ends after 30 April 2027 (UTC), the cutoff in `hack/ci/release-please/proposal.cjs`. Later requests fail.

Before the first write on a maintenance line, retire its push workflow and marker workflow in a separate
reviewed change. Updating `main` alone leaves old workflows active on existing branches. Prepare Release
blocks writes while either legacy workflow remains on the source branch. Check for open legacy marker PRs,
release PRs and leftover proposal branches. Reconcile them before creating a proposal. If preparation stops
after creating a branch, inspect its commit and any associated PR before deciding whether to remove it.

After a late fix, preview the same version again. To regenerate the metadata on the existing PR, use
`operation=refresh` and set `expected_head` to the full current PR head SHA. Refresh replaces the generated
changelog, chart, manifest and PR body. Save edits first. Move handwritten files off the branch and remove
`release:candidate` and `release:ready` before refreshing. Restore the reviewed notes afterward and qualify
the new head. If the branch update succeeds but the PR body or labels are stale, retry the refresh with the
new head SHA. The workflow repairs the PR metadata without another commit only if the generated tree matches
and the current source commit is a parent of the proposal head. If the source advances, refresh includes the
new source commit even when the generated files stay the same.
Normal pushes on branches with the new workflow do not open or refresh proposals.

## Run the release

1. **Create the proposal.** Review the preview and freeze the source branch. Run **Prepare Release** from
   `main` with the same version and `operation=create`. For example, to propose the first RC, run

   ```sh
   gh workflow run prepare-release.yml --ref main -f version=0.8.0-rc.1 -f operation=create
   ```

   The release PR App opens one draft PR. Verify its source branch, version and generated changes.
   Preparation does not create a tag or authorize qualification or publication.
2. **Complete the release PR.** Commit the release notes and website pages to the release PR branch. Check that the
   manifest, `CHANGELOG.md`, and the chart `version`, `appVersion`, and Artifact Hub annotations agree.
   In GitHub, select **Ready for review** to take the PR out of draft before qualification.
   This action is separate from adding `release:ready` after qualification.
3. **Qualify it.** Add the `release:candidate` label when the content is complete and the base branch is frozen. After
   the API checks pass, approve **Approve Candidate Publication** in the `release-candidate` environment. That approval
   lets the run push candidate images under technical tags; it does not publish a version.
4. **Wait for `Qualified Release Candidate`.** The workflow runs the API contract and generated-file checks,
   govulncheck, Semgrep, two independent image builds, Trivy scans, the release-gate E2E matrix, the previous-stable
   operator upgrade, provenance verification, and byte-for-byte reproducibility of images and payloads.
   On `release-0.7`, the workflow also runs the core API migration E2E scenarios.
   The `release-candidate` artifact retains digests and payloads for 30 days.
5. **Verify migration results.** Only for 0.7.x releases during the migration support window, run the
   [full migration matrix](https://github.com/kubebao/openbao-operator/blob/release-0.7/cmd/api-migration/README.md#run-the-scenarios)
   with the 0.7.x tooling on the same merge commit as the qualified candidate. Include the PKCS#11 and KMIP cases.
   Record the commit and link the results in the release PR. This is a manual check. If any result is missing,
   failed or from a different commit, withhold approval and leave `release:ready` unset.
   For every release, [preview the website](https://github.com/kubebao/openbao-operator/blob/main/website/README.md#preview-a-release)
   with the qualified merge commit as the source and `main` as the documentation base. Fetch that commit and compare
   it with the qualification run, as described there. If they differ, stop and qualify the PR again. Do this before
   you merge the PR. Review the rendered notes and manual. Keep `result.json` for step 10.
6. **Approve and mark ready.** [Create the readiness report](#create-the-readiness-report) and resolve every blocking
   check. The only exception is a full migration matrix that ran outside GitHub Actions, as
   [described below](#record-a-local-migration-matrix). Review the current head as `dc-tec`, then add
   `release:ready`. The `Release PR Gate` requires the label, the path rule, and a passed `Qualified Release Candidate` run for the current head with a
   `dc-tec` environment approval. If qualification finishes after the gate runs, remove and re-add `release:ready`.
7. **Merge.** The manifest change triggers `Release Tag`. It creates a GPG-signed annotated tag and a draft GitHub
   Release.
8. **Approve publication.** Approve **Approve Release Publication** in the `release-publish` environment. The
   `Release` workflow then rebuilds the three images at the tag, requires the qualified digests and payload bytes,
   promotes the images by digest, signs the images and the OCI chart, uploads the assets, and publishes the release.
9. **Verify.** `Post-Release Verification` runs automatically. Check its result on the release PR.
10. **Publish the documentation.** Release workflows do not deploy the site. After verification passes,
    [prepare the documentation change](https://github.com/kubebao/openbao-operator/blob/main/website/README.md#after-a-stable-release)
    from the signed tag, the verification evidence and the matching preview. Review the patch, correct the wording and
    open a separate PR to `main`. The patch adds the release page and the changelog section, and pins the documentation
    line to the new tag. It leaves the release manifest and chart unchanged. Merge the PR manually to deploy the site,
    then check the deployed routes listed in the result. A release candidate has a preview but no documentation PR.

{{< callout type="warning" title="Every push restarts qualification" >}}
Each new head of the release PR needs its own qualification run and its own `release-candidate` approval. That
includes your commits for notes and pages, a proposal refresh, and updates after the base
branch moves. Rerun failed jobs to retry a flaky lane; a rerun qualifies the same head. A head that is behind its base
branch is rejected, because the tag rebuild must reproduce the qualified tree.
{{< /callout >}}

A rerun of failed jobs reuses the run's successful jobs and unexpired binary bundles. Candidate discovery accepts the
run when its final qualification job succeeded and its approval step succeeded, on this or an earlier attempt of the
same run at the same head. Rerunning the protected approval job requires another approval.

If the candidate packaging job runs again, it reuses the retained `release-candidate` bundle only if every file
matches. If no bundle is available, a retry can upload one only when earlier attempts skipped the upload or did
not run the packaging job. A failed or cancelled upload can leave a bundle behind. If the bytes differ or the
upload history is inconclusive, investigate and start a new qualification run before merging.

The gate runs its scripts from the default branch, not from the release PR or its base branch. A patch PR against
`release-X.Y` is therefore checked by `main`'s gate scripts.

## Create the readiness report

`hack/ci/release-readiness.py` compares the evidence for one candidate with the revision that you intend to release.
The report is advisory. It adds no label, approval, or tag, and it does not change the Release PR Gate.

Create the report after qualification and the documentation preview. You need `gh`, Go, Hugo, the release tags, and a
clean checkout of the reviewed `main`. Run every command in this section from that checkout. Do not check out the
release PR or run its scripts. The E2E plan and reports expire after seven days. Collect them before then.

1. Record the target branch and the commits that you reviewed. Take the branch from
   [Choose the source branch](#choose-the-source-branch), not from the PR or the evidence. Use `main` or `release-X.Y`,
   without `origin/`. Two branches can have the same tip, and the qualification run records the base commit but not the
   name of the branch.

   ```sh
   pr=<PR number>
   base_ref=<target branch of this release>
   base=<tip of that branch that you reviewed>
   head=<PR head commit that you reviewed>
   ```

2. Compare the recorded commits with GitHub, and check the paths that the PR changes:

   ```sh
   git fetch origin main "${base_ref}" "refs/pull/${pr}/head"
   test "$(git ls-remote origin "refs/pull/${pr}/head" | cut -f1)" = "${head}" && echo "head matches"
   git merge-base --is-ancestor "${base}" "${head}" && echo "head contains base"
   git diff --name-only --no-renames "${base}" "${head}" | bash hack/ci/check-release-pr-files.sh && echo "paths allowed"
   tree="$(git rev-parse "${head}^{tree}")"
   ```

   Stop if one of the three messages is missing. If the PR is not merged yet, also check that its target branch did not
   move:

   ```sh
   test "$(git ls-remote origin "refs/heads/${base_ref}" | cut -f1)" = "${base}" && echo "base matches"
   ```

   If this message is missing, stop and qualify the updated PR. Skip this check for a report after the merge, because
   the merge moves the branch. Use the base that you recorded before the merge.

3. Generate the test plan from a snapshot of the reviewed base. The release PR cannot change the planner, so the plan
   must match the one that the qualification run used. The report compares them.

   ```sh
   snapshot="$(mktemp -d)" &&
     git archive --output "${snapshot}/base.tar" "${base}" &&
     tar -xf "${snapshot}/base.tar" -C "${snapshot}" &&
     make --silent -C "${snapshot}" E2E_SOURCE_SHA="${base}" e2e-release-matrix > <matrix file> &&
     echo "matrix generated"
   rm -rf "${snapshot:?}"
   ```

   Each command runs only if the previous one succeeded. If `matrix generated` is missing, discard the matrix file and
   stop. The last command removes the snapshot. Keep the matrix file and the recorded identities with the report.

4. Collect the evidence. This command only reads from GitHub.

   ```sh
   python3 hack/ci/release-readiness.py collect \
     --pull-request "${pr}" --run <Release Candidate run ID> --output <evidence file>
   ```

   After the downloads, the command reads the run and the PR again and records which run the gate selects. If the run,
   the PR head, its base, its state or the tip of its target branch changed, the report blocks. Collect the evidence
   again. One change is allowed: if the PR was already merged both times, the tip of its target branch can move. The
   report uses the label, reviews and checks as they are after the downloads.

   For a 0.7.x release, add `--migration-run <run ID>` with the Nightly run of the full migration matrix on the
   qualified merge commit. A run on the PR head does not count, even if both commits have the same tree. Wait until the
   Nightly attempt completes. Until then, the report calls its results provisional and keeps the check unverified. Only
   the migration cases count, so another failed Nightly job does not block the cut.

   If the matrix ran outside GitHub Actions, omit the option and [record the results](#record-a-local-migration-matrix).
5. Create the report. This command does not contact GitHub.

   ```sh
   python3 hack/ci/release-readiness.py report --evidence <evidence file> \
     --version X.Y.Z --base-ref "${base_ref}" --base "${base}" --head "${head}" --tree "${tree}" \
     --run <Release Candidate run ID> --attempt <attempt> --matrix <matrix file> \
     --preview <result.json of the preview> --docs-base <reviewed commit on main> --output <new directory>
   ```

The report blocks if the target branch differs from `--base-ref` before or after the downloads, also for a merged PR.
It shows the expected and the observed branch. The command stops if `--base-ref` is missing or invalid.

After a rerun, the report needs the E2E artifact of the latest execution of each lane. A lane that did not run again
keeps its earlier artifact. If two lanes share one job name, the report compares the number of jobs and artifacts for
each attempt. It keeps the check unverified if it cannot tell which lane lacks an artifact.

The output directory contains `readiness.md` for the review and `readiness.json` for tools. The command exits with
status 0 if no check blocks the cut, 1 if a check blocks it, and 2 if it cannot read the input.

| Status | Meaning | Blocks the cut |
| --- | --- | --- |
| `passed` | The evidence matches the candidate. | No |
| `blocked` | A required result failed or belongs to another candidate. | Yes |
| `unverified` | The evidence is missing, incomplete, or expired. | Only for a required check |
| `advisory` | The result needs a review, such as Nightly, performance, or a rerun. | No |

Read the details of the passed checks too. They list the upgrade actions, the cases outside the release plan, and
runtime budget warnings. In `readiness.json`, `later` lists evidence that exists only after the tag or publication, and
`decision` names the next decision and its owner.

The report describes the PR as it was before the downloads. The source tree, the required checks and the gate result
belong to that head. `Pull request observations`, and `pull_request` in `readiness.json`, also show the PR after the
downloads. If they differ, the report names the changed fields at the top and blocks. The exception is a PR that was
already merged both times. If only the tip of its target branch moved, the report shows both tips, does not name the
field as changed, and does not block for it. Evidence without an observation after the downloads stays readable, but
its candidate check is `unverified`.

`current_gate` shows the last gate result for the original head. `waiting_for` lists the label or approval that the PR
still lacked when it was last observed, at `waiting_head`. If the head changed, an approval of the new head counts there,
but the candidate stays blocked. The gate state is `held` when the gate failed and still waits for the `release:ready`
label or the approval. The state is `failed` when nothing is left to wait for, or when the report blocks the identity or
qualification.
The gate does not check the E2E cases, the bundle, the full migration matrix, or the preview. It can pass while the
report is not ready. Keep the hold until you resolve the difference or, for a local migration matrix
only, record it as described in the next section.

### Record a local migration matrix

The report cannot certify a full migration matrix that ran outside GitHub Actions. Its `full-migration` check stays
unverified and the report stays not ready. For a 0.7.x release, you can still complete
[step 5](#run-the-release) with these results if `full-migration` is the only blocking check. Comment on the release
PR with:

- The full SHA of the qualified merge commit that the matrix ran on, and the version of the 0.7.x tooling.
- The command, the date, and who ran it.
- The result of every case in the matrix, including PKCS#11 and KMIP, with links to the logs.
- A statement by `dc-tec` that they checked the results, and that the report leaves `full-migration` unverified.

If a case is missing or failed, or ran on another commit, withhold approval. This record covers only the migration
matrix. It does not replace another check, the review, `release:ready` or the publication approval.

### Compare the cut rules

`cut_rules` in the report simulates two rules for the merge. Both results are advisory. They change no gate and replace no
step of the release. Always complete the review, the `release:ready` label and the live `Release PR Gate`.

`procedure` is separate. `clear_to_merge` is true only if the next decision of the report is the merge. An `active` result
can be eligible while the procedure still holds the PR, for example when a rerun made the approval older than the
qualification. Then follow the procedure and approve the head again.

`clear_to_merge` also stays false for a [local migration matrix](#record-a-local-migration-matrix). The report names that
exception only if `full-migration` is the only blocking check and you supplied no run with `--migration-run`. It does not
know whether a run on GitHub Actions exists, so check that first and supply the run if there is one. The report cannot
check your local record. A supplied run that is failed, incomplete or malformed, or another missing result, has no
exception.

| Rule | Requires, in addition to complete evidence for an open PR and an unpublished version |
| --- | --- |
| `active` | `release:ready`, a last `dc-tec` review that approves the current head, and a passed `Release PR Gate` |
| `proposed` | The same review, submitted after the qualification passed and no later than `observed_at`, and an accepted gate result. No label. |

Both rules need complete evidence, so a [local migration matrix](#record-a-local-migration-matrix) leaves them
ineligible. If `full-migration` is the only blocking check, that section still permits the release. Its record, the
review, the label and the live gate stay mandatory.

The proposed rule accepts a gate that passed. If the label is missing, it also accepts a gate that failed, because the
active gate must fail then. The report does not know why the gate failed, so read the gate log. A gate that is running or
has no result is not accepted. This is a limit of the rehearsal: its `proposed` result still depends on the active gate.

The proposed rule rejects an approval in the same second as the qualification, because the recorded times do not show the
order. If you approve while the evidence is collected, collect it again. A rerun of the qualification on the same head
makes an earlier approval too old. The active gate does not notice that: it does not compare times, and a qualification
run does not start it. The proposed rule therefore needs a gate that also runs after each qualification.

`hack/ci/release-group.py` rehearses the same rules for a merge group. It requires a record of every PR and commit, and a
release PR must be alone in its group. It checks only that the record is consistent. A real gate must first verify the
Git trees and the PRs. The command exits with status 0 only if the `active` simulation allows the group and the procedure
does not hold its release PR.

Keep `release:ready` until a separate decision replaces it. To return to the current rule after such a change, restore
the label check in the gate, add the label again and rerun the gate. Do not merge a release PR in between.

### Release PRs in a merge group

`main` has no merge queue, so this section applies only after a maintainer enables one. `Release Group Gate` then
reports `Gate Release PR Merge` for each group on `main`.

The event names the group commit and the commit before it, but no pull requests. `hack/ci/merge-group.py` starts at the
tip of `main` and finds the pull request of each commit from the queue branch
`gh-readonly-queue/main/pr-<number>-<parent>`. It then checks that:

- Each commit is one squash commit on the commit before it.
- The pull request is open, targets `main`, and has the same head in the API and in Git.
- A merge of that head into the parent gives the tree of the commit.
- All of this, including the labels, is unchanged at the end of the check.

If one of these points fails, the job fails and the group cannot merge. If the queue still contains the group, rerun
the job. A group without a release PR passes after these checks. For a group with a release PR, the gate:

1. Requires that the release PR is the only member, comes from this repository, changes only the
   [allowed paths](#run-the-release), and that `main` is still the commit that it was qualified on.
2. Renders the documentation preview from the qualified merge commit, with the tools of `main` and without a token.
3. Collects the evidence and creates the readiness report again in this attempt of the job. An earlier report does not
   count. An earlier qualification of the same head and merge commit, and an approval after it, stay valid.
4. Requires a report with `clear_to_merge` and `merge` as the next decision.
5. Requires a passed `Release PR Gate` for this PR, before and after the report. See
   [Evidence from the PR gate](#evidence-from-the-pr-gate).
6. Requires that the qualification run, its attempt, and its merge commit are still the ones in the report.

The gate only reads. It runs its scripts from `main` and never checks out the group. It does not replace a step of
[Run the release](#run-the-release): review the preview, approve the head and add `release:ready` before you queue the
PR. Also check that DCO passed on the PR head. If the gate holds the group, remove the PR from the queue and resolve the
reason in the job log. Then queue it again.

The gate cannot protect itself from its own group. GitHub takes the workflow files from the group commit, so a PR in the
group that changes `release-group.yml` can also change or remove this check, including the rule that a release PR is
alone. Keep release PRs separate from workflow changes: before you queue a release PR, make sure that no queued PR
changes a file in `.github/workflows/`, and add none until the release has merged. Before you enable a queue, decide how
to enforce this before a PR enters it. A check in the group is not enough.

Before you enable a queue, prove these assumptions with a rehearsal:

- GitHub documents only the `gh-readonly-queue/main` prefix. The rest of the branch name comes from earlier rehearsals.
- The workflow token can read pull requests, checks and approvals with the current read permissions.
- GitHub lists the pull request on each `Release PR Gate` run while that pull request is in the queue.
- The branches of all entries still exist when the jobs start.

Releases from `release-X.Y` branches do not use a queue. This includes the supported 0.7.x patches from `release-0.7`,
with a Nightly run or a [local migration matrix](#record-a-local-migration-matrix).

#### Evidence from the PR gate

Another PR can have the same head commit as the release PR. GitHub then lists the gate runs of both PRs on that commit.
The group gate reads all pages of the runs and the checks, reads each run again, and requires that:

- Every run names exactly one PR, and the runs match the checks. A completed run can lack its check only if GitHub
  cancelled the run.
- Every run for the release PR is complete, and the current attempt of the last one passed.
- The collected evidence matches this history and lacks no newer result.

Runs of the other PR do not count, also if they wait or are still running. The report of the group uses only the result
for the release PR.

The gate holds the group if it cannot prove that the history is complete:

- A page is missing, short or repeated, or the total changes between two pages.
- The head has 1,000 or more runs or checks of the gate. GitHub returns at most 1,000 runs, so older ones can be
  missing.
- GitHub names no PR for a run, for example because that PR is closed, or names a PR that now has another head.

If a result arrived during the check, queue the PR again. In the other cases, the release PR can need a new head and a
new qualification. The gate reads each run once before and once after the report. A long history can therefore also
reach the hourly API limit of the workflow token. That holds the group too.

### Repeat the report before the merge

Collect the evidence again and create a new report immediately before the merge. The command reads GitHub in several
requests, so the evidence is not an atomic snapshot. The PR can also change after the last request. When you merge, check
these on GitHub yourself, whatever the report recommends:

- The PR is open and not a draft. Its head SHA and the name of its target branch match the `head` and `base_ref` that
  you recorded.
- The tip of that branch still matches the `base` that you recorded.
- `release:ready`, the `dc-tec` approval of the current head, and a passed `Release PR Gate` are all present.

If one of them differs, do not merge. Collect the evidence again, and qualify the PR again if its head or base changed.

## Review the manager image CBOM

Release packaging scans the digest-pinned manager image for cryptographic material stored in image files,
including the public CA trust bundle from the distroless base image. It produces one CycloneDX 1.7 Cryptography
Bill of Materials (CBOM) for each of `linux/amd64` and `linux/arm64`. Each report identifies the manager image
index digest and its platform.

The `release-candidate` workflow artifact includes both reports. Published releases include them as GitHub
Release assets alongside the SBOMs. Verify the files with the signed `checksums.txt`. Qualification checks
the reports' schema and byte reproducibility. The findings are advisory.

Use the [cryptography policy]({{< relref "/docs/security/cryptography.md" >}}) and
[listener configuration]({{< relref "/docs/configure/server.md#require-post-quantum-tls-key-exchange" >}}) for
algorithms used by operator code and OpenBao listeners. Those include generated ECDSA P-256 keys, certificate
validation, and configurable hybrid TLS key exchange. Actual negotiated groups and external trust chains require
deployment evidence.

## Handle a failed release

Inspect a failure before you rerun it. A byte or provenance mismatch stops publication even after approval. For a
transient infrastructure failure, rerun the failed jobs. Promotion accepts existing version tags and chart packages
only when they match the verified digests and bytes, and a rerun replaces partial draft assets.

If promotion has started and its staged assets are missing, rerun **Package Release Payloads** and its dependent
jobs. Packaging verifies the candidate digests and payload bytes again before it stages the assets. It does not
need a previous report. All publication and verification checks still apply.

Each successful packaging attempt stores `release-reproducibility-report-<attempt>`. Failed comparisons use
`release-reproducibility-report-failed-<attempt>`. The Reproducibility Report workflow selects the package used
by the successful release attempt. A promotion-only retry can reuse an earlier package. If its report is missing,
the reporting workflow stops. It never substitutes a report from another packaging attempt.

To fix an unpublished release:

1. Dispatch `Release Tag` with `operation=remove-unpublished`. Provide the `expected_tag_object_sha`, the
   `expected_commit_sha`, and the `failed_run_id`. The run must be failed, cancelled, or timed out, and its promotion
   job must never have started. The draft must be empty or already removed.
2. Open a fix PR against the release branch. Add `release:candidate` and wait for `Qualified Release Candidate`
   to pass on the replacement candidate.
3. For a 0.7.x release during the migration support window, repeat the full migration check in
   [step 5 of the release procedure](#run-the-release), even if the fix does not affect migration. Run the matrix
   on the replacement candidate's qualified merge commit. Record the commit and link the passing results in the
   fix PR. Do not reuse results from the superseded candidate.
4. For every release, [preview the website](https://github.com/kubebao/openbao-operator/blob/main/website/README.md#preview-a-release)
   again with the replacement candidate's qualified merge commit as the source and `main` as the documentation base.
   Fetch that commit from the fix PR and compare it with the replacement qualification run. If they differ, stop and
   qualify the fix PR again. Review the rendered notes and manual before you merge the fix. Keep the new `result.json`
   for the documentation change. The preview of the superseded candidate is stale.
5. Merge the fix only after all required checks pass. Before retagging, verify that the release branch head has
   the same tree as the qualified replacement candidate. If the tree differs, stop and qualify the new revision.
6. Dispatch `Release Tag` with `operation=create` and `tag_target=branch-head`. The branch head must descend from the
   release PR merge and carry the same version.

A published release cannot be corrected. Release a new version instead.

## Verify a release locally

The automatic verification checks the remote tag, required assets, the checksum signature, the OCI chart signature,
release-please label cleanup, and leftover release-please branches. It stores JSON evidence for 30 days. To run it
locally:

```sh
VERSION=X.Y.Z \
REPO=kubebao/openbao-operator \
EVIDENCE_OUT=dist/post-release-verification.json \
hack/ci/verify-post-release.sh
```

The script needs `gh`, `jq`, `git`, `sha256sum`, `cmp`, Docker Buildx, Helm, and `cosign`. For a release published
before the repository transfer, including 0.5.1 and earlier, also set `PUBLISHER_REPO=dc-tec/openbao-operator` and set
`EXPECTED_CHART_FILE` to the `Chart.yaml` from that release's tag. When you dispatch the workflow for such a release,
select `dc-tec/openbao-operator` as the publisher.

To verify individual artifacts, follow [Supply-chain verification](../../docs/security/supply-chain/).

If `artifacthub-repo.yml` changes, publish the repository metadata separately with `oras`:

```sh
oras push \
  ghcr.io/kubebao/charts/openbao-operator:artifacthub.io \
  --config /dev/null:application/vnd.cncf.artifacthub.config.v1+yaml \
  artifacthub-repo.yml:application/vnd.cncf.artifacthub.repository-metadata.layer.v1.yaml
```

If verification fails or publication state is unexpected, stop and follow the
[publishing incident runbook]({{< relref "/contribute/incident-response.md" >}}).

## Configure release approvals once

Both `release-candidate` and `release-publish` need these environment settings. Committing workflow YAML does not
configure them.

- Set `dc-tec` as the required reviewer and disable administrator bypass. The workflows check for an actual approval
  in the run's review history and fail when the environment is missing or unprotected.
- On `release-candidate`, disable **Prevent self-review** and allow the branch rule `refs/pull/*/merge`. The maintainer
  who adds the label must be able to approve the run.
- On `release-publish`, keep **Prevent self-review** enabled and keep the SemVer tag rules. The release-tag App starts
  this run, so the maintainer can still approve it.

Keep release PRs authored by the release-please App. The PR App may create release PRs but must not create
tags. The tag App needs contents write and the narrow tag-ruleset bypass, and no PR authority. It is the only identity
that should bypass the SemVer tag ruleset. Rotate both App keys and the release-tag GPG key independently.

See GitHub's documentation on
[environments](https://docs.github.com/en/actions/how-tos/deploy/configure-and-manage-deployments/manage-environments)
and [rulesets](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/available-rules-for-rulesets).
