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
  - internal/app/openbaocluster/statusops/condition_upgrade.go
  - api/v1alpha1/openbaocluster_upgrade_report.go
  - internal/app/openbaocluster/statusops/voters.go
  - internal/service/workload/serving_voters.go
  - internal/app/openbaocluster/installation_version.go
  - internal/service/upgrade/rolling/workflow_execute.go
  - internal/service/restore/acknowledgement.go
  - internal/service/restore/target.go
  - internal/service/workload/handoff.go
  - internal/service/upgrade/rolling/upgrade_state.go
---

Use these health checks to make Argo CD wait for the requested voters, read replicas, storage and OpenBao version.
A failed or uncertain `OpenBaoRestore` reports Degraded. You can use the checks with sync waves and
`argocd app wait --health`.

The scripts live in the repository under `config/argocd/kubebao.org/`, in the layout Argo CD uses for its built-in
checks, with a test fixture for each health state.

## Add the health checks

You need permission to change the `argocd-cm` ConfigMap in the namespace where Argo CD runs.

If you already use these checks, update the cluster check before you upgrade the operator. Older scripts
can report Healthy while a replica change or a rollout at the same OpenBao version is pending.

1. Add the following keys to `data` in `argocd-cm`, wherever you manage that ConfigMap, such as your Argo CD Helm
   values or a Kustomize patch. Merge this fragment into the existing ConfigMap to preserve your other settings.

   ```yaml
   data:
     resource.customizations.health.kubebao.org_OpenBaoCluster: |
       local function waiting(message)
         return {status = "Progressing", message = message}
       end

       local function message(report, fallback)
         if report and type(report.message) == "string" and report.message ~= "" then
           return report.message
         end
         return fallback
       end

       local function positiveInteger(value)
         return type(value) == "number" and value > 0 and value % 1 == 0
       end

       -- A requested pause takes precedence over the last observation.
       local spec = type(obj.spec) == "table" and obj.spec or {}
       if spec.paused == true then
         return {status = "Suspended", message = "Reconciliation is paused; availability is not being evaluated"}
       end
       local status = obj.status
       if type(status) ~= "table" then
         return waiting("Waiting for the operator to report status")
       end
       local generation = type(obj.metadata) == "table" and obj.metadata.generation
       if not positiveInteger(generation) or status.observedGeneration ~= generation then
         return waiting("Waiting for the operator to observe the latest spec")
       end

       local conditions = {}
       local invalid = false
       for _, c in ipairs(type(status.conditions) == "table" and status.conditions or {}) do
         if type(c) ~= "table" or type(c.type) ~= "string" or conditions[c.type] then
           invalid = true
         else
           conditions[c.type] = c
         end
       end

       -- Even a partial public report rules out the legacy fallback. Older releases
       -- already published reader readiness, serving and Autopilot conditions.
       local legacy = status.voters == nil and status.openbao == nil and status.operations == nil and
         not conditions.VoterTemplateCurrent and not conditions.VoterStorageReady and
         not conditions.ReadReplicaTemplateCurrent and not conditions.ReadReplicasRegistered and
         not conditions.ReadReplicaStorageReady

       local function current(name)
         local c = conditions[name]
         if c and c.observedGeneration == generation then
           return c
         end
       end

       local function ready(name)
         local c = current(name)
         return c and c.status == "True"
       end

       local available = current("Available")
       if legacy and conditions.Available and conditions.Available.observedGeneration == nil then
         available = conditions.Available
       end
       if available and available.status == "Unknown" and available.reason == "Paused" then
         return {status = "Suspended", message = message(available, "Reconciliation is paused")}
       end

       -- Report a confirmed failure even when other observations are missing.
       local degraded = current("Degraded")
       local warning = degraded and degraded.status == "True" and degraded.reason == "RootTokenStored"
       if degraded and degraded.status == "True" and not warning then
         return {status = "Degraded", message = message(degraded, "The operator reported a failure")}
       end
       local intervention = status.breakGlass
       if type(intervention) == "table" and intervention.active == true then
         return {status = "Degraded", message = message(intervention, "Manual intervention is required")}
       end
       if legacy and status.phase == "Failed" then
         return {status = "Degraded", message = "Cluster phase is Failed"}
       end
       if intervention ~= nil and (type(intervention) ~= "table" or
           intervention.active ~= nil and type(intervention.active) ~= "boolean") then
         return waiting("Waiting for the operator to report whether intervention is required")
       end
       local clear = degraded and (degraded.status == "False" or warning)
       local legacyWithoutDegraded = legacy and not conditions.Degraded
       if invalid or not (clear or legacyWithoutDegraded) then
         return waiting("Waiting for the operator to report current cluster health")
       end
       if not available then
         return waiting("Waiting for the operator to observe the latest spec")
       end
       if available.status ~= "True" then
         return waiting(message(available, "Waiting for all serving voters to become ready"))
       end
       if legacy and status.phase ~= "Running" and status.phase ~= "BackingUp" then
         return waiting("Cluster phase is " .. (type(status.phase) == "string" and status.phase or "not reported"))
       end

       -- Preparation can precede a change to the running Pods. Ignore past outcomes.
       local operations = status.operations
       if operations ~= nil and type(operations) ~= "table" then
         return waiting("Waiting for the operator to report current operations")
       end
       local upgrade = operations and operations.upgrade
       local upgrading = current("Upgrading")
       if (upgrade ~= nil and (type(upgrade) ~= "table" or upgrade.active ~= nil)) or
           ((not legacy or conditions.Upgrading) and (not upgrading or upgrading.status ~= "False")) then
         return waiting("Waiting for the upgrade to finish")
       end

       local requested = spec.replicas
       local voters = legacy and status or status.voters
       if not positiveInteger(requested) or type(voters) ~= "table" or voters.readyReplicas ~= requested or
           (not legacy and voters.publishedReplicas ~= nil and voters.publishedReplicas ~= requested) then
         return waiting("Waiting for the requested voter count")
       end

       -- Only legacy status uses the last installed version in place of a Pod observation.
       local desired = spec.version
       local observed = type(status.openbao) == "table" and status.openbao.version
       if legacy then
         observed = status.currentVersion
       end
       if type(desired) ~= "string" or desired == "" then
         return waiting("Waiting for the requested version")
       end
       if type(observed) ~= "string" or observed == "" or
           not (observed == desired or "v" .. observed == desired or observed == "v" .. desired) then
         local detail = "Waiting for the cluster to report version " .. desired
         if type(observed) == "string" and observed ~= "" then
           detail = detail .. (legacy and "; current version is " or ". Observed version is ") .. observed
         end
         return waiting(detail)
       end

       local function checkReaders(count)
         if count == nil or count == 0 then
           return
         end
         local readers = status.readReplicas
         if not positiveInteger(count) or type(readers) ~= "table" or
             (readers.desiredReplicas ~= nil and readers.desiredReplicas ~= count) or
             readers.readyReplicas ~= count or not ready("ReadReplicasReady") then
           return waiting("Waiting for the requested read replicas to become ready")
         end
         if not ready("ReadReplicaStorageReady") then
           return waiting("Waiting for read replica storage to be ready")
         end
         if not ready("ReadServingAvailable") then
           return waiting("Waiting for read replicas to serve traffic")
         end
         if readers.registeredReplicas ~= count or not ready("ReadReplicasRegistered") then
           return waiting("Waiting for the requested read replicas to register with Raft")
         end
         -- Autopilot may be unavailable. A current negative observation still blocks the wave.
         local autopilot = current("ReadReplicasAutopilotHealthy")
         if (autopilot and autopilot.status == "False") or
             (readers.healthyReplicas ~= nil and readers.healthyReplicas ~= count) then
           return waiting("Waiting for Autopilot to report healthy read replicas")
         end
       end

       if not legacy then
         local template = current("VoterTemplateCurrent")
         if template and template.status == "False" and template.reason == "VoterTemplateRetained" then
           local retained = message(template, "The operator has retained voters on an earlier Pod template")
           return {status = "Suspended", message = retained}
         end
         if not template or template.status ~= "True" or voters.updatedReplicas ~= requested then
           return waiting("Waiting for all voters to use the published template")
         end
         if not ready("VoterStorageReady") then
           return waiting("Waiting for voter storage to be ready")
         end
         if spec.readReplicas ~= nil then
           local pending = checkReaders(type(spec.readReplicas) == "table" and spec.readReplicas.replicas)
           if pending then
             return pending
           end
         end
         -- A zero or omitted reader count still needs confirmation that the pool has drained.
         local readerTemplate = current("ReadReplicaTemplateCurrent")
         if not readerTemplate or readerTemplate.status ~= "True" then
           return waiting(message(readerTemplate, "Waiting for read replica changes to finish"))
         end
       end

       local detail = message(available, "Available")
       if warning then
         detail = detail .. ". Warning: " .. message(degraded, "The operator stores the root token in a Secret")
       end
       return {status = "Healthy", message = detail}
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

Argo CD waits for the cluster to match your request. For example, five ready voters can still serve traffic after
you request three. During the reduction, `Available=True` describes the serving voters. Argo CD waits for three
ready voters on the requested Pod template.

| Health | What to check |
| --- | --- |
| `Suspended` | Check `spec.paused` first. The check honors a pause even before the operator observes it. A retained voter template can also suspend a wave. |
| `Degraded` | Read the current `Degraded` condition or the active `status.breakGlass` intervention. The root token warning is an exception. |
| `Progressing` | Wait for the operator to observe the latest generation. Then check the active upgrade, voters, storage and read replicas. |
| `Healthy` | The cluster meets the checks below. A backup can run while the cluster is healthy. |

After a change to the spec, the check ignores earlier failures until `status.observedGeneration` matches
`metadata.generation`. A paused cluster stays suspended. Use a timeout with `argocd app wait --health` so
automation returns control if a wave cannot proceed.

### Check the active voters

- Check that `Available`, `VoterTemplateCurrent` and `VoterStorageReady` are `True` for the current generation.
- Compare `status.voters.readyReplicas` and `status.voters.updatedReplicas` with `spec.replicas`.
  Both counts must match. If the operator reports `status.voters.publishedReplicas`, it must match too.
- Check that `Upgrading=False` and that `status.operations.upgrade.active` is absent.
  Preparation and a pre-upgrade snapshot both count as an active upgrade.
- Compare `status.openbao.version` with `spec.version`. The check ignores a leading `v` on either version.

If the voter Pods report different versions or omit the version label, Argo CD waits. OpenBao writes a plus sign
in build metadata as a hyphen in the Pod label. The operator cannot distinguish that value from a prerelease, so it
omits the observed version in both cases. A recorded `status.currentVersion` or a past upgrade outcome cannot
confirm which version the Pods now run.

A [verified switch to RollingUpdate](../../operate/upgrade-operator/#switch-to-rollingupdate-before-upgrading)
can leave the serving voters on an earlier Pod revision behind a full partition. If the count and version match
but `VoterTemplateCurrent=False` has reason `VoterTemplateRetained`, Argo CD suspends the wave.
Check the [active voters](../../reference/status-and-events/#active-voters) and plan a separate rollout.

### Check the read replicas

Argo CD waits for `ReadReplicaTemplateCurrent=True` at the current generation. A reader can stay Ready
on the previous revision after you edit its template. If you reduce the pool to zero or remove it,
the operator must first confirm that the readers have stopped.

If you request read replicas, compare `status.readReplicas.readyReplicas` and
`status.readReplicas.registeredReplicas` with `spec.readReplicas.replicas`. Both counts must match.
Check that `ReadReplicasReady`, `ReadReplicasRegistered`, `ReadReplicaStorageReady` and `ReadServingAvailable`
are `True` for the current generation. A missing Autopilot observation alone does not block the wave.
An unhealthy result or a reported healthy count that differs from the request keeps the wave at Progressing.

### Interpret warnings and older reports

With manual initialization, the operator can report `Degraded=True` with reason `RootTokenStored`.
Argo CD includes that warning in a Healthy result if all other checks pass. To avoid storing the root token
in a Secret, [use self-init](../initialize/#use-self-init-for-new-clusters).

For an older operator such as 0.7.1, the check uses `status.phase`, `status.readyReplicas` and
`status.currentVersion`. It accepts an `Available` condition without a generation and cannot verify template
adoption or reader convergence. Once the operator reports the new voter, OpenBao, operation or storage fields,
an incomplete report keeps the wave at Progressing.

Test client access, authentication and restore separately. For the other conditions, see
[OpenBaoCluster status](../../reference/status-and-events/#openbaocluster-status).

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
