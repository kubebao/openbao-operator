---
title: Upgrade a cluster
description: Select an upgrade strategy, create a recovery point, request a version change, and verify the rollout.
eyebrow: Operate · Change management
weight: 3
verifiedBy:
  - api/v1alpha1/openbaocluster_operations_types.go
  - api/v1alpha1/openbaocluster_status_types.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - config/policy/openbao-lock-managed-resource-mutations.yaml
  - internal/adapter/kube/job.go
  - internal/adapter/kube/rolling_prefix.go
  - internal/app/openbaocluster/adminops/reconcile.go
  - internal/platform/constants/annotations.go
  - internal/port/workload/promotion.go
  - internal/port/workload/rolling_prefix.go
  - internal/service/backup/manager_jobs.go
  - internal/service/backup/manager_preconditions.go
  - internal/service/workload/reader_confirmation.go
  - internal/service/workload/reader_withdrawal.go
  - internal/service/workload/voter_rollout.go
  - internal/service/workload/strategy.go
  - internal/service/upgrade/strategy_transition.go
  - internal/service/upgrade/version.go
  - internal/service/upgrade/rolling
  - internal/service/upgrade/rolling_job_identity.go
  - internal/platform/semver/version.go
  - test/integration/rolling_execution_retirement_test.go
  - internal/service/workload/revision_infer.go
  - internal/service/upgrade/bluegreen
  - internal/service/upgrade/bluegreen_target.go
  - internal/service/upgrade/bluegreen/manager_orchestration_test.go
  - internal/service/upgrade/version_compatibility_test.go
  - internal/service/upgrade/raftops/pod_client.go
  - internal/app/openbaocluster/statusops/versioning.go
---

Use `RollingUpdate` unless you need parallel validation or a manual traffic cutover. Both strategies require a healthy
cluster, a supported target version, and a working upgrade identity.

## Choose the strategy

| Strategy | Use it when | Failure boundary |
| --- | --- | --- |
| `RollingUpdate` | You want the default, lower-capacity rollout | The operator updates one Pod at a time, coordinates leader step-down, and holds a failed rollout for an explicit retry |
| `BlueGreen` | You need a parallel Green revision, validation hook, or manual promotion | The operator joins Green as non-voters, promotes it, cuts over, and can abort or roll back according to phase |

{{< callout type="warning" title="Do not cross the OpenBao 2.6 protocol boundary" >}}
Do not upgrade an OpenBao server from a version before 2.6 to 2.6 or newer with either `RollingUpdate` or `BlueGreen`.
Older voters cannot forward requests to an upgraded leader. Health checks can still pass while forwarding and
Autopilot health fail. Changing the strategy does not avoid this limitation.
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
- `Available=True`, `Degraded` is not true, and all declared voter replicas are Ready.
- `status.currentVersion` matches the current `spec.version`.
- No backup, restore, resize, restart, upgrade, Green revision, or break-glass recovery is active.
- A recent snapshot exists and its restore path has been rehearsed.
- The upgrade JWT role has the health, step-down, and Raft capabilities required by the selected strategy.
- The target version and any explicit image are allowed by the compatibility and image-verification policies.
{{< /checklist >}}

Enable a mandatory recovery point for the next change:

{{< command label="configure" title="Require a pre-upgrade snapshot" >}}
spec:
  upgrade:
    preUpgradeSnapshot: true
{{< /command >}}

This requires a valid `spec.backup`. The operator acquires an operation lock so an upgrade, backup, and restore do not
perform conflicting long-running work.

### Avoid spec edits during a rolling snapshot

For `RollingUpdate`, defer unrelated spec edits until the rollout finishes.
The operator selects the snapshot Job by cluster generation. Changing only the backup schedule starts
a new generation and can interrupt the snapshot even if the target version stays the same.
Changing only a cluster label leaves the generation unchanged.

After a spec change, the operator sets a one-second active deadline on unfinished pre-upgrade snapshot
Jobs it owns from earlier generations.
Kubernetes can take longer to stop its Pods. The operator preserves any existing cleanup delay,
which starts when the Job finishes. Regular backups wait for the Job to finish and its Pods to stop.

