---
trigger: always_on
description: Layers, ownership, RBAC, generated files, and tests in this repository
---

# Repository rules

These rules cover what is specific to this repository. For Go style, errors, logging, and security, follow the
[project standards](../../website/content/contribute/standards.md). Lint and `test/unit/conventions` check most of both.
For documentation, follow [`website/EDITORIAL.md`](../../website/EDITORIAL.md), and update `website/content/docs/` in the
same change as the behavior.

## Layers

`make lint` enforces these imports through `depguard` in `.golangci.yml`. Add an import there only as a deliberate
decision, and say why in the pull request.

| Layer | May import |
| --- | --- |
| `internal/controller/*` | Root packages of `internal/app/*`, platform packages. Only `cmd/` wires controllers. |
| `internal/app/*` | Services, ports, platform packages. No adapters, no controller-runtime results. |
| `internal/service/*` | Ports, platform packages, and only the services and adapters that `depguard` lists for that service |
| `internal/port/*` | Interfaces and neutral types. No adapters. |
| `internal/adapter/*` | Ports, platform packages. No services, no other adapters. |

- Controllers observe, delegate, save the result, and requeue. Decisions belong in `internal/app` or `internal/service`.
- Core packages must build, install, and run without the optional module `claims.kubebao.org`.

The [architecture pages](../../website/content/contribute/architecture/_index.md) explain the reasons.

## Ownership

- **Operation lock:** only `internal/service/opslifecycle` writes `status.operationLock`. It admits one holder per
  cluster. A [forced restore takeover](../../website/content/contribute/architecture/operations.md#use-one-persisted-operation-lock)
  cannot stop a running Job or revoke an accepted Raft operation.
- **Status:** each field has one writer. Health writes observations and conditions, Lifecycle writes workload and
  operation progress. Cluster status goes through `patch.go` and `adminopsstatus` in `internal/app/openbaocluster`. The
  [status planes](../../website/content/contribute/architecture/invariants-and-boundaries.md#treat-status-as-owned-planes)
  list who owns what.
- **Tenants:** limit every list to one namespace. Controllers may watch child resources only in single-tenant mode.

## RBAC

Roles are written by hand. There are no `+kubebuilder:rbac` markers.

| Change | Files |
| --- | --- |
| Cluster-wide rights of the operator | `config/rbac/`. Keep these minimal: the controller gets its namespaced rights per tenant. |
| Controller rights in a tenant namespace | `internal/service/provisioner/rbac.go` **and** the allowlist in `config/policy/openbao-restrict-provisioner-rbac.yaml`, which rejects any other rule |
| The same rights in single-tenant mode | `config/rbac/single_tenant_clusterrole.yaml` |
| Access to a Secret that a spec names | `internal/service/provisioner/manager_secret_rbac.go` |

Then run `make helm-sync`. The tests are in `internal/service/provisioner`, `test/utils`, and `test/integration/vap_*`.

## Generated files

Change the source, regenerate, and commit both. Never edit the output.

| Changed | Run |
| --- | --- |
| `api/v1alpha1`, `config/policy`, `config/rbac` | `make verify-generated`: it regenerates, and fails until the result is committed |
| A served API field or its stability | also `make update-api-stability-inventory`, and review the result: it records a decision |
| `internal/adapter/config` | `make test-update-golden` |
| `go.mod`, `go.sum`, `hack/security/osv` | `make vendor` |
| An E2E case or `test/e2e/suites.yaml` | `make e2e-catalog verify-e2e-manifest` |

## Tests

Use the fastest test that can catch the bug. The [testing guide](../../website/content/contribute/testing.md#simulate-a-reconciliation)
shows how to run a simulation and inspect the evidence.

| What can go wrong | Test |
| --- | --- |
| A decision, a parser, a generated object | Unit test next to the code. OpenBao configuration uses golden files. |
| The order of writes, retries, restarts or competing reconciles | Simulate the sequence in the unit suite. Check attempts as well as committed writes. |
| API server validation, defaulting, admission, server-side apply, ownership, status conflicts or watches | Envtest with the `integration` build tag, usually in `test/integration` |
| Something only a real cluster shows: Raft, Pod replacement, storage, networking, images | E2E case in `test/e2e`, with the `e2e` build tag |

- An upgrade, backup, or restore change does not need an E2E case by itself. Add one only if no faster test can catch
  the bug, and prefer extending an existing case.
- A test of watches, caches, or `SetupWithManager` must start a manager. Calling `Reconcile` directly does not cover them.
- `make test-e2e-support` runs the tests of the E2E helpers without a cluster.
