# API reference

OpenBao Operator Next · Unreleased · Page revision c53c24c9138a88e708d573ad0495200f94fc8871

Tracks unreleased behavior on main. Do not use it as a stable production contract.

[Canonical page](https://docs.kubebao.org/next/docs/reference/api/) · [Manual index](https://docs.kubebao.org/next/docs/llms.txt)

Generated fields, defaults, and validation for the OpenBao Operator custom resources.

Use these pages when you need the exact field name, type, default, or validation rule for an operator custom resource.

Choose `OpenBaoCluster` for the desired deployment, `OpenBaoTenant` for namespace delegation or
`OpenBaoRestore` for a recovery request. Compare the schema with
[the installed API](https://docs.kubebao.org/next/docs/get-started/install/#check-the-installed-apis) before applying a change.

> **WARNING · Apply the matching CRDs**
>
> The API reference follows the checked-out generated source on `main`, including local changes. Apply CRDs generated
> from that same checkout. Use the edge channel only when the checkout is clean and `git rev-parse HEAD` matches
> the `sha` in `metadata.json`. The edge publisher can briefly lag a newly merged commit. Do not combine this schema
> with a stable operator release.

## Pages in this section

- [OpenBaoCluster API](https://docs.kubebao.org/next/docs/reference/api/openbaocluster/index.md) · Fields, defaults, and validation for the OpenBaoCluster API.
- [OpenBaoRestore API](https://docs.kubebao.org/next/docs/reference/api/openbaorestore/index.md) · Fields, defaults, and validation for the OpenBaoRestore API.
- [OpenBaoTenant API](https://docs.kubebao.org/next/docs/reference/api/openbaotenant/index.md) · Fields, defaults, and validation for the OpenBaoTenant API.