If the upgrade still requires a snapshot, check the `pre-upgrade-backup-<cluster>-gen<generation>` Job
for the new `metadata.generation`. The operator waits for that Job to succeed before it starts replacing
voters. A late success from the old Job cannot start the rollout. If the replacement fails, you might
have no new recovery point.

## Change strategies on an existing cluster

Change only the strategy, then wait for the operator to accept it. Do not combine the strategy transition with a
version, image, replica, storage, or restart change.

{{< command label="apply" title="Switch to rolling update" >}}
kubectl -n <namespace> patch openbaocluster <name> --type merge -p '{
  "spec": {
    "upgrade": {
      "strategy": "RollingUpdate"
    }
  }
}'
{{< /command >}}

{{< command label="verify" title="Wait for strategy acceptance" >}}
kubectl -n <namespace> get openbaocluster <name> \
  -o jsonpath='{.status.acceptedUpgradeStrategy}{"\n"}'
{{< /command >}}

When you switch a settled BlueGreen cluster to `RollingUpdate`, the operator keeps the promoted voters
running. The rolling configuration can create a new StatefulSet revision. In that case, the operator
can hold the partition at the voter count even when the cluster has only one voter. A strategy change alone
does not request a Pod replacement.

Leave the partition under operator control. To restart the voters after the switch, submit a separate
[restart request](../maintenance/) with `spec.runtime.restartAt`. If a single voter later becomes
unready, you can still submit a corrected template. The operator waits for the Pod and StatefulSet to
agree on readiness before it lowers the partition to zero.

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

After a return to `BlueGreen`, a version-prefix change can select a different image.
If the operator reports that the target matches the active Blue revision, check the image running on
each voter. To deploy a different image, set `spec.image` to a distinct reference, such as the
intended image digest. The operator keeps the active voter pool while you correct the request.

Before switching to `BlueGreen`, configure `spec.upgrade.jwtAuthRole` or use the default
`openbao-operator-upgrade` role created by self-init OIDC bootstrap. Without policy reconciliation, a role created for
a rolling-only cluster might need its policy expanded before the switch; self-init requests are not replayed later.

With [approved policy reconciliation](../operator-policies/), enrollment approves both supported strategies. The operator
updates the built-in upgrade policy after a strategy change, without another approval. Wait for
`PolicyReconciliationReady=True` as well as strategy acceptance before requesting the version change. Custom policies
attached to a custom upgrade role remain administrator-managed.

## Request the version change

After the strategy is accepted, change `spec.version` in a separate request:

{{< command label="apply" title="Request the target version" >}}
kubectl -n <namespace> patch openbaocluster <name> --type merge -p '{
  "spec": {
    "version": "<target-version>"
  }
}'
{{< /command >}}

Use semantic version syntax. The operator blocks downgrades below `status.currentVersion`. If you set `spec.image`,
keep its tag aligned with `spec.version`. For digest-pinned images, `spec.version` still declares the upgrade target.

With `RollingUpdate`, a leading `v` can differ between `spec.version` and `status.currentVersion` when all voters
already use the image in the published template. If you omit `spec.image`, the operator uses the literal version as
the image tag. Changing `2.7.2` to `v2.7.2` can therefore request a different image. Verify that the tag exists.
An image change during this edit follows the rolling upgrade procedure, including the configured pre-upgrade snapshot.

On clusters created by an older operator, the voter StatefulSet might lack the original version string.
The operator can recover the leading `v` from the default image tag when the recorded image matches the
OpenBao container image. A verified digest does not identify the original tag. If you omit `spec.image`, the
operator treats a change from that digest as a rolling upgrade, even if `status.currentVersion` already
matches `spec.version`. This can also trigger a snapshot when the same tag resolves to a new digest.
If you set `spec.image`, check the running images before changing the version.

Before you pin the pending digest in `spec.image` for this legacy upgrade, check the voter StatefulSet.
Verify that `spec.updateStrategy.rollingUpdate.partition` is at least `spec.replicas` on that StatefulSet.
To preserve the configured snapshot requirement, also verify one of these conditions.

