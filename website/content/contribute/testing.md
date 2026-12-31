---
title: Test a change
description: Choose the lowest-cost test layer that proves the changed behavior, then expand with risk.
weight: 4
verifiedBy:
  - mk/development.mk
  - mk/ci.mk
  - hack/ci/run-e2e.sh
  - hack/ci/run-e2e.py
  - test/e2e/e2e_suite_test.go
  - test/e2e/suites.yaml
  - test/e2e/README.md
---

Start at the lowest-cost layer that can prove the behavior. Move up when it depends on Kubernetes API semantics,
controller wiring, or a real workload.

| Change | Layer | Command |
| --- | --- | --- |
| Pure Go logic, parsers, renderers, builders, manifests | Unit tests | `make test` |
| Reconciliation, finalizers, status, admission, defaulting | EnvTest integration | `make test-integration` |
| Networking, storage, upgrades, backup, restore, workload startup | Kind E2E | `make test-e2e E2E_LABEL_FILTER=...` |
| Platform compatibility, disaster recovery, performance | Focused or scheduled validation | See [specialized checks](#run-specialized-checks) |

`make test-ci` runs unit, integration, and E2E support tests together and enforces the coverage floor. It is what the
`Envtest Integration` CI job runs. It skips the tests of the tooling in `hack/`, which `make test` runs.

Slow tests in `test/integration` run in parallel. Call `t.Parallel()` in a new one if it works only in its own
namespace or starts its own API server. Leave it out when the test sets environment variables or changes
cluster-wide objects, such as admission policies and CRDs.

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

## Functional test versions

Functional CI runs OpenBao 2.7.4 on Kubernetes 1.37.0. The release matrix also includes 1.35.8 and 1.36.4.
Run `make e2e-release-matrix` to inspect the selected scenarios. Single-step upgrades start at OpenBao 2.7.2.
The two-step scenarios also test migration from 2.6.

The API migration test uses an OpenBao 2.6.5 SoftHSM image and 2.6 plugin registration. Keep this image
at 2.6.5. The separate Ginkgo SoftHSM suite also defaults to 2.6.5. If you build a different image for
Ginkgo, set `E2E_OPENBAO_VERSION` to match. This override has no effect on the API migration test.

The release candidate checks operator upgrades on 1.37.0 and 1.34.11. The second check uses the
[Kind 0.33.0](https://github.com/kubernetes-sigs/kind/releases/tag/v0.33.0) image for the oldest minor that
the Helm chart accepts. To repeat the 1.34 check locally, use kubectl 1.35.12 to stay within the
[supported client version skew](https://kubernetes.io/releases/version-skew-policy/#kubectl).
Put Helm 4 on `PATH` and set `HELM_INSTALL` to the Helm 3 executable for the initial installation.
Clear any Kind image override so the test uses the selected Kubernetes version.

```sh
unset KIND_NODE_IMAGE
HELM_INSTALL=/path/to/helm3 OPERATOR_UPGRADE_E2E_KUBERNETES_VERSION=1.34.11 make test-e2e-operator-upgrade
```

## Run E2E tests

Run `make test-e2e` with Docker, Kind, kubectl, Python 3 and the [Go toolchain](../setup/). Leave
`KIND_CLUSTER` unset. Each run prepares a private copy of the working source, builds images with unique tags
and creates a Kind cluster with its own network, API port, context and kubeconfig. Use fresh report paths.
The runner refuses to overwrite an existing report.

```sh
reports="$(mktemp -d)"
make test-e2e KIND_NODE_IMAGE=kindest/node:v1.37.0 \
  E2E_LABEL_FILTER='lifecycle && !openshift' E2E_FAIL_ON_EMPTY=true \
  E2E_JUNIT_REPORT="$reports/junit.xml" E2E_JSON_REPORT="$reports/ginkgo.json"
```

Set `E2E_PARALLEL_NODES` for suites that support parallel workers. To preview the target and filters without
running tools, creating files or contacting a cluster, add `E2E_DRY_RUN=true`. A preview does not validate
the selector or count cases. Use `make ci-plan` to see the cases CI selects for a change.

Use a filesystem that supports hard links for the local temporary directory or the split run's
`KUBECONFIG` directory. The runner checks this before reserving a Docker network. It compares the new
kubeconfig with the live Kind configuration, checks API server readiness and verifies the network and node
IDs. It then prints the confirmed IDs and publishes the verified kubeconfig followed by its `.owner` file.
Keep both files private and in place. Cleanup rejects copies and replacements.

To keep a successfully created cluster for debugging, set `E2E_SKIP_CLEANUP=true`. Save the printed
`make cleanup-test-e2e` command and run it when you finish.

### Inspect an interrupted Kind run

The runner attempts cleanup after a failure or interrupt. A cleanup error fails the command.
An abrupt exit can interrupt publication between the two files. If either file is missing or changed,
another process cannot verify ownership. Unconfirmed nodes and their volumes stay in place.

- If both files are intact and only network removal failed, rerun the same cleanup command.
- If proof is incomplete or only some nodes remain, compare the Docker network and container IDs with
  the setup log. Inspect any remaining volumes and private staging files before removing resources.
  Leave resources in place if you cannot confirm ownership. Never delete a cluster by name alone.

### Use a caller-managed cluster

Use a fresh, isolated test cluster. The suite installs cluster-wide resources and can change storage defaults.
It refuses to reuse the operator namespace or OpenBao CRDs. Never run these tests on a shared installation.
Individual tests clean up their fixtures unless configured to preserve them. The caller must remove the cluster
or the remaining installations, including the operator, its namespace, CRDs, and any installed dependencies.

- For an existing cluster such as OpenShift, supply one `KUBECONFIG` file and a pullable operator image.
  The runner pins the file's current context unless you specify `KUBECONFIG_CONTEXT`.
- For a prepared Kind cluster, use `make test-e2e-ci KIND_CLUSTER=<name>`. The runner reads the named
  cluster's kubeconfig and leaves the cluster in place.
- CI uses `make setup-test-e2e`, `make test-e2e-ci`, then `make cleanup-test-e2e` after collecting evidence.
  All three steps use the same unique `KIND_CLUSTER`, `E2E_RUN_ID` and private `KUBECONFIG` path.
  Setup requires an unused path. Cleanup verifies the ownership record, kubeconfig, network and node IDs.
  If cleanup fails, [inspect the interrupted run](#inspect-an-interrupted-kind-run).

```sh
make test-e2e-existing KUBECONFIG=/path/to/test.kubeconfig \
  E2E_OPERATOR_IMAGE=registry.example.org/openbao-operator:test \
  E2E_LABEL_FILTER=openshift E2E_FAIL_ON_EMPTY=true
```

### Register a scenario

`test/e2e/suites.yaml` declares every suite: owner, risk tier, isolation, labels, CI lane, nightly policy, and
parallelism. When you add an E2E scenario or change its scope:

1. Give it one unique `case:<id>` label. Keep the ID when the title, file, or lane changes.
2. Update its suite in `suites.yaml`, including the owning lanes in `ci.lanes`.
3. Run `make e2e-catalog` to update the generated catalog in `test/e2e/catalog`, and commit the result.
4. Run `make verify-e2e-manifest`. It checks the suites and CI matrices against a freshly generated catalog and
   fails if the committed one is out of date. It doesn't change your files.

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
| Existing cluster | An isolated test cluster with `KUBECONFIG` and `E2E_OPERATOR_IMAGE` | `make test-e2e-existing` |

New generated configuration needs a golden fixture and an entry in `hack/ci/openbao-config-compat/manifest.json`.
Run `make test-update-golden` after changing the configuration builder. Network qualification with Cilium is
described in [`test/e2e/networking.md`](https://github.com/kubebao/openbao-operator/blob/main/test/e2e/networking.md).

Continue with [CI]({{< relref "/contribute/ci.md" >}}) to see which of these run on a pull request.
