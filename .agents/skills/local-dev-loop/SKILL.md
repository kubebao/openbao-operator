---
name: local-dev-loop
description: Choose the local run, debug, test, or benchmark loop for operator work.
---

# Skill: local-dev-loop

Run `go version` in the checkout and compare it with `go.mod`. If they differ, check `go env GOTOOLCHAIN`.
`GOTOOLCHAIN=local` forces the host compiler even when the required Go version is cached. For an offline
run, use `GOPROXY=off` with the matching toolchain. See [local setup](../../../website/content/contribute/setup.md).

## Pick the right loop

- For lifecycle changes, [find the owning code and tests](../../../website/content/contribute/architecture/_index.md#trace-a-lifecycle-change).
  Use a [simulation](../../../website/content/contribute/testing.md#simulate-a-reconciliation) for ordering and lost replies,
  envtest for API server behavior, and Kind for real Pod replacement or Raft behavior.
- Use `make run-controller` or `make run-provisioner` to run from your host against the current kubeconfig.
- Use `make debug-controller`, `make debug-provisioner`, or `make debug-test PKG=... TEST=...` when you need breakpoints, stepping, or goroutine inspection with Delve.
- Use `make tilt-up` when the repro depends on in-cluster behavior such as admission policies, RBAC, image wiring, or multi-resource logs.
- Use `make test-sum` or `make test-integration-sum` when you want readable test output plus JUnit and coverage artifacts under `dist/test/`.
- Use `make bench-save` followed by `make bench-compare OLD=... NEW=...` when validating performance-sensitive changes.

## Operating rules

1. Prefer the repo's `make` targets over calling `dlv`, `gotestsum`, or `benchstat` directly.
2. Start with the narrowest loop that can reproduce the issue, then escalate to Tilt only if local binaries are insufficient.
3. Keep benchmark comparisons scoped and repeatable: same package, same benchmark filter, same count.
4. When a debugging or benchmark run produces useful artifacts, cite the generated files in `dist/test/` or `dist/bench/`.