- `openbao.org/voter-digest-source` records the original image by digest.
- `openbao.org/voter-prefix-hold` matches the StatefulSet's `metadata.uid`,
  `openbao.org/voter-template-version` is absent, and the cluster's `spec.version` matches
  `status.currentVersion` exactly.
  The image reference in `openbao.org/resolved-main-image` must also include a digest and match the
  OpenBao container image in the Pod template.

A partition retained from BlueGreen alone is insufficient. If any required check fails, leave `spec.image`
unset. Pinning too early can skip the configured snapshot. To withdraw the change before the upgrade
starts, restore the original image.

If a configuration repair has already switched the voters to `OnDelete`, the operator finishes that repair on
the original image before it starts the image change. If a voter stays unready, you can correct the configuration
again. Finish the repair with the original profile before switching from Development to Hardened.
If image verification blocks unverified images, request the original version and image for the repair.
The original image must pass the current signing policy. Wait for the voters to become ready before
requesting the new image again.

If a prefix edit changes the OpenBao image, keep the current operator in place until the rolling upgrade
finishes. The same precaution applies when only the image digest changes on a multi-voter cluster.
Wait for `status.upgrade` to clear before switching controllers. If an older controller cannot resume the
rollout, restore the operator version that started it. Leave the voter partition and upgrade checkpoint intact.

To withdraw an unstarted edit, restore both the original version and image. Before switching controllers,
check that the voter and reader StatefulSet templates and Pods use the intended image and that all
requested replicas are ready. Two images can report the same OpenBao version.

Apply the matching `OpenBaoCluster` CRD before upgrading the controller. An older CRD can reject or drop
the snapshot record and prevent a voter replacement. Leave the successful Job in place until the CRD is current.

For a prefix change, the operator records the successful snapshot Job name in
`status.upgrade.preUpgradeSnapshotJobName` before it replaces a voter or schedules the Job for cleanup.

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

