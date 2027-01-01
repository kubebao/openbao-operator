---
title: Recover a restore in the Unknown phase
description: Inspect a restore that ended Unknown, complete recovery, and release management with Resume or Abandon.
weight: 1
verifiedBy:
  - internal/service/backup/manager_preconditions.go
  - internal/service/restore/acknowledgement.go
  - internal/service/restore/request.go
  - internal/service/restore/manager_effects.go
  - internal/service/restore/target_health.go
  - internal/service/restore/recovery_restart.go
  - internal/service/workload/restore_handoff.go
  - internal/service/restore/recovery_status.go
  - config/policy/openbao-protect-restore-execution.yaml
  - test/integration/backup_after_restore_test.go
  - test/integration/restore_lock_handoff_test.go
  - test/e2e/backup_restore_test.go
---

Check `status.message` and the target before you act on `Unknown`. The operator can report this phase
when it cannot confirm submission or application. A [new target with `targetLifecycle: Retain`](../new-cluster/)
also waits in `Unknown` for administrator handoff. In that case, `status.target.appliedAt` can already
show that the operator confirmed application. Verify the restored data before you resume management.

The operator never retries the submission. The target keeps its `openbao.org/restore-hold` annotation
and operation lock while it waits for an administrator.

{{< callout type="note" title="Guarantees and limits" >}}
- The hold stops operator management of the target. It does not stop executor or OpenBao processes.
- `Resume` checks health and restored operator access, then restarts voters and read replicas one at a time.
  It does not prove snapshot application or fence old processes.
- An existing-cluster restore stays `Unknown` after management resumes. Its recovery disposition records the handoff.
{{< /callout >}}

## Recover the target

Keep application traffic stopped. Do not submit a second restore. Use the original namespace, restore
name and target cluster name for `<namespace>`, `<restore-name>` and `<cluster>`.

{{< command label="inspect" title="Identify the original execution, target and hold" >}}
kubectl -n <namespace> get openbaorestore <restore-name> -o yaml
kubectl -n <namespace> get openbaocluster <cluster> -o json | jq '{
  uid: .metadata.uid, hold: .metadata.annotations["openbao.org/restore-hold"], lock: .status.operationLock
}'
kubectl -n <namespace> get jobs,pods -l openbao.org/cluster=<cluster> \
  -o custom-columns='KIND:.kind,NAME:.metadata.name,UID:.metadata.uid,OWNER:.metadata.ownerReferences[*].uid'
{{< /command >}}

1. Compare the request UID and `status.execution.targetUID` with your recovery record and the live target.
   Verify the Job and Pod UIDs against the execution. Stop if ownership is uncertain. Check the executor
   logs and restored data. Stop remaining restore executors and stop or fence
   old server processes outside the recovered workload. Deleting a Pod object does not stop a process on an
   unreachable node. An executor Pod that failed before any container started never reports termination; fence its
   node if needed, then delete that Pod.
