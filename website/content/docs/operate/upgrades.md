---
title: Upgrade a cluster
description: Select an upgrade strategy, create a recovery point, request a version change, and verify the rollout.
weight: 12
verifiedBy:
  - api/v1alpha1/openbaocluster_operations_types.go
  - api/v1alpha1/openbaocluster_status_types.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - config/policy/openbao-lock-managed-resource-mutations.yaml
  - internal/adapter/kube/job.go
  - internal/adapter/kube/rolling_prefix.go
  - internal/app/openbaocluster/operations.go
  - internal/service/upgrade/runner.go
  - internal/service/upgrade/report.go
  - internal/app/openbaocluster/infra.go
  - internal/app/openbaocluster/infra_read_replica_cleanup.go
  - internal/app/openbaocluster/infra_scale_down.go
  - internal/app/openbaocluster/statusops/versioning.go
  - internal/platform/constants/annotations.go
  - internal/port/workload/promotion.go
  - internal/port/workload/rolling_prefix.go
  - internal/service/backup/manager_jobs.go
  - internal/service/backup/manager_preconditions.go
  - internal/service/workload/reader_confirmation.go
  - internal/service/workload/reader_withdrawal.go
  - internal/service/workload/voter_prefix.go
  - internal/service/workload/voter_publication.go
  - internal/service/workload/voter_rollout.go
  - internal/service/workload/voter_scale_down.go
  - internal/service/workload/voter_template_repair.go
  - internal/service/workload/voter_withdrawal_test.go
  - internal/service/upgrade/strategy_transition.go
  - internal/service/upgrade/version.go
  - internal/service/upgrade/rolling
  - internal/service/upgrade/rolling_job_identity.go
  - internal/service/upgrade/rolling_publication.go
  - test/integration/rolling_execution_retirement_test.go
  - test/integration/reader_digest_withdrawal_test.go
  - test/integration/single_voter_reader_withdrawal_test.go
  - internal/service/workload/voter_rollout_health.go
  - internal/service/upgrade/bluegreen
  - internal/service/upgrade/version_compatibility_test.go
  - internal/service/upgrade/raftops/pod_client.go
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
The operator selects the snapshot Job by cluster generation and upgrade target.
Changing only the backup schedule starts
a new generation and can interrupt the snapshot even if the target version stays the same.
Changing only a cluster label leaves the generation unchanged.

After a spec change, the operator sets a one-second active deadline on unfinished pre-upgrade snapshot
Jobs it owns from earlier generations.
Kubernetes can take longer to stop its Pods. The operator preserves any existing cleanup delay,
which starts when the Job finishes. Regular backups wait for the Job to finish and its Pods to stop.

Check the cluster events for the Job name. The usual name is
`pre-upgrade-backup-<cluster>-gen<generation>`. If you enable snapshots during a rolling upgrade,
the operator can use `pre-upgrade-<id>-gen<generation>` to distinguish two upgrades at the same
generation. The operator continues to watch a Job that an earlier controller started for the active
upgrade. A queued upgrade takes its own snapshot.

The operator waits for the required Job to succeed before it releases the first voter. A late success
from the old Job cannot start the rollout. If the replacement fails, you might have no new recovery point.

### Recover a failed rolling snapshot

