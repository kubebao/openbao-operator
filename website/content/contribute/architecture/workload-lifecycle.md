---
title: Workload lifecycle
description: How the workload path prepares TLS and infrastructure, initializes one node, and scales safely.
weight: 2
verifiedBy:
  - config/policy/openbao-enforce-managed-image-digests.yaml
  - internal/adapter/security/workload_labels.go
  - internal/app/openbaocluster/applications.go
  - internal/app/openbaocluster/deletionops/handler.go
  - internal/app/openbaocluster/deletionops/retention.go
  - internal/service/configuration/policies.go
  - internal/app/openbaocluster/runtime_applications.go
  - internal/app/openbaocluster/infra.go
  - internal/port/workload/promotion.go
  - internal/service/upgrade/strategy_transition.go
  - internal/service/workload/statefulset_builder.go
  - internal/app/openbaocluster/infra_statefulset.go
  - internal/app/openbaocluster/statusops/observe_test.go
  - internal/port/workload/strategy.go
  - internal/port/workload/topology.go
  - internal/port/workload/topology_test.go
  - internal/service/workload/bluegreen_state.go
  - internal/service/networking/service_revision.go
  - internal/service/networking/services_test.go
  - internal/adapter/raft/autopilot.go
  - internal/adapter/raft/autopilot_runtime_test.go
  - internal/adapter/raft/retained_voters.go
  - internal/port/initmanager/initmanager.go
  - internal/app/openbaocluster/infra_scale_down.go
  - internal/app/openbaocluster/infra_read_replica_cleanup.go
  - internal/app/openbaocluster/infra_scale_down_decision.go
  - internal/app/openbaocluster/infra_scale_down_resume_decision_test.go
  - internal/app/openbaocluster/infra_scale_down_resume.go
  - internal/app/openbaocluster/infra_scale_down_resume_frozen_test.go
  - internal/app/openbaocluster/infra_restart_ordering.go
  - internal/app/openbaocluster/infra_read_pool_test.go
  - internal/app/openbaocluster/infra_operational_ordering_test.go
  - internal/app/openbaocluster/storage_test.go
  - internal/app/openbaocluster/workload.go
  - internal/app/openbaocluster/workload_test.go
  - internal/app/openbaocluster/patch.go
  - test/integration/cluster_status_identity_test.go
  - internal/platform/resourceapply/observed.go
  - internal/platform/resourceownership/ownership.go
  - internal/platform/resourceownership/self_init.go
  - internal/service/bootstrap/config.go
  - internal/adapter/config/published_seal.go
  - internal/service/workload/seal_wiring.go
  - internal/service/bootstrap/voter_inputs.go
  - internal/service/workload/voter_restart_inputs.go
  - test/integration/voter_removal_inputs_test.go
  - test/integration/voter_removal_resume_test.go
  - internal/adapter/cluster/rbac.go
  - internal/service/provisioner/manager_secret_rbac.go
  - internal/service/bootstrap/manager.go
  - test/integration/selfinit_completion_test.go
  - test/integration/selfinit_upgrade_test.go
  - internal/service/restore/manager_validation.go
  - internal/service/restore/manager_reconcile.go
  - internal/service/restore/manager_status.go
  - internal/service/restore/recovery_restart.go
  - internal/service/workload/compute.go
  - internal/service/workload/statefulset_builder_containers.go
  - internal/service/workload/statefulset_builder_probe_volumes.go
  - internal/service/workload/statefulset_builder_spec.go
  - internal/service/workload/configuration.go
  - cmd/bao-config-init/render.go
  - cmd/bao-config-init/main_test.go
  - config/policy/openbao-lock-controller-statefulset-mutations.yaml
  - test/integration/voter_startup_config_test.go
  - test/integration/voter_rollout_inputs_test.go
  - test/integration/voter_config_publication_integration_test.go
  - internal/service/certs/manager.go
  - internal/service/certs/manager_test.go
  - internal/service/certs/reload_test.go
  - internal/adapter/openbao/client_health.go
  - internal/service/init/manager_client.go
  - internal/service/init/manager_pods.go
  - internal/service/init/manager_reconcile.go
  - internal/service/init/manager_root_token.go
  - internal/service/init/manager_initialize.go
  - internal/service/init/manager_test.go
  - internal/service/workload/manager.go
  - internal/platform/constants/annotations.go
  - internal/port/workload/rolling_prefix.go
  - internal/adapter/kube/rolling_prefix.go
  - internal/service/backup/manager_preconditions.go
  - internal/app/openbaocluster/operations.go
  - internal/app/openbaocluster/installation_version.go
  - internal/service/upgrade/runner.go
  - internal/app/openbaocluster/statusops/versioning.go
  - internal/service/upgrade/rolling/snapshot_create.go
  - internal/service/upgrade/rolling/snapshot_job.go
  - internal/service/upgrade/rolling/snapshot_results.go
  - internal/service/upgrade/rolling/retry.go
  - internal/service/upgrade/rolling/retry_reset.go
  - internal/service/upgrade/rolling/snapshot_job_test.go
  - internal/service/upgrade/rolling/snapshot_workflow.go
  - internal/service/upgrade/rolling/workflow_prepare.go
  - api/v1alpha1/openbaocluster_status_types.go
  - internal/service/upgrade/rolling/manager.go
  - internal/service/upgrade/rolling/rollout_wait.go
  - internal/service/upgrade/rolling/publication_integration_test.go
  - internal/service/workload/reader_confirmation.go
  - test/integration/reader_digest_withdrawal_test.go
  - internal/service/workload/reader_withdrawal.go
  - internal/service/workload/voter_prefix.go
  - internal/service/workload/voter_publication.go
  - internal/service/workload/voter_rollout.go
  - internal/service/workload/voter_rollout_integration_test.go
  - internal/service/workload/voter_scale_down.go
  - internal/service/workload/voter_template_repair.go
  - internal/service/workload/voter_withdrawal_test.go
  - internal/service/workload/voter_rollout_health.go
  - internal/service/workload/finalization_provenance.go
  - test/integration/scale_down_restore_test.go
  - test/integration/rolling_retry_target_test.go
  - test/integration/voter_scale_down_during_rollout_test.go
  - test/integration/voter_upgrade_scale_down_recovery_test.go
