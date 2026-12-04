---
title: Add Argo CD health checks
description: Let Argo CD wait for an OpenBaoCluster to become available and report failed or uncertain restores.
weight: 15
verifiedBy:
  - config/argocd/kubebao.org/OpenBaoCluster/health.lua
  - config/argocd/kubebao.org/OpenBaoRestore/health.lua
  - test/manifests/argocd
  - api/v1alpha1/openbaocluster_types.go
  - api/v1alpha1/openbaorestore_types.go
  - internal/app/openbaocluster/statusops/condition_builders.go
  - internal/app/openbaocluster/statusops/blocked_policy.go
  - internal/app/openbaocluster/statusops/versioning.go
---

Add the operator's Lua health checks to Argo CD so that an Application reports an `OpenBaoCluster` as Healthy only after
the operator has observed its latest spec, every voter replica is ready, and the cluster runs `spec.version`, and
reports a failed or uncertain `OpenBaoRestore` as Degraded. Argo CD has no built-in health check for the `kubebao.org`
kinds, so without these checks an Application's health says nothing about OpenBao. With them, sync waves and
`argocd app wait --health` can wait for the cluster before they apply resources that depend on it.

The scripts live in the repository under `config/argocd/kubebao.org/`, in the layout Argo CD uses for its built-in
checks, with a test fixture for each health state.

## Add the health checks

You need permission to change the `argocd-cm` ConfigMap in the namespace where Argo CD runs.

1. Add the following keys to `data` in `argocd-cm`, wherever you manage that ConfigMap, such as your Argo CD Helm
   values or a Kustomize patch. The block is a fragment: merge it into the existing ConfigMap, because replacing the
   ConfigMap removes your other Argo CD settings.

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

   The scripts use only Lua's base and table libraries, so they do not need `resource.customizations.useOpenLibs`.

2. Check the health that Argo CD reports. Replace `<application>` with the name of the Application that manages your
   OpenBao resources:

   ```bash
   argocd app get <application>
   ```

   The `OpenBaoCluster` and `OpenBaoRestore` rows show a health status. A row without one means Argo CD did not match
   the key; check that it is `kubebao.org_` followed by the kind.

## OpenBaoCluster health

The check reports the health of the first row that matches:

| Health | When |
| --- | --- |
| `Progressing` | The operator has not reported status, or `status.observedGeneration` is older than `metadata.generation`. |
| `Suspended` | The `Available` condition is `Unknown` with reason `Paused` for the current generation. |
| `Degraded` | The `Degraded` condition is `True` with any reason except `RootTokenStored`, or `status.phase` is `Failed`. |
| `Healthy` | The `Available` condition is `True` for the current generation, `status.phase` is `Running` or `BackingUp`, and `status.currentVersion` equals `spec.version`. |
| `Progressing` | Any other state, such as the `Initializing` and `Upgrading` phases. |

Because generations come first, after you change the spec the cluster reports Progressing until the operator observes
the change, even if the previous status was Degraded. The health message is the `Degraded` condition's message when
the cluster is Degraded, and otherwise the `Available` condition's message, the version the check waits for, or the
phase.

The operator sets `Available` to `Unknown` with reason `Paused` while `spec.paused` is `true`, because it does not
evaluate availability during a pause. A paused cluster keeps its last phase, so a cluster paused after a failed upgrade
reports Suspended, not Degraded. Argo CD does not treat Suspended as Healthy: a sync does not move past the wave that
contains a paused cluster, and `argocd app wait --health` keeps waiting.

Healthy means that every voter replica in `spec.replicas` is Ready, as the `Available` condition reports, and that the
operator has recorded `spec.version` in `status.currentVersion`. A leading `v` on either version does not matter.
After you change `spec.version`, the existing voters stay ready until the upgrade starts, so `Available` alone would
let a later sync wave start before the upgrade. The cluster reports Progressing until the operator records the new
version, and Degraded if the upgrade fails. This is the end state that
[Verify the result](../../operate/upgrades/#verify-the-result) describes for an upgrade.

`OpenBaoSealed` and `RaftMembershipReady` do not affect health. Healthy does not show that clients can reach OpenBao
through your Gateway or Ingress, that people can sign in, or that a backup restores; test those outcomes directly. For
the other conditions the operator reports, see
[OpenBaoCluster status](../../reference/status-and-events/#openbaocluster-status).

When `spec.selfInit.enabled` is not `true`, the operator stores the root token in a Secret and sets `Degraded=True`
with reason `RootTokenStored`. The check treats that reason as a warning: a cluster that is otherwise ready reports
Healthy, and the health message adds the warning after the `Available` message. The operator reports
`RootTokenStored` only when no other degradation applies, so the warning does not hide another problem. To clear it,
[use self-init](../initialize/#use-self-init-for-new-clusters).

## OpenBaoRestore health

| `status.phase` | Health |
| --- | --- |
| `Pending`, `Validating`, `Running`, or not reported | `Progressing` |
| `Completed` | `Healthy` |
| `Failed` | `Degraded` |
| `Unknown` | `Degraded` |

The health message is `status.message`. `Unknown` means the operator submitted the snapshot but cannot confirm that
OpenBao applied it, and it does not retry. Follow
[Recover an uncertain restore](../../operate/restore/recover-uncertain/) before you acknowledge the restore. For the
restore conditions, see [OpenBaoRestore status](../../reference/status-and-events/#openbaorestore-status).

## Wait for OpenBao before dependent resources

Argo CD applies a sync wave only after every resource in the earlier waves is Healthy. Put the `OpenBaoCluster` in an
earlier wave than the resources that need a serving OpenBao, such as External Secrets stores. Add this annotation
fragment to the `OpenBaoCluster` metadata, and leave the dependent resources in the default wave `0` or later:

```yaml
metadata:
  annotations:
    argocd.argoproj.io/sync-wave: "-1"
```

In a pipeline, wait until the Application is Healthy before later steps run. Replace `<application>` with the
Application name and `<seconds>` with the longest time a sync can take:

```bash
argocd app wait <application> --health --timeout <seconds>
```

The command exits with an error if the Application is not Healthy before the timeout. A dependent resource that needs
more than ready replicas, such as a configured auth method or policy, needs its own readiness check.
