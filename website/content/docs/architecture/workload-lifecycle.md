---
title: Workload lifecycle
description: How the workload path prepares TLS and infrastructure, initializes one node, and scales safely.
eyebrow: Cluster lifecycle
weight: 2
verifiedBy:
  - internal/app/openbaocluster/applications.go
  - internal/service/configuration/policies.go
  - internal/app/openbaocluster/runtime_applications.go
  - internal/app/openbaocluster/infra.go
  - internal/port/workload/promotion.go
  - internal/service/upgrade/strategy_transition.go
  - internal/service/workload/statefulset_builder.go
  - internal/service/workload/voter_rollout.go
  - internal/app/openbaocluster/infra_reduction.go
  - internal/app/openbaocluster/infra_scale_down_resume.go
  - internal/service/workload/maintenance.go
  - test/integration/scale_down_maintenance_test.go
  - internal/adapter/raft/autopilot.go
  - test/integration/scale_down_restore_test.go
  - internal/app/openbaocluster/infra_operational_ordering_test.go
  - internal/app/openbaocluster/workload.go
  - internal/app/openbaocluster/workload_test.go
  - internal/service/certs/manager.go
  - internal/service/certs/manager_test.go
  - internal/service/certs/reload_test.go
  - internal/service/init/manager_reconcile.go
  - internal/service/init/manager_initialize.go
  - internal/service/init/manager_test.go
  - internal/app/openbaocluster/infra_oidc.go
  - internal/app/openbaocluster/patch.go
  - internal/adapter/openbao/client_health.go
  - internal/platform/resourceownership/self_init.go
  - internal/service/bootstrap/config.go
  - internal/service/init/manager_client.go
  - internal/service/init/manager_pods.go
  - internal/service/init/manager_root_token.go
  - test/integration/selfinit_upgrade_test.go
  - test/integration/selfinit_completion_test.go
---

The workload controller converges the resources needed to run OpenBao. First boot is deliberately different from steady
state: the operator starts one pod, confirms initialization, and only then applies the requested replica count.

## Reconcile in dependency order

The application layer runs the workload reconcilers in this order:

1. Reconcile certificate material or verify its readiness.
2. Reconcile infrastructure. This step validates the version and image, computes safe StatefulSet intent, renders
   bootstrap configuration, and then reconciles networking, identity, and voter and read-replica workloads.
3. Reconcile storage expansion and any restart needed to observe it.
4. Reconcile initialization while the cluster is uninitialized.
5. Reconcile Day 2 Autopilot settings after initialization, when no upgrade blocks the change.

The infrastructure step is an application-level sequence, not six independent top-level reconcilers. That ordering keeps
configuration and resource identity aligned before the workload is applied.

## Keep service write surfaces narrow

| Service | Primary responsibility |
| --- | --- |
| Certificates | Create or observe TLS material; request in-pod reload before OpenBao 2.7 |
| Bootstrap and configuration | Render `config.hcl`, self-init requests, seal prerequisites, ACME cache storage, and managed audit-file storage |
| Networking | Reconcile Services, Ingress or Gateway resources, backend trust, and NetworkPolicies |
| Identity | Reconcile the workload ServiceAccount and namespaced RBAC |
| Workload | Reconcile voter and read-replica StatefulSets, PodDisruptionBudgets, revision resources, and rollout triggers |
| Storage | Reconcile volume expansion and controlled restart progress |
| Initialization | Detect or perform initialization, persist the appropriate status, and make the first Autopilot attempt |

The services share three contracts:

- `internal/service/configuration` keeps `config.hcl` semantics consistent between normal bootstrap and blue-green startup;
- `internal/platform/resourceidentity` keeps names, labels, and selectors consistent;
- `internal/platform/resourceapply` provides owner-aware server-side apply behavior while service-specific exceptions stay
  with the owning service.

