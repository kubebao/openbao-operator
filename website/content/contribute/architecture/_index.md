---
title: Architecture
description: The control-plane boundaries and lifecycle contracts that keep OpenBao Operator safe to reconcile.
weight: 3
hideChildren: true
verifiedBy:
  - .agents/rules/repository.md
  - .golangci.yml
  - test/unit/conventions/conventions_test.go
  - internal/app/openbaocluster/runtime_applications.go
  - internal/controller/openbaocluster/setup.go
  - internal/controller/openbaocluster/lifecycle.go
  - internal/controller/openbaocluster/health.go
  - internal/app/openbaocluster/operations.go
  - internal/app/openbaocluster/patch.go
  - internal/app/openbaocluster/infra_scale_down.go
  - internal/app/openbaocluster/infra_scale_down_resume.go
  - internal/service/workload/on_delete.go
  - internal/service/workload/replacement.go
  - internal/platform/resourceapply/voter.go
  - internal/service/upgrade/rolling/publication.go
  - internal/service/upgrade/rolling/transition.go
  - internal/service/upgrade/rolling/read_replicas.go
  - internal/service/upgrade/rolling/preparation.go
  - internal/service/upgrade/rolling/retry.go
  - internal/service/backup/job_reservation.go
  - internal/service/backup/manager_status.go
  - internal/service/backup/restore_testing.go
  - internal/service/restore/request.go
  - internal/service/restore/manager_validation.go
  - internal/service/restore/manager_effects.go
  - internal/service/restore/recovery_restart.go
  - cmd/bao-backup/restore_flow.go
---

OpenBao Operator separates fast workload repair from long-running operations and destructive recovery. The architecture
is organized around the contracts that must survive retries, controller restarts, and partial failure.

## Read by concern

| Concern | Reference |
| --- | --- |
| Package direction, controller roles, status ownership, and cross-cutting safety rules | [Invariants and boundaries](invariants-and-boundaries/) |
| Certificate readiness, configuration, workload resources, initialization, and scale-out | [Workload lifecycle](workload-lifecycle/) |
| Backup, restore, upgrade, operation locks, and resumable status | [Operations](operations/) |
| Tenant namespace RBAC, Secret allowlists, quotas, and controller handoff | [Tenant provisioning](provisioning/) |

## Lifecycle at a glance

1. The provisioner establishes a tenant namespace boundary when multi-tenancy is enabled.
2. Lifecycle prepares TLS and infrastructure, starts one OpenBao Pod and waits for initialization before scaling out.
3. Lifecycle repairs the workload and advances backup and upgrade operations. A separate Health controller observes
   the cluster and publishes conditions.
