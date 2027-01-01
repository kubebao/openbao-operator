---
title: Operations
description: The coordination model for backup, restore, upgrade, status persistence, and operation locks.
weight: 3
verifiedBy:
  - internal/service/upgrade/rolling/snapshot_workflow.go
  - internal/port/workload/upgrade_compatibility.go
  - internal/service/workload/handoff.go
  - api/v1alpha1/openbaocluster_controller_state.go
  - api/v1alpha1/openbaocluster_status_types.go
  - config/policy/openbao-lock-managed-resource-mutations.yaml
  - internal/app/openbaocluster/operations.go
  - internal/service/upgrade/rolling/start.go
  - internal/service/upgrade/rolling/lock.go
  - internal/service/upgrade/rolling/publication.go
  - internal/service/upgrade/rolling/completion.go
  - internal/service/upgrade/outcome.go
  - internal/service/upgrade/requests.go
  - internal/service/configuration/policies.go
  - internal/app/openbaocluster/patch_test.go
  - internal/app/openbaorestore/restore.go
  - internal/app/openbaorestore/reconcile_test.go
  - internal/service/opslifecycle/lock.go
  - internal/service/opslifecycle/lock_test.go
  - internal/platform/statusapply/openbaocluster_operationlock.go
  - internal/service/restore/manager_validation.go
  - internal/service/backup/manager_reconcile.go
  - internal/service/backup/manager_effects.go
  - internal/service/backup/manager_jobs.go
  - internal/service/backup/manager_execution_test.go
  - internal/service/backup/job_reservation.go
  - internal/service/backup/job_reservation_test.go
  - internal/service/backup/attempt_receipt.go
  - internal/service/backup/receipt_failure_recovery_test.go
  - test/integration/backup_submission_test.go
  - internal/service/backup/retention_reservation.go
  - internal/service/backup/retention_lifecycle.go
  - internal/service/backup/retention_job.go
  - internal/service/backup/snapshot_summary.go
  - internal/service/restore/manager_reconcile.go
  - internal/service/restore/manager_effects.go
  - internal/service/restore/submission_claim.go
  - internal/service/restore/terminal_receipt_test.go
  - internal/service/restore/manager_helpers.go
  - internal/service/restore/manager_status.go
  - internal/service/restore/acknowledgement.go
  - internal/service/restore/request.go
  - internal/service/restore/request_test.go
  - test/integration/restore_lock_handoff_test.go
  - test/integration/restore_request_identity_test.go
  - internal/service/restore/manager_test.go
  - internal/service/upgrade/rolling/manager_test.go
  - internal/service/upgrade/rolling/read_replicas.go
  - internal/service/upgrade/rolling/transition.go
  - internal/service/upgrade/rolling/voters.go
  - internal/service/upgrade/rolling/step_down.go
  - internal/service/upgrade/raftops/pod_client.go
  - internal/service/upgrade/snapshot/validation.go
  - internal/service/upgrade/snapshot/job_state.go
  - internal/service/upgrade/snapshot/job_state_test.go
---

Backup, restore, and upgrade are long-running operations with different control paths but one collision boundary. Their
progress is persisted so reconciliation can resume after a process restart or a transient failure.

## Separate routine repair from disruptive work

| Path | Responsibility |
| --- | --- |
| Lifecycle repair | Converge configuration, identity, networking, storage and StatefulSets |
| Lifecycle operations | Advance backups and upgrades after checking the current installation and reservation |
| Health | Observe workload health independently and publish conditions |
| Restore controller | Validate and execute explicit `OpenBaoRestore` requests outside normal cluster reconciliation |
| Operation lifecycle service | Standardize lock identity, acquire and release behavior, retry intent, and phase audit fields |

`internal/service/opslifecycle` coordinates operations. The domain services decide when to release the next
voter, whether a restore source is valid, and whether a backup target is usable.

## Use one persisted operation lock

`status.operationLock` is the mutex for disruptive work on an `OpenBaoCluster`. The lock records both the operation and
holder. Acquisition renews an exact matching lock, and release succeeds only for the matching identity.