2. If the target sealed again, check the OpenBao logs for `failed to setup audit table`. Compare the
   [audit paths in the snapshot](../#check-the-audit-paths-in-the-snapshot) with the writable mounts on
   the target. A successful Job alone does not confirm that OpenBao applied the snapshot.
3. Repair voter health, unseal access, and restored operator JWT/TLS trust when needed. See
   [Restore authentication](../authentication/). Keep application traffic stopped
   throughout recovery.
4. Decide who takes responsibility for the target before you acknowledge the result.

## Acknowledge the outcome

| Action | Effect |
| --- | --- |
| `Resume` | Keeps the hold and lock while replacing each original voter and read-replica Pod. Releases management after all replacements are ready. |
| `Abandon` | Pauses the original target, removes its hold, and releases the lock. The administrator takes responsibility for remaining processes and resources. |

`Resume` requires a recorded Job UID, terminated executor Pods, and a live, unchanged target that is not paused, not
being deleted, and not locked by another operation. Disposable targets do not support `Resume`. If the target is
missing or replaced, `status.message` directs you to use `Abandon`. Acknowledgements are accepted after the restore is `Unknown`, or
after target cleanup fails (`Abandon` only). You cannot pre-approve a future outcome.

For `Resume`, repeat the read-only checks immediately before acknowledging. Substitute the verified request's
`metadata.uid` and `metadata.resourceVersion` below. If an acknowledgement already exists or the resource changes,
stop and inspect the latest disposition. Do not overwrite another administrator's decision.

{{< command label="recover" title="Request managed recovery for the verified restore" >}}
kubectl -n <namespace> annotate openbaorestore <restore-name> \
  --resource-version='<resource-version>' 'openbao.org/restore-acknowledge=<request-uid>/Resume'
{{< /command >}}

## Monitor recovery

Watch the `Recovery` column and `status.message`. The request keeps its hold while waiting. Recovery has no automatic
timeout or replay.

| `RecoveryReleased` reason | Meaning |
| --- | --- |
| `AwaitingAcknowledgement` | No valid acknowledgement yet. |
| `Restarting` | A Pod is being replaced; the message shows progress. |
| `WaitingForPod` | A Pod is missing or not Ready. Check its events, unseal access, and readiness. |
| `VoterHealthUnavailable` | The operator cannot confirm all voters are healthy or that the health and Raft checks identify the same active voter. |
| `OperatorAccessUnavailable` | The operator cannot authenticate to the active voter or read Raft membership from it. Check JWT, TLS trust, and Raft permissions. |
| `MembershipChanged` | Raft membership does not match the workload. Inspect it before continuing. |
| `RecoveryBlocked` | A precondition failed, such as a changed topology or target identity. The message names it; restore the condition or use `Abandon`. |
| `Resumed`, `Abandoned` | Management was handed back. |

The operator prefers remaining standbys and steps down a multi-voter leader before restarting it. A single-voter
restart interrupts service. Both `RollingUpdate` and `OnDelete` use this path. With manual unseal, unseal each new Pod
before recovery can continue. Do not change the workload topology during the restart.

For a fresh retained target, `Resume` also enables the normal configuration and Kubernetes API token mount before
replacing its Pod. The hold remains until that replacement is healthy and controller authentication succeeds.

Wait for `status.restart.completedAt`, `status.administratorDisposition: Resume`, and `RecoveryReleased=True` with
reason `Resumed`. For a fresh retained target, the request can then become `Completed` if the operator
confirmed that OpenBao applied the snapshot. [Verify the target after Resume](../new-cluster/#verify-a-retained-target-after-resume).
An existing-cluster request remains `Unknown` after the operator releases the hold.

The `openbao_restore_state` metric reports 0 when no request exists, 1 for pending or running, 2 for success, 3 for failure, 4 for an unresolved unknown
outcome or blocked cleanup, 5 for restarting, 6 for resumed management, and 7 for administrator handoff. It is rebuilt
from retained requests. An unresolved recovery takes precedence over newer requests; otherwise the newest request
wins. Deleting the last request removes the series, which the dashboard displays as no restore.

## Cancel managed recovery or take over

Once `status.restart` is recorded, removing the annotation does not cancel the restart. Set the same request UID
with `/Abandon` to take over before recovery is released. After `status.administratorDisposition` is recorded,
admission rejects a conflicting decision. Manage the target directly after that handoff. If the controller restarted
after releasing the hold but before recording `Resume`, `Abandon` still pauses the cluster; check `RecoveryReleased`
before switching.

Before `Abandon`, suspend GitOps reconciliation for the target or ensure its desired configuration keeps
`spec.paused: true`. Otherwise GitOps can revert the pause and allow normal management to resume. Pausing management
does not stop running Pods or client traffic.

Keep the `/Abandon` acknowledgement in place until you see `RecoveryReleased=True`. Removing it after the
controller pauses the cluster and clears the hold does not undo the pause. The controller can release the
lock before it records the disposition. If the disposition is missing, verify the request UID and reapply
`/Abandon` for that UID to complete the handoff.

## Resume backups

You can keep the `Unknown` request for its recovery record. It stops blocking manual and scheduled backups when
`status.administratorDisposition` is `Resume` or `Abandon`, `status.completionTime` is set, and the
`RecoveryReleased` condition is `True` for the current request generation.

Another active restore, a recovery hold, or a paused cluster still blocks backups. After `Abandon`, set
`spec.paused: false` on the original target only after administrator recovery is complete. A released request
does not block a replacement cluster with the same name.

Delete the request when you no longer need its evidence. Keep the namespace enrolled and the operator running until
finalizers finish.