Resource writes retain the UID and resource version observed during the ownership check. If the object is absent,
the operator uses a create request that rejects a concurrent creation. A conditional metadata patch then transfers
the operator's create field ownership to SSA so later reconciles can remove obsolete fields. This adds one request
when a resource is first created. Existing resources use SSA with the observed UID and resource version. A conflict
requires a fresh ownership check. Deletes also use the observed UID as a precondition.

## Apply the TLS ownership model

| Mode | Certificate owner | Certificate service behavior |
| --- | --- | --- |
| `OperatorManaged` | Operator | Create and rotate the CA and server Secrets |
| `External` | User or external controller | Wait for the required Secrets and validate them when their content changes |
| `ACME` | OpenBao | Do not create or watch certificate Secrets; OpenBao and the rendered listener configuration own issuance and cache lifecycle |

Certificate changes do not require a StatefulSet rollout. With OpenBao 2.7.0 or later, the operator enables
`tls_auto_reload` on the API listener and the optional metrics-only listener. OpenBao polls the mounted certificate and
key files every 10 seconds. Earlier versions use the in-pod wrapper to poll `tls.crt` every 10 seconds and send
`SIGHUP` when its content changes. For those versions, the certificate service also records the active certificate
hash on ready Pods. Kubernetes must project a changed Secret into the Pod before either watcher can reload it.

{{< callout type="note" title="ACME is outside the certificate service" >}}
The certificate service returns without action in ACME mode. Listener rendering and cache prerequisites belong to the
bootstrap and configuration path; live issuance belongs to OpenBao.
{{< /callout >}}

## Initialize one pod, then scale

The workload specification is capped at one voter until `status.initialized` is true. This prevents multiple fresh pods
from racing to form the first Raft cluster.

### Self-initialization

OpenBao initializes itself. The initialization service checks ordinal 0 of the stable voter StatefulSet,
including a retained BlueGreen revision. The StatefulSet must have no deletion timestamp. Its controller
reference and `openbao.org/owner-uid` annotation must identify the cluster. The running Pod must have the
expected cluster and management labels and the exact StatefulSet controller reference. A pool label, when
present, must identify the voter pool.

The service needs evidence of both initialization and unseal from that voter. It accepts a positive
initialization label and a negative seal label together. If both labels are absent or both are true, it
checks HTTPS health on a verified Pod address without following redirects. It checks the Pod UID and
resource version again before accepting the response. Incomplete or invalid label pairs delay confirmation.
Pod readiness alone cannot confirm initialization.

The service replaces pending requests in the owned `<cluster>-config-init` ConfigMap with a completion
marker before Workload publishes `status.initialized` and `status.selfInitialized`. A stale update or
delete cannot overwrite the marker because the write checks the resource version. After an interruption,
Bootstrap preserves the marker even if the administrator disabled self-init. The marker retires the
requests and removes the need for bootstrap OIDC discovery. The initialization service still checks the
voter before it records completion. Self-init does not create a root token Secret.

If signing key discovery fails after Bootstrap publishes the requests, Workload can still confirm
completion using the same voter checks. Until the voter passes those checks, Workload preserves the
published requests and reports the discovery error. It records completion before scaling out.

If a status write conflicts, Workload checks the cluster UID and reads the latest progress. When the
generation or `status.workload` changed, Workload can still record a new initialization confirmation.
It preserves the latest policy observations and error status. Other progress updates require a fresh
reconcile.

