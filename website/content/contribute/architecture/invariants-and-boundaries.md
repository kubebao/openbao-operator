---
title: Invariants and boundaries
description: The safety properties, package layers, controller split, and status ownership model of OpenBao Operator.
weight: 1
verifiedBy:
  - .agents/rules/architecture.md
  - .ast-grep/policy/architecture-boundaries.yml
  - internal/controller/openbaocluster/split_reconcilers.go
  - internal/controller/openbaocluster/split_reconcilers_test.go
  - internal/controller/openbaocluster/reconcile_integration_test.go
  - internal/controller/openbaocluster/security_events.go
  - internal/app/openbaocluster/adminopsstatus/mutate.go
  - internal/app/openbaocluster/applications.go
  - internal/app/openbaocluster/applications_test.go
  - internal/app/openbaocluster/patch.go
  - internal/app/openbaocluster/patch_test.go
  - internal/platform/statusapply/openbaocluster_mutate_apply.go
  - internal/platform/statusapply/openbaocluster_operationlock.go
  - internal/platform/statusapply/openbaocluster_test.go
  - internal/service/backup/manager_effects.go
  - internal/service/backup/manager_status.go
  - internal/service/upgrade/acknowledgements.go
  - internal/service/upgrade/rolling/checkpoint_integration_test.go
  - internal/service/upgrade/rolling/failure.go
  - internal/service/upgrade/rolling/lifecycle.go
  - internal/service/upgrade/rolling/retry.go
  - test/integration/adminops_acknowledgements_test.go
  - test/integration/adminops_upgrade_requests_test.go
  - test/integration/backup_history_test.go
  - test/integration/cluster_status_identity_test.go
---

The operator is a lifecycle supervisor for operator-owned `OpenBaoCluster` resources. It is not an import layer for
arbitrary unmanaged OpenBao clusters.

## Preserve these invariants

| Area | Invariant |
| --- | --- |
| Identity | Provisioner and controller identities remain separate. Tenant access is explicitly provisioned, and Secret read or write access is derived from named resources rather than wildcard enumeration. |
| Ownership | The operator owns generated configuration, identity, networking, and workload resources. Users change the custom resource or use a documented maintenance path instead of editing generated objects. |
| Production posture | The Hardened profile requires self-initialization, trusted TLS, and a non-static unseal path. `OperatorManaged` TLS is not a Hardened production trust model. |
| Guardrails | Request-time authorization belongs to admission. Reconciliation rechecks the subset that must remain visible at runtime. Sensitive reconciliation pauses when required admission dependencies are unavailable. |
| Integrations | Gateway, ACME, audit storage, Kubernetes API, backup, and restore dependencies surface through explicit status and readiness contracts. The surrounding platform still owns the external systems. |
| Lifecycle | A new cluster starts with one pod. Restore remains an explicit destructive request. Backup, restore, and upgrade do not overlap on the same cluster. |
| Data consistency | OpenBao remains the source of truth for Raft snapshots, membership, and data consistency. The operator coordinates those operations instead of reimplementing the data plane. |
| Optional modules | Core APIs live in `kubebao.org`. Optional modules use separate API groups, may depend on stable core contracts, and must not become prerequisites of the core build or runtime. |

`internal/platform/hardenedcontract` assigns stable rule IDs and enforcement ownership to Hardened guardrails. Moving a
rule between admission and runtime enforcement is a contract change and requires the catalog, policy, runtime, and
agreement tests to change together.

## Follow the layer direction

| Layer | Packages | Responsibility |
| --- | --- | --- |
| L0 | `api/v1alpha1` | Declarative API data and validation markers |
| L1 | `cmd/*` | Process startup and dependency construction; shared startup helpers live in `internal/platform/entrypoint` |
| L2 | `internal/controller/*` | Fetch, observe, delegate, patch, and requeue |
| L3 | `internal/app/*` | Coordinate domain workflows and phase ordering |
| L4 | `internal/service/*` | Own domain behavior such as workload, backup, restore, and upgrade |
| L5 | `internal/port/*` | Stable interfaces and neutral contract types |
| L6 | `internal/adapter/*` | Implement integrations and ports |
| L7 | `internal/platform/*` | Cross-cutting reconciliation, status, security, logging, and ownership utilities |

Dependencies point inward through the declared seams:

- controllers normally call app facades and platform utilities;
- app packages call services, ports, and platform utilities, but not adapters;
- services may call ports, adapters, and platform utilities, but never controllers;
- adapters may call ports and platform utilities, but never services or controllers;
- ports never import adapters.

`.ast-grep/policy/architecture-boundaries.yml` declares the package allowlists, and `make lint-ast` enforces the rules
generated from it. A new import across these boundaries requires an explicit
architecture decision, not only a compiling build.

## Keep controller work separated

| Controller path | Owns | Reason for the split |
| --- | --- | --- |
| `OpenBaoCluster` workload | Certificates, infrastructure, storage, initialization, Autopilot follow-up, and workload-side status | High-churn repair must continue while administrative work is waiting. |
| `OpenBaoCluster` AdminOps | Backup and upgrade orchestration | Long-running workflows need their own retry and status model. |
| `OpenBaoCluster` status | Observation, conditions, finalizer, and cluster deletion | Status aggregation and deletion must not be coupled to workload mutation. |
| `OpenBaoRestore` | Validation and destructive restore workflow | Restore has its own request, status, finalizer, and operation-lock lifecycle. |
| `OpenBaoTenant` provisioner | Tenant onboarding and namespace-scoped guardrails | Privileged namespace setup is a Day 0 responsibility, not a workload side effect. |
| Tenant Secret RBAC | Secret allowlists in each tenant Role | Secret references change with cluster specs, not with tenant onboarding. |
| Restore metrics | Restore state metrics for the target cluster | Metric refresh must not add work to the restore polling loop. |

