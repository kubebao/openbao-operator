---
title: Test a change
description: Choose the lowest-cost test layer that proves the changed behavior, then expand with risk.
eyebrow: Contribute
weight: 3
verifiedBy:
  - Makefile
  - test/e2e/suites.yaml
  - hack/tools/e2e_plan/selection.go
  - hack/tools/e2e_report/selection.go
  - hack/ci/run-e2e.sh
  - hack/ci/build-e2e-binaries.sh
  - hack/ci/create-network-kind.sh
  - hack/dev/tool-versions.env
  - hack/perf/v2/scenarios.yaml
---

Start at the lowest-cost layer that can prove the contract. Move upward when the behavior depends on Kubernetes API semantics, controller wiring, or a real workload.

| Change | First useful layer | What it proves |
| --- | --- | --- |
| Pure Go logic, parsers, renderers, helpers | Unit tests | Deterministic in-process behavior |
| Builders, manifests, patches, fake-client contracts | Unit and focused package tests | Emitted resource shape without API-server semantics |
| Reconciliation, finalizers, status, admission, defaulting | EnvTest integration | Real API-server behavior |
| Networking, storage, upgrades, backup, restore, workload startup | Kind E2E | Controller and workload behavior in a cluster |
| Platform compatibility, disaster recovery, performance | Scheduled or focused environment validation | Evidence for environment-specific assumptions |

The controller-runtime fake client is not a replacement for the API server. Use EnvTest when the test depends on validation, defaulting, subresources, watches, cache wiring, `Generation`, or `ResourceVersion`.

{{< command label="verify" title="Run the baseline before review" >}}
devenv test
devenv tasks run operator:bootstrap
devenv tasks run operator:doctor
devenv tasks run operator:ci-core
{{< /command >}}

Go package checks cover `api/`, `cmd/`, `hack/`, `internal/`, and `test/`. Local output directories such as
`artifacts/` and `dist/` are outside this scope, so generated Go files there do not enter lint, vet, or test discovery.
Formatting verification also covers Go fixtures under `.github/` and `.semgrep/`. When you add a source package in a
new top-level directory, add that directory to `GO_SOURCE_DIRS` in `mk/development.mk`.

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

## Run specialized lanes

- Use `make fuzz` for parsers, renderers, auth, or normalization code. Set `FUZZTIME` or `FUZZ_TARGET_FILTER` for a focused run.
- Use `make verify-perf` for changes that may affect reconcile cost, convergence, startup, or lifecycle timing.
- Use `make test-e2e-existing` for OpenShift and other platform-specific checks that Kind cannot reproduce.
- Use `make test-e2e-operator-upgrade` when controllers, CRDs, Helm, profiles, or migrations must preserve resources made by the prior stable operator.
- Use the manual HSM lane for KMIP and PKCS#11 paths that require test-only provider fixtures.

E2E suites are declared in `test/e2e/suites.yaml`. Update the suite owner, risk tier, isolation class, labels, coverage tags, CI lane, nightly policy, and parallelism whenever an E2E spec changes ownership or scope. Then run `make verify-e2e-manifest`.

Give each E2E scenario one unique `case:<id>` label. Keep the ID when the title, file, or lane changes.
Declare the owning lanes in the suite's `ci.lanes` and make their full selectors select each automatic scenario once.
Each automatic owner must be included in the full CI matrix and use an automatic PR scope.
The planner rejects missing IDs, undeclared or overlapping owners, and automatic scenarios without an executable owner.
Manual platform and external-cluster scenarios retain their separate qualification requirements.

Generated matrices list `expected_case_ids` for every lane. CI validates those IDs against the Ginkgo report and
requires every planned scenario to pass exactly once. A dry run can check selection but cannot prove execution.

