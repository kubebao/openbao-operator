---
title: Add Argo CD health checks
description: Let Argo CD wait for an OpenBaoCluster to become available and report failed or uncertain restores.
eyebrow: Configure
weight: 15
verifiedBy:
  - config/argocd/kubebao.org/OpenBaoCluster/health.lua
  - config/argocd/kubebao.org/OpenBaoRestore/health.lua
  - test/manifests/argocd
  - api/v1alpha1/openbaocluster_types.go
  - api/v1alpha1/openbaorestore_types.go
  - internal/adapter/openbao/api_paths.go
  - internal/adapter/openbao/client_health.go
  - internal/port/openbao/health.go
  - internal/app/openbaocluster/statusops/condition_builders.go
  - internal/app/openbaocluster/statusops/blocked_policy.go
  - internal/app/openbaocluster/statusops/versioning.go
  - internal/service/restore/acknowledgement.go
  - internal/service/restore/target.go
  - internal/service/upgrade/bluegreen_target.go
  - internal/service/upgrade/rolling/upgrade_state.go
---

Use these optional checks to make Argo CD wait for an available `OpenBaoCluster` that reports the requested
version and flag failed or uncertain `OpenBaoRestore` operations. The operator does not install these checks.
They use the `kubebao.org` API group. The scripts and fixtures are under `config/argocd/kubebao.org/` in the
operator source tree. Use the [0.7.1 scripts](https://github.com/kubebao/openbao-operator/tree/0.7.1/config/argocd/kubebao.org)
for this release.

## Add the health checks

You need permission to update the `argocd-cm` ConfigMap in the Argo CD namespace.

1. Merge these keys into `data` in the configuration that manages `argocd-cm`. Preserve the other keys.
   The scripts use the Lua base and table libraries and do not require `resource.customizations.useOpenLibs`.

   ```yaml
   data:
     resource.customizations.health.kubebao.org_OpenBaoCluster: |
       local hs = {}

       if obj.status == nil then
         hs.status = "Progressing"
         hs.message = "Waiting for the operator to report status"
         return hs
       end

       local generation = obj.metadata.generation or 0
       if (obj.status.observedGeneration or 0) < generation then
         hs.status = "Progressing"
         hs.message = "Waiting for the operator to observe the latest spec"
         return hs
       end

       local conditions = {}
       for _, condition in ipairs(obj.status.conditions or {}) do
         conditions[condition.type] = condition
       end

       local available = conditions.Available
       local availableCurrent = available ~= nil and
         (available.observedGeneration == nil or available.observedGeneration == generation)

       -- A paused cluster keeps its last phase, which can be Failed, so report the pause first.
       if availableCurrent and available.status == "Unknown" and available.reason == "Paused" then
         hs.status = "Suspended"
         hs.message = available.message or "Reconciliation is paused"
         return hs
       end

       -- Degraded reasons that only warn: a cluster that is otherwise ready stays Healthy.
       local warningReasons = { RootTokenStored = true }
       local degraded = conditions.Degraded
       local warning = nil
       if degraded ~= nil and degraded.status == "True" then
         if not warningReasons[degraded.reason] then
           hs.status = "Degraded"
           hs.message = degraded.message
           return hs
         end
         warning = degraded.message
       end

       if obj.status.phase == "Failed" then
         hs.status = "Degraded"
         hs.message = "Cluster phase is Failed"
         return hs
       end

       -- spec.version can start with "v"; the version read from the pods does not.
       local desiredVersion = obj.spec.version
       local currentVersion = obj.status.currentVersion
       local versionReached = currentVersion ~= nil and (currentVersion == desiredVersion or
         "v" .. currentVersion == desiredVersion or currentVersion == "v" .. desiredVersion)

       local readyPhases = { Running = true, BackingUp = true }
       local availableNow = availableCurrent and available.status == "True"
       local ready = availableNow and readyPhases[obj.status.phase]
       if ready and versionReached then
         hs.status = "Healthy"
         hs.message = available.message or "Available"
         if warning ~= nil then
           hs.message = hs.message .. ". Warning: " .. warning
         end
         return hs
       end

       hs.status = "Progressing"
       if ready then
         -- The old voters stay ready until the upgrade starts, so readiness alone does not mean the new version runs.
         hs.message = "Waiting for the cluster to report version " .. desiredVersion
         if currentVersion ~= nil then
           hs.message = hs.message .. "; current version is " .. currentVersion
         end
       elseif available ~= nil and available.status ~= "True" then
         hs.message = available.message
       elseif available ~= nil and not availableNow then
         hs.message = "Waiting for the operator to observe the latest spec"
       else
         hs.message = "Cluster phase is " .. (obj.status.phase or "not reported")
       end
       return hs
     resource.customizations.health.kubebao.org_OpenBaoRestore: |
       local healthByPhase = {
         Pending = "Progressing",
         Validating = "Progressing",
         Running = "Progressing",
         Completed = "Healthy",
         Failed = "Degraded",
         -- The operator could not confirm the outcome, so an administrator must review the restore.
         Unknown = "Degraded",
       }

       local hs = {}

       if obj.status == nil or obj.status.phase == nil then
         hs.status = "Progressing"
         hs.message = "Waiting for the operator to report status"
         return hs
       end

       hs.status = healthByPhase[obj.status.phase] or "Progressing"
       hs.message = obj.status.message or ("Restore phase is " .. obj.status.phase)
       return hs
   ```

2. Apply the updated configuration through your usual deployment process.
3. Replace `<application>` with the name of the Application that manages your OpenBao resources. Check its health.

   ```bash
   argocd app get <application>
   ```

   The `OpenBaoCluster` and `OpenBaoRestore` rows show a health status. If a row has no status, check the ConfigMap
   namespace and the key for that kind. The key must end with `kubebao.org_` followed by the case-sensitive kind.

## OpenBaoCluster health

The first matching row determines health.

| Health | Condition |
| --- | --- |
| `Progressing` | Status is absent or `status.observedGeneration` is older than `metadata.generation`. |
| `Suspended` | The current `Available` condition is `Unknown` with reason `Paused`. |
| `Degraded` | The `Degraded` condition is `True` for a reason other than `RootTokenStored`, or the phase is `Failed`. |
| `Healthy` | The current `Available` condition is `True`, the phase is `Running` or `BackingUp`, and the versions match. |
| `Progressing` | Any other state, including `Initializing` and `Upgrading`. |

The check accepts an `Available` condition if its `observedGeneration` matches the resource generation or the
condition omits that field. A paused cluster retains its last phase. The pause takes precedence over that phase,
so a cluster paused after a failed upgrade reports `Suspended`. A sync wave that requires health keeps waiting.

`Available=True` means all requested voters are ready. The old voters can still be ready after you request an
upgrade, so the check also compares `status.currentVersion` with `spec.version`. It ignores a single leading `v`.
If you omit `spec.image`, the operator uses the literal version as the image tag. Changing the prefix can then
trigger a rolling or blue-green upgrade even when the version comparison passes.

After initialization, if no upgrade is in progress and the operator cannot read the Pod version labels, it can
set an empty `status.currentVersion` from `spec.version`. Argo CD can report `Healthy` before the operator observes
the running version. If a dependency requires a specific version, use a
[separate sync](#verify-the-running-version-before-a-separate-sync).

Build metadata must match exactly. For example, a Pod label can report `2.7.3-build.1` for `2.7.3+build.1`
because Kubernetes label values cannot contain `+`. The first value is also a valid prerelease version.
The check reports `Progressing` while the recorded version differs from the requested build.

After a blue-green promotion, the operator keeps the target version in `status.blueGreen.greenVersion` until
`status.currentVersion` records it. The saved target lets the status controller preserve `+` in the build
metadata even when the Pod label uses `-`. A conflicting label delays publication. Argo CD keeps checking
the recorded version after the blue-green phase returns to `Idle`.

If the operator stores the root token in a Secret, `Degraded=True` with reason `RootTokenStored` adds a warning to
an otherwise healthy result. See [Use self-init](../initialize/#use-self-init-for-new-clusters).

The check does not evaluate `OpenBaoSealed` or `RaftMembershipReady`. Test client connectivity, authentication and
backup recovery separately. See [OpenBaoCluster status](../../reference/status-and-events/#openbaocluster-status).

## OpenBaoRestore health

| `status.phase` | Health |
| --- | --- |
| `Pending`, `Validating`, `Running`, or absent | `Progressing` |
| `Completed` | `Healthy` |
| `Failed` or `Unknown` | `Degraded` |

`Unknown` means the operator cannot confirm submission or application of the snapshot. It does not retry the
submission. Follow [Recover an uncertain restore](../../operate/restore/recover-uncertain/) before you acknowledge it.

A restore into an existing cluster can remain `Unknown` after `Resume` or `Abandon`. The check still reports
`Degraded`. A retained fresh target with confirmed snapshot application can reach `Completed` after `Resume`.
To verify that the operator released recovery, check `status.message` and the `RecoveryReleased` condition.
See [Monitor recovery](../../operate/restore/recover-uncertain/#monitor-recovery) and
[OpenBaoRestore status](../../reference/status-and-events/#openbaorestore-status).

## Wait for OpenBao before dependent resources

Use waves in one Application only when dependent resources can rely on the version the cluster reports.
Argo CD can start the next wave as soon as the current wave is healthy.

Within one Application, place the operator, its CRDs and tenant prerequisites in an earlier sync wave than the
cluster. Keep prerequisites in the default wave `0` if they have no wave annotation.
See [Apply tenant and cluster together](../../get-started/onboard-namespace/#apply-tenant-and-cluster-together).

1. Add this annotation to the `OpenBaoCluster` metadata.

   ```yaml
   metadata:
     annotations:
       argocd.argoproj.io/sync-wave: "1"
   ```

2. Add this annotation to resources that depend on the cluster.

   ```yaml
   metadata:
     annotations:
       argocd.argoproj.io/sync-wave: "2"
   ```

3. For a manual sync in a pipeline, apply the pushed revision and wait for both sync and health.
   Replace `<application>` with the Application name, `<revision>` with the commit SHA and `<seconds>` with the
   timeout for each command.

   ```bash
   argocd app sync <application> --revision <revision> --timeout <seconds>
   argocd app wait <application> --sync --health --timeout <seconds>
   ```

   With automated sync, wait for Argo CD to apply the target revision. Check the revision before relying on
   health because an earlier revision can still be healthy. If a command times out, inspect the Application
   before continuing. Test any required auth methods or policies separately.

## Verify the running version before a separate sync

If a workload requires a specific OpenBao version, put it in a separate Application. Keep automated sync
disabled for that Application until you finish these checks.

1. Sync the Application that manages OpenBao. Wait for the intended revision to report `Synced` and `Healthy`.
2. Send `GET /v1/sys/health` directly to each running voter Pod using its API address and the cluster's TLS
   settings. A request through a load-balanced Service can reach the same voter more than once.
3. Check the `version` field in every response against the required version, including any build metadata.
   If a voter is unreachable, omits the version or reports a different version, leave the dependent Application
   unsynced and investigate.
4. After every voter reports the required version, sync the dependent Application.