Check the Job conditions. A nonzero failed Pod count alone does not mean the Job failed. For a
version upgrade, Kubernetes retries failed Pods in the same Job up to its backoff limit of three.
For a [prefix-only change](#change-a-version-prefix-during-a-rolling-update), the Job has no retries.

If `Failed=True`, inspect the failed Job and correct the cause. The operator keeps that Job for the
current generation. Restarting the controller does not reset the retry count.

- If the cause is in the cluster spec, correcting the spec starts a new generation. The operator
  schedules the old Job for cleanup.
- If you repaired an external dependency, check `status.upgrade`. If it is absent and all voters
  still run the original image, restore the original version and image in the spec. Wait for the
  original workload to settle before [requesting the upgrade again](#request-the-version-change).
  The new generation gets a separate snapshot Job.
- If `status.upgrade` already identifies a rolling attempt, keep the accepted target. Check the
  [rolling recovery procedure](#recover-a-held-rolling-failure) before changing any inputs.

The default managed-resource admission policy blocks direct Job deletion by cluster users.
Only if both admission policy and Kubernetes RBAC permit deletion can you retry the same generation
by deleting the terminally failed Job.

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

### Change a version prefix during a rolling update

Compare `spec.version` with `status.currentVersion`. An earlier edit can leave a leading `v` on only one
of these values. If you omit `spec.image`, the operator uses the literal version as the image tag.
Changing `2.7.2` to `v2.7.2` or removing the prefix can therefore request a different image. Verify that the tag
exists. OpenBao can report `2.7.2` for both tags. When the voter StatefulSet has converged, the operator uses the
version spelling recorded on that StatefulSet to distinguish the two tags.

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

When the versions differ only by a leading `v`, the operator checks the published template and the voter Pods.

- If all voters use the published image, an ordinary configuration rollout can continue.
- If the image changes, the operator follows the rolling upgrade procedure. It takes the configured pre-upgrade
  snapshot before it replaces a voter. Regular backups wait while the upgrade is pending or in progress.
- If a previous operator locked the only voter before it recorded the upgrade, the rolling manager resumes
  the upgrade even if the images match. A voter retained by a BlueGreen handoff stays on its current revision
  when only the configuration differs.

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

If the snapshot fails, [recover the snapshot](#recover-a-failed-rolling-snapshot) before continuing.

If you also reduce the voter count before the upgrade starts, the partition protects all voters still in the
StatefulSet. For example, when you scale from five voters to three, the operator keeps partition 5 until the
StatefulSet accepts four replicas. A failed write leaves the partition in place.

### Withdraw an interrupted prefix edit

Keep the operator that accepted the edit in place until withdrawal finishes. If you also need to change the
operator version, follow the [operator recovery checks](../upgrade-operator/#recover-from-a-failed-operator-upgrade).

Before the upgrade starts, restore the original `spec.version`, including any leading `v`, and the original
image. Changing only the version can leave a different image in the request. A voter retained by a
BlueGreen handoff stays on its original revision.

Before you change the read pool, check the voter StatefulSet annotations. For the same server version,
the operator has deferred the change if `openbao.org/voter-rollout-template` starts with `deferred:`
and either of these conditions applies.

- `openbao.org/voter-template-version` differs from `status.currentVersion` only by a leading `v`.
- `openbao.org/voter-digest-source` records the original image. Restoring that image withdraws the
  change even when `spec.version` and `status.currentVersion` are identical.

A single voter can hold partition 1 without a deferred template. If `openbao.org/voter-prefix-hold`
matches the voter StatefulSet UID, the operator also checks the existing read pool before reducing it.
If you also request a new pool and the read StatefulSet is absent, the operator checks for reader Pods,
data claims and earlier reader activity in status. It waits until those checks are clear and Raft
confirms that the held voter is the only member.

For both types of hold, the operator checks the retained voters and the read pool before restoring
the voter template. If all voters still run the original image, the operator can restore the reader image
first. If you changed the target again, the readers might still use the first target image. The operator
waits for every reader to be ready on that image and report the original server version before restoring it.

When you return to Hardened, the operator restores the digest-pinned configuration init image with the
server image. It holds both replica counts until the reader Pods are ready on the original image.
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

If the operator cannot read a required version, it retries the check and keeps the reader
template and replica counts unchanged. Check connectivity to the reader and its TLS configuration.
You can still [authorize maintenance](../maintenance/#authorize-direct-maintenance-only-when-required)
to inspect the Pod. Wait for the maintenance annotation before you access it. If the reader reports
a different version, use the recovery procedure for that upgrade.

A failed image pull or a container in `CrashLoopBackOff` after a nonzero exit can leave a reader
without a version report. In these cases, the operator can restore the template without the
report. It rechecks the reader Pods before updating the StatefulSet and retries if it observes a
change. A reader can start and register a different version after its last check. Kubernetes
can then replace that Pod before the operator observes its version. Verify the running
images and versions after recovery.

After the operator observes a drained read StatefulSet at zero replicas, it can restore the original
image in that template before scaling up.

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

If the read StatefulSet is absent and the operator has deferred either change, requesting
readers during withdrawal blocks both withdrawal and creation of the new pool. Use separate updates
when you add readers for the first time or re-enable a pool after cleanup.

1. Leave `spec.readReplicas` unset when you restore the original version and image. If you already
   combined the changes and withdrawal is waiting, confirm that the read StatefulSet and reader Pods
   are absent before removing the newly added `spec.readReplicas` field. The operator waits while
   `status.readReplicas` still reports registered or ready readers or bound volumes.
2. Verify that the voter StatefulSet template uses the original image and that every voter Pod is
   Ready on that image.
3. Add `spec.readReplicas` to [configure the read pool](../../configure/read-replicas/).

### Add voters after a BlueGreen handoff

After a switch from `BlueGreen` to `RollingUpdate`, a single voter can still use an older revision of the
StatefulSet template. If the requested and reported versions differ only by a leading `v`, the operator
compares the requested image with the original Pod before it increases the replica count. This check also
applies while the StatefulSet still uses `OnDelete`.

- If the images match, partition 1 keeps the original voter in place while the new voters join.
- If the images differ, the operator sets the partition to the requested voter count. It waits for the voters
  to become healthy and takes the configured pre-upgrade snapshot before replacing any voter.

If `spec.version` exactly matches `status.currentVersion`, including any leading `v`, an image digest change
during this expansion normally keeps partition 1. The original voter keeps its image and new voters use the requested
image.

If the original version string is missing and a default image changes from a verified digest, the operator
holds all voters for the rolling upgrade. It records the previous image in `openbao.org/voter-digest-source`
when it raises the partition. If the controller stops before it updates the template, verify the full partition
and the [image annotations](#change-a-version-prefix-during-a-rolling-update) before you pin the pending
digest. A partition retained from BlueGreen alone does not preserve the snapshot requirement.
Withdrawing this edit leaves a partition retained by the BlueGreen switch in place.

If you withdraw a prefix edit after the operator locks the expansion, restore the original image or
request an upgrade before continuing.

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

## Control a blue-green promotion

Set `spec.upgrade.blueGreen.autoPromote: false` before the upgrade begins. Wait until
`status.operations.upgrade.active.stage` reports `AwaitingPromotion`. During `Syncing`, a validation hook
or synchronization check can still be running.

{{< command label="inspect" title="Check which attempt is waiting" >}}
kubectl -n <namespace> get openbaocluster <name> -o json | jq '.status.operations.upgrade.active'
{{< /command >}}

Check the cluster, `executionID`, `targetVersion`, and `promotion.greenRevision`. To approve this candidate,
copy `promotion.id` from the output you reviewed. Replace `<promotion-id>` with that value.

{{< command label="apply" title="Approve the reviewed Green revision" >}}
kubectl -n <namespace> patch openbaocluster <name> --type merge \
  -p '{"spec":{"upgrade":{"requests":{"promote":"<promotion-id>"}}}}'
{{< /command >}}

Check the active upgrade again. The operator verifies the candidate before it starts promotion.
If the Pods or validation results change, the operator can withdraw the offer. Review any new ID
before you approve it. A timestamp or an ID from a previous attempt cannot approve the new offer.
A change to `status.upgradeRequests.lastHandledPromote` means the operator read the request.
[Verify the result](#verify-the-result) before you make another change.

For an upgrade that started on an older operator, the stage can report `AwaitingPromotion` without
a `promotion` field. Only for that case, use a fresh request value such as a UTC timestamp.
The operator reserves the `p1-` prefix for promotion IDs.

Setting `autoPromote` to `true` cannot cancel a requirement for manual approval. If you require
manual approval before the promotion Job starts, the operator can still block an automatic
promotion it has accepted. Changing the setting cannot stop a Job that has already started.

When you configure a BlueGreen validation hook, the operator verifies its image through
`spec.operatorImageVerification` before it creates the Job. It pins a verified image by digest.
`Block` stops the upgrade when verification fails. `Warn` keeps the original reference.
The Hardened profile requires `Block` when you enable verification.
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

The operator records each rolling attempt in `status.upgrade.executionID`. For the active attempt and the
last outcome, read [upgrade attempts](../../reference/status-and-events/#upgrade-attempts). Treat each ID as opaque.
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

## Retry a blue-green upgrade after rollback

If rollback itself failed, [recover the rollback](../recover-failed-rollback/) first. A retry request cannot
repair Raft membership or clear a recovery hold.

When rollback finishes, the operator releases the operation lock. If the same target is still requested,
`Upgrading=False` has reason `UpgradeRolledBack`. Blue continues serving requests. Repairing a hook or restarting
the controller does not start another attempt.

1. Check that `status.operations.upgrade.last` identifies the failed execution and its outcome is `RolledBack`.
2. Fix the cause. Keep the requested version, image and voter count unchanged to retry the same target.
3. Set `spec.upgrade.requests.retry` to a new non-empty value. The operator ignores a value already present when
   rollback finishes.
4. Check `status.upgradeRequests.lastHandledRetry` for that value. Watch `status.operations.upgrade.active` for
   a new execution ID. The previous result remains visible until another attempt finishes.

If you withdraw the upgrade, wait for the operator to observe the installed version before requesting the
discarded target again. A different version, image reference or voter count selects a different target.
The operator evaluates that request after cleanup without waiting for a retry.

## Rollback and cleanup

A blue-green upgrade can only roll back before the `Cleanup` phase, because `Cleanup` removes Blue peers from Raft.
From `Cleanup` onward, the operator refuses `spec.upgrade.requests.rollback` and automatic rollback with a
`RollbackRefused` warning event. It retries the current phase, and applies any spec change made during that time
after the current upgrade completes. The operator records Green's target image, version, and replica count and Blue's
original replica count in `status.blueGreen`. Changes to `spec.replicas` do not change the active upgrade's cleanup
checks or rollback quorum. When resuming an older operation without these fields, the operator recovers its image and
replica counts from the existing StatefulSets. It stops if it cannot recover those inputs.

If the target changes before promotion, the operator discards Green and keeps the Blue voters.
Green servers might already have joined Raft as non-voters. The operator removes those peers and waits for
the Green Pods to release their data before [retiring the Green claims](../recover-failed-rollback/#wait-for-rollback-cleanup).
A failed peer removal stops cleanup, even if promotion never started.

During rollback, the operator checks that the peer removal Job covered the original Green replica count.
If both the count and the Green StatefulSet are missing, the operator keeps the upgrade lock and the
Green data claims. It also retains claims when an ordinal falls outside the verified range. Check
the Raft membership before you [recover a failed rollback](../recover-failed-rollback/).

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
labels on the active Pods before requesting another upgrade or switching strategies. OpenBao replaces
the `+` in build metadata with `-` in the Kubernetes label. For example, `2.7.3-build.5` matches a recorded
target of `v2.7.3+build.5`. Adding or removing only the leading `v` does not start another promotion.

When inferring the active BlueGreen revision, the operator counts matching, non-terminating Pods from StatefulSets
with verified ownership by the current cluster. Pending Pods count toward the total. Only Pods that are both
Running and Ready count toward readiness. The revision and OpenBao image come from the verified StatefulSet's
Pod template. Inferring a revision does not confirm that an OpenBao server is running.

Before deleting a retired Blue or aborted Green StatefulSet, the operator verifies its current-cluster controller
owner reference, `openbao.org/owner-uid` annotation, and Pod-template revision. An ownership or revision mismatch
stops cleanup and preserves the StatefulSet. For an unrevisioned Blue workload, the operator also checks
`status.blueGreen.blueControllerRevision` when that field is recorded.

## Verify the result

{{< command label="verify" title="Watch upgrade state" >}}
kubectl -n <namespace> get openbaocluster <name> -w
kubectl -n <namespace> get pods -l openbao.org/cluster=<name> -o wide
kubectl -n <namespace> get events --sort-by=.lastTimestamp
{{< /command >}}

Check the outcome for the execution ID you followed. If a retry has started, `last` can still describe
the previous attempt. Verify [current observations](../../reference/status-and-events/#openbaocluster-status)
before you finish. Confirm that `status.currentVersion` matches `spec.version` as described above,
`status.phase=Running`, `Available=True`, `VoterTemplateCurrent=True` and all declared replicas are Ready.
Verify the expected Raft membership independently.
