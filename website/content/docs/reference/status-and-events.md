---
title: Status and events
description: Interpret VoterTemplateCurrent, VoterStorageReady, other conditions, operation checkpoints and Kubernetes events.
weight: 2
verifiedBy:
  - api/v1alpha1/openbaocluster_controller_state.go
  - internal/port/openbao/acme_cache.go
  - internal/port/workload/topology.go
  - internal/service/upgrade/requests.go
  - internal/service/upgrade/outcome.go
  - internal/service/upgrade/rolling/publication.go
  - internal/service/upgrade/rolling/voters.go
  - internal/service/upgrade/rolling/completion.go
  - api/v1alpha1/openbaocluster_status_types.go
  - api/v1alpha1/openbaocluster_upgrade_result.go
  - internal/app/openbaocluster/statusops/voters.go
  - internal/app/openbaocluster/statusops/observe.go
  - internal/app/openbaocluster/statusops/blocked_policy.go
  - internal/app/openbaocluster/statusops/condition_upgrade.go
  - internal/service/workload/data_claims.go
  - internal/app/openbaocluster/storage.go
  - internal/app/openbaocluster/statusops/condition_builders.go
  - internal/service/workload/serving_voters.go
  - internal/service/workload/compute.go
  - internal/app/openbaocluster/statusops/policy_reconciliation.go
  - api/v1alpha1/openbaocluster_types.go
  - api/v1alpha1/openbaorestore_types.go
  - api/v1alpha1/openbaotenant_types.go
  - internal/controller/openbaocluster
  - internal/app/provisioner
  - internal/service/backup
  - internal/service/restore
  - internal/service/upgrade
---

Use status for the latest controller observation and Events for the sequence that led to it. A condition's `reason`
and `message` contain the actionable detail; do not treat the high-level phase as a complete health check.

## Inspect current state

```bash
kubectl -n <namespace> get openbaocluster <name> \
  -o jsonpath='{.status.conditions}' | jq

kubectl -n <namespace> get openbaorestore <name> \
  -o jsonpath='{.status.conditions}' | jq

kubectl -n <namespace> get events --sort-by=.lastTimestamp
```

Use `kubectl describe` on the parent custom resource to see status and recent Events together.

## Workflow checkpoints

| Workflow | Conditions to inspect |
| --- | --- |
| Hardened cluster with External TLS | `Available`, `TLSReady`, `UserAccessBootstrap`, `ProductionReady` |
| Hardened cluster with ACME | `Available`, `ACMEIntegrationReady`, `ACMECacheReady`, `UserAccessBootstrap`, `ProductionReady` |
| Gateway exposure | `GatewayIntegrationReady`; inspect Route parent status for controller detail |
| Strict NetworkPolicy | `APIServerNetworkReady` |
| Scheduled backups | `BackupConfigurationReady`, `BackingUp` |
| File audit storage | Check `AuditFileStorageReady`, `Degraded` and voter readiness. [Verify audit writes](../../configure/storage/#check-audit-writes-before-first-startup) on the active voter. |
| Restore | `RestoreConfigurationReady`, then `RestoreComplete`; `RecoveryReleased` after an uncertain outcome |
| Restore tests | `Passed` in `status.backup.restoreTest.conditions` on the source cluster |
| Approved policy repair | `PolicyReconciliationReady`; inspect warning events when false |

## OpenBaoCluster status

A cluster can serve requests while its voters still use an earlier Pod template. Check the observation,
the running voters and the upgrade separately.

{{< command label="inspect" title="Compare desired and observed state" >}}
kubectl -n <namespace> get openbaocluster <name> -o json | jq '{
  uid: .metadata.uid, requested: .metadata.generation, observed: .status.observedGeneration,
  version: .spec.version, installed: .status.currentVersion, requestedVoters: .spec.replicas, voters: .status.voters,
  openbao: .status.openbao, readers: .status.readReplicas, lastUpgrade: .status.lastUpgrade,
  conditions: [.status.conditions[]? |
    select(.type | IN("Available", "Degraded", "VoterTemplateCurrent", "VoterStorageReady", "Upgrading"))]
}'
{{< /command >}}

1. Compare `status.observedGeneration` with `metadata.generation`. Check the `observedGeneration` on
   each condition you use. If either generation is missing or differs, wait for a current observation.
   Matching generations alone do not prove that the workload has converged.
2. Check `Available` and `Degraded`. During a pause the operator reports both as `Unknown`
   and clears the live voter and reader counts. The previous phase can remain visible.
