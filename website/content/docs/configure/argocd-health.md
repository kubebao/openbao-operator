---
title: Add Argo CD health checks
description: Wait for the requested voters, template and OpenBao version before Argo CD starts the next sync wave.
weight: 15
verifiedBy:
  - config/argocd/kubebao.org/OpenBaoCluster/health.lua
  - config/argocd/kubebao.org/OpenBaoRestore/health.lua
  - test/manifests/argocd
  - api/v1alpha1/openbaocluster_types.go
  - api/v1alpha1/openbaorestore_types.go
  - internal/app/openbaocluster/statusops/condition_builders.go
  - internal/app/openbaocluster/statusops/blocked_policy.go
  - internal/app/openbaocluster/statusops/voters.go
  - internal/service/workload/serving_voters.go
  - internal/app/openbaocluster/installation_version.go
  - internal/service/upgrade/commit.go
  - internal/service/restore/acknowledgement.go
  - internal/service/restore/target.go
  - internal/service/upgrade/bluegreen_target.go
  - internal/service/upgrade/rolling/upgrade_state.go
---

Use these health checks to make Argo CD wait for the requested voter count, Pod template and OpenBao version.
A failed or uncertain `OpenBaoRestore` reports Degraded. You can use the checks with sync waves and
`argocd app wait --health`.

The scripts live in the repository under `config/argocd/kubebao.org/`, in the layout Argo CD uses for its built-in
checks, with a test fixture for each health state.

## Add the health checks

You need permission to change the `argocd-cm` ConfigMap in the namespace where Argo CD runs.

If you already use these checks, update the cluster check before you upgrade the operator. Older scripts
can report Healthy while a replica change or a rollout at the same OpenBao version is pending.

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
       if generation == 0 or obj.status.observedGeneration ~= generation then
         hs.status = "Progressing"
         hs.message = "Waiting for the operator to observe the latest spec"
         return hs
       end

       local conditions = {}
       for _, condition in ipairs(obj.status.conditions or {}) do
         conditions[condition.type] = condition
       end

       local available = conditions.Available
       local template = conditions.VoterTemplateCurrent
       local voters = obj.status.voters
       local legacy = voters == nil and obj.status.openbao == nil and template == nil
       local availableCurrent = available ~= nil and
         (available.observedGeneration == generation or (legacy and available.observedGeneration == nil))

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
         -- Availability covers the serving pool. A sync wave must also wait for the requested voters.
         local requested = obj.spec.replicas
         local count = obj.status.readyReplicas
         if not legacy then
           count = voters and voters.readyReplicas
         end
         if not requested or requested < 1 or count ~= requested then
           hs.status = "Progressing"
           hs.message = "Waiting for the requested voter count"
           return hs
         end
         if template and template.observedGeneration == generation and
             template.status == "False" and template.reason == "VoterTemplateRetained" then
           hs.status = "Suspended"
           hs.message = template.message or "The operator has retained voters on an earlier Pod template"
           return hs
         end
         if not legacy and (not template or template.observedGeneration ~= generation or
             template.status ~= "True" or voters.updatedReplicas ~= requested) then
           hs.status = "Progressing"
           hs.message = "Waiting for all voters to use the published template"
           return hs
         end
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
| `Progressing` | The operator has not reported status, or `status.observedGeneration` is missing or differs from `metadata.generation`. |
| `Suspended` | The `Available` condition is `Unknown` with reason `Paused` for the current generation. |
| `Degraded` | The `Degraded` condition is `True` with any reason except `RootTokenStored`, or `status.phase` is `Failed`. |
| `Suspended` | The cluster is available at the requested count and version, but the operator retains an earlier voter template. |
| `Healthy` | The phase is `Running` or `BackingUp`, the serving pool is available, and the voter count, template and version checks below pass. |
| `Progressing` | Any other state, such as the `Initializing` and `Upgrading` phases. |

After a spec change, Argo CD reports Progressing until the operator observes the change, even if the
previous status was Degraded.

The operator sets `Available` to `Unknown` with reason `Paused` while `spec.paused` is `true`, because it does not
evaluate availability during a pause. A paused cluster keeps its last phase, so a cluster paused after a failed upgrade
reports Suspended. A sync stops at a wave that contains a suspended cluster.

After a blue-green promotion, the upgrade can succeed while the new voters still use the template that
joined them to the cluster. The operator can publish the steady-state template without replacing those
voters. In that case, `VoterTemplateCurrent=False` has reason `VoterTemplateRetained`. Argo CD reports
Suspended because the operator does not automatically replace these Pods. A later template edit can also
leave voters on an earlier revision.

