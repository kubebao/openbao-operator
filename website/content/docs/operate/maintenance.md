---
title: Run planned maintenance
description: Drain, scale, restart, or pause a cluster without bypassing quorum and admission safeguards.
weight: 14
verifiedBy:
  - internal/port/workload/upgrade_compatibility.go
  - api/v1alpha1/openbaocluster_types.go
  - api/v1alpha1/openbaocluster_workload_types.go
  - config/policy/openbao-lock-managed-resource-mutations.yaml
  - config/rbac/openbaocluster_maintenance_role.yaml
  - internal/service/workload/statefulset_builder.go
  - internal/controller/openbaocluster/split_reconcilers.go
  - internal/controller/openbaocluster/status.go
  - internal/app/openbaocluster/statusops/blocked_policy.go
  - internal/service/bootstrap/config.go
  - internal/adapter/config/published_seal.go
  - internal/service/workload/seal_wiring.go
  - internal/service/bootstrap/voter_inputs.go
  - internal/adapter/cluster/rbac.go
  - internal/service/provisioner/manager_secret_rbac.go
  - internal/service/workload/maintenance.go
  - internal/service/workload/pdb.go
  - internal/adapter/raft/autopilot.go
  - internal/app/openbaocluster/infra.go
  - internal/app/openbaocluster/infra_scale_down.go
  - internal/app/openbaocluster/infra_scale_down_decision.go
  - internal/app/openbaocluster/infra_scale_down_resume.go
  - internal/service/restore/manager_validation.go
  - internal/service/restore/manager_reconcile.go
  - internal/service/restore/manager_status.go
  - internal/service/restore/manager_effects.go
  - internal/service/upgrade/rolling_publication.go
  - internal/service/upgrade/rolling/read_replicas.go
  - internal/service/workload/manager.go
  - internal/service/workload/voter_scale_down.go
  - internal/service/workload/voter_restart_inputs.go
  - internal/platform/constants/annotations.go
  - internal/service/workload/statefulset_builder_spec.go
  - test/integration/scale_down_restore_test.go
  - test/integration/voter_removal_confirmation_test.go
  - test/integration/voter_rollout_inputs_test.go
  - test/integration/voter_removal_inputs_test.go
  - test/integration/voter_removal_resume_test.go
  - test/integration/voter_upgrade_scale_down_recovery_test.go
  - cmd/bao-wrapper/process_runner.go
---

Use the parent `OpenBaoCluster` controls for planned work. Directly changing operator-managed StatefulSets, Pods, or
PVCs bypasses lifecycle coordination and is normally blocked by admission.