Each controller delegates to its matching `internal/app` package. Application code sequences domain services; services
own their write surfaces. Controllers must not accumulate broad business orchestration.

## Treat status as owned planes

Each writer updates only its part of `OpenBaoCluster` status. Status, Workload, and AdminOps use separate server-side
apply field managers. The operation lock uses an optimistic merge patch.

| Plane | Owns |
| --- | --- |
| Observed status | Phase, leader, replicas, current version, observed generation, and conditions |
| Workload status | Initialization, self-initialization, and workload progress |
| AdminOps status | Backup, restore, upgrade, accepted upgrade strategy, blue-green, requests, break-glass, and AdminOps state |
| Operation lock | `status.operationLock` only |

Status and Workload include the observed `metadata.resourceVersion` in the apply request. After a version conflict,
they read directly from the API server. A different UID stops the write. A change to the spec invalidates progress
computed from the previous generation. Workload can still record newly confirmed initialization or self-initialization
for the same UID. In that case, it preserves the live workload progress. The initial write, version conflicts and
temporary read failures share a limit of five attempts. If two passes confirm initialization, the retry keeps
the first recorded initialization mode and the latest workload progress. Enabling self-init after standard
initialization can produce an inert ConfigMap without changing how the cluster was initialized.

Status checks the resource version when it updates finalizers or warning timestamps. After a timestamp conflict,
Status checks the UID and generation and recalculates which warnings are due. It records the timestamps before
emitting the events. If the controller stops between these steps, the event can be missed for one warning interval.
If the API server rejects the timestamps because the annotations exceed the size limit, Status checks the cluster
again and queues any warnings still due. These warnings can repeat until the timestamps fit.

AdminOps reads the cluster before each status write, including retries. It checks the UID and uses the resource
version from that read. By default, AdminOps applies its complete status plane. Omitting a field owned by the
same field manager can clear it. AdminOps checks the UID again before copying the result back to the caller.
If the cluster was replaced after a successful write, the caller gets an error and keeps its original observation.

Before recording rolling upgrade progress, failure or completion, AdminOps compares the live `status.upgrade`
checkpoint with the one it observed. An older pass cannot restore a retired checkpoint or undo a partition change
within the same execution. An ordinary progress write can accept an identical result that another pass saved.

During rolling execution or lock contention on an active upgrade, the failure reporter updates metrics
and emits a warning event and an audit record for the first failure. An acknowledged write is sufficient
even if the next read fails. If the write response is lost, the reporter checks the cluster UID and the
full failure checkpoint in a fresh read. It skips the report if it cannot confirm the write.

Resume validation can record a timeout directly in status without these reports. While waiting for a retry,
the controller sets the status gauge to Failed. It does not repeat warnings, audit records or counter
increments. A restart before reporting can therefore leave a failure visible only in status and the gauge.

Rolling retries and checkpoint retirement use an optimistic merge patch limited to `status.upgrade` and
`status.upgradeRequests.lastHandledRetry`. Omitting fields from a server-side apply can leave values owned by
another writer. A retry records the new execution ID and the request receipt in the same write that clears the
failure and the last step-down time. If a retry authorizes cleanup of a legacy attempt, AdminOps records the
receipt when it removes the checkpoint.

Backup initializes status only if it is still absent. Before it records a Job result or an image verification
failure, it compares the live attempt receipt, schedule and backup history with the values it observed. Each
retry repeats the comparison. A rejected write emits no result event. If the Job result commits and the
next read observes newer progress, Backup emits the event and audit record for the committed result, then
requeues before starting retention or releasing the lock. Backup preserves the current retention and
restore-test status when it records a result.

Before the final write, AdminOps checks the live receipt for each retry, promotion or rollback request it
handled. If the receipt differs from both the value observed at the start of the pass and the token being
recorded, AdminOps stops the write unless it is recording a rollback failure as described below. A different
request in the spec stays pending. The check cannot detect an intervening receipt if a later pass restores the
original value.

Acknowledging a break-glass hold can advance the rollback attempt. AdminOps checks the accepted strategy,
BlueGreen status and hold together before writing that transition. During rollback, AdminOps ignores promotion
and rollback requests. If a rollback Job fails, AdminOps preserves any changed receipts for those requests and
records the new hold for the same attempt. If another pass has saved the same recovered strategy and BlueGreen
status, AdminOps can still record the failure while the previous hold is unchanged. A pass that only reports an
error preserves the current hold.

## Account for tenancy watch boundaries

Single-tenant mode can watch owned child resources in the namespace set by `WATCH_NAMESPACE`. Multi-tenant mode avoids cluster-wide
child watches because those watches would require list and watch access across tenant namespaces. It relies on parent
events, explicit progress requeues, retries, and periodic status refresh instead.

Adding multi-tenant child watches changes the RBAC and trust model. Review the permissions, controller registration,
repair latency, and tests together.

{{< callout type="warning" title="Break glass is not normal ownership" >}}
Force ownership, restore lock override, and other escape hatches are explicit recovery paths. They must not become the
default way to resolve reconciliation conflicts.
{{< /callout >}}
