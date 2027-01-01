# OpenBao Operator: agent guide

Kubernetes operator for OpenBao, written in Go with controller-runtime. `CLAUDE.md` links to this file.

## Ask before you add tooling

Do not add scripts, tools, lint rules, CI jobs, or tests about CI unless the maintainer explicitly said yes to that
addition. Tests about CI are tests that check workflows, scripts, make targets, or other tests. A passing review
or a found bug is not a yes. Fix the product code, add an ordinary test of its behavior, and suggest the tooling in your
report. Prefer deleting or simplifying tooling over extending it.

## Layout

- `api/v1alpha1`: CRD types. `config/`: generated CRDs, RBAC, admission policies. `charts/`: Helm chart.
- `cmd/`: the manager and its helper binaries.
- `internal/`: layered packages (controller, app, service, port, adapter, platform). Lint enforces the import direction;
  see `.agents/rules/repository.md`.
- `test/integration` uses envtest. `test/e2e` uses Ginkgo on Kind, with the suites in `test/e2e/suites.yaml`.
- `hack/`: CI, release, and generation tooling. `website/`: Hugo documentation.

## Commands

`make help` lists everything. The usual loop:

```sh
make test                # unit tests
make test-integration    # envtest
make test-e2e-support    # tests of the E2E helpers, without a cluster
make lint                # golangci-lint
make verify-generated    # generated files are committed and current
make ci-core             # everything that CI runs without a cluster

# Kind cluster. Fails when no test matches.
make test-e2e E2E_FOCUS="Backup" E2E_FAIL_ON_EMPTY=true
```

Use `PKG=./path` and `TEST=Regex` with `make test` or `make test-integration`. Check that the intended test ran.
Go can exit successfully with no matches. See [focused tests](website/content/contribute/testing.md#run-focused-tests)
and [simulation traces](website/content/contribute/testing.md#simulate-a-reconciliation).

`make bootstrap` installs pinned tools in `bin/`, and the make targets and tests use those. If you run `kustomize`
yourself, use `bin/kustomize`: newer versions fail on `config/default`. Go builds use the committed `vendor/` tree. Code
in `test/e2e` needs `-tags e2e`, and integration tests need `-tags integration`. Without the tag, Go skips those files.

## Rules and skills

- `.agents/rules/repository.md`: layers, ownership, RBAC, generated files, and which test to write. Read it before you
  edit.
- [Trace a lifecycle change](website/content/contribute/architecture/_index.md#trace-a-lifecycle-change)
  from the decision to the write and its tests. Read the owning package's `doc.go` for its invariants.
- `.agents/skills/`: steps for status conditions, E2E tests, design models, the local dev loop, and code review.
  `.claude/skills` links to it.
- `website/content/contribute/`: the contributor guide. It wins when the rules differ from it.

## Conventions

- Pull request titles use Conventional Commits with a scope, such as `fix(upgrade): ...`. Merging squashes the commits.
- Sign off every commit with `git commit -s`. Fill in `.github/pull_request_template.md`.