---

Lifecycle starts one OpenBao Pod, confirms initialization and then applies the requested replica count. On each pass
it repairs the workload before checking which operations can proceed. Health observes the results independently.

## Reconcile in dependency order

The application layer runs the workload reconcilers in this order:

1. Delete terminal pods so their StatefulSet can replace them.
2. Reconcile certificate material or verify its readiness.
3. Reconcile infrastructure. This step validates the version and image, computes safe StatefulSet intent, renders
   bootstrap configuration, and then reconciles networking, identity, and voter and read-replica workloads.
4. Request volume expansion.
5. Reconcile initialization while the cluster is uninitialized.
6. Reconcile Day 2 Autopilot settings after initialization, when no upgrade blocks the change.
7. Check whether a Pod must restart to finish filesystem expansion. A restart can depend on updated Autopilot
   thresholds. If Autopilot requests a retry without returning an error, independent resize checks still run.
8. Advance the ordinary voter rollout under the `openbao-voter-rollout` field owner once neither Autopilot nor
   the resize step requests a retry.

The infrastructure step runs its parts in sequence, which keeps configuration and resource identity aligned before the
workload is applied.

## Identify the source and serving voters

`ResolveVoterTopology` in `internal/port/workload` uses the effective upgrade strategy and the recorded BlueGreen
status. When Workload initializes BlueGreen status, it first looks for a revision in the verified StatefulSet
templates that own the existing Pods. If it cannot recover a revision, it derives one from the requested version,
resolved image and replica count. A recorded empty Blue revision preserves the original StatefulSet name.

Infrastructure uses the Blue revision for the source StatefulSet. Health follows Blue until the `Cleanup` phase
selects a nonempty Green revision. When the original Blue Pods have no OpenBao revision label, Health and Networking
can use the recorded Kubernetes controller revision to distinguish them from Green Pods during BlueGreen.

After a switch to RollingUpdate, Health still follows the retained StatefulSet and its Pods. Networking removes the
revision selector from the external and ACME challenge Services.

## Keep service write surfaces narrow

| Service | Primary responsibility |
| --- | --- |
| Certificates | Create or observe TLS material; request in-pod reload before OpenBao 2.7 |
| Bootstrap and configuration | Render `config.hcl` and prepare the self-init ConfigMap, seal prerequisites, ACME cache storage, and managed audit-file storage |
| Networking | Reconcile Services, Ingress or Gateway resources, backend trust, and NetworkPolicies |
| Identity | Reconcile the workload ServiceAccount and namespaced RBAC |
| Workload | Publish `config.hcl` for each pool and revision. Reconcile StatefulSets, PodDisruptionBudgets, revision resources, and rollout triggers |
| Storage (application layer) | Reconcile volume expansion and controlled restart progress |
| Initialization | Detect or perform initialization, persist the appropriate status, and make the first Autopilot attempt |