Start with the checks below. Then choose one operation. [Drain a node](#drain-a-node),
[request a restart](#request-a-rolling-restart) or [change capacity](#scale-with-the-parent-resource).
If a previous [reduction is pending](#investigate-a-pending-reduction), resolve it first.

## Check quorum and disruption protection

Use `<namespace>` for the workload namespace and `<name>` for the cluster. Verify the
[current conditions and voter counts](../../reference/status-and-events/#openbaocluster-status).
Stop if there is an active operation, uncertain membership or no usable recovery point.

For three or more voter replicas, the operator creates `<cluster>-pdb` with `maxUnavailable: 1`. It does not create a
voter PodDisruptionBudget for one or two replicas because one voluntary eviction would already break quorum.

{{< command label="verify" title="Check placement and the disruption budget" >}}
kubectl -n <namespace> get pods -l 'openbao.org/cluster=<name>,openbao.org/workload-pool' -o wide
kubectl -n <namespace> get pdb <name>-pdb -o yaml
{{< /command >}}

Use an authenticated `bao` session for this cluster with permission to read Raft configuration.

{{< command label="verify" title="Identify the voting members and leader" >}}
bao operator raft list-peers
{{< /command >}}

Confirm one leader and a healthy voting majority throughout the planned disruption. A single voter cannot
serve while it restarts. Two voters lose quorum when one stops. Schedule an outage in either case.

{{< callout type="note" title="A PodDisruptionBudget covers voluntary disruption only" >}}
Node drains, autoscaler evictions, and the eviction API respect a PDB. Node loss, OOM termination, and kernel failure
do not. Keep enough voters across independent failure domains.
{{< /callout >}}

## Drain a node

Check the other workloads on `<node-name>`. Drain one node at a time. Wait for replacement readiness
and verify Raft membership before continuing. If eviction is blocked, investigate the budget or local
data before retrying.

{{< command label="apply" title="Drain a node" >}}
kubectl drain <node-name> --ignore-daemonsets
{{< /command >}}

The drain stops if a Pod uses `emptyDir`. The `--delete-emptydir-data` flag discards that local data.
Use it only after the affected workload owners confirm that the data can be lost.
Do not use `--disable-eviction` to bypass the PDB during routine maintenance.

During normal Pod termination, the wrapper forwards `SIGTERM` to OpenBao and waits for it to exit. It sends
`SIGKILL` if the child remains alive after 25 seconds. Managed OpenBao Pods use the default 30-second termination grace
period. Forced deletion or a shorter grace period can prevent OpenBao from completing shutdown.

## Request a rolling restart

1. Record the current restart value and the UID of every voter and read replica. Run these checks with `jq`.
   The workload pool label excludes backup and restore Pods that share the cluster label.

   {{< command label="inspect" title="Compare restart requests and Pod identities" >}}
   kubectl -n <namespace> get openbaocluster <name> -o json | jq '{
     uid: .metadata.uid, requested: .spec.runtime.restartAt, generation: .metadata.generation,
     observed: .status.observedGeneration, voters: .status.voters, readers: .status.readReplicas
   }'
   kubectl -n <namespace> get pods -l 'openbao.org/cluster=<name>,openbao.org/workload-pool' -o json |
     jq '.items[] | {pod: .metadata.name, uid: .metadata.uid,
       restart: .metadata.annotations["openbao.org/restart-at"],
       ready: [.status.conditions[]? | select(.type=="Ready").status]}'
   {{< /command >}}

2. Change `spec.runtime.restartAt` once. The new value must be non-empty and different from the last one.
   If a GitOps controller owns the field, change it in the source manifest. Otherwise use this patch.

   {{< command label="apply" title="Request a new restart timestamp" >}}
   restart_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
   kubectl -n <namespace> patch openbaocluster <name> --type merge \
     -p "{\"spec\":{\"runtime\":{\"restartAt\":\"$restart_at\"}}}"
   {{< /command >}}

3. Repeat step 1. If submission timed out, check the stored value before you consider a retry.
   A new timestamp requests another rollout. The operator updates the Pod template. With a steady read pool,
   [read replicas](../../configure/read-replicas/) converge before voter replacement starts.
4. For each server, match the annotation to the requested value. Require a new UID and `Ready=True`.
   Check `VoterTemplateCurrent=True` at the current generation. The last replacement can use the new
   template before it is ready. Wait for `status.voters.readyReplicas` and `status.voters.updatedReplicas`
   to match `spec.replicas`. If a replacement stays sealed,
   [repair its dependency](../recover-sealed/) before you proceed.
5. Check Raft membership again and read known data through the application endpoint.

## Scale with the parent resource

Change `spec.replicas` for voters or `spec.readReplicas.replicas` for read replicas on the `OpenBaoCluster`. When
the operator's admission policies are enabled, they reject updates to the `scale` subresource on operator-managed
StatefulSets, even in maintenance mode.

A cluster can have up to 15 voters and 100 read replicas.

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
   kubectl -n <namespace> get pods -l 'openbao.org/cluster=<name>,openbao.org/workload-pool' -o wide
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
add, the operator waits. Verify its owner and recovery requirements. Never reuse stale Raft data.
Increase the desired count on the parent resource. Verify the new Pods, their claims and their Raft roles.
Read replicas do not contribute to voting quorum.

### Investigate a pending reduction

If you reduce the voter count during a configuration rollout, the operator first finishes the published
rollout. Wait for the rollout and the reduction to finish before changing the unseal Secret reference.
Keep the old Secret and its files until all voters use the new reference.

If `status.workload.lastError.reason` is `VoterStartupInputsMissing`, check the input named in the error
against the current StatefulSet template and its mounted configuration.

- If changing `spec.unseal.credentialsSecretRef` removed the operator's access to the old Secret, restore
  the previous unseal configuration. The provisioner reconciles read access from the current reference.
  Restoring the Secret alone cannot restore access.
- Restore any missing Secret or file, including the TLS Secret. For a KMS plugin, include the files that the
  published seal configuration references under `/etc/bao/seal-creds`.
- For a static seal, restore the original key material. The operator checks only the metadata of the static
  key and TLS Secrets, not their contents. It does not generate a replacement key during this wait.

Even without a rollout, the operator checks the configuration, self-initialization marker, unseal Secret, and
TLS Secret that the remaining voters need to restart. If one is missing or cannot be read, it keeps the voter
count and does not remove a voter. The reduction continues after you restore the input.

After Raft confirms removal, the operator lowers only the StatefulSet replica count. A missing startup
input no longer blocks this step. The operator checks pending configuration and Pod template changes
in a later reconciliation.

If the operator stopped after a voter left Raft and at least two voters should remain, a later attempt reads
the Raft membership. It finishes the reduction only if every remaining voter Pod is a Raft voter and any other
members are nonvoting read replicas. Otherwise, it keeps the voter count and tries again.

During a rollout, the operator checks the published inputs again before it replaces another voter. If every
voter in an `OnDelete` repair is already Ready on the corrected template, the operator can finish the repair
without reading the old unseal Secret. It still checks Raft health before finishing the rollout. If you
restored the previous reference, reapply the change after the rollout and reduction finish.

If the published template needs a missing self-initialization ConfigMap, the operator can restore an inert
copy after it confirms completion. It checks the restored ConfigMap again before releasing a voter.

A restore blocks new peer removals as soon as it acquires the operation lock. If the StatefulSet still
specifies the old count when the operator checks the [restore target](../restore/#before-you-begin), the
request fails before Job creation. Scaling can resume once the operator releases the lock. If the first
release fails, restore cleanup retries it.

When scaling from two voters to one, the controller can finish writing the new count after Raft confirms
peer removal. If the lock was free or a backup held it, the write can finish even if another backup
starts or a restore reserves the cluster. The cluster must still request the same reduction, even if an
unrelated setting changes. A pause or restore hold blocks the write. A later reconciliation cannot use
the same confirmation. An absent peer does not confirm the removal, even if both Pods are Ready.

During a voter scale-down, the operator removes the highest ordinal one step at a time, steps it down if it is the
leader, removes its Raft peer, and waits for the StatefulSet to settle before the next decrement.

If peer removal succeeds but the replica update is interrupted, the removed process can remain Ready. If a
separate disruption leaves the removed Pod terminating, the operator can finish that decrement after authenticated
Raft observations confirm that the selected peer is absent and every retained member has the expected role,
address, health, and ready Pod.

Recovery changes only the replica count, then requeues before applying other workload changes. Unavailable or
ambiguous observations keep the workload unchanged. For a terminating victim, recovery requires the same
highest-ordinal Pod UID, StatefulSet owner, and current revision. Only the target workload can have one fewer
current replica. During voter recovery, the read StatefulSet must have matching current and update revisions.
If you remove `spec.readReplicas`, voter recovery still checks every reader in the live read StatefulSet until it drains.

An accepted upgrade keeps its voter and reader counts. If you request fewer voters during the
upgrade, the operator defers the reduction until the rollout finishes. When both pools shrink,
the operator waits for Kubernetes to observe the voter decrement before removing a read peer.

To [withdraw an upgrade](../upgrades/#withdraw-a-version-change-before-the-upgrade-starts),
restore the original version and image before `status.upgrade` appears. Once an attempt starts,
let it finish before changing the version or reducing the voter count.

If Raft removed a peer before the replica write failed, the operator can finish that decrement
after it verifies the retained Pods and the companion StatefulSet. A held legacy partition or
mixed revisions block recovery. Complete a legacy rollout with the controller that started it.
After a recovered decrement, the operator checks both pools again before removing another peer.

Recovery compares two authenticated configurations that bracket fresh retained-member health checks. The member
IDs, normalized addresses, roles, and leader must match. OpenBao 2.6.4 returns a zero configuration index, so
recovery treats zero as unavailable metadata. A changed index still blocks recovery when either observation
supplies a nonzero value. These observations do not establish a committed configuration epoch. Recovery assumes
operator-managed membership without concurrent native membership changes. Matching observations cannot exclude a
change that is reverted between reads.

[Raft permits one uncommitted membership change at a
time](https://github.com/hashicorp/raft/blob/v1.7.3/configuration.go#L139-L160). Interrupted voter recovery
requires enough healthy retained voters for a majority of the pre-decrement voter count. This permits recovery
from three voters to two. Interrupted recovery from two voters to one remains blocked and requires manual
recovery. If the second voter is a Raft member again, the operator can remove it and finish the reduction.
Read-replica recovery retains every voter and requires all voters to be healthy.

This recovery applies to voters and read replicas. Status observations and operation-lock renewals do not block
it. The operator checks the scale decision and operation identity again before changing the replica count. A
changed operation or an active restore hold blocks recovery.

You can disable maintenance during a two-to-one hold. If you enable it, the grant can stay pending, for example
while the second voter is not Ready. Before you rely on direct access, verify that `openbao.org/maintenance` is
`true` on the StatefulSet and on each Pod that you will change:

{{< command label="inspect" title="Check the maintenance grant" >}}
kubectl -n <namespace> get statefulsets,pods \
  -l 'openbao.org/cluster=<name>,openbao.org/component notin (backup,restore,upgrade-snapshot)' -o json | \
  jq -r '.items[] | .kind + "/" + .metadata.name + "\t" +
    (.metadata.annotations["openbao.org/maintenance"] // "not granted")'
{{< /command >}}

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

After the reconcilers observe a pause and finish any writes in progress, the operator stops updating
maintenance annotations. Disabling maintenance during the pause can leave existing annotations in place.
To block new requests while paused, revoke the caller's `maintenance` permission.

When the direct action is complete, end any active debug session and disable maintenance mode. Removing
the annotation blocks new debug requests from maintenance users but does not stop a running debug container.
If reconciliation is paused, resume it when safe. Before closing the maintenance window, verify that
`openbao.org/maintenance` is absent from the cluster's voter and read-replica Pods and StatefulSets.

## Pause reconciliation for a bounded repair

Set `spec.paused` to `true` to pause reconciliation for one cluster during inspection.

{{< command label="apply" title="Pause a cluster" >}}
kubectl -n <namespace> patch openbaocluster <name> --type merge -p '{"spec":{"paused":true}}'
{{< /command >}}

The workload and admin-operation reconcilers skip a pass when they read `spec.paused: true`.
Updates already in progress can still complete. For example, a workload reconciliation that read the cluster
before the pause can still update the self-init ConfigMap.

The status reconciler continues to handle deletion and finalizers. When it reports the pause, it sets
`Available` to `Unknown` with reason `Paused`. Check cluster health separately.

Kubernetes controllers continue acting while the operator is paused. A StatefulSet can recreate a Pod, a scheduler
can move it, and storage or node controllers can still change infrastructure.

Resume only after you record the manual change and its desired-state consequence:

{{< command label="apply" title="Resume reconciliation" >}}
kubectl -n <namespace> patch openbaocluster <name> --type merge -p '{"spec":{"paused":false}}'
{{< /command >}}

Pausing reconciliation cannot complete a previous operator's upgrade. If a legacy rollback is unresolved,
[recover it on the compatible operator](../recover-failed-rollback/) before you upgrade the operator.

## Close the window

Verify `status.phase=Running`, `Available=True`, all declared replicas Ready, and the expected Raft membership. Then
uncordon drained nodes and remove any temporary maintenance RBAC binding.
