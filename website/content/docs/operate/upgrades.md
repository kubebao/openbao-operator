---
title: Upgrade the OpenBao server
description: Upgrade the OpenBao server, verify a rolling replacement or diagnose a stuck upgrade before retrying.
weight: 12
verifiedBy:
  - api/v1alpha1/openbaocluster_upgrade_result.go
  - api/v1alpha1/openbaocluster_operations_types.go
  - api/v1alpha1/openbaocluster_status_types.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - config/policy/openbao-lock-managed-resource-mutations.yaml
  - internal/adapter/kube/job.go
  - internal/app/openbaocluster/operations.go
  - internal/service/upgrade/requests.go
  - internal/service/upgrade/outcome.go
  - internal/app/openbaocluster/infra.go
  - internal/app/openbaocluster/infra_read_replica_cleanup.go
  - internal/app/openbaocluster/infra_scale_down.go
  - internal/app/openbaocluster/installation_version.go
  - internal/platform/constants/annotations.go
  - internal/port/workload/voter_version.go
  - internal/service/backup/manager_jobs.go
  - internal/service/backup/manager_preconditions.go
  - internal/service/workload/on_delete.go
  - internal/service/workload/replacement.go
  - internal/service/upgrade/rolling/publication.go
  - internal/service/upgrade/rolling/transition.go
  - internal/service/upgrade/rolling/read_replicas.go
  - internal/service/upgrade/rolling/voters.go
  - internal/service/upgrade/rolling/retry.go
  - internal/service/upgrade/rolling/transition_integration_test.go
  - internal/service/workload/voter_publication.go
  - internal/service/workload/voter_rollout.go
  - internal/service/workload/voter_scale_down.go
  - internal/service/workload/handoff.go
  - internal/port/workload/upgrade_compatibility.go
  - internal/service/upgrade/version.go
  - internal/service/upgrade/rolling
  - internal/service/upgrade/rolling_publication.go
  - test/integration/single_voter_reader_withdrawal_test.go
  - internal/service/workload/voter_rollout_health.go
  - internal/service/upgrade/version_compatibility_test.go
  - internal/service/upgrade/rolling/step_down.go
---

If you are changing the operator version, follow [Upgrade the operator](../upgrade-operator/).
Keep the OpenBao server version unchanged during that upgrade.

Use `RollingUpdate` to upgrade OpenBao in place. The read-replica StatefulSet uses Kubernetes
`RollingUpdate`. The voter StatefulSet uses `OnDelete` throughout its lifetime. The operator waits
for the readers to converge before it publishes the voter template. It then replaces stale standbys
one at a time and transfers leadership before replacing a stale leader.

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
  for a pending rollout.
- `status.currentVersion` matches the current `spec.version`.
- No backup, restore, resize, restart, upgrade, or recovery is active.
- A recent snapshot exists and its restore path has been rehearsed.
- Record the current Pod UIDs and running images. Start a client check that reads a known record through
  the normal endpoint. Capture errors, retries and response times before and during the rollout.