If the pre-upgrade snapshot for a prefix change fails, inspect the failed Job. The operator stops retrying
while that Job exists for the current generation. If the cause is in the cluster spec, correct it to
[start a new generation](#avoid-spec-edits-during-a-rolling-snapshot). The operator schedules the failed
Job for cleanup and retries cleanup separately if necessary.

If you corrected an external dependency, the default managed-resource admission policy blocks direct Job
deletion by cluster users. Withdraw the upgrade and wait for the original workload to settle before you
submit the corrected request. Only if both admission policy and Kubernetes RBAC permit deletion can you
retry the same generation by deleting the failed Job.

If you change the target version and reduce the voter count before the upgrade starts, the partition
protects every voter still in the StatefulSet. For example, when you scale from five voters to three,
the operator keeps partition 5 until the StatefulSet accepts four replicas. If the write fails, the
partition stays in place to prevent a rollout of the superseded image.

If the version prefix still differs and a previous operator locked a single voter before it recorded the
upgrade, the rolling manager resumes the upgrade even when the images match. Wait for the operator to
release the partition.

To withdraw an interrupted prefix edit before an upgrade starts, restore the original version and image.
Restoring only the version spelling can leave a different image in the request. If the operator has
locked the original voter for expansion, it waits for the original image or a new upgrade request.

If the operator locked the partition before it published the new image, it can reduce the pool
while the voters and readers still run the original image. A pending configuration change can
also leave the original digest under a full partition. In both cases the operator checks the
StatefulSet revisions and Pod images before it proceeds. The partition stays in place.

If the same edit reduces a pool, the operator first tries to finish any interrupted Raft peer removal.
Before starting a new reduction, it checks that the partition still protects every voter and that the
Ready voter Pods still run the original image. It can then restore the reader image at the live replica
counts. This also applies if you remove `spec.readReplicas` or set `spec.readReplicas.replicas` to zero.

If the operator restores the voter digest but stops before it updates the readers, the retained
`openbao.org/voter-digest-source` annotation identifies the original image. The operator can
restore the readers while the voter partition still holds a configuration change. A partition
lock alone does not establish that the voter image was restored.

Use the original tag even if OpenBao reports the version without the leading `v`. The operator compares
the requested version with the held template and verifies the image on the running voters. When
restoring the reader image, it checks the mounts in the existing reader template. It applies new
storage settings during normal reconciliation.

If you request a first reader while reducing the voter count, the operator checks for existing reader
Pods, data claims and Raft peers before starting the reduction. It creates the new pool after the
reduction. If it finds resources from a previous pool, check their ownership and recovery requirements
before you proceed.

If the reader template uses an earlier target, each reader must be Ready on that target and report the
original server version before the operator can restore the image. For Hardened clusters, the operator
also checks the configuration init image digest. A new reduction waits for the readers to recover or
the read pool to drain. The operator still checks Raft membership before it reduces the count.

If you change the target again before a reader rollout finishes, some Pods can still use an
intermediate image. The operator checks that each reader on an earlier image is Ready, belongs
to the read StatefulSet and reports the original server version. The StatefulSet status must
also account for the earlier revision.

A running reader on the withdrawn image must report the original server version. If the
`openbao-version` label contains a hyphen, it can identify a prerelease or a build. The operator
reads the full version from that reader before restoring the image. If the reader is unready
and its image reference matches the original voter image pinned by digest, the operator skips
this read. Restoring the template leaves that reader's image unchanged. A new scale-down still
waits for the readers to recover.

If a required version check fails, check connectivity to the reader and its TLS configuration.
If the reader reports a different version, use the recovery procedure for that upgrade.

A failed image pull or a container in `CrashLoopBackOff` after a nonzero exit can leave a reader
without a version report. In these cases, the operator can restore the template without the
report. It rechecks the reader Pods before updating the StatefulSet and retries if it observes a
change. Kubernetes can still update a Pod independently of the template. Verify the running
versions after recovery.

Kubernetes can leave a failed reader Pod on the withdrawn revision after the template reverts.
If the Pod still cannot pull the image or start OpenBao, check the Pod and the StatefulSet separately.

1. Confirm that no upgrade is active, all voters are Ready on the original image, and the read
   StatefulSet template specifies that image. Check that the failed Pod belongs to that read StatefulSet.
2. Follow the [maintenance procedure](../maintenance/#authorize-direct-maintenance-only-when-required).
   Wait for `openbao.org/maintenance=true` on the failed reader Pod.
3. Delete only that failed reader Pod. Leave the voter Pods and persistent volume claims in place.
   Disable maintenance after the deletion request.
4. Verify that the replacement reader becomes Ready on the original image before the pool shrinks.
   If the replacement fails, inspect its events and check registry access before you retry.

If the new image has reached the StatefulSet but no voter has been replaced, the operator checks the
running voters before it publishes the restored image. It keeps the full partition during this write,
even if the write fails and the controller restarts. An ordinary configuration rollout can then resume.
Voters retained by a BlueGreen handoff stay on their original revision.

For a single voter, the operator waits for the StatefulSet to reflect the current request and checks that
the voter uses the published image before it releases the partition. If you still request more voters,
the operator keeps the original voter in place while the new voters join.

After a switch from `BlueGreen` to `RollingUpdate`, the only voter can still run an older revision of the
StatefulSet template. Before you add voters, compare `spec.version` with `status.currentVersion`.
An earlier edit can leave a leading `v` on only one of these values.

If the values differ only by a leading `v`, the operator verifies the original Pod and compares its image
with the requested image. It sets the partition before publishing the new replica count, even if the
StatefulSet still uses `OnDelete`.

- If the images match, partition 1 keeps the original voter in place while the new voters join.
- If the images differ, the operator sets the partition to the requested voter count. It waits for the
  voters to become healthy and takes the configured pre-upgrade snapshot before replacing any voter.

When `spec.version` exactly matches `status.currentVersion`, including any leading `v`, a change to the
image digest during scale-up normally keeps partition 1. The original voter keeps its image and the new voters
use the requested image. This also applies if the StatefulSet still uses `OnDelete`.

If the original version string is missing and a default image changes from a verified digest, the operator
holds all voters for the rolling upgrade. It records the previous image in `openbao.org/voter-digest-source`
when it raises the partition. If the controller stops before it updates the template, verify the full partition
and the [image annotations](#request-the-version-change) before you pin the pending digest. A partition
retained from BlueGreen alone does not preserve the snapshot requirement.
Withdrawing this edit leaves a partition retained by the BlueGreen switch in place.

If you withdraw a prefix edit after the operator locks the expansion, restore the original image or
request an upgrade before continuing.

If the StatefulSet template already specifies a different image from the original Pod, the operator
checks the template against its recorded image and the Pod against `status.currentRevision` on the
StatefulSet. The scale-up waits if the operator cannot verify either value.

If a later prefix edit locks a rolling StatefulSet at partition 0, the operator records the StatefulSet UID in
`openbao.org/voter-prefix-hold`. This lets the operator release that partition after you withdraw the edit,
even when the cluster has BlueGreen history. An edit cannot take over a partition retained by the switch.

## Wait for Raft catch-up between voter replacements

For `RollingUpdate`, the operator checks Raft health before releasing each voter replacement. This check covers
ordinary Pod-template changes, such as startup budgets and resources, and managed version upgrades. A Ready Pod can
still be catching up with the leader.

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
unavailable voter first, then replaces other outdated voters under the Raft gate. This also permits a later
template to replace a deferred BlueGreen-to-RollingUpdate template without recreating Pods from the old current
revision. It restores `RollingUpdate` only after all voters have the correction and fresh Raft health.

Install the fix on a settled cluster; it does not retroactively protect a rollout already started by an older
operator.

## Control a blue-green promotion

Set `spec.upgrade.blueGreen.autoPromote: false` before the upgrade begins to hold a healthy Green revision in
`Syncing`. Approve it by changing the one-shot request value:

{{< command label="apply" title="Approve a held promotion" >}}
kubectl -n <namespace> patch openbaocluster <name> --type merge -p "{
  \"spec\": {
    \"upgrade\": {
      \"requests\": {
        \"promote\": \"$(date -u +%Y-%m-%dT%H:%M:%SZ)\"
      }
    }
  }
}"
{{< /command >}}

