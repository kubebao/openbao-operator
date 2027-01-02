---
title: Reference
description: Exact compatibility, support, API, status, event, release, and limitation contracts for OpenBao Operator.
eyebrow: Reference
weight: 5
hideChildren: true
verifiedBy:
  - website/data/navigation.yaml
  - website/generated/api-reference.md at 0.7.1
  - api/v1alpha1/openbaocluster_status_types.go
  - test/e2e/suites.yaml
  - SECURITY.md
---

Use reference pages when you need an exact field, supported version, observable condition, or project policy.

<div class="link-grid">
  <a href="compatibility/"><strong>Compatibility</strong><p>Validated Kubernetes and OpenBao versions, CI coverage, and upgrade cautions.</p></a>
  <a href="api/"><strong>API</strong><p>Generated fields, defaults, and validation for each custom resource.</p></a>
  <a href="status-and-events/"><strong>Status and events</strong><p>Condition types, phases, Events, and audit-log signals.</p></a>
  <a href="release-lifecycle/"><strong>Release lifecycle</strong><p>Support window, channels, stable gates, and deprecation rules.</p></a>
  <a href="known-limitations/"><strong>Known limitations</strong><p>Unsupported paths, incomplete contracts, and current constraints.</p></a>
</div>

A validated version does not imply that every topology or transition is supported. Check compatibility and known
limitations together before you choose an upgrade or recovery path.
