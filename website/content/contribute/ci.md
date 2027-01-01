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
  - hack/tools/ci_checks/text.go
  - hack/tools/ci_report/attempt.go
  - hack/tools/ci_report/history.go
  - hack/tools/ci_report/main.go
  - hack/tools/ci_checks/routes.go
  - hack/tools/ci_checks/results.go
  - hack/tools/ci_checks/results_compare.go
  - hack/ci/configure-e2e-lane.py
  - hack/ci/route-paths.sh
  - hack/ci/compare-plan.sh
  - test/e2e/suites.yaml
---

Pull-request CI selects checks from changed paths, including both sides of a rename. `CI Required` validates
the recorded plan for that run. It fails if a selected job fails, is cancelled, is missing, or is skipped.

For pull requests to `main`, the merge queue runs the automatic E2E lanes, the operator upgrade test and fuzz tests
on the proposed merge commit. The queue skips two slow E2E scenarios. They run [nightly](#nightly) or on request
with `ci:full-e2e`.

| Event | What runs |
| --- | --- |
| Pull request to `main` | The fast checks that the changed paths select, plus the E2E suites that a [label](#request-more-e2e-coverage) requests |
| [Merge group](#merge-groups) | Full validation except for the two nightly E2E scenarios |
| [Push to `main`](#pushes-to-main) | The Edge build, without tests if a merge group tested the commit |
| [Nightly](#nightly) | What the merge queue does not test |

Only `main` has a merge queue. For other targets, including `release-X.Y` and integration branches, the pull request
runs the fuzz and E2E tests that the changed paths select. Documentation-only changes normally skip them.

Changing the target branch starts a new CI run, even if the head commit stays the same. Check the new run before
merging. A rerun of an earlier attempt uses the original target. Editing only the title or description leaves the
current run in place. The skipped `CI Metadata` check cannot satisfy `CI Required`.

To reproduce the cluster-independent checks locally, run the [local baseline](../setup/#establish-the-local-baseline).
`operator:ci-core` runs `make ci-core`, which needs Docker because it builds and scans the images.

## Preview a change

Run `make ci-plan` from the repository root with Go, Bash, Git, and a version of grep that supports `-zE`.
By default, the command prints a JSON plan for a pull request to `main` without labels. It uses your local
`origin/main` ref without fetching it. The preview combines paths changed between the base and HEAD with
staged, unstaged, deleted, and nonignored untracked paths.
It includes both sides of renames and keeps a staged path even if a later edit cancels the change.

Run `make ci-plan CI_PLAN_FORMAT=text` for a list of selected checks, reasons, local commands and omissions.
The text view uses the same plan as the default JSON output. It reports duration estimates as unknown because
the planner has no timing history. Local edits can change the plan without changing HEAD. Even a committed
preview describes inputs only. Check the tested SHA and attempt in Actions before using results.

The commands reproduce individual checks. Review the [E2E prerequisites](../testing/#run-e2e-tests) before
running a lane. A label filter alone does not set up its cluster, images or network. The text view omits
commands for filters that contain unsupported characters. Inspect the JSON instead of evaluating planner output.

Read `expected.checks` for the jobs that feed the CI gate. A value of `false` means the job is excluded.
`reasons` lists the event, routing outputs, or requests that select each job. `lanes` lists the complete
matrix rows, including the effective filters, versions, images, and scenario IDs from the checked-in E2E catalog. An empty matrix has an `expected.e2eExclusionReason`.
The preview does not run tests or regenerate the catalog.

For another target, set both `CI_PLAN_BASE_REF` and `CI_PLAN_BASE`. The branch name selects the CI policy.
The commit or ref sets the base for the diff. To preview a change against `release-0.7`, run these commands.

```sh
git fetch origin release-0.7
make ci-plan CI_PLAN_BASE_REF=release-0.7 CI_PLAN_BASE=origin/release-0.7
```

To reproduce a pull request event, start with a clean checkout. Set `base_ref` to the event's target branch name
and `base_sha` to its base commit ID. CI compares that commit directly to the PR head.
If you check out GitHub's tested merge commit, also set `CI_PLAN_HEAD` to its second parent.
The plan records the tested commit in `expected.sha`.

The target branch can advance between the event and the merge. The first parent of the merge is then newer than
the base SHA from the event. The plan records it as `testedBase` and still compares from `base`, so changes from
the target do not select jobs. The preview fails if the merge has another PR head, does not have exactly two
parents, or has a first parent that is neither the event base nor a descendant of it.

```sh
make ci-plan CI_PLAN_MODE=committed CI_PLAN_BASE_REF="$base_ref" CI_PLAN_BASE="$base_sha"
make ci-plan CI_PLAN_FORK=true CI_PLAN_LABELS=ci:backup,ci:seal
make ci-plan CI_PLAN_MODE=committed CI_PLAN_EVENT=workflow_dispatch CI_PLAN_BASE= CI_PLAN_MANUAL=backup,seal
```

For `CI_PLAN_EVENT=push`, use committed mode and an empty `CI_PLAN_BASE`.
Manual runs and merge groups also have no base. Manual runs accept `full`, `backup`, `upgrade`, `hardened`, and `seal`
as comma-separated requests.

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
as a pass. Manual and label-triggered runs have the scope `supplementary`. They do not replace a required result.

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

### Investigate a failed attempt

Unit, integration, and E2E jobs and the CI gate add a warning and a job summary on failure.
Inspect the first failed step before cleanup. On a group or a push to `main`, ask the integrator to check the
combined or landed revision. Preserve earlier failures when a retry passes. Check the original lane report
for selected skips after a failure. A skipped case provides no evidence that the case passed or failed.

Open `summary.json` in `ci-measurements-<attempt>`. Its `attemptEvidence` record uses version 1. The snapshot
excludes the measurement job itself. The later `results.json` compares the planned cases and artifacts.
A successful gate, a failed comparison and a partial retry can coexist. Missing required evidence still blocks
acceptance. The reports do not change GitHub check outcomes.

### Summarize a week of CI

Prepare a private JSON file with one entry per pull request for the interval. Use the GitHub REST run **attempt**
and its complete paginated job list for each workflow. Include failed, cancelled and superseded attempts.
Use each run and attempt pair once across the file, including shared group runs. Keep CodeQL, Edge publication
and operator benchmarks under their own workflow names. Omit unknown optional fields. Exclude logs and credentials.

This example shows the input shape with one observed job and no plan comparison.

```json
{
  "version": 1,
  "merges": [{
    "pr": 42,
    "reviewRequestedAt": "2026-01-02T10:00:00Z",
    "reviewedAt": "2026-01-02T10:05:00Z",
    "attempts": [{
      "workflow": "CI",
      "phase": "pr",
      "run": {
        "id": 1001, "run_attempt": 1, "event": "pull_request",
        "head_sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
        "created_at": "2026-01-02T10:00:00Z", "conclusion": "failure"
      },
      "relevantJobIDs": [23],
      "jobs": [{
        "id": 23, "name": "Unit Tests", "status": "completed", "conclusion": "failure",
        "created_at": "2026-01-02T10:00:02Z", "started_at": "2026-01-02T10:00:04Z",
        "completed_at": "2026-01-02T10:00:41Z"
      }]
    }]
  }]
}
```

Set `history` to the input path. Write the report outside the checkout.

```sh
out="$(mktemp -d)"
go run ./hack/tools/ci_report --history "$history" --json-out "$out/report.json" --markdown-out "$out/report.md"
```

The example reports a two-second wait, 37 seconds of execution and a failure 41 seconds after workflow creation.
The gate and coverage are unknown. Use these fields to complete the report.

- For each pull request, supply `openedAt`, `reviewRequestedAt`, `reviewedAt`, `queuedAt`, `decisionAt`,
  `mergedAt` and `mergeSHA` when available. Use RFC 3339 timestamps. Each entry in `checks` contains
  `name`, `conclusion` and `completedAt` for the reviewed revision. The report cannot infer required checks.
- Set `phase` to `pr`, `group` or `post-merge`. Group rebuilds count distinct group head SHAs after the first.
  Include `run_started_at` on retries. GitHub can assign new IDs to earlier executions. The reporter excludes
  inherited jobs and jobs of unknown origin from measured execution and first failures. Job rows retain their
  conclusions. A missing duration is null. A measured zero is 0. Job waits run from job creation to start.
  Concurrent execution times add up.
- List the jobs that test the changed behavior in `relevantJobIDs`. Otherwise the first relevant result stays
  unknown. Include job `steps` to preserve failures before cancellation. Feedback times start at workflow
  creation for attempt 1 and at the attempt start for retries. Use `diagnosis` only for a verified
  `operation-lock-timeout`. This records a symptom and leaves the cause open.
- Supply `testedSHA` separately from the event head. For CI, include the matching `results.json` object as
  `results`. The reporter checks the run, attempt and tested commit. It also checks the event, head and
  pull request number when the comparison supplies them.

`comparison` preserves the status from `results.json`. For `coverage` to pass, the current attempt must have
a successful `CI Required` gate and successful results for all listed jobs, including change detection.
Cancellation, duplicate lanes and missing case evidence invalidate passing coverage. Reused Edge or advisory
jobs mark the attempt as partial without changing required coverage.

The importer checks retries against the last attempt with passing coverage for the same pull request, run,
event, tested commit and plan digest. A retry must retain the recorded jobs and the same set of lanes and
case IDs per lane. The importer identifies a lane by its ID and Kubernetes version. Order does not matter.
A missing, failed or inconsistent comparison does not replace the previous evidence.

An extra validation job alone cannot establish that a required job is missing. Excluded jobs can succeed too.
The importer flags these rows for inspection and excludes the gate, Edge and advisory work from validation
counts. It cannot reconstruct missing plan inputs or prove completeness from job rows. Use the original plan
and the plan comparison to verify the selected jobs and cases.

### Merge groups

CI, CodeQL and the Release Group Gate have `merge_group` triggers for `main`. GitHub starts them only while a merge
queue is on for `main`.

Every group runs the same validation plan. The E2E matrix excludes `controller-jwt-renewal-recovery`
and `rolling-consecutive-execution-identity`. These scenarios run [nightly](#nightly) or on a PR with `ci:full-e2e`.
Changed paths and `ci:` labels do not change the group plan. The jobs pass the E2E images as artifacts and do
not publish them. CodeQL analyzes all four language groups on the group commit. The
[Release Group Gate]({{< relref "/contribute/release.md#release-prs-in-a-merge-group" >}}) decides whether a release PR
can merge.

GitHub runs the workflow files from the group commit. A pull request that changes them also changes the checks of its
own group, so review these changes with care.

To see the plan of a group, run this command from a clean checkout:

```sh
make ci-plan CI_PLAN_MODE=committed CI_PLAN_EVENT=merge_group CI_PLAN_BASE=
```

### Pushes to main

A merge queue moves `main` to the exact commit that a group tested. For each push, the `Detect Changes` job looks for a
merge group run of CI on that commit in which `CI Required` passed.

- If it finds one, CI skips the tests. Their result is on the group run, which the plan names in `testedBy`.
- If it does not, CI runs the same jobs and scenarios as for a group. This applies to a direct merge, to a merge while
  the queue is off, and when GitHub does not answer. A passing pull request run does not count.

The Edge candidate build waits for `CI Required` in both cases, and `Publish Edge` uses only a CI run that passed.

To see the plan of a push after a passed group, set `CI_PLAN_TESTED_BY` to the address of the group run:

```sh
make ci-plan CI_PLAN_MODE=committed CI_PLAN_EVENT=push CI_PLAN_BASE= CI_PLAN_TESTED_BY="$run_url"
```

## Pull-request jobs

| Job | Local command |
| --- | --- |
| Lint | `make lint-ci` |
| Repository Checks | `make verify-go-toolchain-sync verify-fmt verify-generated verify-e2e-manifest`, the API contract commands below, then `make license-check verify-tidy` |
| Unit Tests | `make test GO_PACKAGE_PATTERNS=./hack/...` |
| Envtest Integration, in three parts | `make test-ci` |
| OpenBao Components | Run the component commands below |
| Fuzz Smoke | `make fuzz` |
| OpenBao Config Compatibility | `make verify-openbao-config-compat` |
| Security (vulncheck, Semgrep, Trivy FS) | `make vulncheck semgrep-ci security-scan-fs` |
| Security (Trivy built images) | `make security-scan-built-images` |
| Workflow Lint | `make verify-workflows` |
| Docs Build | `make docs-build` |
| Helm Chart | `make verify-helm helm-test helm-e2e-smoke`, then `bash hack/ci/verify-openshift-helm.sh` |
| Operator Upgrade E2E | `make test-e2e-operator-upgrade` |
| E2E lanes | `make test-e2e E2E_LABEL_FILTER=...` (see [Run E2E tests](../testing/#run-e2e-tests)) |

A pull request to `main` skips Fuzz Smoke. It runs Operator Upgrade E2E and E2E lanes only with a request label.
If the PR changes a root Dockerfile or the root `.dockerignore`, CI builds and scans the shipped images.
Otherwise, the image scan uses the E2E Dockerfiles. The merge queue always builds and scans the shipped images.

`Unit Tests` covers the tooling in `hack/`. `Envtest Integration` runs all other unit tests with the integration tests, so
no test runs twice.

Lint, the test jobs and the Go analysis of CodeQL restore one build cache with compiled packages, lint results and
tools. Only Nightly saves it, on `main`, when the dependencies or tools changed. It contains no test results. Until
the next Nightly run, a pull request that changes `go.mod` compiles more and takes longer.

Run the API enforcement tests before checking the contract against the latest release.

```sh
go test -count=1 ./hack/tools/api_inventory ./hack/tools/crd_compatibility ./test/manifests/apicontract
make verify-api-contract
```

This check rejects unclassified API fields, stale inventory snapshots, and breaking or review-required schema
changes against the latest released CRDs. `make report-crd-compatibility` prints a diagnostic report.

`OpenBao Components` runs these commands against real OpenBao containers.

```sh
make test-policy-reconciliation-openbao POLICY_TEST_OPENBAO_IMAGE=openbao/openbao:<version> # 2.6.5 and 2.7.4
make test-controller-jwt-openbao OPENBAO_JWT_TEST_IMAGE=openbao/openbao:<version>           # 2.6.5 and 2.7.4
make test-tls-key-exchange-openbao                                                       # 2.7.4
```

`Repository Checks` and `OpenBao Components` run every check, even after one fails.

E2E lanes come from `test/e2e/suites.yaml`. Do not duplicate routing or version values in workflow logic. Run
`make e2e-ci-matrix` to see the full matrix, and `make test-ci-tools` after changing routing or reporting code.

### Investigate an OpenBao component failure

When CI selects the Go tests, `OpenBao Components` runs the five OpenBao checks one after another. All must pass
for `CI Required`. Unit Tests and Envtest Integration can finish independently. The log prints the command that
reproduces each check.

1. Open the first failing attempt. Match the revision, run and attempt to
   `openbao-components-<run>-<attempt>`. CI retains each artifact for seven days. A cancelled runner might stop
   before upload. A missing artifact or a skipped case leaves the check unverified.
2. Read the first failure before the cleanup steps. Check the phase, last completed operation, elapsed time,
   assertion location and Docker exit status when available. Docker exit 125 alone does not establish a cause.
   The author investigates assertions and timeouts, including failures followed by cancellation or a later pass.
3. Keep the original result. A partial rerun can inherit other jobs from an earlier attempt.
   Only consider one authorized retry of the affected job on the same revision after confirming an
   infrastructure interruption and checking all dependent effects, including possible Edge publication.
   If the evidence or authorization is unclear, stop and ask a maintainer.

### Changed E2E files

These path rules apply to PRs targeting branches other than `main`. For `main`, the [merge group](#merge-groups)
runs the automatic E2E lanes except for the two nightly scenarios.

When you change a file under `test/e2e/`, CI adds the scenarios that run it to the lanes selected by the path
rules. A scenario file adds its own scenarios. A shared helper adds the scenarios in every file that uses it,
directly or through another helper. This includes helpers in other test packages, such as `test/utils/`. CI adds
every automatic scenario if it cannot determine the users, for example after a deletion or a change to suite
setup. Changes confined to the suite manifest, the generated catalog, Markdown files, or the Go tests of a helper
package add no scenarios.

CI also follows paths under `test/` that E2E code names, such as the CSI hostpath manifests. Those manifests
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

Use `ci:full-e2e` to run the [two nightly scenarios](#nightly) before merging. The merge queue excludes them.
Request a smaller suite when you need an earlier result for a specific operation. On branches other than `main`,
CI also selects backup, upgrade, security, provisioner, admission, controller and seal coverage from changed paths.

Automatic labels such as `backup`, `upgrades`, and `controller` are for triage. Adding or removing them does not
change the plan.

When you open, reopen, retarget or push to a pull request, CI combines the active requests with the checks
selected by the diff. Removing a request affects future plans.
It does not cancel a run or change its recorded checks.

| Label | Effect |
| --- | --- |
| `ci:full-e2e` | Run the full E2E set, including the slow nightly scenarios |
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
| Nightly | Daily | What full CI runs do not cover; see [Nightly](#nightly) |
| Restore Compatibility | Daily | Restore scenarios against the 2.7.0 minimum and the latest stable OpenBao release |
| CodeQL | Pull requests, pushes, weekly | Code scanning for Actions, Go, JavaScript/TypeScript, and Python; `CodeQL Required` reports the result |
| Scorecard | Pushes to `main`, weekly | Advisory OpenSSF Scorecard results; not a merge or release gate |
| Release Candidate | Release PRs labelled `release:candidate` | The full release profile; see [Prepare a release]({{< relref "/contribute/release.md" >}}) |

Passing pull-request CI does not authorize publication. Edge, nightly, and release channels add their own
reproducibility, provenance, and signing gates; see [supply-chain controls]({{< relref "/contribute/supply-chain.md" >}}).

### Nightly

Full CI runs test the primary Kubernetes version, so Nightly runs only these checks:

- Every day: vulnerability and security scans with current data, longer fuzzing, the configuration check with the
  upstream schema changes, E2E smoke tests on the older Kubernetes versions, and two scenarios that are too slow for CI:
  controller JWT renewal (`controller-jwt-renewal-recovery`) and consecutive upgrades
  (`rolling-consecutive-execution-identity`).
- On Sunday, instead of these E2E tests: every nightly lane on one older Kubernetes version, which alternates each week,
  and selected scenarios on IPv4, IPv6, and dual-stack clusters.

If you change one of the two slow scenarios, add the `ci:full-e2e` label to run it before the merge.

Run `make e2e-nightly-matrix` to see the lanes of a day, and add `E2E_NIGHTLY_PROFILE=weekly-full` for Sunday. The
nightly channel build waits for the scans, the configuration check, and the E2E lanes of that run.