- The controller can log in to OpenBao, and its policy allows it to
  [transfer leadership](../../configure/operator-authorization/#authorize-rolling-upgrades).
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

Configure `spec.backup` with the same [credentials as a scheduled backup](../backups/#before-you-begin).
When the Job uses JWT, the operator can start the snapshot and record its completion without the Secret
in `tokenSecretRef`. The operator acquires an operation lock to prevent conflicting operations.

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

The operator evaluates the request and reports progress in the `Upgrading` condition, including the accepted
target version. API acceptance alone does not confirm the rollout.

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

## Verify the result

Use `<namespace>` and `<name>` for the namespace and name of the cluster you upgraded.
If you want to follow progress, run this optional watch. Press Ctrl+C to stop watching before continuing.
Stopping the watch does not cancel the upgrade.

{{< command label="inspect" title="Watch the upgrade until you are ready to check the result" >}}
kubectl -n <namespace> get openbaocluster <name> --watch
{{< /command >}}

1. Compare the request with the latest status. Use `jq` to show the cluster identity and the relevant fields.

   {{< command label="inspect" title="Compare the requested version and the observed result" >}}
   kubectl -n <namespace> get openbaocluster <name> -o json | jq '{
     uid: .metadata.uid, requested: .metadata.generation, observed: .status.observedGeneration,
     target: .spec.version, installed: .status.currentVersion, phase: .status.phase,
     active: .status.upgrade.executionID, result: .status.lastUpgrade, voters: .status.voters,
     conditions: [.status.conditions[]? | select(.type | IN("Available", "Upgrading", "VoterTemplateCurrent", "VoterStorageReady", "Degraded"))]
   }'
   {{< /command >}}

   If the observed generation is missing or differs from the requested generation, wait and check again.
   For a version upgrade, compare the cluster UID, target and execution ID with the attempt you followed.
   Require `status.lastUpgrade.outcome=Succeeded` for that attempt. During a retry, `status.lastUpgrade`
   can still describe the previous attempt. A retry receipt alone does not confirm that a new attempt started.
   If a failure holds the rollout, [resolve it before retrying](#recover-a-held-rolling-failure).
   A same-version image change does not produce a new version upgrade result.

2. Check the running Pods and recent events.

   {{< command label="verify" title="Verify Pod identities, images and readiness" >}}
   kubectl -n <namespace> get pods -l openbao.org/cluster=<name> -o wide
   kubectl -n <namespace> get pods -l openbao.org/cluster=<name> \
     -o custom-columns='NAME:.metadata.name,UID:.metadata.uid,IMAGE:.spec.containers[?(@.name=="openbao")].image'
   kubectl -n <namespace> get events --sort-by=.lastTimestamp
   {{< /command >}}

   Check [current observations](../../reference/status-and-events/#openbaocluster-status).
   Require `status.phase=Running`, `Available=True`, `VoterTemplateCurrent=True` and `VoterStorageReady=True` for the current
   generation. Verify that `status.currentVersion` matches `spec.version` as described above, all declared
   replicas are Ready and every voter runs the requested image.

3. Use an authenticated OpenBao session for this cluster with permission to read Raft membership.

   {{< command label="verify" title="Check the live Raft members" >}}
   bao operator raft list-peers
   {{< /command >}}

   Confirm one leader, the expected voter IDs and the intended nonvoting members. Check read replicas
   separately if configured. Stop if membership differs from the planned topology.

4. Compare client errors, retries and response times with the pre-upgrade baseline. Record any observation gaps.
   Read a known record through the application's normal endpoint and identity. Confirm the expected result
   before closing the maintenance window. A successful health probe alone cannot verify client access.

## Resolve changes to an upgrade request

### Change a request during a rolling snapshot

The operator records the version transition and the required backup before it publishes either
pool. Turning off `preUpgradeSnapshot` while the backup runs does not cancel that requirement.

You can adjust voter resources or scheduling while the backup runs or readers update. The operator
rechecks the proposed template. If the edit leaves the version, images, configuration, serving pools
and recovery policy unchanged, the operator can keep the snapshot and use the new voter settings.
A change that affects these checks can require a new preparation or hold the upgrade.

You can change the backup schedule, retention or restore test settings without interrupting the Job.
If you change the backup destination while the Job runs, the operator asks Kubernetes to stop the Job.
It waits for a terminal Job condition before it starts a replacement. A cancelled Job cannot authorize
the rollout, even if it reports success or you restore the original destination.

Check cluster events for the Job name. The operator tracks the Job by name and UID across restarts.
A replacement Job gets a separate reservation.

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

### Enable the snapshot during a retry

Enable snapshots before requesting the upgrade. After the operator authorizes a transition, a new
snapshot cannot establish the original recovery point. A retry retains the accepted snapshot receipt
even after Kubernetes removes the completed Job. If a change to the backup requirement blocks publication,
restore the settings that the operator accepted.

### Withdraw a version change before the upgrade starts

While `status.upgrade` is absent, restore the original `spec.version` and `spec.image` together.
Wait for any pending snapshot Job to stop and for the operation lock to clear. Check both StatefulSets
and their Pods to confirm which images are running.

Once `status.upgrade` exists, keep the accepted version and image until that attempt finishes.
Changing the request cannot undo a publication. If the operator holds a pending voter template
because the request changed, restore the accepted inputs. After voter publication, the operator
finishes the accepted rollout before it handles later edits. For example, a startup probe change
then runs as a separate rollout with its own template.

## Wait for Raft catch-up between voter replacements

The operator checks Raft health before releasing each replacement in a multi-voter rollout. This check covers
ordinary Pod-template changes, such as startup budgets and resources, and managed version upgrades. A Ready Pod
can still be catching up with the leader.

The operator waits until the remaining voters are Ready, have the expected voting
membership, and meet the configured Autopilot health, contact, term, and log-lag thresholds. It then requires a fresh
observation from each remaining follower. Its replication index must advance or its contact age must decrease.
An increasing contact age does not prove a new heartbeat. The voters must also reach the previously observed leader
index. The check excludes read replicas from voting quorum. A controller restart preserves the hold and its
observation. Single-voter and two-voter clusters still require a write outage during replacement.

The controller needs authenticated read access to `sys/storage/raft/configuration` and
`sys/storage/raft/autopilot/state`. The default self-init OIDC controller policy provides this access. If you manage
a custom controller identity or policy, grant these reads before requesting a rollout.

If progress stops, check the cluster events, operator logs, Raft membership and Pod readiness.
Restore authentication or peer health before continuing. A managed upgrade retains its original
readiness deadline. If the deadline expires, [retry the upgrade](#recover-a-held-rolling-failure).

The published voter template applies immediately to any new Pod, including a Pod that Kubernetes
recreates after a node failure. Do not delete Pods to advance the rollout. The operator checks
the StatefulSet UID and the mounted configuration before a replacement. A recreated StatefulSet
has a new UID, even if its name and template match. The operator holds the attempt in that case.

During a healthy ordinary rollout, the operator defers later changes until the published template
converges. If a template leaves one voter unready, correct the cause and keep the same version
and voter count. The operator can apply the correction and replace the unavailable voter first.

## Recover a held rolling failure

The operator marks a rolling upgrade as failed when `status.upgrade.failure.reason` contains a
non-whitespace character. Fix the reported cause, then set `spec.upgrade.requests.retry` to a new value.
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

Retry the accepted version. If an image cannot start, correct `spec.image` and request the retry
in the same edit. Keep the serving counts unchanged. The operator verifies the identity of each
pool and assigns the retry a new execution ID. It waits for the readers before publishing a voter
correction. With one voter unavailable, it checks the remaining voters and repairs the unavailable
one first. If two voters are unavailable, restore one before the operator can continue.

A retry cannot restore a voter that Raft has removed. Check the membership and the mounted configuration
if the retry waits. After a step-down failure, restore the controller's access to OpenBao.

Follow the `Upgrading` condition from preparation through voter replacement. After the attempt ends, check its
[outcome](../../reference/status-and-events/#upgrade-attempts) in `status.lastUpgrade`.
Controller restarts preserve the execution ID. A new attempt gets a new ID.

## Transfer leadership before replacing the leader

Before the operator replaces the voter that leads Raft, it asks that voter to step down. It sends the request only to
that voter, and only after the [Raft checks](#wait-for-raft-catch-up-between-voter-replacements) pass for the others.
If another voter wins an election first, it keeps its leadership. The operator does not replace the old leader until
Raft shows a different one. A single voter has no successor, so the operator replaces it without a step-down.

If the reply gets lost or the controller restarts, the operator checks the leader again and repeats the request if
necessary. `status.upgrade.lastStepDownTime` shows when it first asked the current voter.

| Failure reason | Cause | Action |
| --- | --- | --- |
| `StepDownFailed` | OpenBao refused the request with 401 or 403 | Fix the [controller role or policy](../../configure/operator-authorization/#troubleshoot-authorization), then [retry](#recover-a-held-rolling-failure) |
| `StepDownTimeout` | The voter still leads 60 seconds after the first request | Check Raft health and the controller logs, then [retry](#recover-a-held-rolling-failure) |

In both cases the voter keeps running, and the operator does not release it.

## Recover a single voter after a correction

Plan for an outage until the replacement becomes Ready. Correct the image or configuration on the
`OpenBaoCluster`. For a failed version upgrade, also [request a retry](#recover-a-held-rolling-failure).
Keep the persistent volume claim.

Wait for the operator to publish the correction. Check that the StatefulSet has observed its latest
generation. Compare the Pod's `controller-revision-hash` label with `status.updateRevision` on the
StatefulSet. The operator replaces an outdated Pod. Verify that the new UID is Ready on that revision
and that OpenBao is unsealed. With `OnDelete`, `status.currentRevision` can still name an older revision.
