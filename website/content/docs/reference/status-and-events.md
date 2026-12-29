---
title: Status and events
description: Condition types, phases, Kubernetes Events, and audit-log signals exposed by the operator.
weight: 2
verifiedBy:
  - api/v1alpha1/openbaocluster_status_types.go
  - api/v1alpha1/openbaocluster_upgrade_report.go
  - internal/app/openbaocluster/statusops/voters.go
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
| File audit storage | `AuditFileStorageReady`; inspect `Degraded` when recreation is required |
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
  openbao: .status.openbao, upgrade: .status.operations.upgrade,
  conditions: [.status.conditions[]? |
    select(.type == "Available" or .type == "VoterTemplateCurrent" or .type == "Degraded")]
}'
{{< /command >}}

1. Compare `status.observedGeneration` with `metadata.generation`. Check the `observedGeneration` on
   each condition you use. If either generation is missing or differs, wait for a current observation.
   Matching generations alone do not prove that the workload has converged.
2. Check `Available` and `Degraded`. Use `status.phase` for context. Its possible values are
   `Initializing`, `Running`, `Upgrading`, `BackingUp` and `Failed`.
3. To verify a rollout, check `VoterTemplateCurrent` and compare the ready and updated counts with
   `spec.replicas`. A voter can use the new template before it becomes Ready.

### Active voters

The following fields describe the active voter pool. They exclude steady read replicas. A missing value
means the operator could not establish that fact. A count of zero means the operator observed zero.

Status describes the last observation. The operator normally schedules the next health check in one minute.
During a rolling upgrade or template rollout, it requests another check in five seconds, even when all voters
are Ready. If the serving StatefulSet still refers to an earlier request under the rolling strategy,
the operator also checks more often for up to one normal interval after `VoterTemplateCurrent` becomes `Unknown`.
If the request has to wait for an upgrade, that interval starts when the upgrade finishes.
Reconciliation can take longer. A deliberate hold after promotion does not trigger faster checks.

For example, if you request three voters while five still serve, `Available=True` means all five are Ready.
If two lose readiness, `Available=False` once the Pod and StatefulSet counts agree.
While the counts disagree, `Available` is `Unknown` and `voters.readyReplicas` is absent.

During a blue-green upgrade, Health checks Blue until promotion enters cleanup. It then checks Green.
A candidate pool cannot make the serving pool available. A replacement in the same pool still counts
toward readiness when its Pod revision differs from the original revision.

Health checks the published restart annotation and OpenBao image before reporting template adoption.
For example, the voter template can keep an earlier restart time while the read replicas restart.
Health leaves `voters.updatedReplicas` unset and reports `VoterTemplateCurrent=Unknown` when it
cannot match the publication to the request. Immediately after Green starts serving, wait for the
operator to publish the normal voter configuration. The operator records the image reference in
`openbao.org/voter-template-source` on the StatefulSet. Adding this annotation alone does not restart Pods.

A blue-green cluster can retain a digest without a record of the tag that produced it. This can
happen on older StatefulSets or after a change from a tag to a digest and back. Repeated reconciliation
of the digest cannot confirm the tag. Adoption stays unknown until the operator publishes the requested
reference or you request the same verified digest. Check the image before changing the request.
Do not edit the annotation.

After promotion, the operator can keep the running voters on the earlier revision. In this case,
`VoterTemplateCurrent=False` with reason `VoterTemplateRetained` means that automatic replacement
is on hold. The upgrade can have succeeded even though the voters still use the earlier template.

| Field under `status` | What the operator observed |
| --- | --- |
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

Read `status.operations.upgrade` for both RollingUpdate and BlueGreen. Match the cluster UID and the
full `executionID` before attributing an outcome to a request. The accepted `targetVersion` can differ
from a newer edit to `spec.version`.

