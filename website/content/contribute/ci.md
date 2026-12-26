---
title: Understand pull-request CI
description: See which checks run on a pull request, how to reproduce them locally, and how to request more E2E coverage.
weight: 5
verifiedBy:
  - .github/workflows/ci.yml
  - .github/workflows/ci-label-dispatch.yml
  - .github/workflows/codeql.yml
  - .github/workflows/nightly.yml
  - .github/workflows/scorecard.yml
  - mk/ci.mk
  - mk/development.mk
  - hack/tools/openbao_component/main.go
  - hack/tools/openbao_component/openbaotest/docker.go
  - hack/tools/ci_checks/main.go
  - hack/tools/ci_checks/preview.go
  - hack/tools/ci_checks/routes.go
  - hack/tools/ci_checks/group.go
  - hack/tools/ci_checks/results.go
  - hack/tools/ci_checks/results_compare.go
  - hack/ci/configure-e2e-lane.py
  - hack/ci/route-paths.sh
  - hack/ci/compare-plan.sh
  - test/e2e/suites.yaml
---

Pull-request CI selects checks from changed paths, including both sides of a rename. `CI Required` validates
the recorded plan for that run. It fails if a selected job fails, is cancelled, is missing, or is skipped.
Changes confined to the documentation site normally skip cluster E2E tests.