The ConfigMap and the file rendered by `bao-config-init` have separate lifetimes. See
[Check pending requests](../../configure/initialize/#check-pending-requests) before changing an input.

### Legacy operator initialization

New clusters require self-init OIDC and Target mode. For existing clusters that use standard initialization,
the service checks the unrevisioned first voter over HTTPS before it submits the initialization request.
It stores the returned root token in a Secret before it records `status.initialized`.

If an administrator enables self-init before the status write, a stored standard initialization result
for this cluster still takes precedence. Recovery verifies initialization and unseal over HTTPS,
retires pending requests and records standard initialization. It does not submit a second request.
A successful health check cannot recover a lost root token.

### Preserve promoted voters during a strategy change

AdminOps accepts a strategy change before Workload converts the voter StatefulSet. If Workload first
renders the pending request under `OnDelete`, it records the request generation in
`openbao.org/voter-handoff-generation` on the StatefulSet. This distinguishes the switch from a later
configuration edit.

When only the rolling configuration changes, Workload records the request generation and the deferred
template fingerprint in the same write that sets the partition to the voter count. It then publishes
the configuration and template. Once the template records the new generation, Workload clears the
handoff annotation. A retry can recover the hold even if the image resolves to a different reference.
For multiple voters, Workload substitutes the previous OpenBao and init container images and checks
that the result matches the deferred template fingerprint. Removing an operator-owned input is a
separate template change. Workload accounts for Pod labels, annotations, image pull Secrets,
environment variables, volumes and mounts that another field manager retains through server-side apply.
For a list entry, that manager must retain each field Workload previously applied. For example, sharing
only an environment variable's name still allows Kubernetes to remove its value.

If image resolution changes during a retry, Workload records the original image reference in
`openbao.org/voter-previous-image`. For example, the new template can use a digest while the
retained Pods still use the tag. Before a repair, a reduction or a return to BlueGreen, the operator
checks that every retained Pod belongs to the StatefulSet, uses the current revision and runs the
recorded image. Mixed references keep the operation pending. Reductions and strategy changes also
require all voters to be ready. If only one voter is unavailable, Workload can stage a corrected
template under `OnDelete`. The operator still checks Raft health before replacing a Pod.

A later restart or image request at the same version can supersede the hold. For a single voter,
Workload preserves the original reference across later edits. A restart that waits for read replicas
can proceed when image resolution changes. Before releasing the voter, Workload checks that
Kubernetes observed the latest template. The live Pod must belong to the StatefulSet, use the
current revision and run the published image or the recorded previous image. If the Pod and
StatefulSet agree that the voter is unready, Workload can still lower the partition to zero for a
separate correction. It clears the previous image when it releases the partition. Kubernetes can
wait for the old Pod to become ready under `OrderedReady`. Workload does not delete the sole voter.

To accept a return to BlueGreen with a deferred template, AdminOps verifies that all promoted voters
are still held and ready. It records the image that the voters run in `status.blueGreen.blueImage`.
If a later version-prefix edit requests a different image, BlueGreen must deploy it before Status
can report the new version. Workload removes the deferred marker in the same write that restores
`OnDelete`, even if a voter loses readiness after acceptance. The original image reference stays
on the StatefulSet until the current revision changes. A temporary return to the original tag can
make the revisions match without replacing the voters. During status recovery, the operator checks
every retained Pod before it infers the running image. If every owned Pod runs the published image
on the update revision, the operator can recover that image even when `status.currentRevision`
still identifies the previous template. A partial or mixed pool cannot confirm either image.

A rolling image change can preserve the name of the promoted StatefulSet. When a version-prefix
edit selects a tag and Blue runs a verified digest, AdminOps verifies the tag again. If every owned
voter runs that digest, AdminOps records the requested version and tag in `status.blueGreen.greenVersion`
and `status.blueGreen.greenImage`. Status publishes that spelling only while both inputs still match.
AdminOps clears the pair after publication or a new request. An actual promotion clears `greenImage`
at completion so Status can still report the promoted version after an edit.

AdminOps waits for a complete view of the voters. If any voter runs another image, the change needs
a new pool even when the template already specifies the requested digest. AdminOps rejects a target
that would reuse the active Blue revision before it takes the upgrade lock. After a return to
BlueGreen, the pool name alone cannot confirm a version change. A rolling upgrade can change the
running version while preserving that name.

### Autopilot and scale-out

Initialization makes an initial attempt to configure Raft Autopilot. A separate Day 2 reconciler retries and applies
later Autopilot changes after initialization. It yields while an upgrade owns the relevant lifecycle state.

Once initialization status is durable, the infrastructure path removes the one-pod cap. Additional voter and read
replica pods join through the rendered Raft configuration.

When maintenance is disabled, the infrastructure reconciler revokes maintenance access on owned StatefulSets
and their Pods before validating workload changes. This metadata update can proceed while scaling is blocked.
If the owner UID annotation is absent, the reconciler can still revoke access on the current voter or
reader StatefulSet when its managed labels and cluster controller reference match. Each Pod must have
that StatefulSet as its controller. Revocation does not record ownership or authorize a replica change.

For a settled legacy voter or reader StatefulSet without an owner UID annotation, scale-down first checks
the managed labels, controller reference and current revision. The operator records the owner UID in a
separate reconciliation before it can remove a member. It never replaces a conflicting owner UID.

During [scale-down](../../operate/maintenance/#scale-with-the-parent-resource), the infrastructure reconciler
handles one replica decrement at a time and defers pending template changes. It checks the current cluster
and StatefulSet before changing membership and again before patching the count. Raft removal and the
Kubernetes update are separate operations. For the last step from two voters to one, only a successful
removal response in the same reconciliation permits the count change.

Before a new voter membership change, the operator reads the configuration and bootstrap inputs
from the API server. With a fully held rolling update, it checks the first retained Pod against the
StatefulSet owner and current revision. With `OnDelete` or a settled revision, it uses the published
Pod template. The configuration must match the recorded hash. If the Pod mounts a self-init
ConfigMap, that map must contain the completion marker. The operator reads only metadata for
static unseal and TLS Secrets. It checks referenced keys for external unseal credentials.
These checks do not test provider connectivity or guarantee that a future restart will succeed.

When the StatefulSet still reports all voters Ready after an interrupted decrement, the operator
checks Raft membership before reconciling Autopilot. If the departing voter is already absent, it
skips the Autopilot update and startup checks. The usual ownership and restore checks still apply
to the count update. An absent peer alone cannot authorize a reduction from two voters to one.

## Reconcile approved policies

With `spec.reconcilePolicies: true`, the workload controller verifies built-in OpenBao policies after the workload
steps, including when a step fails or requests a retry. A policy error does not prevent infrastructure repair or
Autopilot reconciliation. The controller reads each policy and writes only missing or changed contents. Failure to
repair one policy does not stop verification of the others.

Successful verification is cached for five minutes across pod events and controller restarts. A change to the desired
runtime policies bypasses this interval. The runtime revision tracks the selected strategy's policy, independently of
the approval document that permits both strategies. During an unfinished upgrade, reconciliation retains the accepted
strategy's permissions, including when its operation lock must be recovered. After completion it applies the requested
strategy's policy.

Forbidden requests (403) and missing auth or write endpoints (404) retry after five minutes. Other failures retry after
30 seconds. Unrelated reconciles respect the persisted retry deadline; a desired policy change bypasses it.
External drift is detected at the next verification while reconciliation and OpenBao are available.

The workload status records individual policy observations and the last successful complete verification. Policy
errors are separate from other workload errors and appear in `PolicyReconciliationReady`, `Degraded`, and warning
events. A warning event is emitted on the first failure or when its message changes. See
[status and events](../../reference/status-and-events/#policy-reconciliation-status) for the fields and
[operation gating](../operations/#check-policy-readiness-per-operation) for their consumers.

## Preserve the handoff

| Boundary | Required outcome |
| --- | --- |
| Before the first pod | TLS or ACME prerequisites, configuration, networking, identity, and storage are ready enough for startup |
| Before initialization | The operator verifies the identity of the first voter |
| Before scale-out | Workload records initialization in status after it retires any pending self-init requests |
| During steady state | Generated resources remain operator-owned and changes route through the custom resource |
| During an upgrade | Workload repair continues, but Autopilot and rollout changes respect upgrade ordering |

For user-facing configuration choices, see [Configure a cluster](../../configure/).