`autoPromote` is snapshotted when an upgrade starts. Changing it during an in-flight upgrade affects only the next
upgrade.

When a BlueGreen validation hook is configured, the operator verifies its image through
`spec.operatorImageVerification` before creating the Job and pins a successful result by digest. `Block` stops the
upgrade when verification fails; `Warn` keeps the original reference and is not permitted by the Hardened profile.
The Job disables ServiceAccount token automounting, runs non-root with a read-only root filesystem, drops all
capabilities, uses RuntimeDefault seccomp, inherits `spec.imagePullSecrets`, and receives bounded resources.

## Recover a held rolling failure

Fix the cause recorded in `status.upgrade.failure`, then change `spec.upgrade.requests.retry`:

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

During retry preparation, the operator holds the voter StatefulSet under `OnDelete`. This also allows a corrected
Pod template to be staged after a failed upgrade. The retry repairs voters one at a time and waits for Raft catch-up
between replacements. Controller restarts preserve the reset progress. A Pod that recovers without a reset is kept.
After all voters have the requested template and fresh Raft health, the operator restores `RollingUpdate` and
acknowledges the retry request. A repair can replace the leader; clients must retry through a brief leadership
change. Check `status.adminOps.lastError` when retry preparation waits.

Before resetting failed Pods, the operator waits for the StatefulSet to reflect the current cluster generation
and for the StatefulSet controller to observe that template. The Bao container image must match the resolved
image recorded by workload reconciliation, including a verified digest when image verification succeeds.
If the image differs or the resolved-image annotation is missing, the retry waits for workload reconciliation.

The operator records each rolling attempt in `status.upgrade.executionID`. Treat this value as an opaque identifier.
Controller restarts preserve it. Starting a new upgrade or retrying a failed rollout creates a new execution ID,
so a retained leader step-down Job cannot satisfy a later attempt.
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

