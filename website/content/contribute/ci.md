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

Pull-request CI selects checks by the paths a change touches. `CI Required` is the single required check: it fails
when any selected job fails, is cancelled, or is skipped unexpectedly. Documentation-only changes skip the cluster E2E
lanes.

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

Changes to backup, upgrade, security, provisioner, admission, controller, or seal paths select their E2E shards
automatically. To force a wider set on a pull request from this repository, add a label:

| Label | Effect |
| --- | --- |
| `ci:full-e2e` | Run the full pull-request E2E set |
| `backup` | Run the backup and restore shards |
| `upgrades` | Run the upgrade shards |
| `security`, `provisioner`, `admission`, `controller` | Run the Hardened and security shards, including penetration scenarios |

Labels do not apply to fork pull requests. A manual `CI` workflow run accepts the same choices as `force_*_e2e` inputs,
plus `force_seal_e2e` for the HSM, KMIP, and PKCS#11 lane.

## Fork pull requests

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
