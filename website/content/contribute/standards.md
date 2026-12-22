---
title: Follow project standards
description: Apply the repository rules for Go, controllers, errors, security, generated artifacts, and pull requests.
weight: 2
verifiedBy:
  - .github/workflows/prepare-backport.yml
  - hack/ci/prepare_backport.py
  - .ast-grep/policy/architecture-boundaries.yml
  - Makefile
  - mk/development.mk
  - .github/workflows/pr-standards.yml
  - .github/pull_request_template.md
---

Keep changes typed, level-triggered, reviewable, and aligned with the repository's enforced package boundaries. Prefer a direct implementation over a speculative abstraction.

## Shape the change

- Keep one main theme per pull request. Avoid unrelated cleanup and drive-by formatting.
- Avoid `any` and `interface{}` in core logic unless an external boundary requires them.
- Wait for a repeated pattern before extracting a shared abstraction.
- Use defined types for enum-like values. Avoid packages named `util`, `common`, or `shared`.
- Prefer additive CRD evolution. Document and test any unavoidable migration.
- Update architecture policy before introducing a boundary the current policy forbids.

Controllers observe current state, delegate work, patch status, and requeue. They must be idempotent. Do not use unmanaged goroutines, `time.Sleep`, or shell commands such as `kubectl`, `helm`, or `bao` in controller paths.

## Write idiomatic, diagnosable Go

- Keep acronyms consistently cased: `ServeHTTP`, `ParseURL`, and `userID`.
- Wrap errors with local context and `%w`.
- Use Kubernetes typed-error helpers instead of matching error strings.
- Use exported sentinel errors only when callers need `errors.Is` control flow.
- Return errors from controllers; do not panic.
- Use structured `logr` fields. Never log tokens, keys, passwords, or Secret data.
- Name important constants and keep imports grouped as standard library, third party, and local packages.

```go
if err := r.Client.Create(ctx, secret); err != nil {
    return fmt.Errorf("create bootstrap secret %s/%s: %w", secret.Namespace, secret.Name, err)
}
```

## Preserve security boundaries

Use `crypto/rand` for security-sensitive values, restrict secret files to permissions such as `0600`, validate CR-derived paths and ranges, and minimize sensitive data lifetime in memory. Reuse the repository's identity, apply, ownership, and configuration boundaries instead of copying their logic into another service.

Metrics use the `openbao_` prefix and stable labels. Logs use consistent, contextual field names.

## Regenerate owned artifacts

Never edit generated output by hand.

| Changed source | Owning command |
| --- | --- |
| Go API types | `make manifests generate` |
| Go module versions and OSV policy sources | `make vendor` |
| API comments or shapes | `make api-reference` |
| Served CRD stability decisions | `make update-api-stability-inventory` |
| Chart CRD, admission, policy, or RBAC inputs | `make helm-sync` |
| Architecture boundary policy | `make generate-ast-rules` |
| Configuration renderer behavior | `make test-update-golden` |

Review every regenerated diff and commit source and output together. `make verify-generated` fails when generated
output is out of date.

## Update the documentation

Follow [`website/EDITORIAL.md`](https://github.com/kubebao/openbao-operator/blob/main/website/EDITORIAL.md) for
structure, style, and version lines. Run `make docs-serve` to preview the site and `make docs-build` to validate it.

## Open a pull request

Target `main` for features, routine dependency updates and fixes. If a fix also needs a patch, identify the affected
release line and explain the urgency under **Risk and Compatibility**. Until 0.8.0 ships, propose backports to
`release-0.7` only for urgent security or data integrity issues, regressions or broken backup, restore or upgrade
paths. After 0.8.0 ships, target `release-0.8` for regular backports. Limit backports to `release-0.7` to
migrator security and correctness fixes during the announced
[migration support window](/contribute/release/#check-the-migration-support-window).

Before merging a fix on `main`, ask a maintainer to choose one of these options.

- Leave the PR without a backport label for the next minor.
- Use `backport:consider` to request a decision. This label does not start preparation.
- Use `backport:0.7` only for a confirmed urgent fix. Merging an eligible PR with this label
  [starts backport preparation](/contribute/release/#prepare-a-backport) automatically.

For a correction made only on a maintenance branch, link a follow-up PR or issue for review on `main`.
If the correction does not apply to `main`, record the reason in the maintenance PR.

Pull requests are squash-merged, so the pull-request title becomes the commit on the target branch and the
release-please changelog entry. CI checks that:

- the title uses `<type>(<scope>): <description>`, with one of `feat`, `fix`, `docs`, `style`, `refactor`, `perf`,
  `test`, `build`, `ci`, `chore`, or `revert`, and `!` for a breaking change;
- the description keeps every section of the pull-request template and checks at least one box.

Individual commit subjects are not checked. Report security issues privately as described in
[`SECURITY.md`](https://github.com/kubebao/openbao-operator/blob/main/SECURITY.md), not in a pull request.

Continue with [testing]({{< relref "/contribute/testing.md" >}}) and [CI]({{< relref "/contribute/ci.md" >}}).