The consecutive rolling and idle strategy-switch scenarios require two upgrades. Set
`E2E_UPGRADE_SEQUENCE=2.6.4,2.7.0,2.7.4` to select their initial, intermediate, and final
OpenBao versions. The sequence must contain exactly three increasing semantic versions
without build metadata. The tests use these versions as container image tags.
The first strategy-switch step uses BlueGreen and the second uses RollingUpdate. Both strategies reject a
pre-2.6 to 2.6-or-newer transition, including 2.6 prereleases. The planner rejects these sequences before execution.
See the [upgrade compatibility restriction]({{< relref "/docs/reference/compatibility" >}}).
The sequence is independent of the single-hop `E2E_UPGRADE_FROM_VERSION`, `E2E_UPGRADE_TO_VERSION`,
and blue-green overrides. The default sequence is `2.6.3,2.6.4,2.6.5`.
The release gate retains those patch-upgrade runs and adds both scenarios with a sequence ending at 2.7.4.
The rolling row uses `2.6.4,2.6.5,2.7.4`. The strategy-switch row uses `2.6.4,2.7.0,2.7.4`.
The `upgrade-protocol-boundary` scenario separately verifies rejection of the legacy crossing without voter replacements.
Ginkgo reports record the selected sequence, and Kind preloads its images.

`make test-e2e-ci` uses the selected cluster. It deletes the named Kind cluster after a successful run
unless you set `E2E_SKIP_CLEANUP=true`. Use a disposable cluster and a separate kubeconfig. To match
functional CI, run these commands in a new shell and verify that the server version is `v1.37.0`.

```sh
KIND_CLUSTER="openbao-e2e-$(date +%s)"
KUBECONFIG="$(mktemp -d)/kubeconfig"
export KIND_CLUSTER KUBECONFIG
kind create cluster --name "$KIND_CLUSTER" --image kindest/node:v1.37.0 --kubeconfig "$KUBECONFIG"
kubectl version
```

Set `E2E_FAIL_ON_EMPTY=true` with label filters. Write Ginkgo JSON and JUnit reports so a failed lane retains selected specs, failure details, and slow-test evidence.

```sh
make test-e2e-ci \
  E2E_LABEL_FILTER='lifecycle && !openshift' \
  E2E_JUNIT_REPORT=artifacts/e2e-reports/local/junit.xml \
  E2E_JSON_REPORT=artifacts/e2e-reports/local/ginkgo.json \
  E2E_FAIL_ON_EMPTY=true
```

For another run, create a fresh cluster. To reuse a compiled suite locally, build it from a clean checkout
with the pinned Go toolchain. The default bundle
location is `artifacts/e2e-binaries`. It records the current commit and platform; a bundle from another commit or
platform is rejected.

```sh
make build-e2e-binaries
make test-e2e-ci \
  E2E_BINARY_DIR=artifacts/e2e-binaries \
  E2E_LABEL_FILTER='lifecycle && !openshift' \
  E2E_PARALLEL_NODES=2 \
  E2E_JUNIT_REPORT=artifacts/e2e-reports/local/junit.xml \
  E2E_JSON_REPORT=artifacts/e2e-reports/local/ginkgo.json \
  E2E_FAIL_ON_EMPTY=true
```

Add `E2E_DRY_RUN=true` to check selection in serial mode without running suite hooks or deleting a Kind cluster. Dry-run reports
cannot qualify a lane. Without `E2E_BINARY_DIR`, `make test-e2e-ci` compiles the source suite as before.
Run `make test-ci-tools` to check shared execution, bundle verification, worker coordination, and report validation
without a cluster.

Continue with [CI routing]({{< relref "/contribute/ci.md" >}}).

## Cilium networking labs

`hack/ci/create-network-kind.sh` creates an isolated Docker network and a three-node Kind cluster.
The `ipv4`, `ipv6`, `dual-ipv4`, and `dual-ipv6` profiles use VXLAN from the initial Cilium installation.
They enable BPF masquerading and remote-node masquerading so Pods can reach the node-hosted Kubernetes API.
Setup waits for node readiness and the CoreDNS rollout before workload tests start.

