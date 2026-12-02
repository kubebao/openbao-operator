---
trigger: always_on
glob: "**/*.md"
description: Documentation standards for the OpenBao Operator
---

# Documentation Standards

See [Documentation Style Guide](../../website/EDITORIAL.md).

## Structure

- `website/content/docs/` — Documentation for the branch you are on: `next` on `main`, the minor line on `release-X.Y`
- `website/snapshots/<line>/` — Frozen stable lines released before docs were built from git refs
- Later stable lines are built from their release branches at the refs in `website/data/version_lines.yaml`;
  see `website/README.md`
- `website/content/contribute/` — Contributor guides and architecture, tracking `main` and shared across lines

## Rules

1. Update docs when behavior changes
2. Use the Hugo `callout` shortcode for warnings and notes
3. Use relative links between docs
4. Tables must have consistent spacing (MD060)
5. Code blocks must specify language
6. Keep lines under 120 characters when possible

## Key Locations to Update

Non-trivial changes should update:

- `website/content/contribute/architecture/` for new components or changed controller boundaries
- `website/content/docs/` for user-facing behavior
- `website/content/docs/security/` for security-related changes

## Building Docs

```sh
make docs-serve         # Local preview (CI-equivalent)
make docs-build         # Validate (CI-equivalent; strict)

# Or use the pinned local Nix invocation documented in website/README.md.
```
