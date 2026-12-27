# E2E suite notes

The contributor guide explains how to run E2E tests and register scenarios:
<https://docs.kubebao.org/contribute/testing/>. This file records suite-specific details that matter when you change
or debug a particular suite. Network qualification is described in [networking.md](networking.md), and cross-cluster
restore in [restore-cross-cluster.md](restore-cross-cluster.md).

## Bootstrap coverage

Changes to the bootstrap paths in [the lifecycle path list](../../hack/ci/e2e-lifecycle-paths.txt) select both
the upgrade and backup suites. BlueGreen exercises startup with a revisioned voter. The suite does not force
a delayed seal label or a particular source of initialization evidence.
The fresh-target restore tests cover the restore controller's independent health check and the restore outcome.
The restore controller can place a hold before Workload records `status.selfInitialized`. These tests do not
verify that Workload confirmed self-init before the handoff.

## Upgrade version sequences

The consecutive rolling and idle strategy-switch scenarios perform two upgrades. `E2E_UPGRADE_SEQUENCE` selects their
initial, intermediate, and final OpenBao versions, for example `2.6.4,2.7.0,2.7.4`. It must contain exactly three
increasing versions without build metadata, which the tests use as image tags. The default is
`DefaultSequence` in `test/e2e/upgradeversions/versions.go`; the release gate adds rows ending at the current 2.7 target
(see `suites.yaml`).

The first strategy-switch step uses BlueGreen and the second RollingUpdate. Both strategies reject a pre-2.6 to 2.6 or
newer crossing, and the planner rejects such sequences before execution. The `upgrade-protocol-boundary` scenario
verifies that rejection separately. The sequence is independent of `E2E_UPGRADE_FROM_VERSION`,
`E2E_UPGRADE_TO_VERSION`, and the blue-green overrides.

Changes to voter strategy, topology, revision, BlueGreen coordination, or rollout code in `internal/port/workload`
select the upgrade lanes without a PR label. The `upgrade-bluegreen-core` lane runs the idle strategy-switch case
on upgrade PRs. It checks that changing strategy preserves the active StatefulSet and the promoted Pods.

The `upgrade-rolling` and `upgrade-bluegreen-core` lanes use two Ginkgo workers. Each ordered scenario owns its tenant
namespace and, where it takes snapshots, its own RustFS namespace. Gateway API scenarios use a separate serial
suite because they install shared CRDs and GatewayClasses.

The `upgrade-operation-lock` lane runs the three `Serial, Ordered` cases on one worker in a separate Kind cluster.
The cases pause that controller while rolling upgrades can run in parallel. For a manual nightly run, select
`upgrade-operation-lock` to check backup and upgrade ordering. Selecting only `upgrade-rolling` omits those cases.

## Controller JWT

`make test-controller-jwt-openbao` runs an EnvTest API server and two disposable OpenBao containers. It checks
Pod-bound token issuance, the controller ServiceAccount boundary, mode migration, and rejected cross-target and shared
JWT replay with inline and standard authentication. Set `OPENBAO_JWT_TEST_IMAGE` to test another OpenBao image.

The `controller-jwt` E2E scenario runs the deployed controller against self-initialized OpenBao. It waits past the
ten-minute token lifetime, requires OpenBao to reject the expired credential within 90 seconds, and checks that
Autopilot and policy repair continue with fresh tokens from the same controller process. Allow about 35 minutes:

```sh
make test-e2e E2E_LABEL_FILTER=controller-jwt E2E_TIMEOUT=35m E2E_FAIL_ON_EMPTY=true
```

The operator-upgrade harness (`make test-e2e-operator-upgrade`) covers migrating an existing Shared cluster to Target
with a fixture administrator role, while preserving cluster and PVC UIDs.

## Operator upgrade

`make test-e2e-operator-upgrade` upgrades a published stable operator, 0.7.0 or later, to the candidate.
`test/fixtures/operator-upgrade/versions.env` pins the baseline; refresh it with
`make update-operator-upgrade-baseline BASELINE_VERSION=X.Y.Z`.

1. The harness seeds legacy Shared-mode resources under the pinned 0.5.3 CREATE contract and upgrades them to the
   fixed 0.6.3 source in `legacy-bootstrap.env`.
2. It migrates them to the published baseline's chart and images with that release's checksum-verified migration CLI.
   Candidate code does not take part in this bootstrap.
3. It verifies the baseline manager and helper images, healthy Pods, retained PVCs, and pre-existing data, and records
   the resource identities.
4. It applies the candidate CRDs and upgrades the operator in place with Helm. Cluster, Tenant, StatefulSet, PVC, and
   recovery Secret identities must survive, and the legacy Shared-to-Target authentication and credential-custody
   checks run against the candidate.

Ordinary CI upgrades to `OPERATOR_UPGRADE_TARGET_RELEASE` from `versions.env`, or to the version in
`.release-please-manifest.json` when that pin is unset. Release qualification supplies the candidate version. The
0.5.0-to-0.5.1 schema fixtures and the standalone API group migration qualification run separately.

## Restore suites

The `backup-restore` lane covers storage-provider backup and restore. The `restore-tests` lane covers managed targets,
scheduled restore tests, and cleanup after the full confirmation timeout. They run in separate clusters.

For Azure tests, the Kind harness creates the blob container through the Azurite Service proxy.
With `make test-e2e-existing`, the harness runs an Azure CLI Pod in the `azure` namespace instead.
That cluster must be able to pull `mcr.microsoft.com/azure-cli:latest`. The Azure fixture does not require
the existing-cluster runner to have `update` permission on `services/proxy`.

`restore-minimal` has two independently owned fixture groups, so it can run with `E2E_PARALLEL_NODES=2`. Each group
owns its source and destination namespaces, Transit service, storage emulator, and credentials. The emulator runs as
root in its own namespace so the source and destination keep restricted Pod Security. Run `make test-e2e-support` to
check fixture ownership without a cluster.

`E2E_RESTORE_OPENBAO_VERSION` selects the OpenBao version for fresh-restore source and target fixtures. The Transit
seal service keeps its own pinned version. The daily Restore Compatibility workflow runs these scenarios against the
2.7.0 minimum and the latest stable upstream release.

With `make test-e2e-existing` on an isolated cluster, set `E2E_OPENBAO_VERSION` and `E2E_OPENBAO_IMAGE`, and set the
API-server egress addresses through `E2E_API_SERVER_CIDR` and `E2E_API_SERVER_ENDPOINT_IPS`.

## Performance scenarios

If Kind cleanup fails, `perfcheck` stops capture even with `--continue-on-sample-error`. Check the cleanup
error and inspect the remaining resources before starting another run.

Inspect the scenario artifacts before changing a performance baseline. Warmup errors still fail the summary, and a
scenario without measured samples cannot pass. The rolling-upgrade scenario writes an `availabilityProbes` JSONL
artifact with each probe's status and, for failures, Pod readiness and EndpointSlice state; the zero-failure
availability gate stays in effect. The restore scenario's `restore_total_seconds` runs from the request to recovery
release and does not confirm that the snapshot was applied.
