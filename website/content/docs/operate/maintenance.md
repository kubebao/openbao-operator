---
title: Run planned maintenance
description: Drain, scale, restart, or pause a cluster without bypassing quorum and admission safeguards.
eyebrow: Operate · Maintenance
weight: 14
verifiedBy:
  - api/v1alpha1/openbaocluster_types.go
  - api/v1alpha1/openbaocluster_workload_types.go
  - config/policy/openbao-lock-managed-resource-mutations.yaml
  - config/policy/openbao-lock-managed-statefulset-scale.yaml
  - config/rbac/openbaocluster_maintenance_role.yaml
  - internal/service/workload/statefulset_builder.go
  - internal/controller/openbaocluster/split_reconcilers.go
  - internal/app/openbaocluster/statusops/blocked_policy.go
  - internal/service/workload/maintenance.go
  - internal/service/workload/pdb.go
  - internal/adapter/raft/autopilot.go
  - internal/app/openbaocluster/infra.go
  - internal/app/openbaocluster/infra_reduction.go
  - internal/app/openbaocluster/infra_scale_down.go
  - internal/app/openbaocluster/infra_scale_down_resume.go
  - internal/app/openbaocluster/infra_scale_down_resume_decision.go
  - internal/service/restore/manager_effects.go
  - test/integration/scale_down_interruption_test.go
  - test/integration/scale_down_maintenance_test.go
  - test/integration/scale_down_restore_test.go
  - test/integration/vap_managed_pod_debug_test.go
  - test/integration/vap_managed_statefulset_scale_test.go
  - cmd/bao-wrapper/process_runner.go
  - test/integration/selfinit_upgrade_test.go
---

Use the parent `OpenBaoCluster` controls for planned work. Directly changing operator-managed StatefulSets, Pods, or
PVCs bypasses lifecycle coordination and is normally blocked by admission.

## Check quorum and disruption protection

For three or more voter replicas, the operator creates `<cluster>-pdb` with `maxUnavailable: 1`. It does not create a
voter PodDisruptionBudget for one or two replicas because one voluntary eviction would already break quorum.

{{< command label="verify" title="Check placement and the disruption budget" >}}
kubectl -n <namespace> get pods -l openbao.org/cluster=<name> -o wide
kubectl -n <namespace> get pdb <name>-pdb -o yaml
kubectl -n <namespace> exec <pod-name> -- bao operator raft list-peers
{{< /command >}}

The Raft command requires an authenticated OpenBao session with configuration read access. Use your approved
interactive login path; do not pass a privileged token on the command line.

{{< callout type="note" title="A PodDisruptionBudget covers voluntary disruption only" >}}
Node drains, autoscaler evictions, and the eviction API respect a PDB. Node loss, OOM termination, and kernel failure
do not. Keep enough voters across independent failure domains.
{{< /callout >}}

Drain one failure domain at a time and wait for replacement readiness before continuing:

{{< command label="apply" title="Drain a node" >}}
kubectl drain <node-name> --ignore-daemonsets --delete-emptydir-data
{{< /command >}}

Do not use `--disable-eviction` to bypass the PDB during routine maintenance.

During normal Pod termination, the wrapper forwards `SIGTERM` to OpenBao and waits for it to exit. It sends
`SIGKILL` if the child remains alive after 25 seconds. Managed OpenBao Pods use the default 30-second termination grace
period. Forced deletion or a shorter grace period can prevent OpenBao from completing shutdown.

## Scale with the parent resource

Change `spec.replicas` for voters or `spec.readReplicas.replicas` for read replicas on the `OpenBaoCluster`.
When the managed-resource admission policies are enabled, they reject writes to the `scale` subresource
of managed StatefulSets, including requests from a HorizontalPodAutoscaler (HPA) or a maintenance user.
Before upgrading, [check for HPAs that target these StatefulSets](../upgrade-operator/#check-scaling-and-debugging-before-upgrading-from-070).
The 0.7 `OpenBaoCluster` API has no `scale` subresource.

{{< callout type="warning" title="Scaling down deletes data claims" >}}
The StatefulSet deletes the persistent volume claim (PVC) for each removed ordinal, even when
`spec.deletionPolicy` is `Retain`. That policy applies when you delete the cluster. Before reducing either
pool, [take a recovery snapshot](../backups/) and verify the stored object and access to the original unseal key.
Increasing the count again does not restore a deleted claim.
{{< /callout >}}

### Change the voter count

Use `<namespace>` and `<name>` for the namespace and name of the `OpenBaoCluster`.
The example reduces five voters to three. A `Hardened` cluster requires at least three voters.

1. Check the current request, the running workloads and the live Raft configuration. Run `bao` in an
   authenticated session for this cluster with permission to read Raft membership.

   {{< command label="inspect" title="Compare the requested and running voter counts" >}}
   kubectl -n <namespace> get openbaocluster <name> \
     -o custom-columns='REQUESTED:.spec.replicas,GENERATION:.metadata.generation,OBSERVED:.status.observedGeneration'
   kubectl -n <namespace> get statefulsets -l openbao.org/cluster=<name> \
     -o custom-columns='NAME:.metadata.name,DESIRED:.spec.replicas,CURRENT:.status.replicas,READY:.status.readyReplicas'
   kubectl -n <namespace> get pods -l openbao.org/cluster=<name> -o wide
   bao operator raft list-peers
   {{< /command >}}

   Identify the voter StatefulSet separately from any read replicas. Confirm five healthy voters and a leader.
   If a change is already in progress, wait for it to finish. If three voters are already requested, skip the
   patch and check progress. Keep the current configuration, TLS and unseal credentials available.

2. After you verify the recovery point, reduce the requested count. The patch stops if the request has
   changed from five. If the patch fails, repeat the checks before deciding whether to continue.

   {{< command label="apply" title="Reduce five voters to three" >}}
   kubectl -n <namespace> patch openbaocluster <name> --type=json -p '[
     {"op":"test","path":"/spec/replicas","value":5},
     {"op":"replace","path":"/spec/replicas","value":3}
   ]'
   {{< /command >}}

