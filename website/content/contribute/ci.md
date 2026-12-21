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
  - hack/tools/ci_checks/main.go
  - test/e2e/suites.yaml
---

Pull-request CI selects checks from changed paths, including both sides of a rename. `CI Required` validates
the recorded plan for that run. It fails if a selected job fails, is cancelled, is missing, or is skipped.
Changes confined to the documentation site normally skip cluster E2E tests.

To reproduce the cluster-independent checks locally, run the [local baseline](../setup/#establish-the-local-baseline).
`operator:ci-core` runs `make ci-core`, which needs Docker because it builds and scans the images.

## Pull-request jobs

| Job | Local command |
| --- | --- |
| Lint | `make lint-ci` |
| Verify Formatting, go.mod/go.sum, Go Toolchain Sync, vendor/ | `make verify-fmt verify-tidy verify-go-toolchain-sync verify-vendor` |
| Verify Generated Artifacts | `make verify-generated` |
| API Contract | `make verify-api-contract` |
| Unit Tests | `make test`, plus `make test-policy-reconciliation-openbao` and `make test-tls-key-exchange-openbao` |
| Envtest Integration | `make test-ci`, plus `make test-controller-jwt-openbao` |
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