These labs qualify the selected IP families and policy assertions with this Cilium configuration.
They do not qualify native routing. Native routing requires the underlying network to forward Pod-CIDR traffic;
Docker bridge and host firewall settings can prevent that forwarding even when nodes are Ready.
Do not change shared host networking to make a lab pass. Cilium 1.20.3 classifies IPv6 BPF masquerading as beta.
See Cilium's [routing](https://docs.cilium.io/en/stable/network/concepts/routing/)
and [masquerading](https://docs.cilium.io/en/stable/network/concepts/masquerading/) documentation.

## OpenBao configuration compatibility

Run `make verify-openbao-config-compat` with Docker available. The version matrix and fixture expectations live in
`hack/ci/openbao-config-compat/manifest.json`. Each selected release uses its own upstream parser module and SDK.
The default matrix uses 2.6.5 for migration compatibility and 2.7.4 as the current release. OpenBao 2.4 and 2.5 are
outside this default gate.
The check calls both `ParseConfig` and `Validate`, verifies parsed block counts and selected effective values, and
rejects paths absent from the upstream parser or Raft backend inventory.

New configuration output needs a golden fixture and a manifest entry. The check fails if a golden file is unlisted
or a declared operator configuration path has no fixture. Every golden fixture must have a positive case in the
default matrix. Set version bounds and expected diagnostic fragments for version-specific features.
The contract also checks removed built-in seals for a matching KMS plugin declaration.
A negative case passes only when it detects the declared problem. An unrelated failure or an unexpectedly accepted
configuration fails the check.

```sh
make verify-openbao-config-compat
make report-openbao-config-schema-drift
# Check one release while retaining the complete fixture contract.
bash hack/ci/openbao-config-compat.sh 2.7.4
```

Each run writes a new directory under `dist/test/openbao-config-compat/` and prints its path.
Set `COMPAT_REPORT_DIR` to select another output directory. Reports retain the upstream commit, version role,
parser diagnostics, and contract problems separately.
Nightly reports compare every selected release using qualified parser and profile paths, Raft configuration map
accesses, and `retry_join` JSON fields. Provider-defined seal options and audit/API payloads remain outside that
source inventory. Upstream options that the operator does not expose are informational, not compatibility failures.

This gate proves configuration recognition and the declared parsed-value assertions. It does not qualify provider
credentials, plugin execution, API request effects, TLS negotiation, or certificate reload behavior. Use
`make test-tls-key-exchange-openbao` for the released-server Raft and listener TLS contract. Use the focused TLS,
initialization, and unseal E2E suites for their lifecycle and provider contracts.

## Diagnose performance findings

Inspect the scenario artifacts before changing a performance baseline. Warmup scenario errors remain failures in the summary,
even though warmup measurements do not enter the performance comparison. A scenario with no measured samples cannot pass.

The rolling-upgrade scenario writes an `availabilityProbes` JSONL artifact. Each probe records its timestamp,
duration, HTTP status or transport error, and availability result. Failed HTTP responses retain up to 4 KiB of health
or proxy response data. Failed probes also capture Pod readiness,
deletion state, and public Service EndpointSlices. Errors while collecting this state remain separate from the probe result.
The zero-failure availability gate remains in effect.

OpenBao Services select server Pods with `openbao.org/component=openbaocluster`.
Helper Job Pods use other component values and do not serve OpenBao endpoints.

The restore scenario owns its source cluster and snapshot fixture. After observing a successful submission receipt,
the harness acknowledges administrator `Resume` and waits for managed Pod replacement and hold release.
`restore_total_seconds` measures the interval from the restore request to recovery release.
The restore can remain `Unknown`: this measurement does not confirm snapshot application.
The scenario records submission acceptance, recovery acknowledgement, and recovery release as separate phases.

## Policy approval and repair

Run `make test-policy-reconciliation-openbao` with Docker available. The test starts a disposable OpenBao dev server
on loopback and exercises the production policy client and reconciliation manager. It checks exact-content authorization,
rejected extra parameters and legacy paths, deleted-policy repair, unchanged-policy writes, switching upgrade strategies
under one approval, independent backup readiness, and retry cooldown after revocation.
The Unit Tests CI job runs this check against OpenBao 2.6.5 and 2.7.4.
The local command defaults to 2.6.5. Set `POLICY_TEST_OPENBAO_IMAGE` to test another OpenBao image.

Run `make build-policy-approvals` to generate both release approval files in `dist/`. The generator uses the same policy
definitions as bootstrap and runtime reconciliation. For a specific manifest, run
`go run ./hack/tools/operator_policy_approval --cluster cluster.yaml`. Operators use the release assets instead of
building these tools.

## Controller JWT isolation

Run `make test-controller-jwt-openbao` with Docker available. The test starts an EnvTest API server and two disposable
OpenBao servers on loopback. It verifies Pod-bound token issuance, the controller's ServiceAccount permission boundary,
mode migration, and rejected cross-target and shared JWT replay with both inline and standard authentication.
The Envtest Integration CI job runs this check against OpenBao 2.6.5 and 2.7.4. The local command defaults to 2.6.5;
set `OPENBAO_JWT_TEST_IMAGE` to select another image. The test removes its containers when it finishes.

The `controller-jwt` E2E scenario runs the deployed controller against self-initialized OpenBao Pods. It verifies the
generated controller role, Raft Autopilot repair, and approved policy repair after the original ten-minute JWT expires,
with the same controller Pod and process. It also restores older shared role trust onto a Target cluster and repairs
those audience restrictions through an independent administrator login.

The operator-upgrade harness owns existing-CR migration. It creates a Shared Hardened cluster with the previous
release, verifies continuity after installing the candidate, then prepares its existing role, patches the same CR to
Target, removes shared trust, checks rejected shared and unrelated audiences, and verifies controller Autopilot repair.
It preserves the cluster and PVC UIDs. This uses a fixture administrator role; production users must supply their own
independent administrator login. The harness also checks static restore-token labeling on the legacy Development
cluster before verifying retained credential custody. Run `make test-e2e-operator-upgrade` for these paths.

```sh
make test-e2e-ci \
  E2E_LABEL_FILTER=controller-jwt \
  E2E_TIMEOUT=35m \
  E2E_FAIL_ON_EMPTY=true \
  E2E_JUNIT_REPORT=dist/test/controller-jwt/junit.xml \
  E2E_JSON_REPORT=dist/test/controller-jwt/ginkgo.json
```

This serial scenario uses the default inline transport and waits beyond the TokenRequest's recorded expiration,
with a minimum elapsed lifetime of ten minutes. It then requires OpenBao to reject that credential within 90 seconds,
retaining the generated role's clock-skew and expiration leeway. Periodic policy repair overlaps the lifetime wait.
After rejection, an approved idle strategy change triggers policy verification without resetting credential identity,
changing the OpenBao version, or backdating status.
Allow up to 25 minutes for setup, reconciliation, and recovery. The snapshot operation uses the Raft API on the same CR;
object storage, the OpenBaoRestore Job, and recovery into a different CR UID require their own E2E coverage.

The `restore-minimal` suite has two independently owned, ordered fixture groups. With `E2E_PARALLEL_NODES=2`, the real
ten-minute identity-mismatch deadline runs alongside the other restore journeys. Each group owns its source and
destination namespaces, Transit service, storage emulator, and credentials. The emulator uses a separate namespace
because it runs as root; source and destination namespaces retain restricted Pod Security. Approval withdrawal and
scheduled-source changes cannot affect the other group. Run `make test-e2e-support` to check fixture ownership and
request-copy contracts without a cluster.
When using `test-e2e-existing` with an isolated test cluster, set both `E2E_OPENBAO_VERSION` and `E2E_OPENBAO_IMAGE`,
and configure its API-server egress addresses through `E2E_API_SERVER_CIDR` and `E2E_API_SERVER_ENDPOINT_IPS`.

The Restore Compatibility workflow runs daily and supports manual dispatch. It resolves the latest stable OpenBao
release through the upstream GitHub Releases API and runs the scheduled and retained restore scenarios against
that release and the 2.7.0 minimum. Before creating a cluster, it waits up to five minutes for each release image.
Image unavailability fails preparation without starting or reporting restore scenarios. The retained scenario verifies
independent authentication and known fixture data
before and after a target restart. Reports record the exact tested version. Set `E2E_RESTORE_OPENBAO_VERSION` to
select a version locally; the default is 2.7.4. This override applies to fresh-restore source and target fixtures.
The Transit seal service retains its separate pinned version.

The `upgrade-rolling` and `upgrade-bluegreen-core` lanes use two Ginkgo workers. Each ordered scenario owns its tenant
namespace. Rolling snapshot recovery and native Blue/Green snapshot promotion also own separate RustFS namespaces;
their endpoints and snapshot egress policies select that backend. Cleanup deletes storage with a namespace UID
precondition and preserves evidence if tenant or storage cleanup fails. The scenarios retain their separate initial
states, version pairs, replica counts, availability checks, and verification durations.
Operation-lock scenarios retain `Serial, Ordered` because they pause the shared controller. Ginkgo runs them after
parallel scenarios finish. Gateway API scenarios use a separate serial suite because they install shared CRDs and
GatewayClasses. The verification, recovery, and Gateway lanes retain their existing worker counts.