3. Repeat the checks in step 1. Wait until the observed generation matches the request, the voter StatefulSet
   reports three desired, current and ready replicas, and the same three voters appear in Raft with one leader.
   Confirm that an application can read known data before starting more maintenance.

   If five voters still serve, the reduction is incomplete even if `Available=True`. Do not delete Pods,
   remove peers manually or start a drain to advance it. Check the conditions and the guidance below.

### Increase capacity

Check that the previous reduction has finished. If a data claim still exists for an ordinal you intend to
add, verify its owner and recovery requirements before continuing. Never reuse stale Raft data.
Increase the desired count on the parent resource. Verify the new Pods, their claims and their Raft roles.
Read replicas do not contribute to voting quorum.

### Investigate a pending reduction

During a voter scale-down, the operator selects the highest ordinal, steps it down if it is the leader,
removes its Raft peer, and waits for the StatefulSet to settle before the next decrement.

A running voter can remain Ready after a ConfigMap or Secret disappears. Before removing a voter,
the operator checks the configuration and bootstrap inputs that a replacement voter would use.
Keep the current ConfigMaps, TLS and unseal Secrets, and access to them until scale-down finishes.
Change the unseal provider or credentials reference separately.

If the count stays unchanged, check the controller logs for `Scale down safety check blocked reconciliation`.
When the reason identifies a missing input, restore the original resource or its read permissions.
If the operator needs to reconcile the configuration, first verify that the departing voter is still
a Raft member. Then set `spec.replicas` back to the current StatefulSet count and withdraw any pending
configuration changes. Wait for the voters to become healthy before retrying. Never generate a new
static unseal key to replace a lost key.

Finish scaling before you [restore a snapshot](../restore/#before-you-begin). When the operator observes
a restore lock, it stops new peer removals. A restore can fail before Job creation if the StatefulSet
still requests the old count.

If peer removal succeeds but the replica update is interrupted, the removed process can remain Ready.
When the StatefulSet is still settled at three or more voters and the peer is absent from Raft,
the operator can finish the count update even if startup inputs are missing or Autopilot settings
have changed. Restore the original inputs before restarting a retained voter or reducing the count again.

The operator can also recover when the removed Pod is terminating. In that case, the retained voters
must meet the majority requirement below. Authenticated Raft observations must confirm that the selected
peer is absent and every retained member has the expected role, address, health, and ready Pod.

Recovery changes only the replica count, then requeues before applying other workload changes. Unavailable or
ambiguous observations keep the workload unchanged. For a terminating victim, recovery requires the same
highest-ordinal Pod UID, StatefulSet owner, and current revision. Only that target workload can have one fewer
current replica; companion workloads retain their normal checks.

Recovery compares two authenticated configurations that bracket fresh retained-member health checks. The member
IDs, normalized addresses, roles, and leader must match. OpenBao 2.6.4 returns a zero configuration index, so
recovery treats zero as unavailable metadata. A changed index still blocks recovery when either observation
supplies a nonzero value. These observations do not establish a committed configuration epoch. Recovery assumes
operator-managed membership without concurrent native membership changes. Matching observations cannot exclude a
change that is reverted between reads.

[Raft permits one uncommitted membership change at a
time](https://github.com/hashicorp/raft/blob/v1.7.3/configuration.go#L139-L160). Interrupted voter recovery
requires enough healthy retained voters for a majority of the pre-decrement voter count. This permits recovery
from three voters to two. Read-replica recovery retains every voter and requires the voter workload to be
settled and healthy.

For a reduction from two voters to one, the operator can finish the replica update in the same reconciliation
after OpenBao confirms removal. If the lock was free or a backup held it, a new backup or restore reservation
alone does not block this update. The operator checks that the same reduction still applies. A pause, a
restore hold, or active break-glass access blocks the update.

If the response is lost or the controller stops before the update, it cannot reuse that removal on a
later reconciliation. When both Pods are Ready and both voters remain in Raft, the operator can retry
the removal after the normal checks. If only one voter appears, the operator keeps two replicas even
when both Pods are Ready. A single voter cannot prove that the removal committed.

If the reduction remains blocked, preserve both volumes. Check the cluster and StatefulSet identities, the
leader, the surviving member's health and the result of the original removal. An absent peer or a client
timeout alone cannot establish the result. If you cannot confirm the committed state, stop further membership
changes and use your recovery procedure. If the cluster has no leader, follow
[Recover a cluster without a leader](../recover-no-leader/).

When resuming an interrupted reduction in a later reconciliation, the operator checks the scale decision
and operation identity again before changing the replica count. A changed operation, restore lock, pause,
restore hold, or active break-glass access blocks recovery. Status observations and lock renewals alone
do not block recovery.

## Request a rolling restart

Change `spec.runtime.restartAt` to a new non-empty value. An RFC 3339 timestamp is recommended.

{{< command label="apply" title="Restart managed workloads" >}}
kubectl -n <namespace> patch openbaocluster <name> --type merge -p "{
  \"spec\": {
    \"runtime\": {
      \"restartAt\": \"$(date -u +%Y-%m-%dT%H:%M:%SZ)\"
    }
  }
}"
{{< /command >}}