The workload service checks the required TLS Secret and shared volume claims before it stages the
configuration in the pool's ConfigMap. It then publishes the StatefulSet template. A full partition can
still recreate a Pod from `currentRevision`, so the previous template needs its own input after either write.

For a new pool, the operator creates the StatefulSet with its initial replica count. For an existing
pool, server-side apply preserves the observed count. Omitting a previously owned field can reset it to
its default. Workload checks the cluster again before it increases the count. The scale patch includes
the StatefulSet UID and resource version from publication. A conflicting write requires a fresh read.
When a pool shrinks, the operator completes the membership and count change before it publishes pending edits.

New voter and read replica pools project `config-<sha256>.hcl` to `config.hcl`. The digest covers the
source before Pod-specific substitution and matches `openbao.org/config-hash`. Admission keeps the ConfigMap
name, file path and permissions fixed. The init container checks the digest when the template supplies it.
Older init images read the same path. An installed template that reads the original `config.hcl` key
keeps it until the HCL changes. Reverting the edit selects the original content by digest.

Before the service removes earlier sources, Kubernetes must observe the StatefulSet generation and report
all requested replicas as updated and Ready. A rolling update also requires matching revisions and all
replicas at `currentRevision`. For BlueGreen voters, `OnDelete` can leave `currentRevision` unchanged after
every Pod has been replaced. For both update strategies, the service checks the live Pods. Each must
belong to the StatefulSet, run `updateRevision`, be Ready and mount the accepted source. A terminating
Pod delays cleanup. The service rechecks the StatefulSet generation and revision before cleanup.

If the API rejects a repair while both revisions are live, the service removes only the key it just added.
It first verifies the accepted template and conditions cleanup on the ConfigMap version. An uncertain write
leaves the key in place. During a hold, the service restores a missing key only if the render matches the
published digest. During a single-voter restore, Resume controls the initial switch to managed configuration.

When a reduction waits for an ordinary rollout, infrastructure can return before normal bootstrap preparation.
Before Workload releases a voter, it verifies the mounted configuration against the published template hash.
Bootstrap uses those bytes and the Pod template to identify the required seal files and environment keys. For
a declared KMS plugin, Bootstrap checks string attributes in the matching seal block that point to files in
the credentials mount. It checks only metadata for static unseal and TLS Secrets. It can restore a completed
self-init marker and verify it on the next pass.

Workload clears `VoterStartupInputsMissing` when the check succeeds, all repaired voters use the corrected
template and are Ready, or the requested voter count reaches or exceeds the published count. A temporary
hold on the replica change does not cancel the reduction. If the rollout finishes before Workload saves
the status update, Workload clears the error when the StatefulSet reports matching revisions for its
current generation with no repair or retry hold. Scale-down still waits for voter readiness and Raft health.

Tenant permissions follow the current unseal reference. If Kubernetes denies access to a Secret in the
published template, Workload holds replacements and retries. Restoring the previous unseal reference lets
the provisioner reconcile the read grant. Bootstrap then checks the input again. The published template
does not grant access to Secrets. A successful check cannot guarantee availability until the Pod starts.

Before removing a voter, infrastructure checks the inputs a remaining voter needs to restart. It verifies
scale-down authority before restoring missing configuration or a completed self-initialization marker.
A restore lock blocks these repairs.

After Raft confirms removal, infrastructure patches only the replica count. A pending template change,
a missing input or an oversized ConfigMap cannot block this step. If a StatefulSet status update causes a
conflict, infrastructure checks the workload identity, metadata and spec again before retrying the patch.
The next reconciliation reassesses both pools.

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

Bootstrap publishes active requests in `<cluster-name>-config-init`. The digest for the voter configuration
covers the base template. It excludes this separate input. Changing just the request payload can update the
ConfigMap without changing the Pod template.

