---
title: Upgrade a cluster
description: Prepare a recovery point, request a rolling OpenBao upgrade, and verify voters and client traffic.
weight: 12
verifiedBy:
  - api/v1alpha1/openbaocluster_operations_types.go
  - api/v1alpha1/openbaocluster_status_types.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - config/policy/openbao-lock-managed-resource-mutations.yaml
  - internal/adapter/kube/job.go
  - internal/app/openbaocluster/operations.go
  - internal/service/upgrade/requests.go
  - internal/service/upgrade/report.go
  - internal/app/openbaocluster/infra.go
  - internal/app/openbaocluster/infra_read_replica_cleanup.go
  - internal/app/openbaocluster/infra_scale_down.go
  - internal/app/openbaocluster/installation_version.go
  - internal/platform/constants/annotations.go
  - internal/port/workload/promotion.go
  - internal/port/workload/voter_version.go
  - internal/service/backup/manager_jobs.go
  - internal/service/backup/manager_preconditions.go
  - internal/service/workload/reader_withdrawal.go
  - internal/service/workload/voter_prefix.go
  - internal/service/workload/voter_publication.go
  - internal/service/workload/voter_rollout.go
  - internal/service/workload/voter_scale_down.go
  - internal/service/workload/voter_template_repair.go
  - internal/service/workload/voter_withdrawal_test.go
  - internal/service/workload/handoff.go
  - internal/port/workload/upgrade_compatibility.go
  - internal/service/upgrade/version.go
  - internal/service/upgrade/rolling
  - internal/service/upgrade/rolling_job_identity.go
  - internal/service/upgrade/rolling_publication.go
  - test/integration/rolling_execution_retirement_test.go
  - test/integration/single_voter_reader_withdrawal_test.go
  - internal/service/workload/voter_rollout_health.go
  - internal/service/upgrade/version_compatibility.go
  - internal/service/upgrade/version_compatibility_test.go
  - internal/service/upgrade/raftops/actions.go
---

The operator supports only `RollingUpdate`. It upgrades the existing cluster in place. When you use read
replicas, it checks that the readers have reached the target before replacing voters. It then replaces one
voter at a time and coordinates leader step-down when another voter can take over.

Plan for client retries during leader changes. A cluster with one or two voters loses write quorum during
replacement. Even with more voters, a healthy rollout cannot guarantee uninterrupted requests. A hold can
leave different versions running in the same cluster. It does not create an isolated pool for validation or
give you an automatic way to reverse changes to Raft data.

