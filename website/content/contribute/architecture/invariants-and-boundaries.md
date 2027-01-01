---
title: Invariants and boundaries
description: The safety properties, package layers, controller split, and status ownership model of OpenBao Operator.
weight: 1
verifiedBy:
  - internal/platform/statusapply/openbaocluster.go
  - .agents/rules/repository.md
  - .golangci.yml
  - test/unit/conventions/conventions_test.go
  - internal/controller/openbaocluster/lifecycle.go
  - internal/controller/openbaocluster/health.go
  - internal/app/openbaocluster/operations.go
  - internal/service/upgrade/rolling/lock.go
  - internal/service/upgrade/rolling/publication.go
  - internal/service/upgrade/rolling/completion.go
  - internal/service/upgrade/outcome.go
  - internal/app/openbaocluster/statusops/voters.go
  - internal/app/openbaocluster/installation_version.go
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
  - internal/service/upgrade/requests.go
  - internal/service/upgrade/rolling/checkpoint_integration_test.go
  - internal/service/upgrade/rolling/failure.go
  - internal/service/upgrade/rolling/checkpoint.go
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
| Lifecycle | A new cluster starts with one Pod. Backup, restore and upgrade share [one operation lock](../operations/#use-one-persisted-operation-lock). A forced restore can replace the holder while earlier work is still running. |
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

The `depguard` section of `.golangci.yml` declares the allowed imports, and `make lint` enforces them. A new import
across these boundaries requires an explicit architecture decision, not only a compiling build. A test in
`test/unit/conventions` checks who writes each status field, which resources controllers watch, and that reads stay
in one namespace.

## Keep controller work separated

| Controller path | Owns | Reason for the split |
| --- | --- | --- |
| `OpenBaoCluster` Lifecycle | Finalizer, deletion, warnings, installation, repair, backups and upgrades | One queue orders mutations for each cluster. A wait in one domain can leave other work eligible. |
| `OpenBaoCluster` Health | Observations and conditions | Health can report what it observes while a repair or operation is waiting. |
| `OpenBaoRestore` | Validation and destructive restore workflow | Restore has its own request, status, finalizer, and operation-lock lifecycle. |
| `OpenBaoTenant` provisioner | Tenant onboarding and namespace-scoped guardrails | Privileged namespace setup is a Day 0 responsibility, not a workload side effect. |
| Tenant Secret RBAC | Secret allowlists in each tenant Role | Secret references change with cluster specs, not with tenant onboarding. |
| Restore metrics | Restore state metrics for the target cluster | Metric refresh must not add work to the restore polling loop. |

Lifecycle reads the cluster again after repair. If the UID or generation changed, it defers operations and
reconciles the new object. It checks the restore hold, tenant onboarding and admission policies again before
running an operation. An existing backup
reservation or active retention run gets priority. Otherwise, Lifecycle checks upgrades first. Each domain saves
its own progress before another domain can refresh the observation. Lifecycle uses the earliest retry time and
observes the cluster again when an external reservation changes. Acquiring or releasing its own lock
does not bypass the retry delay. Renewing a lock alone does not wake the queue.

## Treat status as owned planes

The two controllers keep separate field managers for observed, workload and operation status. The field manager
names also identify writes from older operator versions. A change to a controller name does not transfer ownership.

| Plane | Owns |
| --- | --- |
| Health | Phase, leader, replica counts, voter and OpenBao observations, observed generation and conditions |
| Lifecycle workload | Initialization, self-initialization and workload progress |
| Lifecycle operations | Installed version, serving voter identity, accepted strategy, rolling preparation and progress, last upgrade outcome and retry receipt, backup, restore, recovery holds and operation errors |
| Operation lock | `status.operationLock` and the backup reservation in `status.controllerState.backup`, in one optimistic merge patch |

Health uses the same StatefulSet and Pod inventory for the [public observations](/next/docs/reference/status-and-events/#active-voters)
and conditions. A change to the recorded serving pool can invalidate an observation without changing the spec
generation. After a conflict, Health checks the pool identity before it reuses that observation.

Lifecycle records `status.lastUpgrade` in the same write that ends an attempt. The result is history only.
Reconciliation uses the accepted inputs, operation reservation, checkpoint and
request receipt to decide what to do after a restart.

Lifecycle establishes `status.currentVersion` from the installed workload. It advances the version when an upgrade
completes. Health preserves a version it still owns from an older release until Lifecycle takes ownership.
A leader change alone cannot advance the accepted version. If an initialized installation has no accepted
version and the operator cannot establish one, it preserves the voter template and waits for evidence.
Lifecycle continues to repair peer discovery while it waits. In multi-tenant mode it also checks discovery
periodically after a permanent configuration error because it cannot watch individual Services.

Health and the workload writer include the observed `metadata.resourceVersion` in the apply request. After a conflict,
they read directly from the API server. A different UID stops the write. A change to the spec invalidates progress
computed from the previous generation. Lifecycle can still record newly confirmed initialization or self-initialization
for the same UID. In that case, it preserves the live workload progress. The initial write, version conflicts and
temporary read failures share a limit of five attempts. If two passes confirm initialization, the retry keeps
the first recorded initialization mode and the latest workload progress. Enabling self-init after standard
initialization can produce an inert ConfigMap without changing how the cluster was initialized.

Lifecycle checks the resource version before updating finalizers or warning timestamps. On conflict, it checks the
UID and generation and recalculates which warnings are due. It records
the timestamps before emitting events. If it stops between steps, the event can be missed for one warning interval.
If the annotations exceed the API server's size limit, Lifecycle checks the cluster again and queues warnings that are
still due. These warnings can repeat until the timestamps fit.

The operation writer reads the cluster before every status write, including retries. It checks the UID and uses the
resource version from that read. By default, it applies the complete set of fields it owns. Omitting an owned
field can clear it. The writer checks the UID again before copying the result back to the caller.
If the cluster was replaced after a successful write, the caller gets an error and keeps its original observation.

Before recording rolling upgrade progress, failure or completion, Lifecycle compares the live `status.upgrade`
checkpoint with the one it observed. An older pass cannot restore a retired checkpoint or overwrite newer observations
within the same execution. An ordinary progress write can accept an identical result that another pass saved.

During rolling execution or lock contention on an active upgrade, the failure reporter updates metrics
and emits a warning event and an audit record for the first failure. An acknowledged write is sufficient
even if the next read fails. If the write response is lost, the reporter checks the cluster UID and the
full failure checkpoint in a fresh read. It skips the report if it cannot confirm the write.

Resume validation can record a timeout directly in status without these reports. While waiting for a retry,
the controller sets the status gauge to Failed. It does not repeat warnings, audit records or counter
increments. A restart before reporting can therefore leave a failure visible only in status and the gauge.

Rolling retries and checkpoint retirement use an optimistic merge patch for upgrade status.
Omitting fields from a server-side apply can leave values owned by another writer. A retry records the new
execution ID and the request receipt in the same write that clears the failure and the last step-down time.

Backup initializes status only if it is still absent. Before it records a Job result or an image verification
failure, it compares the live attempt receipt, schedule and backup history with the values it observed. Each
retry repeats the comparison. A rejected write emits no result event. If the Job result commits and the
next read observes newer progress, Backup emits the event and audit record for the committed result, then
requeues before starting retention or releasing the lock. Backup preserves the current retention and
restore-test status when it records a result.

Before saving a retry receipt, Lifecycle compares `status.upgradeRequests.lastHandledRetry` with the
value it observed and the token it handled. If the receipt matches neither, the write stops. A different
request in the spec stays pending. Recording an ignored retry preserves any legacy receipts and does
not start an attempt.

## Account for tenancy watch boundaries

Single-tenant mode can watch owned child resources in the namespace set by `WATCH_NAMESPACE`. Multi-tenant mode avoids cluster-wide
child watches because those watches would require list and watch access across tenant namespaces. It relies on parent
events, explicit progress requeues, retries, and periodic status refresh instead.

Adding multi-tenant child watches changes the RBAC and trust model. Review the permissions, controller registration,
repair latency, and tests together.

{{< callout type="warning" title="Keep recovery overrides separate" >}}
Force ownership, restore lock override, and other escape hatches are explicit recovery paths. They must not become the
default way to resolve reconciliation conflicts.
{{< /callout >}}
