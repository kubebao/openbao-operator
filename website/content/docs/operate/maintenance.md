---
title: Run planned maintenance
description: Drain, scale, restart, or pause a cluster without bypassing quorum and admission safeguards.
weight: 14
verifiedBy:
  - api/v1alpha1/openbaocluster_types.go
  - api/v1alpha1/openbaocluster_workload_types.go
  - cli/internal/cli/controls.go
  - cli/internal/cli/control_selection_test.go
  - cli/internal/cli/control_recovery_test.go
  - cli/internal/cli/restart_restrictions_test.go
  - cli/internal/control/submit.go
  - client/operations/restart_assessment.go
  - config/policy/openbao-lock-managed-resource-mutations.yaml
  - config/rbac/openbaocluster_maintenance_role.yaml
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

Change `spec.replicas` for voters or `spec.readReplicas.replicas` for read replicas on the `OpenBaoCluster`. When
the operator's admission policies are enabled, they reject updates to the `scale` subresource on operator-managed
StatefulSets, even in maintenance mode.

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

After Raft confirms removal, a missing startup input no longer blocks the lower replica count. The operator
plans to write only the count when it reduces a settled cluster from two voters to one or when the voter
configuration changes during the reduction. In these cases, it skips the second input check.

For other settled voter reductions on initialized clusters, the operator checks the inputs again to decide
which change to write first. If an input is unavailable, it writes the lower count before other changes. During
this check, it can restore a missing configuration or the marker of a completed self-initialization. It does not
recreate an unseal Secret. It cannot repair inputs while a restore holds the operation lock.

If the operator stopped after a voter left Raft and at least two voters should remain, a later attempt reads
the Raft membership. It finishes the reduction only if every remaining voter Pod is a Raft voter and any other
members are nonvoting read replicas. Otherwise, it keeps the voter count and tries again.

During a rollout, the operator checks the published inputs again before it replaces another voter. If every
voter in an `OnDelete` repair is already Ready on the corrected template, the operator can finish the repair
without reading the old unseal Secret. It still checks Raft health before restoring `RollingUpdate`. If you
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

If you reduce `spec.replicas` after the operator publishes an upgrade but before it replaces any voter, the
StatefulSet can have two revisions. The operator verifies the target version and rendered template at the live
replica count before removing a peer from either pool. If you reduce both pools, the operator waits for
Kubernetes to report the final voter count before removing a read peer. If the template also changes, scale-down waits.
You can still enable or disable maintenance during this hold. To resume, revert the additional template change
on the `OpenBaoCluster` and reapply it after the upgrade. A pending voter restart can wait until the upgrade
finishes, even if the read replicas have already restarted.

Before you withdraw an upgrade, check both pools. The partition must protect every voter, and all voters must
be ready on the original revision. The read StatefulSet and its Pods must still use the original OpenBao image.
If the read pool has received the target image, keep the target version and image and let the upgrade finish.

If these conditions hold and the upgrade has not started, restore `spec.version` and `spec.image` to the
running version and image. If you also reduce `spec.replicas`, the operator restores the template at the live
voter count before it prepares the first decrement.

If the replica write fails after peer removal and the departing voter becomes unready or starts terminating,
the operator can finish the interrupted decrement while the upgrade is frozen. The StatefulSet must reflect the
current cluster generation. The partition must still protect every voter, and no Pod can have moved to the new
revision. Recovery preserves the template and partition. The upgrade starts separately.

If the interrupted write affects a read replica, the voter revisions normally must match. A frozen rolling
upgrade permits recovery with two voter revisions when you still request at least one reader. The voter count
must match the request. Every voter must remain Ready on the original revision under a full partition.

Before the upgrade starts, the published voter template must match the current cluster generation. At the
initial checkpoint, the operator verifies the voter publication recorded by the upgrade. A later change to
the requested reader count can advance the generation without invalidating that publication. Older upgrades
without a recorded publication still require the current generation.

After the Raft observations, the operator rechecks the voter StatefulSet, the retained Pods, and the identity
of the departing reader. It finishes only the interrupted decrement, even if you requested a further reduction.
The upgrade still waits for the read pool to converge before releasing a voter.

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
changed operation, active restore hold, or break-glass state blocks recovery.