Check the [active voters](../../reference/status-and-events/#active-voters) and the upgrade outcome.
If the next wave requires every voter to use the published template, plan a separate rollout.
Use a timeout with `argocd app wait --health` so automation returns control during a hold.

To report Healthy, the check requires all of the following.

- `Available=True` and `VoterTemplateCurrent=True` both refer to the current generation.
- `status.voters.readyReplicas` and `status.voters.updatedReplicas` both equal `spec.replicas`.
- `status.currentVersion` matches `spec.version`. The check ignores a leading `v` on either version.

For example, five voters can stay ready after you request three. `Available=True` describes those five voters.
Argo CD waits for three ready voters on the requested template.

Older operators that report none of `status.voters`, `status.openbao` and `VoterTemplateCurrent` can only
confirm the ready count through `status.readyReplicas`. For these clusters, the check accepts an `Available`
condition without its own generation and cannot confirm template adoption. Once any of the three signals
appears, incomplete voter status keeps the check at Progressing.

If you omit `spec.image`, the operator uses `spec.version` as the image tag, including any leading `v`.
Use the tag published by your registry. For example, the official OpenBao image for release `v2.7.3` uses the
tag `2.7.3`.

After you change `spec.version`, the existing voters stay ready until the upgrade starts, so `Available` alone would
let a later sync wave start before the upgrade. The cluster reports Progressing until the operator records the new
version, and Degraded if the upgrade fails. This is the end state that
[Verify the result](../../operate/upgrades/#verify-the-result) describes for an upgrade.

Build metadata, such as `+build.1`, must match too. OpenBao replaces `+` with `-` in the `openbao-version` Pod label.
A new cluster that requests `2.7.3+build.1` can initially report `2.7.3-build.1` in `status.currentVersion`.
Argo CD reports Progressing because that value can also identify a prerelease.

After a successful upgrade, the operator records the target version in `status.currentVersion`.
The health check compares the requested version with this recorded version, even when the blue-green phase is
already `Idle`.

`OpenBaoSealed` and `RaftMembershipReady` do not affect health. Healthy does not show that clients can reach OpenBao
through your Gateway or Ingress, that people can sign in, or that a backup restores. Test those outcomes directly. For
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

The health message is `status.message`. `Unknown` means the operator cannot confirm whether it submitted the
snapshot, or cannot confirm that OpenBao applied a submitted snapshot, and it does not retry. On an existing cluster,
the operator can confirm only that OpenBao accepted the snapshot, so a restore into an existing cluster that submits its
snapshot ends `Unknown`. Follow [Recover an uncertain restore](../../operate/restore/recover-uncertain/) before you
acknowledge the restore.

A restore into an existing cluster stays `Unknown` after `Resume` or `Abandon`, so Argo CD still reports it Degraded
after management resumes. A retained fresh target whose snapshot application the operator confirmed becomes `Completed`
after `Resume`, and Argo CD then reports it Healthy. To see whether
recovery was released, read `status.message` and the `RecoveryReleased` condition, which is `True` with reason
`Resumed` or `Abandoned` once management is handed back; see
[Monitor recovery](../../operate/restore/recover-uncertain/#monitor-recovery). For the other restore conditions, see
[OpenBaoRestore status](../../reference/status-and-events/#openbaorestore-status).

## Wait for OpenBao before dependent resources

Argo CD applies a sync wave only after every resource in the earlier waves is Healthy. When one Application manages
OpenBao and the resources that use it, put the `OpenBaoCluster` in a wave after its prerequisites and before the
resources that need a serving OpenBao:

| Wave | Resources |
| --- | --- |
| `0` | Prerequisites: the operator's CRDs, the operator, and tenant prerequisites such as the `OpenBaoTenant`. |
| `1` | The `OpenBaoCluster`. |
| `2` | Resources that need a serving OpenBao, such as External Secrets stores. |

The cluster cannot become Healthy until its CRD exists and the operator runs, so a cluster in an earlier wave than its
prerequisites stalls the first sync. Resources without the annotation are in wave `0`. For the tenant, see
[Apply tenant and cluster together](../../get-started/onboard-namespace/#apply-tenant-and-cluster-together).

1. Add this annotation fragment to the `OpenBaoCluster` metadata:

   ```yaml
   metadata:
     annotations:
       argocd.argoproj.io/sync-wave: "1"
   ```

2. Add this annotation fragment to the metadata of each resource that needs a serving OpenBao:

   ```yaml
   metadata:
     annotations:
       argocd.argoproj.io/sync-wave: "2"
   ```

In a pipeline, sync the revision the pipeline pushed, then wait until the Application is both synced and Healthy
before later steps run. Replace `<application>` with the Application name, `<revision>` with the Git revision to
deploy, such as a commit SHA, and `<seconds>` with the longest time each command can wait:

```bash
argocd app sync <application> --revision <revision> --timeout <seconds>
argocd app wait <application> --sync --health --timeout <seconds>
```

`--health` alone is not enough: until Argo CD applies the new revision, the Application can still report Healthy for
the previous deployment, so the wait returns before the change lands. `--sync` also waits until the live resources
match the revision. For an Application with automated sync, omit `--revision`: Argo CD refuses a revision other than
the Application's target revision while automated sync is enabled.

`argocd app wait` exits with an error if the Application is not synced and Healthy before the timeout. A dependent
resource that needs more than ready replicas, such as a configured auth method or policy, needs its own readiness
check.