3. To verify a rollout, check `VoterTemplateCurrent` and `VoterStorageReady`. Compare the ready and
   updated counts with `spec.replicas`. A voter can use the new template before it becomes Ready.
4. If you request read replicas, [check the read pool](../../configure/read-replicas/#read-pool-status)
   separately. Availability describes voters only.

Use `status.phase` for context. Its possible values are `Initializing`, `Running`, `Upgrading`,
`BackingUp` and `Failed`. A phase alone cannot confirm that a rollout has finished.

### Active voters

The following fields describe the active voter pool. They exclude steady read replicas. A missing value
means the operator could not establish that fact. A count of zero means the operator observed zero.

Status describes the last observation. The operator normally schedules the next health check in one minute.
During a rolling upgrade or template rollout, it requests another check in five seconds, even when all voters
are Ready. If the serving StatefulSet still refers to an earlier request under the rolling strategy,
the operator also checks more often for up to one normal interval after `VoterTemplateCurrent` becomes `Unknown`.
If the request has to wait for an upgrade, that interval starts when the upgrade finishes.
Reconciliation can take longer.

For example, an upgrade can commit to five voters before you request a reduction to three.
The operator reports five in `status.voters.publishedReplicas`. The new request sets `spec.replicas` to three. At this point,
`Available=True` means all five voters are Ready.
If two lose readiness, `Available=False` once the Pod and StatefulSet counts agree.
While the counts disagree, `Available` is `Unknown` and `voters.readyReplicas` is absent.

After registration, `status.controllerState.servingVoters` identifies the serving StatefulSet. An empty
`revision` names `<cluster>`. A nonempty revision names `<cluster>-<revision>`. A missing object does
not establish which pool serves. If an earlier operator used BlueGreen,
[verify the switch](../../operate/upgrade-operator/#switch-to-rollingupdate-before-upgrading)
before upgrading the operator. Never edit status to select a pool.

A Ready voter can run an earlier Pod revision. To check adoption, the operator compares the published count,
generation, version, restart annotation, and image with the request. It uses `openbao.org/voter-template-source`
on the StatefulSet to identify the requested image even when verification resolves a tag to a digest.
A digest alone cannot identify the original tag. Do not edit the annotation.

When the operator cannot match the publication to the request, it leaves `voters.updatedReplicas` unset and
reports `VoterTemplateCurrent=Unknown`.

| Field under `status` | What the operator observed |
| --- | --- |
| `voters.publishedReplicas` | Replica count in the serving StatefulSet. Check Raft membership separately. |
| `voters.readyReplicas` | Ready Pods in the serving StatefulSet, confirmed against its current status |
| `voters.updatedReplicas` | Pods on the published revision and OpenBao image. Absent until the publication matches the requested generation and count. |
| `openbao.initialized` | True after confirmed initialization. Before confirmation, false requires every active voter to report that it is uninitialized. |
| `openbao.reportedLeader` | Exactly one active voter reports leadership and every voter reports its role |
| `openbao.sealedReplicas` | The number of sealed voters when all active voters report seal state |
| `openbao.version` | The same unambiguous version appears on every active voter |

OpenBao publishes its reports through Kubernetes service registration. A leader report alone cannot
establish Raft quorum. During an upgrade, `openbao.version` can be absent while the voters run different
versions. It can also be absent when a label cannot distinguish a prerelease from build metadata.
`status.currentVersion` records the installed version that the operator established or last committed.
`spec.version` is the requested version.

### Upgrade attempts

While an attempt runs, `Upgrading` is `True`. Its message names the accepted versions, which can differ from a
newer edit to `spec.version`.

| `Upgrading` message | What to check |
| --- | --- |
| Preparing to upgrade | Compare the accepted version with the request. The operator can still be checking a replacement request or stopping an earlier snapshot. |
| Taking a snapshot | Check the pre-upgrade snapshot Job. The operator waits for the required snapshot before it publishes either pool. |
| Rolling upgrade in progress | Compare the published voter count, Pod revisions and observed OpenBao version with the accepted target. |

The `status.upgrade.currentPartition` field and the `openbao_upgrade_partition` metric report how many
voters remain to be observed Ready on the accepted revision. A leader can remain on the old revision
while lower ordinals update. Check `status.upgrade.completedPods` for the observed ordinals. With
`OnDelete`, the StatefulSet's `currentRevision` can still refer to the old revision after convergence.

`status.lastUpgrade` keeps the last attempt that ended. Its `outcome` is `Succeeded`, `Failed` or `Cancelled`.
Match the cluster UID, the `targetVersion` and `finishedAt` before attributing an outcome to a request. A retry gets
a new `executionID`, so a failed attempt remains visible while the retry runs. A cancelled attempt has no finish time.

`status.upgradeRequests.lastHandledRetry` records the retry value the operator observed, even if it
ignored the request. Check `Upgrading` and the [retry Events](../../operate/upgrades/#recover-a-held-rolling-failure)
to confirm that a new attempt started.

An absent `lastUpgrade` means that no attempt with a known identity has ended. It does not prove that the
cluster is idle. Use the documented checks for the operation you want to perform. For backups, inspect `status.backup.latestSnapshot` and compare the snapshot with
the restore test recorded under `status.backup.restoreTest`. A successful backup does not prove a restore.

### Service and integration conditions

| Type | Signal |
| --- | --- |
| `Available` | All voters in the serving StatefulSet are Ready. Unknown if Health cannot verify the pool or the count. |
| `VoterTemplateCurrent` | All requested voters use the published Pod template. Unknown while publication or adoption cannot be verified. |
| `TLSReady` | TLS assets required by the selected mode |
| `ACMEIntegrationReady` | Operator-known ACME reachability and Gateway prerequisites |
| `ACMECacheReady` | Shared ACME cache readiness when configured or when multiple voters or any readers can serve challenges |
| `GatewayIntegrationReady` | Referenced Gateway, GatewayClass, listener, and managed Route attachment |
| `IngressIntegrationReady` | Managed Ingress prerequisites and load-balancer progress |
| `APIServerNetworkReady` | Kubernetes API egress configuration in standard NetworkPolicies and the optional Cilium policy; does not probe live connectivity |
| `AuditFileStorageReady` | The shared audit PVC and workload mount are ready. Verify write access and log delivery separately. |

### Security and production conditions

| Type | Signal |
| --- | --- |
| `ProductionReady` | Operator-known Hardened posture checks; not API stability or project support |
| `UserAccessBootstrap` | Heuristic recognition of a human login bootstrap path; not proof that login works |
| `CloudUnsealIdentityReady` | Operator-known cloud KMS identity prerequisites |
| `EtcdEncryptionWarning` | The operator cannot verify Kubernetes etcd encryption |
| `SecurityRisk` | Development or otherwise relaxed security controls |
| `NodeSecurityCapabilityMismatch` | Requested workload hardening is unavailable on the node platform |

### Operation and storage conditions

| Type | Signal |
| --- | --- |
| `Upgrading` | Upgrade orchestration is active, idle, or failed |
| `BackingUp` | Backup orchestration is active or idle |
| `BackupConfigurationReady` | Operator-known backup authentication, storage, identity, and egress prerequisites |
| `StorageConfigured` | Voter claims use a consistent StorageClass selection |
| `VoterStorageReady` | Every requested voter has a bound data claim at the requested size with no expansion or filesystem restart pending |
| `ReadReplicaStorageConfigured` | Read-replica claims use a consistent StorageClass selection |
| `ReadReplicaStorageReady` | All requested readers meet the same claim checks as voters |
| `ReadReplicasReady` | Desired read-replica Pods are Ready |
| `ReadReplicaTemplateCurrent` | All requested readers run the current Pod template. After removal, `True` with reason `ReadReplicasDisabled` confirms that the pool has drained |
| `ReadServingAvailable` | An observed read replica can serve reads for the validated OpenBao version |
| `ReadReplicasRegistered` | Raft identifies every requested reader as a non-voter |
| `RaftMembershipReady` | The same registration check for existing clients. True when no read replicas are requested. |
| `ReadReplicasAutopilotHealthy` | Autopilot reports healthy read-replica peers |
| `Degraded` | A workload, operation, or configuration problem needs attention |

### Observed OpenBao conditions

| Type | Signal |
| --- | --- |
| `OpenBaoInitialized` | Initialization label on voter Pod 0 |
| `OpenBaoSealed` | Seal label on voter Pod 0 |
| `OpenBaoLeader` | Leader discovery from service-registration labels |

These conditions use registration labels. For a count across the voter pool, use `status.openbao.sealedReplicas`.

## Policy reconciliation status

`PolicyReconciliationReady` is present only when `spec.reconcilePolicies` is enabled. It is `True` after the current
runtime bundle is verified, `False` while pending or failing, and `Unknown` when reconciliation is paused or blocked by
the security profile. Policy failures also contribute to `Degraded`.

| Field under `status.workload` | Meaning |
| --- | --- |
| `policyReconciliation.revisions` | Policy name to verified content digest; an empty value means missing or changed contents awaiting repair; an absent key means unobserved |
| `policyReconciliation.attemptedRevision` | Runtime bundle used for the latest attempt and its retry schedule |
| `policyReconciliation.lastVerified` | Time of the last successful complete verification |
| `policyReconciliation.retryAfter` | Earliest retry for the same attempted runtime bundle after a failure |
| `policyReconciliation.lastError` | Policy failure, independent of `status.workload.lastError` |
| `policyRevision` | Last completely verified runtime bundle; informational and not an operation gate |

Failed policy reads preserve previous observations. See [operation gating](/contribute/architecture/operations/#check-policy-readiness-per-operation)
for how backup and upgrade use them, and [policy enrollment](../../operate/operator-policies/) for administrator actions.

## OpenBaoRestore status

`status.phase` moves through `Pending`, `Validating`, and `Running`, then ends `Completed`, `Failed`, or `Unknown`.
`Unknown` means the snapshot was submitted but its application is not confirmed; see
[Recover an uncertain restore](../../operate/restore/recover-uncertain/).

| Type | Signal |
| --- | --- |
| `RestoreConfigurationReady` | Operator-known authentication, storage, identity, and egress prerequisites |
| `RestoreComplete` | Terminal restore result |
| `OperationLockOverride` | A forced disaster-recovery restore cleared another operation lock |
| `RecoveryReleased` | Whether management was handed back after an uncertain outcome; the reason names the current step |

`AmbientIdentityAssumed` means the operator identified a provider default chain. It does not prove that the cloud-side
role, service account, or permission binding works.

## OpenBaoTenant status

Require `status.provisioned: true` and `Provisioned=True` for the current generation. When provisioning is blocked or
fails, the condition is false with a specific reason and `status.lastError` retains the failure summary for
compatibility.

## Kubernetes Events

The operator emits these lifecycle reasons on parent resources. `Normal` records progress or accepted input;
`Warning` records failure, contention, a safety override, or another state that needs attention.

| Workflow | Event reasons |
| --- | --- |
| Cluster safety and storage | `ProfileNotSet`, `DevelopmentProfile`, `UnsafeAdmissionDisabled`, `AmbientUnsealIdentity`, `StaticUnsealInUse`, `RootTokenStored`, image-verification reasons, `PVCResize`, `PVCResizeLeaderStepDown`, `PVCResizePodRestart` |
| Initialization | `InitStarted`, `InitCompleted`, `InitFailed` |
| Policy repair | `PolicyReconciliationFailed` |
| Tenant Secret RBAC | `TenantSecretRBACSynchronized` |
| Upgrade | `UpgradeStarted`, `PreUpgradeSnapshotJobCreated`, `PreUpgradeSnapshotCompleted`, `PreUpgradeSnapshotFailed`, `RollingRetryRequested`, `RollingRetryAccepted`, `UpgradeComplete`, `UpgradeFailed`, `OperationLockBlocked` |
| Backup | `BackupManualTriggerAccepted`, `BackupSkipped`, `BackupStarted`, `BackupIdentityConfiguration`, `BackupJobCreated`, `BackupCompleted`, `BackupFailed`, `OperationLockBlocked` |
| Restore | `RestoreValidationStarted`, `RestoreStarted`, `RestoreIdentityConfiguration`, `RestoreJobCreated`, `RestoreCompleted`, `RestoreFailed`, `OperationLockBlocked`, `OperationLockLost`, `OperationLockOverride` |
| Tenant provisioning | `TenantProvisioned`, `TenantRBACCleaned`, `TenantProvisioningBlocked`, `TenantProvisioningFailed` |

`PVCResizePodRestart` means the Kubernetes API accepted a request to delete the Pod for a filesystem resize.
The replacement has a new UID. Check its readiness and the claim's `FileSystemResizePending` condition
separately. The operator skips this Event if the Pod was already absent.

`TenantRBACCleaned` confirms that tenant RBAC and the operator-managed `ResourceQuota` and `LimitRange` were removed.
Pod Security labels are intentionally outside that event's cleanup contract.

Controllers also write structured audit records to their logs for security-sensitive and lifecycle actions. Condition
types are API surface. Reason, Event, and audit-event values can expand as the controller gains new failure modes.
