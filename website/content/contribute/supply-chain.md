---
title: Protect the software supply chain
description: Apply dependency, provenance, reproducibility, distribution, and repository controls from design through publication.
weight: 6
verifiedBy:
  - .github/CODEOWNERS
  - .github/workflows/ci.yml
  - .github/workflows/release-pr-gate.yml
  - .github/workflows/release-group.yml
  - hack/ci/check-release-pr.sh
  - .github/workflows/release.yml
  - .github/workflows/publish-edge.yml
  - .github/workflows/publish-nightly.yml
  - .github/workflows/reusable-channel-hardening.yml
  - Makefile
---

Treat planning, implementation, verification, publication, and operational feedback as one lifecycle. Release controls cannot compensate for an unreviewable design or an unverified implementation.

## Build once and promote the same subject

Build immutable artifacts, verify their provenance and reproducibility, then promote those subjects by digest. Do not rebuild during publication and claim the new bytes are the object that passed earlier checks.

| Channel | Trust posture | Published surface |
| --- | --- | --- |
| Pull-request CI | Validation only; no publication | Test and policy evidence |
| Edge | Provenance, reproducibility, signing, and packaged-chart installation gates | Images, signed OCI chart, manifests, checksums, and provenance metadata |
| Nightly | Provenance, byte-reproducibility, and signing gates | Images, channel manifests, checksums, and provenance metadata |
| Prerelease and stable | Provenance, reproducibility, signing, and release evidence | Images, chart, manifests, CRDs, checksums, SBOMs, notes, and attestations |

Use vendored Go dependencies, pinned workflow actions and build inputs, deterministic artifact generation, identity-constrained signing, and retained release evidence. A reproducibility failure indicates changed or nondeterministic inputs; diagnose it before publication.

{{< callout type="warning" title="Single-maintainer constraint" >}}
Automation, pinned identities, and retained evidence improve assurance, but they do not create genuine two-person release separation. Record this limitation instead of treating automated approval as independent human review.
{{< /callout >}}

## Enforce dependency policy

The blocking license gate covers every program in the release images on Linux AMD64 and ARM64. It uses the vendored
modules. When you ship another program or platform, update the package list and `license-check` in `mk/development.mk`.

| License class | Policy |
| --- | --- |
| Apache-2.0, BSD-2-Clause, BSD-3-Clause, ISC, MIT, Unicode-DFS-2016 | Allowed with required notices |
| MPL-2.0 | Allowed with explicit file-level copyleft handling and review |
| Strong copyleft, source-available, field-of-use restricted, unknown, or unrecognized | Do not ship |

For a new MPL-2.0 dependency, preserve notices, avoid casual vendored patches, retain source for redistributed modified files when required, and call it out in the pull request. Treat allowlist changes as maintainer policy changes and update the machine-enforced configuration with the prose.

`make ci-core` runs `make verify-vendor` and `make license-check`. Run `make license-report` to list the licenses of
the shipped dependency graph.

GitHub dependency review catches newly introduced package vulnerabilities. The vendored full-tree gate and maintainer review remain authoritative for the license policy of shipped binaries.

## Keep distribution claims narrow

Releases use the OCI Helm chart in GHCR, indexed by Artifact Hub, plus GitHub Release assets. Edge charts use a separate
`charts-edge/openbao-operator` OCI repository that remains unregistered in Artifact Hub. OperatorHub and OLM bundles are not published.

Installer manifests under `dist/` are generated channel artifacts, not hand-maintained source. Edge charts are
published from successful `main` CI with version `0.0.0-edge.<run-id>.<attempt>.g<commit>`; `make verify-edge-chart`
checks their packaging, rendering, reproducibility, and publication retry guards. Artifact Hub metadata for release charts must describe the chart, changes, images, CRDs, maintainers, links, prerelease state, and security-update state. Repository ownership metadata is published separately for the OCI chart location.

## Maintain repository controls

Review changes to workflows, CI tooling and tests carefully. A pull request can change the checks that evaluate it.
Check the [repository rulesets](https://github.com/kubebao/openbao-operator/rules) for the target branch.

- On `main`, GitHub requires a pull request, resolved review threads, passing required checks and the
  [merge queue](../ci/#merge-groups). The branch rules allow a merge without review approval.
- On `release-X.Y` branches, the `review-approvals` ruleset requires approval from someone other than the last pusher.
  A code owner must approve changes to paths listed in
  [CODEOWNERS](https://github.com/kubebao/openbao-operator/blob/main/.github/CODEOWNERS).
  The ruleset permits a designated maintainer to bypass these review requirements through a pull request.
- On both targets, required checks have no bypass actors. For [release PRs](../release/#run-the-release),
  the release gate also requires `dc-tec` to approve the current head commit.

Review the GitHub Actions settings when you change a workflow.

- External contributors' workflow runs require approval. Keep fork secret and write-token forwarding disabled.
- KubeBao's organization Actions policy allows the Scorecard, SARIF upload, and CodeQL actions only at specific
  revisions. Add a reviewed revision to the allowlist before you merge an update to one of those action pins;
  otherwise the workflow fails at startup.
- CodeQL uses the advanced setup in `codeql.yml`, not GitHub's default setup, so that fork pull requests are scanned.
  Keep `CodeQL Required` in the required status checks for `main` and the release branches.

## Escalate trust failures

Stop publication when signer identity, workflow identity, provenance, checksums, or rebuild bytes do not match. Preserve evidence and use the [supply-chain incident runbook]({{< relref "/contribute/incident-response.md" >}}) before rotating or reissuing anything.

Continue with [release management]({{< relref "/contribute/release.md" >}}).
