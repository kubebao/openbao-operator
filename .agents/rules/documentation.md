---
trigger: always_on
glob: "**/*.md"
description: Documentation standards for the OpenBao Operator
---

# Documentation Standards

Follow [`website/EDITORIAL.md`](../../website/EDITORIAL.md) for structure, style, links, and `verifiedBy` evidence.
[`website/README.md`](../../website/README.md) covers building the site and maintaining version lines.

## Where to update

- `website/content/docs/` for user-facing behavior on the branch you are on: `next` on `main`, the minor line on
  `release-X.Y`.
- `website/snapshots/<line>/` when a fix also applies to a stable line that is still a snapshot.
- `website/content/contribute/architecture/` for new components or changed controller boundaries.

Update the docs in the same change as the behavior.

## Build

```sh
make docs-build   # strict build and link, navigation, and redirect checks
make docs-serve   # local preview
```