Each request is edge-triggered: use a new non-empty value. For blue-green rollback repair failures, use
[Recover a failed rollback](../recover-failed-rollback/) instead of retrying blindly.

A blue-green upgrade can only roll back before the `Cleanup` phase, because `Cleanup` removes Blue peers from Raft.
From `Cleanup` onward, the operator refuses `spec.upgrade.requests.rollback` and automatic rollback with a
`RollbackRefused` warning event. It retries the current phase, and applies any spec change made during that time
after the current upgrade completes. The operator records Green's target image, version, and replica count and Blue's
original replica count in `status.blueGreen`. Changes to `spec.replicas` do not change the active upgrade's cleanup
checks or rollback quorum. When resuming an older operation without these fields, the operator recovers its image and
replica counts from the existing StatefulSets. It stops if it cannot recover those inputs.

An older operator might have saved a Pod label as the target version. The operator checks whether the saved
version, image, and replica count identify the promoted revision. It also checks for an omitted `spec.image`
because the StatefulSet records the resolved image. If the saved target does not match, the operator checks
the current request. If neither matches, it keeps the upgrade lock in `Cleanup`
or `RestoringReadReplicas` until it can recover the version from the promoted StatefulSet's voters.
If a version label contains a hyphen, it can identify either a prerelease or a build. The operator reads
`/v1/sys/health` on those voters to distinguish them. If a read fails or the versions disagree, check
the operator's connectivity to the promoted Pods and verify that the voters run the same build.

After promotion and read replica recovery, `status.blueGreen.phase` can return to `Idle` before
`status.currentVersion` changes. The operator keeps the promoted version in `status.blueGreen.greenVersion`
until `status.currentVersion` records it. A later edit to `spec.version` does not replace that target.
If the observed Pod version conflicts with the promoted version, the operator waits. Check the version
labels on the active Pods before requesting another upgrade or switching strategies. The Pod label uses `-` in place
of `+` in build metadata. For example, `2.7.3-build.5` matches a recorded
target of `v2.7.3+build.5`.

If you add or remove a leading `v`, the operator updates the version spelling without another promotion
when Blue already uses the requested image. A different image digest or default tag starts a blue-green
upgrade. If you omit `spec.image`, the default tag includes the prefix exactly as specified in `spec.version`.

To infer the active BlueGreen revision, the operator counts non-terminating Pods controlled by a StatefulSet
that belongs to the current cluster. It counts Pending Pods in the total. Only Running, Ready Pods count toward
readiness. The operator reads the revision and image from the StatefulSet's Pod template. An inferred revision
does not confirm that an OpenBao server is running.

Before deleting a retired Blue or aborted Green StatefulSet, the operator verifies its current-cluster controller
owner reference, `openbao.org/owner-uid` annotation, and Pod-template revision. An ownership or revision mismatch
stops cleanup and preserves the StatefulSet. For an unrevisioned Blue workload, the operator also checks
`status.blueGreen.blueControllerRevision` when that field is recorded.

## Verify the result

After the final rolling checks pass, the operator records `status.upgrade.completedAt`. It keeps the target
version in `status.upgrade` until the status controller publishes that version in `status.currentVersion`.
This step can span a controller restart. If the checkpoint cannot be saved, verify that the
[installed CRD matches the controller](../../reference/operator-upgrades/#upgrade-a-helm-installation).

{{< command label="verify" title="Watch upgrade state" >}}
kubectl -n <namespace> get openbaocluster <name> -w
kubectl -n <namespace> get pods -l openbao.org/cluster=<name> -o wide
kubectl -n <namespace> get events --sort-by=.lastTimestamp
{{< /command >}}

Verify that `status.currentVersion` matches `spec.version`. For a rolling update, disregard a single leading `v`
only after confirming that all voters use the requested image. Build metadata must match.
Confirm that `status.phase=Running`, `Available=True`, all declared
replicas are Ready, and Raft membership matches the intended topology.