On a voter that receives `--self-init`, `bao-config-init` appends the mounted requests only for ordinal zero.
It writes the result to an `emptyDir` shared with the OpenBao container. Updating the mounted input leaves
that file unchanged. A replacement Pod renders the input mounted when its init container runs. The Pod UID
identifies the replacement, but carries no record of the input it read. With an `OnDelete` StatefulSet,
a new template revision alone also leaves existing Pods in place.

OpenBao performs its own initialization. The initialization service verifies the first voter and checks its
initialization and seal state. Both values must come from the same observation. Pod readiness can reflect an earlier
state. It cannot confirm completion.

The service checks the voter's registration labels. If both are absent or report an initialized but sealed voter,
the service checks the voter over HTTPS. This handles a delayed seal update after unseal on both original and
revisioned voters. Incomplete or malformed registration keeps self-init pending. New restore targets use HTTPS
until handoff because their configuration omits service registration.

For self-init health checks, the client resolves the Pod's DNS name and connects only to addresses in the
verified Pod's status. It can use either IP family. It verifies the cluster's TLS identity and refuses redirects.
After a positive response, the service checks the StatefulSet and Pod ownership again. It accepts the result only
if the Pod UID and resource version still match.

After OpenBao reports that it is initialized and unsealed, the service makes the existing self-init ConfigMap inert
before setting `status.initialized` and `status.selfInitialized` for Workload to persist. It does not create a
root-token Secret. A later render that reads the completion marker omits the requests. The marker cannot
withdraw requests from an earlier render.

If the controller stops before Workload saves status, Bootstrap preserves the owned completion marker even
when an existing Shared cluster disables self-init. The marker retires the requests. A pending request or
a marker from a previous cluster with the same name cannot establish completion.

A user can enable self-init while standard initialization is running or after it stores its result.
Until status identifies the initialization method, Init checks the marker and looks for a standard result
before it loads the first voter. If the root-token Secret is missing or lacks the current cluster's owner
UID annotation, Init continues with self-init checks. With the `Retain` deletion policy, the operator removes
the controller reference but leaves the previous cluster's UID on the Secret. Other read errors stop the pass.

If the annotation matches, Init requires the exact controller reference, a nonempty result and no deletion
timestamp. If any check fails, recovery stops for that pass. To recover standard initialization, Init confirms
over HTTPS that the unrevisioned first voter is initialized and unsealed. It records only `status.initialized`
and never repeats the init request.

When self-init is enabled and no standard result is available, Init checks the current voter before setting
both status fields. An owned marker also permits this check after self-init is disabled. A later marker
cannot change a method that Workload already recorded.

Workload runs Infrastructure before Init. Bootstrap checks the ownership of any existing self-init ConfigMap
before rendering requests. If the check fails, Bootstrap leaves the ConfigMap unchanged and returns an
ownership error. For example, a completion marker with a conflicting owner UID stops the pass before
request validation.

With self-init enabled, Bootstrap can recreate a missing marker from published initialization status.
An owned marker lets Bootstrap skip rendering while status is pending.