- `active` identifies an attempt in progress. Its `stage` describes the last observed step. For BlueGreen,
  `Syncing` can include unfinished checks. Only `AwaitingPromotion` indicates that the operator is waiting
  for [manual promotion](../../operate/upgrades/#control-a-blue-green-promotion).
- `last` retains one confirmed outcome. A retry gets a new ID, so a failed attempt can appear under
  `last` while the retry is active. The possible outcomes are `Succeeded`, `Failed`, `RolledBack` and
  `Cancelled`. An outcome describes that attempt only. Check current health separately.

For BlueGreen, `RolledBack` also covers a discarded candidate that never became a voter.
After cleanup, the operator clears the rollback timer, reason, and retry count in `status.blueGreen`.
Use `last.executionID` and `last.outcome` to check the completed attempt. If `Upgrading=False` has reason
`UpgradeRolledBack`, the operator waits for [a retry or a new target](../../operate/upgrades/#retry-a-blue-green-upgrade-after-rollback).

The BlueGreen upgrade counters track recorded phase changes. A rollback counts as one failure when
recovery starts. A successful promotion can finish after the operator restores the read replicas.
The operator records `openbao_upgrade_duration_seconds` only when it knows both timestamps for the
same execution. Its version labels identify the accepted upgrade, even if you edit the request again.

An older checkpoint or a preparatory snapshot can lack an execution identity or a confirmed target.
An absent report does not prove that the cluster is idle. Use the documented checks for the operation
you want to perform. For backups, inspect `status.backup.latestSnapshot` and compare the snapshot with
the restore test recorded under `status.backup.restoreTest`. A successful backup does not prove a restore.

### Service and integration conditions

| Type | Signal |
| --- | --- |
| `Available` | All voters in the serving StatefulSet are Ready. Unknown if Health cannot verify the pool or the count. |
| `VoterTemplateCurrent` | All requested voters use the published Pod template. Unknown while publication or adoption cannot be verified. |
| `TLSReady` | TLS assets required by the selected mode |
| `ACMEIntegrationReady` | Operator-known ACME reachability and Gateway prerequisites |
| `ACMECacheReady` | Shared ACME state for HA or blue-green topologies |
| `GatewayIntegrationReady` | Referenced Gateway, GatewayClass, listener, and managed Route attachment |
| `IngressIntegrationReady` | Managed Ingress prerequisites and load-balancer progress |
| `APIServerNetworkReady` | Kubernetes API egress configuration in standard NetworkPolicies and the optional Cilium policy; does not probe live connectivity |
| `AuditFileStorageReady` | Shared audit PVC readiness and workload mount adoption |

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
| `StorageConfigured` | A consistent voter StorageClass is configured or resolved; not proof that a resize completed |
| `ReadReplicaStorageConfigured` | Equivalent storage selection for the read-replica pool |
| `ReadReplicasReady` | Desired read-replica Pods are Ready |
| `ReadServingAvailable` | An observed read replica can serve reads for the validated OpenBao version |
| `ReadReplicasRegistered` | The observed non-voter count matches the requested steady read pool size |
| `RaftMembershipReady` | The same registration check for existing clients. True when no read replicas are requested. |
| `ReadReplicasAutopilotHealthy` | Autopilot reports healthy read-replica peers |
| `Degraded` | A workload, operation, configuration, or break-glass problem needs attention |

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
| Upgrade | `UpgradeStarted`, `PreUpgradeSnapshotJobCreated`, `PreUpgradeSnapshotCompleted`, `PreUpgradeSnapshotFailed`, `RollingRetryRequested`, `RollingRetryAccepted`, `BlueGreenHoldEntered`, `BlueGreenPromotionApproved`, `UpgradeComplete`, `UpgradeFailed`, `RollbackStarted`, `BreakGlassEntered`, `BreakGlassAcknowledged`, `OperationLockBlocked` |
| Backup | `BackupManualTriggerAccepted`, `BackupSkipped`, `BackupStarted`, `BackupIdentityConfiguration`, `BackupJobCreated`, `BackupCompleted`, `BackupFailed`, `OperationLockBlocked` |
| Restore | `RestoreValidationStarted`, `RestoreStarted`, `RestoreIdentityConfiguration`, `RestoreJobCreated`, `RestoreCompleted`, `RestoreFailed`, `OperationLockBlocked`, `OperationLockLost`, `OperationLockOverride` |
| Tenant provisioning | `TenantProvisioned`, `TenantRBACCleaned`, `TenantProvisioningBlocked`, `TenantProvisioningFailed` |

`TenantRBACCleaned` confirms that tenant RBAC and the operator-managed `ResourceQuota` and `LimitRange` were removed.
Pod Security labels are intentionally outside that event's cleanup contract.

Controllers also write structured audit records to their logs for security-sensitive and lifecycle actions. Condition
types are API surface. Reason, Event, and audit-event values can expand as the controller gains new failure modes.