You can disable maintenance during a two-to-one hold. If you enable it, the grant can stay pending, for example
while the second voter is not Ready. Before you rely on direct access, verify that `openbao.org/maintenance` is
`true` on the StatefulSet and on each Pod that you will change:

{{< command label="inspect" title="Check the maintenance grant" >}}
kubectl -n <namespace> get statefulsets,pods -l openbao.org/cluster=<name> -o json | \
  jq -r '.items[] | .kind + "/" + .metadata.name + "\t" +
    (.metadata.annotations["openbao.org/maintenance"] // "not granted")'
{{< /command >}}

{{< command label="apply" title="Set the voter count" >}}
kubectl -n <namespace> patch openbaocluster <name> --type merge -p '{
  "spec": {
    "replicas": 3
  }
}'
{{< /command >}}

Hardened clusters reject fewer than three voters. The StatefulSet deletes the PVC for an ordinal removed by scaling,
so take a recovery snapshot before reducing capacity.

## Submit a guarded change with kubebao-cluster

Use `pause`, `resume`, `maintenance enable`, `maintenance disable`, or `restart` to change one field on an
`OpenBaoCluster`. Pause and maintenance are independent. Changing maintenance never resumes reconciliation.
The operator cannot propagate maintenance while paused.

Specify the cluster name, context, namespace, API group, and a trusted kubeconfig for each control. The examples
use `kubebao.org`. Use `openbao.org` for a legacy cluster. Through the host, select a named target before
`cluster`, as in `kubebao --target payments-prod cluster restart --kubeconfig <file> --dry-run`. The same
selection works after `kubectl kubebao`. Omit the cluster name and identity flags or repeat matching values.

Put control flags after the full action, such as `maintenance enable`. Choose one mode per invocation.
Both modes require read and patch access to the selected cluster. A server dry run validates a proposed change
without persisting it. Omit `--wait` and `--request-file` in this mode.

{{< command label="inspect" title="Validate a restart without changing the cluster" >}}
kubebao-cluster restart <name> --context <context> -n <namespace> --api-group kubebao.org \
  --kubeconfig <file> --dry-run
{{< /command >}}

Restart requires the operator to acknowledge the current generation. Both `spec.upgrade.strategy` and
`status.acceptedUpgradeStrategy` must report `RollingUpdate`. Resolve a pause, operation lock, restore hold,
break-glass restriction, or blue-green status before requesting a restart.

Before submitting, choose a new path in a private directory. Record the path so you can recover it if the
terminal closes. The command reads the cluster again, saves the plan in a mode-`0600` file, and sends at most
one JSON Patch. The patch tests the UID, resource version, and generation from that read. If saving the file
fails or the file already exists, the command sends no patch.

{{< command label="apply" title="Submit one restart and wait for evidence" >}}
request='<private-directory>/restart-<change-id>.json'
kubebao-cluster restart <name> --context <context> -n <namespace> --api-group kubebao.org \
  --kubeconfig <file> --submit --request-file "$request" --wait --wait-timeout 10m
{{< /command >}}

API acceptance does not establish that the operator applied the change. With `--wait`, the command checks
later observations. If the operator has not acknowledged the current generation, the result remains
incomplete. Check the reported restrictions and both upgrade strategies before continuing.

Restart verification requires the saved marker and ready workloads linked by owner UID.
It does not establish serving health or Raft quorum. Maintenance and restart verification require permission
to list StatefulSets and Pods in the selected namespace.

If the response or output is lost, use the same file and connection. Do not resubmit. Observation reads the
original target and stops on replacement. A matching state cannot prove that the original patch succeeded.

{{< command label="inspect" title="Observe the saved request without submitting another patch" >}}
kubebao-cluster observe --context <context> --kubeconfig <file> --request-file "$request" --wait
{{< /command >}}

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

Pause is independent of blue-green break glass. If `status.breakGlass.active=true`, follow
[Recover a failed rollback](../recover-failed-rollback/) and acknowledge its current nonce only after repair.

## Close the window

Verify `status.phase=Running`, `Available=True`, all declared replicas Ready, and the expected Raft membership. Then
uncordon drained nodes and remove any temporary maintenance RBAC binding.