To reproduce the cluster-independent checks locally, run the [local baseline](../setup/#establish-the-local-baseline).
`operator:ci-core` runs `make ci-core`, which needs Docker because it builds and scans the images.

## Preview a change

Run `make ci-plan` from the repository root with Go, Bash, Git, and a version of grep that supports `-zE`.
The command prints JSON. It uses the local `origin/main` ref without fetching it. The preview combines the
paths changed between the base and HEAD with staged, unstaged, deleted, and nonignored untracked paths.
It includes both sides of renames and keeps a staged path even if a later edit cancels the change.

Read `expected.checks` for the jobs that feed the CI gate. A value of `false` means the job is excluded.
`reasons` lists the event, routing outputs, or requests that select each job. `lanes` lists the complete
matrix rows, including the effective filters, versions, images, and scenario IDs from the checked-in E2E catalog. An empty matrix has an `expected.e2eExclusionReason`.
The preview does not run tests or regenerate the catalog.

To compare committed changes, start with a clean checkout and set `CI_PLAN_BASE` to the base SHA from
the event. CI compares the base directly to the PR head. When you check out GitHub's tested merge commit,
also set `CI_PLAN_HEAD` to its second parent. The plan records the tested commit in `expected.sha`.

The target branch can advance between the event and the merge. The first parent of the merge is then newer than
the base SHA from the event. The plan records it as `testedBase` and still compares from `base`, so changes from
the target do not select jobs. The preview fails if the merge has another PR head, does not have exactly two
parents, or has a first parent that is neither the event base nor a descendant of it.

```sh
make ci-plan CI_PLAN_MODE=committed CI_PLAN_BASE="$base_sha"
make ci-plan CI_PLAN_FORK=true CI_PLAN_LABELS=ci:backup,ci:seal
make ci-plan CI_PLAN_MODE=committed CI_PLAN_EVENT=workflow_dispatch CI_PLAN_BASE= CI_PLAN_MANUAL=backup,seal
```

The default event is a same-repository pull request without labels. Use `CI_PLAN_EVENT=push` in committed
mode with the previous main SHA for a push. Manual runs have no base. They accept `full`, `backup`,
`upgrade`, `hardened`, and `seal` as comma-separated requests.

### Compare the path matchers

`hack/ci/route-paths.sh` selects the CI routes. The Go matcher in `hack/tools/ci_checks/routes.go` applies the
same rules for comparison and does not select CI jobs. When you change a pattern in one matcher, change it in
the other. Both read the `hack/ci/e2e-*-paths.txt` files. `make test-ci-tools` fails if the matchers disagree on
a tracked file outside `vendor/`.

Set `CI_PLAN_MATCHER=go` to build the plan with the Go matcher. In this plan, `unrouted` lists the changed paths
that match no rule.

Save both plans outside the checkout. The preview includes untracked files, so a plan saved in the checkout
changes the next result. This example requires `jq`:

```sh
plans="$(mktemp -d)"
make ci-plan > "$plans/shell.json"
make ci-plan CI_PLAN_MATCHER=go > "$plans/go.json"
for matcher in shell go; do
  jq -S 'del(.matcher, .unrouted)' "$plans/$matcher.json" > "$plans/$matcher-compare.json"
done
diff "$plans/shell-compare.json" "$plans/go-compare.json"
```

If the matchers agree, `diff` prints nothing and exits with status 0. On macOS, the shell matcher can miss
a path that contains a newline because BSD grep handles it differently from GNU grep in CI.

After validation, **CI Measurement (advisory)** compares the shell and Go plans with the recorded routing
outputs, job expectations, and E2E matrix. Inspect the `ci-change-plan-<attempt>` artifact for both plans
and any differences. If a rerun reuses an earlier routing or matrix job, the comparison reports that it
cannot verify the current attempt. Comparison failures do not affect the CI gate. If the shell preview fails, the
step summary gives the reason or names the log to read. There is then no plan, so CI skips the results
comparison below.

### Compare results with the plan

**CI Measurement (advisory)** also compares the plan with the jobs, E2E reports, and artifacts of the current run
attempt. It writes `results.json` to the `ci-change-plan-<attempt>` artifact. `CI Required` remains the merge gate.

Each planned job needs one successful result. Each planned E2E lane needs one set of reports for its exact matrix row,
and each case in that lane must pass once. A case planned on two Kubernetes minors needs two results. The reports must
come from the tested commit and the same run and attempt. `lane.json` in each E2E artifact records the matrix row,
images, run, and attempt that the lane used.

| Status | Meaning |
| --- | --- |
| `passed` | This attempt ran all planned work successfully. |
| `incomplete` | Nothing failed, but `inherited` lists jobs reused from an earlier attempt, or `unverified` lists jobs without the start time needed to rule that out. |
| `failed` | `problems` lists missing, duplicate, skipped, cancelled, failed, or mismatched results. |

`unmeasured` lists successful work without a recorded duration. It does not change the status. On a rerun, a job
without a start time is also `unverified`, because the start time shows which attempt ran it. The record has no times
for inherited jobs. If a required record is missing, the comparison stops without a `results.json`. Do not treat this
as a pass. Manual and label-triggered runs have the scope `supplementary` and do not replace a required result.

Replay the examples from the repository root. The first command passes. The second fails because one case was skipped
on Kubernetes 1.36, although the recorded gate succeeded:

```sh
examples=hack/tools/ci_checks/testdata/results
replay() {
  go run ./hack/tools/ci_checks results --artifacts "$examples" --event "$examples/event.json" \
    --workflow "$examples/ci.yml" --sha "$(printf 'c%.0s' {1..40})" --tree "$(printf 'd%.0s' {1..40})" \
    --parents "$(printf 'b%.0s' {1..40}) $(printf 'a%.0s' {1..40})" --merge-base "$(printf 'b%.0s' {1..40})" \
    --run-id 1001 --attempt 1 --out /tmp/results.json "$@"
}
replay
replay --reports "$examples/failed-reports"
```

Take `--sha`, `--tree`, `--parents`, `--run-id`, and `--attempt` from the checkout and the run that you want to
verify, not from the downloaded records. For a pull request, set `--merge-base` to the output of `git merge-base` for
the event base and the first parent. It must be the event base.

For a merge group, set `--group` to the participants recorded when the group formed and generate `plan.json` from the
checkout. The comparison uses the commits in that plan to check the member order and that each group commit contains
the listed pull request head.

### Merge groups

`main` has no merge queue. CI, CodeQL and the Release Group Gate have `merge_group` triggers for `main`, but GitHub
starts them only if a maintainer enables a queue. That is a separate decision. The checks for pull requests, pushes and
manual runs do not change.

The event names the group commit and the commit before it, but no pull requests. `hack/ci/merge-group.py` starts at the
tip of `main` and finds the pull request of each commit from the queue branch
`gh-readonly-queue/main/pr-<number>-<parent>`. It then checks that:

- Each commit is one squash commit on the commit before it.
- The pull request is open, targets `main`, and has the same head in the API and in Git.
- A merge of that head into the parent gives the tree of the commit.
- All of this, including the labels, is unchanged at the end of the check.

If one of these points fails, the job fails and the group cannot merge. If the queue still contains the group, rerun
the job.

The CI plan of a group combines the paths and `ci:` labels of all its pull requests, even if a later one reverts a
change. Every group passes its E2E images between jobs as artifacts and never publishes them to the registry. CodeQL
analyzes all four language groups on the group commit.

Before you enable a queue, prove these assumptions with a rehearsal:

- GitHub documents only the `gh-readonly-queue/main` prefix. The rest of the branch name comes from earlier rehearsals.
- The workflow token can read pull requests, checks and approvals with the current read permissions.
- GitHub lists the pull request on each `Release PR Gate` run while that pull request is in the queue.
- The branches of all entries still exist when the jobs start.
- GitHub runs the workflow files from the group commit. A pull request that changes them also changes the checks of its
  own group, so these checks cannot guarantee their own isolation. Their review stays essential, and maintainers must
  [keep release PRs separate from workflow changes]({{< relref "/contribute/release.md#release-prs-in-a-merge-group" >}})
  before a pull request enters the queue.

### Preview a merge group

The preview can plan several pull requests as one group. Check out the group head and describe the group in a JSON file outside the checkout, such as `/tmp/group.json`:

```json
{
  "target": "<target branch commit before the first member>",
  "base": "<base commit from the event>",
  "head": "<group head commit>",
  "members": [
    {"number": 101, "head": "<PR head>", "commit": "<commit in the group>", "fork": false, "requests": []},
    {"number": 102, "head": "<PR head>", "commit": "<commit in the group>", "fork": true, "requests": ["ci:seal"]}
  ]
}
```

```sh
make ci-plan CI_PLAN_MODE=committed CI_PLAN_EVENT=merge_group CI_PLAN_BASE="$target_sha" CI_PLAN_GROUP=/tmp/group.json
```

CI stores this file as `group.json` in the `ci-routing` artifact. Use full commit SHAs. Set `CI_PLAN_BASE` to the same commit as `target`. Record this commit when the group forms.
The target branch can advance to an earlier member, and a later replay from that commit would leave the member out.

List every member in order, including members already contained in the event base. The plan
combines the paths and requests of all members, even if a later member reverts a change. The preview rejects
missing or reordered members. If a path matches no rule, the plan selects every route and the full E2E matrix.
Each matcher decides this with its own rules. If the group needs E2E images, the plan selects the fork image jobs,
which use artifacts. `fork` in the plan shows whether a member comes from a fork.

## Pull-request jobs

| Job | Local command |
| --- | --- |
| Lint | `make lint-ci` |
| Verify Formatting, go.mod/go.sum, Go Toolchain Sync, vendor/ | `make verify-fmt verify-tidy verify-go-toolchain-sync verify-vendor` |
| Verify Generated Artifacts | `make verify-generated` |
| API Contract | `make verify-api-contract` |
| Unit Tests | `make test` |
| Envtest Integration | `make test-ci` |
| OpenBao Policy 2.6.5 and 2.7.4 | `make test-policy-reconciliation-openbao POLICY_TEST_OPENBAO_IMAGE=openbao/openbao:<version>` |
| OpenBao TLS 2.7.4 | `make test-tls-key-exchange-openbao` |
| OpenBao Controller JWT 2.6.5 and 2.7.4 | `make test-controller-jwt-openbao OPENBAO_JWT_TEST_IMAGE=openbao/openbao:<version>` |
| Fuzz Smoke | `make fuzz` |
| OpenBao Config Compatibility | `make verify-openbao-config-compat` |
| Security, Dependency Licenses | `make vulncheck semgrep-ci license-check` |
| Workflow Lint | `make verify-workflows` |
| Docs Build | `make docs-build` |
| Helm Chart, Helm E2E Smoke | `make verify-helm`, `make helm-e2e-smoke` |
| Operator Upgrade E2E | `make test-e2e-operator-upgrade` |
| E2E lanes | `make test-e2e-ci E2E_LABEL_FILTER=...` (see [Run E2E tests](../testing/#run-e2e-tests)) |

`API Contract` rejects unclassified API fields, stale inventory snapshots, and breaking or review-required schema
changes against the latest released CRDs. `make report-crd-compatibility` prints a diagnostic report.

E2E lanes come from `test/e2e/suites.yaml`. Do not duplicate routing or version values in workflow logic. Run
`make e2e-ci-matrix` to see the full matrix, and `make test-ci-tools` after changing routing or reporting code.

### Investigate an OpenBao component failure

When CI selects the Go tests, it runs the five OpenBao checks in separate Docker jobs. Each job must pass
for `CI Required` and, on pushes to `main`, for the Edge candidate build. Unit Tests and Envtest Integration
can finish independently. To reproduce a component check, replace `<version>` with the version in the job name.

1. Open the first failing attempt. Match the job, revision, run and attempt to
   `component-<job>-<run>-<attempt>`. CI retains each artifact for seven days. A cancelled runner might stop
   before upload. A missing artifact or a skipped case leaves the check unverified.
2. Read the first failure before the cleanup steps. Check the phase, last completed operation, elapsed time,
   assertion location and Docker exit status when available. Docker exit 125 alone does not establish a cause.
   The author investigates assertions and timeouts, including failures followed by cancellation or a later pass.
3. Keep the original result. A partial rerun can inherit other jobs from an earlier attempt.
   Only consider one authorized retry of the affected job on the same revision after confirming an
   infrastructure interruption and checking all dependent effects, including possible Edge publication.
   If the evidence or authorization is unclear, stop and ask a maintainer.

### Changed E2E files

When you change a file under `test/e2e/`, CI adds the scenarios that run it to the lanes selected by the path
rules. A scenario file adds its own scenarios. A shared helper adds the scenarios in every file that uses it,
directly or through another helper. This includes helpers in other test packages, such as `test/utils/`. CI adds
every automatic scenario if it cannot determine the users, for example after a deletion or a change to suite
setup. Changes confined to the suite manifest, the generated catalog, Markdown files, or the Go tests of a helper
package add no scenarios.

CI also follows paths under `test/` that E2E code names, such as the Gateway API CRDs. The CSI hostpath manifests
add the scenarios of every lane with `installCSIHostPath`. If E2E code starts to use a fixture in another
directory, add its path to `hack/ci/e2e-fixture-paths.txt`. If automatic scenarios use a changed fixture that no
path rule covers, planning fails, even if another change or a label selects E2E. This also applies to a file under
`testdata/` or next to a helper's Go code that E2E code reads or embeds. Other files in these directories add no
scenarios, unless a rule lists them.

Write a fixture path in one expression that starts at `test`: a string, a `Join` call such as `filepath.Join`, or
strings added with `+`. A later part can be a variable. CI then selects the scenarios for every possible value. CI
cannot follow a path if `test` itself comes from a variable or if the parts come from a list. For a fixture in
`hack/ci/e2e-fixture-paths.txt` that no code visibly names, it adds every automatic scenario. If other code does
name the fixture, CI selects only the scenarios of that code.

`expected.e2eSelection.cases` in the `make ci-plan` output lists the added scenario IDs. Scenarios that need a
manual environment stay opt-in.

## Request more E2E coverage

CI selects backup, upgrade, security, provisioner, admission, controller, and seal coverage directly from paths.
Automatic labels such as `backup`, `upgrades`, and `controller` are for triage. Adding or removing them does not
change the plan.

Use the following labels to request additional E2E tests. When you open, reopen, or push to a pull request,
CI combines the active requests with the checks selected by the diff. Removing a request affects future plans.
It does not cancel a run or change its recorded checks.

| Label | Effect |
| --- | --- |
| `ci:full-e2e` | Run the full pull-request E2E set |
| `ci:backup` | Run the backup and restore lanes |
| `ci:upgrade` | Run the workload upgrade lanes |
| `ci:hardened` | Run the signed Hardened lane |
| `ci:seal` | Run the HSM, KMIP, and PKCS#11 lane |

On a same-repository pull request targeting `main`, adding a request label starts a separate run for that
request. If the branch moves before dispatch, the run rejects the old request. The push plans the new revision
with all active labels. Dependabot events do not dispatch extra runs.

For a manual run, select **CI** in GitHub Actions, choose the ref, and enable one or more `force_*_e2e` inputs.
Manual runs check the API contract and use the selected inputs without computing a pull request diff.
The optional PR number is for display. Manual and label-triggered runs report `CI Supplementary`. Each runs
independently and cannot cancel or satisfy `CI Required` on a pull request or on `main`.

### Set up request labels

Before using these requests, check that the repository has all five labels. A maintainer can create any
missing labels with the names in the table. Keep the existing triage labels.

Update older topic branches to include the isolated workflow before requesting extra runs. Earlier versions
of `ci.yml` can report `CI Required` on a manual run and cancel required validation. If the workflow rejects
`expected_head_sha`, update the branch first. Do not retry with the old inputs. The label dispatcher targets
only pull requests into `main`.

## Fork pull requests

For a fork, apply the request labels before the next push or reopen. Adding a label alone does not dispatch
a run against fork code. The next pull request run includes the active requests on the read-only fork path.

A maintainer approves workflow runs from external contributors. Fork runs use the same scenario selection
and report validation, but get read-only permissions and no secrets. Instead of pushing images to GHCR, they pass
images between jobs as workflow artifacts. Approval lets the workflow use runners; it does not make the
contributor's code trusted, so review workflow and action changes before you approve.

## Other workflows

| Workflow | When it runs | What it adds |
| --- | --- | --- |
| Nightly | Daily | Broader Kubernetes and OpenBao versions, the full E2E matrix, and a nightly channel build |
| Restore Compatibility | Daily | Restore scenarios against the 2.7.0 minimum and the latest stable OpenBao release |
| CodeQL | Pull requests, pushes, weekly | Code scanning for Actions, Go, JavaScript/TypeScript, and Python; `CodeQL Required` reports the result |
| Scorecard | Pushes to `main`, weekly | Advisory OpenSSF Scorecard results; not a merge or release gate |
| Release Candidate | Release PRs labelled `release:candidate` | The full release profile; see [Prepare a release]({{< relref "/contribute/release.md" >}}) |

Passing pull-request CI does not authorize publication. Edge, nightly, and release channels add their own
reproducibility, provenance, and signing gates; see [supply-chain controls]({{< relref "/contribute/supply-chain.md" >}}).