The operator patches the lock separately from [workflow status](../invariants-and-boundaries/#treat-status-as-owned-planes).
On a resource version conflict, it reads the cluster again and rechecks the lock holder. A conflicting operation
normally waits and requeues. A restore can take over a non-restore lock only when the request sets both
`spec.force` and `spec.overrideOperationLock` to `true`. An active backup retention reservation blocks
even a forced takeover. A lock change cannot stop a running Job or revoke an accepted Raft operation.

The restore lock holder includes the request name. A new request can reuse that name. The controller
checks the request UID and resource version before it acquires or renews the lock, changes the hold,
or releases the lock during ordinary cleanup. It repeats the lock checks on a cluster patch conflict.
Finalizer patches also require the observed request resource version. A confirmed forced takeover
produces an audit record and a Warning Event even if a later request edit stops reconciliation.

Lock acquisition reads the cluster before it checks the request. Each lock patch requires that
cluster resource version. A fresh target must match the UID recorded during provisioning.
For an existing target, the controller records the UID when it prepares the execution.

An empty lock does not prove that an earlier acquisition stopped. Before it finalizes cancellation
of an unsubmitted restore, the controller invalidates any lock patch that can still succeed.
Releasing the request's lock advances the cluster resource version. A different holder already
blocks acquisition unless the request can override that holder.

When the lock is free or the request can override its holder, the controller writes the request UID
to `status.restoreCancellationUID` on the target cluster. The patch requires the observed cluster
resource version. It leaves the lock, labels, and annotations unchanged. The controller checks that
the response contains the UID and a new resource version. If the response is lost, the next pass
can use the stored UID to confirm the write. A later cancellation can replace the UID.

If acquisition wins the race, the cancellation patch conflicts. The finalizer stays on the request
so the controller can retry cleanup. If cancellation advances the cluster resource version first,
the API server rejects the earlier lock patch even if the acquiring controller has stopped.

An older controller can finalize cancellation without changing the cluster resource version.
In that case, a delayed lock patch can still succeed. If the reconciliation context is still active,
the acquiring controller checks the request again. It attempts to release the lock only if the
lock message identifies the cancelled request UID.

If the context is cancelled before that check or cleanup fails, the lock can outlive the request
and block other operations. Once the request is gone, the controller cannot retry cleanup for it.
A new restore with the same name can renew the lock under its own UID. `spec.overrideOperationLock`
applies only to non-restore locks.

When the controller receives confirmation that the hold was cleared, it attempts to release the lock
even if the acknowledgement changes. Each attempt checks that the request UID still matches and the
target has no new hold. Recording the disposition still requires the original request resource version.

The target can accept an `Abandon` patch even if the controller loses the response. If the administrator
then withdraws the acknowledgement and no managed restart was recorded, the target can remain paused
with the lock held. If the disposition is missing, verify the request UID and
[reapply `Abandon`](/next/docs/operate/restore/recover-uncertain/#cancel-managed-recovery-or-take-over).

## Check policy readiness per operation

When policy reconciliation is enabled, a new backup or upgrade checks only its corresponding policy observation.
An absent observation does not block the operation: enabling reconciliation before enrollment preserves existing
operations. Enrollment failures remain visible through `PolicyReconciliationReady=False` and warning events.

Once a policy has been observed, a missing policy or contents that differ from the required variant block new
operations that need it until repair succeeds. Failed reads preserve earlier observations. A blocked upgrade does not
block an independently approved backup. Running operations can finish and release their locks.

Restore never waits for policy reconciliation. Its configured OpenBao credentials must still authorize the restore.
Policy observations coordinate operations; OpenBao ACLs remain the authorization boundary.

## Back up without moving data through the controller

Lifecycle calls the backup service to perform these steps.

1. Evaluate the cron window or manual trigger and check for an existing attempt.
2. Validate cluster, authentication, target, and conflicting-operation prerequisites.
3. Acquire the backup operation lock.
4. Create an executor Job. The Job authenticates to OpenBao, streams the Raft snapshot, and uploads it to object storage.
5. Observe the terminal Job result and update backup timing, success, or failure status once.
6. If the Job being finalized succeeded, evaluate retention for that Job and release the lock when cleanup ends.

The backup service reserves the Job by recording its name in `status.controllerState.backup.jobName`
with the lock. Before sending the create request it sets `submitting`. The lock message still describes
the reservation for operators. Lifecycle reads the message to recover an older lock only when the typed
reservation is absent.

If the create response is lost, the controller checks for a Job with the reserved name and managed ownership.
It changes a matching submission back to a reservation. Recording the attempt receipt and starting retention
both require a matching reservation.

If the Job is still absent two minutes after submission, the controller checks the acquisition and renewal
times on each attempt to release the lock. A retry can reuse both the Job name and the submission phase.
After releasing the expired lock, the controller evaluates the pending trigger or overdue schedule
again. This can produce an extra backup if Kubernetes already removed
the Job. A restore follows a [different submission rule](#restore-through-an-explicit-request).

The controller never handles snapshot bytes. Provider credentials and transport details are Job inputs; schedule,
status, lock, and retention decisions remain in the control plane. After a restart, the controller can recover
retention for an already recorded success. The source Job UID prevents duplicate cleanup. An earlier success
does not authorize retention for a failed Job.

Before reading a snapshot report, the controller checks the Pod's Job controller reference and the managed
backup labels on the Pod and Job template. If the `openbao-lock-managed-resource-mutations` admission policy
prevents a caller from setting the managed Pod identity, that caller cannot supply or invalidate a report
through an unrelated Pod. Without policy enforcement, matching metadata alone cannot establish who created
the Pod.

Before submitting a GCS or Azure retention Job, the controller checks the successful source executor's report for
the required retention mode. It keeps the original image reference, including a verified digest. The report
describes executor support and does not establish image provenance. After the controller records submission,
it observes the original Job even if the source report disappears.

## Restore through an explicit request

`OpenBaoRestore` is an immutable, CRD-backed job request. Its dedicated controller delegates to the restore application
and service instead of hiding destructive recovery in `OpenBaoCluster` reconciliation.

The restore service validates the target, snapshot source, credentials, initialization state, and lock state before it
creates a restore Job. A force option may override specific safety checks, and operation-lock override requires explicit
intent. The executor sends the snapshot only after the API server acknowledges its submission claim.
If the response is lost, the executor stops. It never reuses a stored claim or retries the submission.

A failed Job closes the claim window when the operator saves its terminal result. A concurrent claim conflicts
with that status write. The operator reads the request again after a conflict.

Before replaying a saved result, the operator checks the target and execution identity. If the original target
is missing or a different cluster has taken its name, the operator records `Unknown`. Once these checks pass,
the same rule applies to live and replayed failures. With a recorded target UID and no submission claim, the
operator records `Failed` before it attempts to release the hold and lock. Otherwise it records `Unknown`.
A legacy execution can lack both fields.

OpenBao applies an accepted snapshot asynchronously. On an existing target the operator cannot confirm
application. It holds the target for administrator recovery through `Resume` or `Abandon`. `Resume` runs a
managed restart before releasing management.

On a new target, the operator checks that the single voter is initialized, unsealed, and active. It confirms
application when that voter reports the expected source cluster ID and version. A retained target still
requires administrator recovery. A disposable target proceeds to cleanup, which can require administrator
intervention. Check application readiness separately after a retained restore reaches `Completed`.

## Advance one upgrade decision at a time

Lifecycle runs only rolling upgrades. If a prior operator managed a BlueGreen cluster, Lifecycle requires
a [verified switch to RollingUpdate](/next/docs/operate/upgrade-operator/#switch-to-rollingupdate-before-upgrading)
before it adopts the serving StatefulSet. It cannot finish an earlier promotion or rollback.

The rolling manager checks the version, image policy, operation ownership, health and snapshot
before it authorizes publication. Readers must converge before the voter StatefulSet can change.
Workload replaces stale standbys before it transfers leadership and replaces the old leader.
Each replacement requires fresh Raft health and catch-up checks. A partial rollout can leave voters
at different versions. Recovery resumes from the observed pools and the recorded attempt.

| Package | Responsibility |
| --- | --- |
| `internal/service/upgrade/rolling` | Transition authorization, snapshot orchestration, reader checks, retries and completion |
| `internal/service/workload` | Pool publication, voter selection, Raft checks, leadership transfer and conditional Pod deletion |
| `internal/service/upgrade/core` | Operation lock and status helpers |
| `internal/service/upgrade/snapshot` | Validates pre-upgrade snapshot prerequisites and reads managed Jobs |
| `internal/service/upgrade/raftops` | Builds OpenBao API clients for individual voter Pods |

## Persist enough state to resume

| Surface | Durable intent |
| --- | --- |
| `status.backup` | Schedule window, last attempt and success, next run, and failure counters |
| `OpenBaoRestore.status` | Validation, running, terminal result, conditions, and Job progress |
| `status.upgrade` | Rolling progress, completed pods, failure, and finalization state |
| `status.controllerState.servingVoters` | Serving StatefulSet identity across rolling attempts |
| `status.lastUpgrade` | Outcome of the last attempt that ended |
| `status.upgradeRequests.lastHandledRetry` | Last retry token observed, including ignored requests |
| `status.operationLock` | Current disruptive operation and exact holder |
| `status.restoreCancellationUID` | Last restore request that needed a separate write to invalidate a pending lock acquisition |

Pre-upgrade snapshots and routine backups use the same backup port types and Job runtime contracts.
The rolling manager owns the pre-upgrade snapshot and records its Job name in the upgrade checkpoint.

{{< callout type="warning" title="Check health before replacing a voter" >}}
An ambiguous health result holds the rollout. A restore requires a separate request and can overwrite
OpenBao data. It never runs automatically to undo a failed upgrade.
{{< /callout >}}