If the cluster uses `BlueGreen`, complete and
[verify the switch to RollingUpdate](../upgrade-operator/#switch-to-rollingupdate-before-upgrading)
on a compatible operator such as 0.7.1 before installing this release. Keep the OpenBao version unchanged
during that switch.

## Check version compatibility

{{< callout type="warning" title="Do not cross the OpenBao 2.6 protocol boundary" >}}
Do not upgrade an OpenBao server from a version before 2.6 to 2.6 or newer.
Older voters cannot forward requests to an upgraded leader. Health checks can still pass while forwarding and
Autopilot health fail.
The operator rejects this version request with `UpgradeVersionIncompatible` before changing workloads.
Keep the current server version until a compatible upgrade path is qualified. API-group migration that retains
the server version is a separate operation.
If a crossing has already started, do not force more voter replacements or downgrade upgraded voters. Preserve
PVCs and plan recovery from the actual voter versions and quorum state.
{{< /callout >}}

Check the [compatibility matrix](../../reference/compatibility/) and the upstream release notes before choosing the
target.

## Prepare the rollout

If database startup approaches the default probe budget, configure a longer
[startup budget](../../configure/storage/#allow-more-time-for-database-startup) before the rollout. The setting
also extends the rolling-upgrade readiness deadline for the sequential voter rollout.

{{< checklist title="Preflight" >}}
- `Available=True`, `Degraded` is not true, and the number of Ready voters matches the requested count.
- The operator has observed the current generation. Check the
  [voter template](../../reference/status-and-events/#openbaocluster-status)
  for a pending rollout or a retained revision.
- `status.currentVersion` matches the current `spec.version`.
- No backup, restore, resize, restart, upgrade, or recovery is active.
- A recent snapshot exists and its restore path has been rehearsed.
- The upgrade Job has a working JWT role with the
  [rolling upgrade policy](../../configure/operator-authorization/#define-the-upgrade-policy).
  For clusters with [policy reconciliation](../operator-policies/), check `PolicyReconciliationReady=True`.
- The target version and any explicit image are allowed by the compatibility and image-verification policies.
{{< /checklist >}}

To require a snapshot for the next version change, add this fragment to your cluster definition before
requesting the upgrade.

{{< command label="configure" title="Require a pre-upgrade snapshot" >}}
spec:
  upgrade:
    preUpgradeSnapshot: true
{{< /command >}}

This requires a valid `spec.backup`. The operator acquires an operation lock so an upgrade, backup, and restore do not
perform conflicting long-running work.

### Change a request during a rolling snapshot

For `RollingUpdate`, the operator records the target workload and the required backup before it publishes
the new template. It waits for the backup to succeed before it replaces the first voter. Turning off
`preUpgradeSnapshot` while the backup runs does not remove that requirement.

You can change the backup schedule, retention or restore test settings without interrupting the Job.
If you change the backup destination while the Job runs, the operator asks Kubernetes to stop the Job.
It waits for a terminal Job condition before it starts a replacement. A cancelled Job cannot authorize
the rollout, even if it reports success or you restore the original destination.

Check the cluster events for the Job name. The usual name is
`pre-upgrade-backup-<cluster>-gen<generation>`. If you enable snapshots after publication but before
the first voter replacement, the operator can use `pre-upgrade-<id>-gen<generation>` to distinguish
two upgrades at the same generation. If the target changes at the same generation, the operator
reserves a different Job name for the replacement. It continues to watch the reserved Job across restarts.
After a voter replacement, a new snapshot cannot capture the original cluster.

### Recover a failed rolling snapshot

Check the Job conditions. A nonzero failed Pod count alone does not mean the Job failed. Kubernetes
retries failed Pods in the same Job up to its backoff limit of three.

If `Failed=True`, inspect the Job and correct the cause. Restarting the controller does not reset
the retry count. Keep the Job until the operator records its outcome. Deleting the Job or substituting
another Job with the same name can block the upgrade.

- If you correct the backup destination before publication, wait for a new snapshot Job.
- If you repaired an external dependency, set `spec.upgrade.requests.retry` to a new value.
  Wait for the replacement Job to succeed. A schedule change or the previous retry value cannot
  restart a failed snapshot.
- If you want to withdraw the upgrade before publication, restore the original version and image.
  Wait for the original workload to settle and the operation lock to clear.
- If `status.upgrade` already identifies a rolling attempt, keep the accepted target. Follow the
  [rolling recovery procedure](#recover-a-held-rolling-failure) if the upgrade itself also failed.

## Check a retained voter revision

After a verified switch on an earlier release, the serving StatefulSet can keep its revision suffix and
a rolling partition equal to the voter count. The partition keeps the original Pods running even if the new
template contains different discovery settings. The cluster can be available while `VoterTemplateCurrent=False`.
The partition alone does not establish that the switch succeeded.

Leave the partition under operator control. To replace the retained Pods, submit a separate
[restart request](../maintenance/#request-a-rolling-restart) with `spec.runtime.restartAt`.
For a single voter, schedule an outage. If the voter becomes unready, you can submit a corrected template.
Before lowering the partition to zero, the operator waits for the StatefulSet controller to observe the new
template and for the Pod and StatefulSet to agree on readiness.

### Recover a single voter after a correction

With the default [`OrderedReady` policy](https://kubernetes.io/docs/concepts/workloads/controllers/statefulset/#forced-rollback),
Kubernetes can wait for an unready Pod even after the operator releases the partition.
If the original Pod stays unready, use the following procedure only for a single voter.

1. Confirm that no upgrade or restore is in progress. Check that the StatefulSet has the corrected
   template, `status.observedGeneration` matches
   `metadata.generation`, and `spec.updateStrategy.rollingUpdate.partition` is `0`.
2. Check that the Pod still runs the old revision. Compare its `controller-revision-hash` label with
   `status.currentRevision` and `status.updateRevision`. Continue only if it matches the current
   revision and differs from the update revision.
3. [Authorize maintenance](../maintenance/#authorize-direct-maintenance-only-when-required).
   Wait for the maintenance annotation. Confirm that the same Pod UID is still unready.
4. Delete only that Pod with a UID precondition. Keep its persistent volume claim. The cluster
   remains unavailable until the replacement becomes ready.
5. Disable maintenance after the deletion request. Check that the operator removes the maintenance
   annotation. Verify that the replacement has a new UID, runs `status.updateRevision` and is ready.

On a single-voter cluster, let any subsequent restart or template change finish before you downgrade
the operator. Wait for the replacement Pod to become ready on the StatefulSet's `status.updateRevision`.
If you downgrade while the partition is still `1`, an older controller can keep the original Pod
running and leave the change pending. Reinstall the controller version that started the change so it
can finish the rollout.

## Request the version change

Replace `<namespace>` and `<name>` with the cluster namespace and name. Replace `<target-version>` with the
supported OpenBao version. If you specify `spec.image`, update it to match the target in the same change.
For a cluster that uses the default server image, request the new version with this command.

{{< command label="apply" title="Request the target version" >}}
kubectl -n <namespace> patch openbaocluster <name> --type merge -p '{
  "spec": {
    "version": "<target-version>"
  }
}'
{{< /command >}}

The operator evaluates the request and reports progress in `status.operations.upgrade`. Check the target
version and execution ID when the attempt starts. API acceptance alone does not confirm the rollout.

Use semantic version syntax. The operator blocks downgrades below `status.currentVersion`.
For digest-pinned images, `spec.version` still declares the upgrade target.

### Change the image without changing the version

If you omit `spec.image`, the operator uses `spec.version` as the image tag. It rejects an edit that only adds
or removes a leading `v`, because both spellings identify the same OpenBao version. To use another tag, a
rebuilt image, or a digest for the same version, set `spec.image`.

The operator handles this like a configuration change. It replaces one voter at a time and
[waits for Raft to catch up](#wait-for-raft-catch-up-between-voter-replacements) between replacements. It does not record an upgrade or take the pre-upgrade snapshot,
even if you enable `spec.upgrade.preUpgradeSnapshot`. If you want a recovery point,
[take a backup](../backups/) before you change the image.

### Enable the snapshot during a retry

If you enable snapshots during a retry, the operator checks whether the rollout has released a voter.
When retry preparation switches the StatefulSet to `OnDelete`, the operator records whether the partition
still held all voters. If it did, the operator checks the live voter revisions before starting a snapshot
and before recording success. A template correction can make the current and update revisions identical.
In that case, the operator still requires the snapshot unless it can confirm a replacement from the retry
plan. For each voter selected for a reset, the operator keeps the original Pod UID until it can check
the replacement. A new UID confirms replacement even when Kubernetes recreates the Pod from the original
template. A later template edit does not change that result.
If the operator cannot verify the Pod identity or revision, it waits.

Once the partition releases a voter or a retry replaces one, a new snapshot cannot capture the original
cluster. The operator skips the snapshot in that case. It also skips the snapshot if an older controller
started the `OnDelete` retry without recording the partition. Enable snapshots before starting the upgrade
to ensure that the operator takes one before releasing a voter.

When the operator records a missing snapshot result, it restarts the first voter's readiness timeout.
If an older attempt has no execution ID and a step-down Job exists for the first voter, the operator
keeps the original start time to identify that Job. The original timeout still applies in this case.

If the Job expires, the same rollout can resume or retry without taking another snapshot of a partially
updated cluster. Changing the target version starts a separate upgrade.

If you also reduce the voter count before the upgrade starts, the partition protects all voters still in the
StatefulSet. For example, when you scale from five voters to three, the operator keeps partition 5 until the
StatefulSet accepts four replicas. A failed write leaves the partition in place.

### Withdraw a version change before the upgrade starts

You can withdraw a version change while `status.upgrade` is absent. Restore the original `spec.version` and
image in the same edit. The operator restores the voter template when these conditions apply.

- The partition still holds every voter, and all voters are Ready on the original image.
- The readers are all Ready on the original image, or you removed the readers and the read pool has drained.

The operator publishes the new image to the readers shortly before it records the upgrade. If your edit arrives
in between, the read StatefulSet can already specify the new image. The operator then keeps both pools unchanged
and does not roll the readers back. Request the new version again and let the upgrade finish.

If the read StatefulSet is absent, requesting readers during withdrawal blocks both the withdrawal and the
creation of the new pool. Use separate updates when you add readers for the first time or re-enable a pool after
cleanup.

1. Leave `spec.readReplicas` unset when you restore the original version and image. If you already
   combined the changes and withdrawal is waiting, confirm that the read StatefulSet and reader Pods
   are absent before removing the newly added `spec.readReplicas` field. The operator waits while
   `status.readReplicas` still reports registered or ready readers or bound volumes.
2. Verify that the voter StatefulSet template uses the original image and that every voter Pod is
   Ready on that image.
3. Add `spec.readReplicas` to [configure the read pool](../../configure/read-replicas/).

### Add voters after a verified switch

Finish the upgrade separately from a change in voter count. A retained revision can still contain the
settings that let the original Pods join as non-voters. When an upgrade and growth are both pending, the
operator can upgrade the existing voters before it adds new ones. Check the serving StatefulSet's replica
count and the actual Raft membership before assuming that more voters are available.

A partition left by the switch does not require a snapshot. Withdrawing an image change can leave that
partition in place.

## Wait for Raft catch-up between voter replacements

The operator checks Raft health before releasing each replacement in a multi-voter rollout. This check covers
ordinary Pod-template changes, such as startup budgets and resources, and managed version upgrades. A Ready Pod
can still be catching up with the leader.

The operator holds the StatefulSet partition until the remaining voters are Ready, have the expected voting
membership, and meet the configured Autopilot health, contact, term, and log-lag thresholds. It then requires a fresh
observation from each remaining follower: its replication index must advance or its contact age must decrease.
An increasing contact age does not prove a new heartbeat. The voters must also reach the previously observed leader
index. The check excludes read replicas from voting quorum. A controller restart preserves the hold and its
observation. Single-voter and two-voter clusters still require a write outage during replacement.

The controller needs authenticated read access to `sys/storage/raft/configuration` and
`sys/storage/raft/autopilot/state`. The default self-init OIDC controller policy provides this access. If you manage
a custom controller identity or policy, grant these reads before requesting a rollout. The upgrade helper's JWT
role does not replace the controller identity.

A `VoterRolloutWaiting` event records why an ordinary rollout is held. Managed upgrades record the reason in
`RollingPartitionRetry` events. Check these events, operator logs, Raft health, and the StatefulSet partition when
progress stops. Restore authentication or peer health before continuing. Do not lower the partition manually to
bypass the check. A managed upgrade retains its overall readiness deadline and requires a retry if that deadline
expires.

A healthy active rollout finishes before the operator applies another template, replica count, or version. The
active rollout uses its published voter count while a scale request waits. If an ordinary template leaves a voter
unready, a correction with the same version and replica count is staged under `OnDelete`. The operator repairs an
unavailable voter first, then replaces other outdated voters under the Raft gate. The same repair path can apply a later
change to a [retained template](#check-a-retained-voter-revision). The operator restores the StatefulSet's
`RollingUpdate` policy only after all voters have the correction and fresh Raft health observations.

When a rolling upgrade starts with multiple voters, the operator records the accepted voter template and its
readiness deadline. If you edit a startup probe during the upgrade, the voters finish the version change with
the original template and deadline. The operator then rolls out the probe change separately. Before releasing
a voter, the operator checks that the mounted ConfigMap still matches the template and verifies Raft health.

Keep the requested version, image, and voter count unchanged until the upgrade finishes. If the operator holds
the upgrade, check the `RollingPartitionRetry` events. On the original StatefulSet, correct any drift in the
template or its configuration. A replacement StatefulSet has a different UID. Reapplying the original manifest
cannot resume that attempt. If the attempt fails, follow [Recover a held rolling failure](#recover-a-held-rolling-failure).

Install the operator update on a settled cluster. Single-voter upgrades, retries, and attempts started by an
older operator still require the template to reflect the current cluster generation.

## Recover a held rolling failure

Fix the cause recorded in `status.upgrade.failure`. Set `spec.upgrade.requests.retry` to a new value.
The following command uses the current UTC time for the request.

{{< command label="apply" title="Retry a rolling upgrade" >}}
kubectl -n <namespace> patch openbaocluster <name> --type merge -p "{
  \"spec\": {
    \"upgrade\": {
      \"requests\": {
        \"retry\": \"$(date -u +%Y-%m-%dT%H:%M:%SZ)\"
      }
    }
  }
}"
{{< /command >}}

Check `status.upgradeRequests.lastHandledRetry` for the request value. The receipt confirms that the
operator handled the request. Check the attempt and [verify the result](#verify-the-result) separately.

For a multi-voter retry, the operator sets the voter StatefulSet to `OnDelete` and stages the corrected Pod template.
It records the original Pod UIDs and checks readiness before each replacement. If one of those voters is unavailable,
the operator repairs it first. Otherwise, it starts with the highest ordinal that needs repair.

Raft and Autopilot must agree on a healthy leader and the voting members, including the unavailable voter.
If Raft has removed that voter, the retry waits for membership to match the voter StatefulSet again.
All other voters must be Ready and pass the Raft health and catch-up checks. If two voters are unavailable,
restore one before the retry can proceed. Before deleting a Pod, the operator also verifies that the mounted
ConfigMap matches the published template.

The operator replaces one voter at a time. A controller restart preserves progress. The retry keeps a Pod that
recovers on the requested template. After all voters have that template and fresh Raft health observations,
the operator restores `RollingUpdate` and acknowledges the retry request. A repair can replace the leader.
Clients must retry through a brief leadership change. Check `status.adminOps.lastError` when retry preparation waits.

Before resetting failed Pods, the operator waits for the StatefulSet to reflect the current cluster generation
and for the StatefulSet controller to observe that template. The Bao container image must match the resolved
image recorded by workload reconciliation, including a verified digest when image verification succeeds.
If the image differs or the resolved-image annotation is missing, the retry waits for workload reconciliation.

Use `status.operations.upgrade.active.executionID` to follow an accepted attempt from preparation through
voter replacement. For the last outcome, check `status.operations.upgrade.last`.
Treat each [execution ID](../../reference/status-and-events/#upgrade-attempts) as opaque.
Controller restarts preserve it. A new attempt gets a new ID, so a retained leader step-down Job cannot
satisfy a later attempt. The controller can store a longer internal identifier in `status.upgrade.executionID`.
If the target voter has a step-down Job, the operator waits for it to finish even if leadership has moved.
If the voter is already a follower and has no step-down Job, the operator skips this step.

After a failure, the operator checks the step-down Jobs for the current voter and the voters listed in
`status.upgrade.completedPods`. It keeps the upgrade lock while it deletes unfinished Jobs and waits for their
Pods to terminate. An ordinary restore waits for this lock. The same check runs before the operator accepts
a retry, changes the upgrade target, or clears a completed attempt. If a forced restore takes the lock during
completion, the operator waits to reacquire it before deleting an unfinished Job.

For an older attempt without an execution ID, the operator compares the Job's creation time with
`status.upgrade.startedAt`. If either timestamp is missing or the Job predates the attempt, inspect the Job
and `status.adminOps.lastError` before requesting a retry. A new retry request permits cleanup without
the timestamp check. The cluster owner, step-down action, and run ID must still match.

During a target change or completion, the retry authorizes cleanup only. The operator acknowledges the
request when it clears the old checkpoint.

## Verify the result

Check the cluster, Pods, and recent events in the cluster namespace.

{{< command label="verify" title="Watch upgrade state" >}}
kubectl -n <namespace> get openbaocluster <name> -w
kubectl -n <namespace> get pods -l openbao.org/cluster=<name> -o wide
kubectl -n <namespace> get events --sort-by=.lastTimestamp
{{< /command >}}

Check the outcome for the execution ID you followed. If a retry has started, `last` can still describe
the previous attempt. Verify [current observations](../../reference/status-and-events/#openbaocluster-status)
before you finish. Confirm that `status.currentVersion` matches `spec.version` as described above,
`status.phase=Running`, `Available=True`, `VoterTemplateCurrent=True` and all declared replicas are Ready.
Verify the expected Raft membership independently. Check the read replicas if configured, then test client
access through the same endpoint and credentials that applications use.