If the ConfigMap is absent or passes the ownership check, Bootstrap renders pending requests when self-init
is enabled and both completion records are missing. A validation error ends the pass before Init can
recover a stored standard result or observe the voter. A healthy voter cannot identify which requests ran.
A legacy StatefulSet without a creation ID also lacks the evidence that Init requires to verify the voter.
Follow the
[bootstrap upgrade checks for the next release](/next/docs/configure/initialize/#finish-existing-bootstrap-before-upgrading)
before changing operators.

Bootstrap uses the UID and resource version from the ConfigMap it checked to update or delete pending input.
If the ConfigMap was absent, Bootstrap uses a create request. A conflicting write causes a fresh check.
Legacy markers with the exact controller reference and managed labels but no owner UID annotation are
read-only evidence.

### Legacy operator initialization

New clusters require self-init OIDC and Target mode. For existing clusters that use standard initialization,
the initialization service waits for the first pod and required TLS material, checks whether the cluster is already
initialized, and calls the init API only when needed. It stores the returned root token in the cluster root-token Secret
without logging the init response, then marks the cluster initialized.

The initialization API returns the result once. If Kubernetes stored the Secret before an interruption,
a later pass can observe the initialized voter and finish publishing status. If the result was lost before
storage, the operator waits for the missing Secret. Another health check cannot reconstruct the result.
This recovery path applies only to operator-managed clusters.

### Autopilot and scale-out

Initialization makes an initial attempt to configure Raft Autopilot. A separate Day 2 reconciler retries and applies
later Autopilot changes after initialization. It yields while an upgrade owns the relevant lifecycle state.

When Raft needs a stored standard initialization result, it checks the controller reference and owner UID
annotation on each read. If the Secret is absent, belongs to another cluster, is being deleted or lacks a usable
result, Autopilot skips configuration. Raft operations that require the result return an error. Other API read
errors stop both paths.

Once initialization status is durable, the infrastructure path removes the one-pod cap. Additional voter and read
replica pods join through the rendered Raft configuration. Safe scale-down and restart ordering are computed before the
StatefulSets are applied.

### Preserve promoted voters during a strategy change

Lifecycle accepts a strategy change before converting the voter StatefulSet. If the workload service first
renders the pending request under `OnDelete`, it records the request generation in
`openbao.org/voter-handoff-generation` on the StatefulSet. This distinguishes the switch from a later
configuration edit.

When only the rolling configuration changes, Workload records the request generation and the deferred
template fingerprint in the same write that sets the partition to the voter count. It then publishes
the configuration and template. Once the template records the new generation, Workload clears the
handoff annotation. A retry can recover the hold even if the image resolves to a different reference.
For multiple voters, Workload substitutes the previous OpenBao and init container images and checks
that the result matches the deferred template fingerprint. Removing an operator-owned input is a
separate template change. Workload checks the template that the API server returns from a server-side
apply dry run. This accounts for defaults, admission and fields that other managers retain. For example,
sharing only an environment variable's name still allows Kubernetes to remove its value. If the API
server rejects the dry run, the operator leaves the promoted Pods in place.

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

To accept a return to BlueGreen with a deferred template, Lifecycle verifies that all promoted voters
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
edit selects a tag and Blue runs a verified digest, Lifecycle verifies the tag again. If every owned
voter runs that digest, Lifecycle records the requested version and tag in `status.blueGreen.greenVersion`
and `status.blueGreen.greenImage`. Lifecycle records the new spelling only while both inputs still match.
It clears the pair after publication or a new request. An actual promotion clears `greenImage` at completion
and records the promoted version even if another edit is waiting.

Lifecycle waits for a complete view of the voters. If any voter runs another image, the change needs
a new pool even when the template already specifies the requested digest. Lifecycle rejects a target
that would reuse the active Blue revision before it takes the upgrade lock. After a return to
BlueGreen, the pool name alone cannot confirm a version change. A rolling upgrade can change the
running version while preserving that name.

### Change the version prefix during a rolling update

A leading `v` has no effect on semantic version comparison, but it can change the default image tag. Lifecycle uses
the published version spelling when the owned voter StatefulSet has converged and the resolved image matches
the template. This preserves a leading `v` that Pod registration can omit. Before publishing a changed image,
Lifecycle records any pending spelling correction. Regular backups also wait for this correction.

When `spec.version` and `status.currentVersion` differ only by this prefix, upgrades and backups wait for Lifecycle to
publish the current generation. They compare the image in the StatefulSet template with the image in each
owned voter Pod. If the images match, an ordinary configuration rollout can continue. Lifecycle resumes a locked
single voter even when its image matches, except when BlueGreen still retains a different revision.

For a prefix change, Lifecycle records the successful snapshot Job name in
`status.upgrade.preUpgradeSnapshotJobName` when it starts the rolling upgrade. A resumed upgrade without
that field must save the observed success against the same checkpoint before it can advance. A retry of
the same rollout keeps the snapshot record. Retargeting clears it with the old checkpoint.

When Lifecycle switches a failed same-version rollout to `OnDelete`, the same patch records
whether the previous partition held all voters in `openbao.org/voter-retry-partition`. The record identifies
the StatefulSet and upgrade attempt. If the partition had released a voter or a legacy retry hold has no
record, Lifecycle skips a newly requested snapshot. It waits if the record belongs to another attempt.

For a full partition, Lifecycle checks the live voter Pods before starting a snapshot Job and before recording
success. The update revision alone proves replacement only when it differs from the current revision.
For each voter in the same attempt's reset plan, Lifecycle verifies the live Pod's owner and revision label
and compares its UID with the recorded UID. A different UID confirms a replacement even if the Pod runs
the original revision. Lifecycle waits for missing or terminating voters before replacing the plan.
It carries confirmed replacements into the next plan. Each remaining reset still requires a fresh Raft check.

For a prefix change, the rolling manager retains the Job until the checkpoint records success or a
later generation supersedes the Job. A failed Job blocks another attempt for that generation while it exists.

For all rolling upgrades, the manager selects the snapshot Job by cluster generation before scheduling
cleanup. A spec edit supersedes an unfinished Job even when the target version stays the same.
The manager checks ownership and uses a resource version precondition to set the older Job's active
deadline to one second. It preserves any existing cleanup delay after completion. A late success from
the older Job cannot satisfy the new generation's snapshot requirement.
If cleanup fails, Lifecycle can still release an idle lock or process a regular backup. It schedules a retry
after one minute or at the next earlier reconciliation.

Workload sets the partition before it publishes a changed image. If a legacy template lacks the original
version tag, Workload saves the source digest in the same patch, including when it defers a promoted
BlueGreen revision. Before the upgrade starts, pinning the pending image preserves the snapshot
requirement if the partition holds all voters and `openbao.org/voter-digest-source` records the original
image. To recover a missing source after pinning, Workload checks that `openbao.org/voter-prefix-hold` matches
the StatefulSet UID and that the partition holds all voters. The template must lack its version annotation,
the requested and reported versions must match exactly, and the recorded digest image must match
the OpenBao container template. A partition retained from BlueGreen alone is insufficient.
Before clearing the source on a matching deferred template, Workload rechecks the live upgrade status.
If the StatefulSet changes before the apply, Workload retries with the new partition and template.

For multiple voters, Workload defers the template so an ordinary rollout cannot release a voter before the
configured snapshot. Lifecycle binds the upgrade to the published fingerprint and checks Raft health before
each replacement. If the request changes before the first replacement, Workload checks the retained voters
before it replaces the deferred template.
A pending scale-down refreshes the publication at the live replica count before preparing a peer removal.

When a prefix edit raises a rolling partition from zero, including during conversion of a converged
`OnDelete` StatefulSet, Workload records the StatefulSet UID in
`openbao.org/voter-prefix-hold`. This distinguishes the new hold from a partition that a BlueGreen handoff
still owns. After withdrawal, Workload checks the current generation and the original Pod image before
releasing a single voter. A partition retained by the handoff stays in place.

### Scale down during a voter rollout

If a scale-down request arrives during an ordinary rolling template change, the infrastructure step asks the workload
service to continue the published rollout at the StatefulSet's current replica count. This also applies before the
first Pod changes, when all voters can still be ready on the previous revision. Before releasing a voter, the service
checks the mounted ConfigMap against the published hash and verifies membership and fresh Raft health. If the map is
missing, the service can recreate it only from a matching render. The controller requeues without preparing a peer
removal. When the check recovers, the controller clears its `VoterScaleDownCheckFailed` error, even if the rollout
still needs another Raft observation. This check preserves errors from other workload steps.

If a later request changes the version or image, the service checks the live voter Pods. Before the first
replacement, a full partition and the `openbao.org/voter-template-version` annotation on the StatefulSet distinguish
a same-version image change from a frozen upgrade. This works with digest references and custom tags. Without a
recorded version, an unreleased image change waits. After the first release, updated voters must use the published
image. If the previous image differs, a ready voter on the update revision must report the current OpenBao version
through service registration. While scale-down waits for the rollout, the controller keeps maintenance
annotations on owned StatefulSets and Pods in sync with `spec.maintenance.enabled`.

During an `OnDelete` repair, the service replaces voters only when the repair marker matches the published
template. When the StatefulSet reports all voters updated, Workload verifies that each Pod belongs to the
StatefulSet, is Ready, runs the corrected revision and mounts its configuration. It can then finish the repair
without reading the old unseal Secret. It rechecks the scale-down decision, Raft health at the published
replica count and StatefulSet identity before it restores `RollingUpdate`. This step cannot delete a Pod.

During a failed upgrade retry, infrastructure publishes the requested generation at the live replica count.
Before Lifecycle resets a voter, it checks Raft health, the mounted configuration and the retry request.
If the cluster has read replicas, Lifecycle first checks that each reader is healthy on its published
revision and that both pools use the retry image and startup budget.

If the deferred marker arrives before the new template, a ready pool can still have matching revisions.
Matching revisions need no repair. The removal check verifies the startup inputs after the adapter reads the
Raft membership, so an interrupted decrement can finish when the departing peer is already absent. With two
voters, Workload verifies the inputs first because an absent peer does not confirm the removal.

Once the StatefulSet reports matching revisions and the repair has finished, the usual scale-down checks run
before each decrement. A version upgrade with a frozen partition follows the staged scale-down path. Lifecycle
controls when the version rollout starts.

### Coordinate voter and read-replica changes

Before removing a Raft peer, `assessPools` compares both StatefulSets with the requested replica counts.
The operator reduces one pool at a time. A reduction writes only the replica count. Template publication
and growth run in separate steps after the reduction. If a pause interrupts growth after an upgrade
template reaches the StatefulSet, the operator revalidates the frozen template at the live count.
A later reconciliation can increase the replica count while the partition still protects every voter.

If the controller stops between voter and reader publication, Lifecycle can already have accepted the
voter revision. Infrastructure checks the live cluster and the accepted voter StatefulSet before it
resumes reader publication. The readers must use the verified voter image and the published startup
budget. A later probe edit waits. If the pools cannot converge by the original deadline, Lifecycle
records a failed upgrade and keeps the remaining voters in place.

For a deferred voter template, `VoterPublicationReplicas` compares the recorded template version with
`status.currentVersion`. If both identify the same server version, Workload holds the read pool during
withdrawal when the prefixes differ or `openbao.org/voter-digest-source` records the original image.
With a recorded source, withdrawal requires a return to that image. Otherwise, restoring the original
version withdraws the prefix change. If the read StatefulSet is absent, requesting new readers in the
same edit blocks withdrawal.

A single voter can keep partition 1 without a deferred fingerprint. For that path, Workload checks
`openbao.org/voter-prefix-hold` against the StatefulSet UID, the earlier source generation and the
running voter's image and revision. The hold permits reader recovery. It grants no authority to release
a voter. If the read StatefulSet is absent, the operator checks status and queries the API server for
reader Pods and data claims by name. It also checks that the held voter is the only Raft member.
Only then can Infrastructure publish the original voter template and create a requested pool.

- **Hold both replica counts.** A frozen voter upgrade needs a refresh or withdrawal. Even an interrupted
  read-replica decrement waits. During withdrawal of a held prefix or digest change, Workload confirms that all
  frozen voters still use the original image. Workload stops withdrawal if it observes a conflicting
  reader version. A running reader on the held target must report the original version. A failed
  pull or a container in `CrashLoopBackOff` after a nonzero exit can recover without registration.
  During a partial rollout, a reader on an earlier image must be Ready and report the original
  version. Workload checks the Pod owner and revision against the observed read StatefulSet.
  If successive target changes leave a Pod on an intermediate revision, the replica counts must
  account for a Pod outside the current and update revisions. For a version label with a hyphen,
  Workload reads the full version from the Pod without following redirects. It skips this read
  for an unready reader whose image reference already matches the original voter image pinned by
  digest. If the request fails, Infrastructure reconciles authorized maintenance on owned
  workloads and returns the error for retry. The reader template stays unchanged.
  Workload rechecks each reader's UID and resource version before it patches the image,
  annotation and profile labels. The optimistic lock covers only the StatefulSet. If a reader
  registers after its last check, Kubernetes can accept the patch and replace the Pod before
  Workload observes the new registration.
  Returning to Development clears the digest requirement. Returning to Hardened also restores the rendered
  digest for the configuration init container. Workload waits for the readers to converge before it publishes
  the voter template at the live replica count.
- **Allow recovery only.** Both pools must shrink, or the voter StatefulSet's `status.replicas` still exceeds
  `spec.replicas` while the read pool must shrink. Voter recovery needs the remaining read peers. The operator
  can finish an interrupted read-replica decrement, but it defers new read peer removals.
- **Reconcile the read pool.** In all other cases, the operator can prepare a new read peer removal after
  the scale-down checks pass. The decrement leaves the voter workload unchanged.

Infrastructure reads the current `OpenBaoCluster` before it asks the Raft adapter to prepare a reduction.
The adapter repeats the check after remote reads, before changing Autopilot, requesting a leader step-down,
or removing a peer. For both pools, this check also reads the live StatefulSet again. The spec, ownership,
readiness, and revisions must still match the observation that started the removal. For voters, it also
verifies the inputs that a remaining voter needs to restart. If a full partition holds the pool on its
current revision, those inputs come from the first voter Pod, not from the published template.

If this check refuses a voter Autopilot change, the adapter makes no change and reads the Raft membership. If the
departing peer is already absent and the retained voters are confirmed, the replica decrement can finish and a
later reconciliation applies the Autopilot settings. Otherwise the adapter returns the refusal. A two-to-one
reduction always returns it.

An absent peer alone does not allow a decrement to two or more voters, even when Autopilot needs no change. The
adapter matches members to Pods by their Raft address, because a node ID can have any name. The voters must be
exactly the Pods that the lower count keeps. Any other member must be a nonvoter with the address of a read
pool Pod. The count holds if a retained voter is missing, duplicated or not a voter, or if a member matches
neither pool. This check does not confirm that each read replica exists, compare the read pool with its requested
count, or check leader health.

The workload writer checks again after it verifies StatefulSet ownership. Both pools use the same
replica-only patch, including when the operator drains disabled readers. Each retry checks the cluster,
StatefulSet identity, ownership, operator annotations and spec. The patch uses the latest resource version and
preserves unrelated annotations. A conflict retries the checks and the patch without repeating the Raft
action.

New Raft actions and interrupted recovery require the same cluster UID, generation, pool selection, and
operation identity.
A restore lock blocks new Raft actions and interrupted recovery before the restore hold appears.
These reads and the subsequent writes are separate requests. A check cannot cancel an action that Raft
has already accepted.

Before reducing either pool, the operator records a missing owner UID on a legacy StatefulSet with
the exact controller reference and matching management labels. This check ends the pass without enabling
maintenance or removing a peer. After recording the UID, the operator rechecks ownership on the next pass.

Only the pass that receives confirmation of the second voter's removal can finish the replica-only patch
across a lock change. In that pass, transient errors reading the StatefulSet or cluster use the same
retry limit as patch conflicts. If the lock was free or a backup held it, the patch can proceed when the lock is
free, a backup holds it, or a restore has reserved it. The two observations can refer to different backups.
An upgrade lock must keep the same holder and acquisition time. A pause or restore hold blocks the patch.

An unrelated edit can advance the cluster generation. The same cluster must still request the same
reduction on the same workload. Observing an absent peer does not confirm removal. After a restart,
one retained voter cannot establish a majority of the original two.

Before holding an existing cluster, Restore checks its StatefulSets against the pool names and counts used
by managed `Resume`. A count mismatch fails the prepared request. Restore retries lock release during
terminal cleanup if necessary. The workload controller can resume scaling after the lock clears.

The operator checks for an interrupted decrement before preparing a new removal. During a frozen rolling
upgrade, the voter StatefulSet can report different `status.currentRevision` and `status.updateRevision` values.
When they differ, the [recovery prerequisites](../../../docs/operate/maintenance/#scale-with-the-parent-resource)
depend on which pool had the interrupted write.

- **Read-replica recovery** requires the published voter count to match `spec.replicas` on the `OpenBaoCluster`.
  The cluster must still request at least one read replica.
- **Voter recovery** can finish a decrement while the StatefulSet still specifies more voters than requested.
  For example, if Raft has removed the fourth voter, the operator can finish the write from four to three.

Recovery verifies membership twice, rechecks identities and patches only the replica count. A conflict requires
a fresh observation. The operator requeues after each recovered decrement.

Requested restarts follow a separate order. On an initialized cluster with an existing voter StatefulSet and
active read replicas, the operator preserves the voter template's `openbao.org/restart-at` annotation until
the read pool converges on `spec.runtime.restartAt` at the replica count selected for this reconciliation.

## Reconcile approved policies

With `spec.reconcilePolicies: true`, Lifecycle verifies built-in OpenBao policies after the workload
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
[status and events](../../../docs/reference/status-and-events/#policy-reconciliation-status) for the fields and
[operation gating](../operations/#check-policy-readiness-per-operation) for their consumers.

## Preserve the handoff

| Boundary | Required outcome |
| --- | --- |
| Before the first pod | TLS or ACME prerequisites, configuration, networking, identity, and storage are ready enough for startup |
| Before initialization | Pod 0 is reachable through the configured trust path |
| Before scale-out | Initialization is confirmed in status; self-init bootstrap requests cannot replay |
| During steady state | Generated resources remain operator-owned and changes route through the custom resource |
| During an upgrade | Workload repair continues, but Autopilot and rollout changes respect upgrade ordering |

For user-facing configuration choices, see [Configure a cluster](../../../docs/configure/).
