---
title: Test a change
description: Choose the lowest-cost test layer that proves the changed behavior, then expand with risk.
weight: 4
verifiedBy:
  - mk/development.mk
  - mk/ci.mk
  - test/e2e/suites.yaml
  - test/e2e/README.md
---

Start at the lowest-cost layer that can prove the behavior. Move up when it depends on Kubernetes API semantics,
controller wiring, or a real workload.

| Change | Layer | Command |
| --- | --- | --- |
| Pure Go logic, parsers, renderers, builders, manifests | Unit tests | `make test` |
| Reconciliation, finalizers, status, admission, defaulting | EnvTest integration | `make test-integration` |
| Networking, storage, upgrades, backup, restore, workload startup | Kind E2E | `make test-e2e-ci E2E_LABEL_FILTER=...` |
| Platform compatibility, disaster recovery, performance | Focused or scheduled validation | See [specialized checks](#run-specialized-checks) |

`make test-ci` runs unit, integration, and E2E support tests together and enforces the coverage floor. It is what the
`Envtest Integration` CI job runs.

The controller-runtime fake client does not replace the API server. Use EnvTest when a test depends on validation,
defaulting, subresources, watches, cache wiring, `Generation`, or `ResourceVersion`.

## Run focused tests

Run one package or test directly. Integration tests need the `integration` build tag and the EnvTest binaries that
`make test-integration` installs:

```sh
go test ./internal/service/backup/... -run TestSchedule
make test-integration
```

Go checks cover `api/`, `cmd/`, `hack/`, `internal/`, and `test/`. When you add a package in a new top-level directory,
add the directory to `GO_SOURCE_DIRS` in `mk/development.mk`.

Before review, run the [local pull-request baseline](../setup/#establish-the-local-baseline).

## Run E2E tests

E2E tests create a Kind cluster. Select scenarios with a Ginkgo label filter, fail on an empty selection, and write
reports so a failed run keeps its evidence:

```sh
make test-e2e-ci \
  E2E_LABEL_FILTER='lifecycle && !openshift' \
  E2E_FAIL_ON_EMPTY=true \
  E2E_JUNIT_REPORT=artifacts/e2e-reports/local/junit.xml \
  E2E_JSON_REPORT=artifacts/e2e-reports/local/ginkgo.json
```

Add `E2E_DRY_RUN=true` to check the selection without running anything. Set `E2E_PARALLEL_NODES` for suites that
support parallel workers.

`test/e2e/suites.yaml` declares every suite: owner, risk tier, isolation, labels, CI lane, nightly policy, and
parallelism. When you add an E2E scenario or change its scope:

1. Give it one unique `case:<id>` label. Keep the ID when the title, file, or lane changes.
2. Update its suite in `suites.yaml`, including the owning lanes in `ci.lanes`.
3. Run `make verify-e2e-manifest`.

CI requires every planned scenario in a lane to pass exactly once, so a missing or duplicated case ID fails the lane.
Suite-specific notes, such as upgrade version sequences and restore fixtures, are in
[`test/e2e/README.md`](https://github.com/kubebao/openbao-operator/blob/main/test/e2e/README.md).

## Run specialized checks

These need Docker unless noted.

| Check | Use it for | Command |
| --- | --- | --- |
| Fuzzing | Parsers, renderers, auth, normalization | `make fuzz` (set `FUZZTIME` or `FUZZ_TARGET_FILTER`) |
| OpenBao configuration | Generated server configuration against the upstream parser | `make verify-openbao-config-compat` |
| Policy reconciliation | Policy authorization and repair against a real OpenBao | `make test-policy-reconciliation-openbao` |
| Controller JWT | Token issuance and cross-target replay | `make test-controller-jwt-openbao` |
| TLS key exchange | Hybrid post-quantum TLS on Raft and listeners | `make test-tls-key-exchange-openbao` |
| Operator upgrade | Resources created by the previous stable operator | `make test-e2e-operator-upgrade` |
| API migration | Released installations moved to `kubebao.org` | `make test-e2e-api-migration` |
| Performance | Reconcile cost, convergence, and lifecycle timing | `make verify-perf` |
| Existing cluster | OpenShift and platforms Kind cannot reproduce (needs `KUBECONFIG`) | `make test-e2e-existing` |

New generated configuration needs a golden fixture and an entry in `hack/ci/openbao-config-compat/manifest.json`.
Run `make test-update-golden` after changing the configuration builder. Network qualification with Cilium is
described in [`test/e2e/networking.md`](https://github.com/kubebao/openbao-operator/blob/main/test/e2e/networking.md).

Continue with [CI]({{< relref "/contribute/ci.md" >}}) to see which of these run on a pull request.
