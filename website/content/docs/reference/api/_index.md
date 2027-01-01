---
title: API reference
description: Generated fields, defaults, and validation for the OpenBao Operator custom resources.
weight: 1
verifiedBy:
  - api/v1alpha1
  - website/generated/api-reference.md
---

Use these pages when you need the exact field name, type, default, or validation rule for an operator custom resource.

Choose `OpenBaoCluster` for the desired deployment, `OpenBaoTenant` for namespace delegation or
`OpenBaoRestore` for a recovery request. Compare the schema with
[the installed API](../../get-started/install/#check-the-installed-apis) before applying a change.

{{< callout type="warning" title="Apply the matching CRDs" >}}
The API reference follows the checked-out generated source on `main`, including local changes. Apply CRDs generated
from that same checkout. Use the edge channel only when the checkout is clean and `git rev-parse HEAD` matches
the `sha` in `metadata.json`. The edge publisher can briefly lag a newly merged commit. Do not combine this schema
with a stable operator release.
{{< /callout >}}