The value becomes a Pod-template annotation and creates a new StatefulSet revision. When steady read replicas exist,
the operator converges that pool before it restarts voters.

## Authorize direct maintenance only when required

Set maintenance mode only for a controlled action that must directly mutate or delete a managed resource:

{{< command label="apply" title="Enable maintenance mode" >}}
kubectl -n <namespace> patch openbaocluster <name> --type merge -p '{
  "spec": {
    "maintenance": {
      "enabled": true
    }
  }
}'
{{< /command >}}

The operator writes `openbao.org/maintenance=true` to managed voter and read-replica Pods and StatefulSets. Admission
allows a caller through only when that annotation is present and the caller has the custom `maintenance` verb on the
owning `OpenBaoCluster`. The caller still needs ordinary Kubernetes RBAC for the target action.

Before you update, delete, or debug a voter or read-replica Pod, wait for the operator to set its
maintenance annotation. Admission checks the annotation and StatefulSet controller reference on the
stored Pod. A maintenance grant does not authorize these actions on a backup Job Pod, even if it
retains an annotation from an earlier operator version.

To add an ephemeral debug container, the caller needs `patch` or `update` on `pods/ephemeralcontainers`,
depending on the client. The container must meet the namespace's Pod Security requirements.

After the reconcilers observe a pause and finish any writes in progress, maintenance annotations stop
changing. Disabling maintenance during the pause leaves existing annotations in place. To block new
requests while paused, revoke the caller's `maintenance` permission. Resume reconciliation when safe
and verify that the operator removes the annotations.

End any active debug session before you disable maintenance mode. Removing the annotation blocks new debug
requests from maintenance users but does not stop a running debug container.

Disable maintenance mode as soon as the direct action is complete. During infrastructure reconciliation,
the operator removes the annotation from verified StatefulSets and their Pods even if scale-down is
waiting for a replica or a restore. Check that the annotation is absent before you pause reconciliation.

## Pause reconciliation for a bounded repair

Use `spec.paused` when the operator must stop changing one cluster while you inspect it:

{{< command label="apply" title="Pause a cluster" >}}
kubectl -n <namespace> patch openbaocluster <name> --type merge -p '{"spec":{"paused":true}}'
{{< /command >}}

When the workload and admin-operation reconcilers observe the pause, they skip normal reconciliation.
The pause does not cancel writes already in progress. The status reconciler continues deletion and
finalizer work and marks evaluated conditions with reason `Paused`. `Available` becomes `Unknown`.

Kubernetes controllers continue acting while the operator is paused. A StatefulSet can recreate a Pod, a scheduler
can move it, and storage or node controllers can still change infrastructure. An existing Pod can start
OpenBao with a previously rendered configuration. Before you correct
[pending self-init requests](../../configure/initialize/#check-pending-requests), control startup
independently of the pause.

Resume only after you record the manual change and its desired-state consequence:

{{< command label="apply" title="Resume reconciliation" >}}
kubectl -n <namespace> patch openbaocluster <name> --type merge -p '{"spec":{"paused":false}}'
{{< /command >}}

Pause is independent of blue-green break glass. If `status.breakGlass.active=true`, follow
[Recover a failed rollback](../recover-failed-rollback/) and acknowledge its current nonce only after repair.

## Close the window

Verify `status.phase=Running`, `Available=True`, all declared replicas Ready, and the expected Raft membership. Then
uncordon drained nodes and remove any temporary maintenance RBAC binding.