4. The restore controller handles destructive recovery through an individual `OpenBaoRestore` request.
5. Backup, restore and upgrade share [one operation lock](operations/#use-one-persisted-operation-lock) per cluster.
   A forced restore can take over the lock without stopping work that already started.

## Trace a lifecycle change

Start with the behavior you want to change. Search the checkout for the named function and test.
Read the package overview with `go doc`, for example `go doc ./internal/service/workload`.
Check what a new controller can read if the previous one stops immediately after the write.

Distinguish a read from a repair. For example, `readMountedConfig` inspects the mounted configuration.
`EnsureVoterRestartConfig` can restore missing data. After a repair, the controller waits for another pass
to verify the stored bytes before replacing a Pod.

### Replace or remove a voter

- **Replace a Pod.** In `internal/service/workload`, `rollOrdinary` checks the current request. During an
  [upgrade](workload-lifecycle/#authorize-the-transition-before-publishing-a-pool), `rollPublishedVoters` in
  `internal/service/upgrade/rolling` supplies the upgrade checks instead. Both paths call `RollVoters`.
  It records the selected Pod UID on the StatefulSet before `resourceapply.DeleteVoter` sends the conditional
  delete. Check `TestVoterReplacementSimulation` for ordinary replacement,
  `TestReplacementSurvivesLostDeleteAndLeadershipTransfer` for a lost reply and
  `TestRollingPublicationRechecksExactFailureCheckpoint` for upgrade authorization.
- **Reduce the voter count.** In `internal/app/openbaocluster`, `reducePool` calls `removePeerBeforeDecrement`
  before changing the replica count. Only an acknowledged voter removal permits the two-to-one change in
  that pass. After an interruption, `finishRemovedPeerScaleDown` checks the retained
  membership before calling `PatchReplicas`. See [scale-down ordering](workload-lifecycle/#scale-down-during-a-voter-rollout)
  and `TestVoterRemovalSimulation`.

### Start a backup or upgrade

`NewOperationFactory` in `internal/app/openbaocluster` wires both managers. The operation that owns the snapshot
decides when a Job can start.

- **Scheduled or manual backup.** In `internal/service/backup`, `decideBackup` selects the action.
  `applyCreateBackup` reserves the Job name under the lock. `markBackupSubmission` rechecks the reservation
  before creation. `markBackupJobObserved` clears the submission flag on the lock.
  Follow the [attempt receipt](operations/#back-up-without-moving-data-through-the-controller)
  through `TestBackupLostCreateReply` and `TestBackupRecoversCommittedJobAfterLostCreateResponse`.
- **Backup measurements.** `publishBackupMetrics` updates Prometheus gauges. `repairBackupMeasurements`
  can write the size and duration to `status.backup`. See `TestDurationBackfillPublishesOnlyConfirmedStatus`.
- **Pre-upgrade snapshot.** In `internal/service/upgrade/rolling`, `prepareRollingSnapshot` follows the reserved
  Job. When a snapshot is required, `authorizeTransition` checks its completion and UID before saving the
  [upgrade authorization](operations/#advance-one-upgrade-decision-at-a-time) in `status.upgrade`.
  If the reservation changes, `stopReservedSnapshotJob` records the stop request before shortening the Job
  deadline. See `TestRollingSnapshotSimulation`.
- **Publish an upgrade.** In `advanceTransition`, `reconcileReaders` can publish the reader template or
  record the new pool UID. `PublishVoters` rechecks the readers and the live authorization after staging
  configuration and before applying the voter template. See `TestVoterRecheckDoesNotAdoptReaderPool`
  and `TestAuthorizationAcrossPublicationRestart`.
- **Retry a failed upgrade.** In `rolling`, `retryTransition` checks the accepted attempt.
  `acceptRetry` clears the failure and records the request token in the same status write.
  See `TestRetryPatchClearsFailureAndRecordsReceiptTogether`.

### Restore a snapshot or resume management

- **Take or release the lock.** In `internal/service/restore`, `acquireRestoreLock` checks the request identity.
  `recheckRequestAndReleaseStaleLock` can release a lock acquired during cancellation.
  `invalidateRestoreAcquisition` prevents a delayed acquisition from succeeding after cancellation.
  See [lock takeover](operations/#use-one-persisted-operation-lock), `TestRestoreLockWinsDuringCancellation`
  and `TestRestoreReportsOverrideAfterRequestEdit`.
- **Submit a restore.** In `restore`, `reconcileExecutionReadiness` can record a failure and release the lock.
  A non-nil `stop` ends the pass even when the status write succeeds. `decideRestore` selects the next action.
  `applyRestoreDecision` handles Job creation and records the result. The executor in `cmd/bao-backup`
  must receive confirmation from `ClaimRestore` before sending the snapshot. See
  `TestExecuteRestoreClaimFailureOrExpiryPreventsPOST` and `TestRestoreClaimAdmissionAndConcurrency`.
- **Recover after a restart.** `finishTerminalExecution` uses the saved result, target UID and submission claim
  to [classify the outcome](operations/#restore-through-an-explicit-request). See `TestRestoreFailedJobReceipt`
  for legacy requests. After `Resume`, `restartAcknowledgedTarget` records progress in `status.restart`.
  `TestResumeRestartsOnceAcrossLostResponses` checks that the controller saves completion before releasing the hold.
- **Run a scheduled restore test.** In `internal/service/backup`, `reconcileActiveRestoreTest` saves the
  result before deleting the child request on a later pass. See `TestRestoreTestReservesOneRequestAcrossRestarts`.

### Change cluster status

Check [field ownership](invariants-and-boundaries/#treat-status-as-owned-planes) before editing a writer. Start with
`applyObservedStatus` in `internal/app/openbaocluster/patch.go` and `TestClusterStatusProjectionConflict`.
Use the [testing guide](../testing/#run-focused-tests) to run a focused test or inspect a simulation.

{{< callout type="note" title="Architecture is a change contract" >}}
Use these pages when changing controller responsibility, package dependencies, status ownership, or lifecycle ordering.
Use the task guides to install, configure, and operate a cluster.
{{< /callout >}}
