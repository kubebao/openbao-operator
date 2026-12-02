---
title: Contribute
description: Local setup, standards, testing, CI, supply-chain controls, and release guidance for OpenBao Operator contributors.
weight: 7
hideChildren: true
verifiedBy:
  - mk/development.mk
  - mk/ci.mk
aliases:
  - /latest/contributing/
  - /dev/contributing/
---

Contributions may use AI assistance, but the submitter remains responsible for correctness, security, testing, and understanding the change.

## Start a change

1. [Set up the workstation]({{< relref "/contribute/setup.md" >}}) and run the local baseline once.
2. Read the [project standards]({{< relref "/contribute/standards.md" >}}) for the code or documentation you will change.
3. Choose the smallest [test layer]({{< relref "/contribute/testing.md" >}}) that proves the behavior.
4. Regenerate owned artifacts and review every generated diff.
5. Open a pull request with a conventional title and the completed template.

Report security issues privately as described in
[`SECURITY.md`](https://github.com/kubebao/openbao-operator/blob/main/SECURITY.md).

## Contributor routes

<div class="link-grid">
  <a href="{{< relref \"/contribute/setup.md\" >}}"><strong>Set up a workstation</strong><p>Bootstrap tools and choose a local development loop.</p></a>
  <a href="{{< relref \"/contribute/standards.md\" >}}"><strong>Follow project standards</strong><p>Apply the Go, controller, security, documentation, and generated-file rules.</p></a>
  <a href="{{< relref \"/contribute/architecture/_index.md\" >}}"><strong>Understand the architecture</strong><p>Invariants, package layers, controller split, status ownership, and lifecycle coordination.</p></a>
  <a href="{{< relref \"/contribute/testing.md\" >}}"><strong>Test a change</strong><p>Choose unit, integration, E2E, fuzz, performance, or platform validation.</p></a>
  <a href="{{< relref \"/contribute/ci.md\" >}}"><strong>Run CI-equivalent checks</strong><p>Map local evidence to pull-request and scheduled workflows.</p></a>
  <a href="{{< relref \"/contribute/supply-chain.md\" >}}"><strong>Protect the supply chain</strong><p>Review dependency, provenance, distribution, and governance controls.</p></a>
  <a href="{{< relref \"/contribute/release.md\" >}}"><strong>Prepare a release</strong><p>Build once, promote by digest, publish, and retain evidence.</p></a>
  <a href="{{< relref \"/contribute/incident-response.md\" >}}"><strong>Respond to a publishing incident</strong><p>Contain, investigate, rotate trust, and recover release automation.</p></a>
</div>
