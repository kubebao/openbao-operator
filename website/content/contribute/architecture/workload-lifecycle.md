---
title: Workload lifecycle
description: How the workload path prepares TLS and infrastructure, initializes one node, and scales safely.
weight: 2
verifiedBy:
  - internal/service/configuration/render.go
  - internal/adapter/config/operator_policies.go
  - api/v1alpha1/openbaocluster_controller_state.go
  - config/policy/openbao-enforce-managed-image-digests.yaml
  - internal/adapter/security/workload_labels.go
  - internal/app/openbaocluster/applications.go
  - internal/app/openbaocluster/deletionops/handler.go
  - internal/app/openbaocluster/deletionops/retention.go
  - internal/service/configuration/policies.go
  - internal/app/openbaocluster/runtime_applications.go
  - internal/app/openbaocluster/infra.go
  - internal/port/workload/upgrade_compatibility.go
  - internal/service/workload/statefulset_builder.go
  - internal/app/openbaocluster/infra_statefulset.go
  - internal/app/openbaocluster/statusops/observe_test.go
  - internal/port/workload/strategy.go
  - internal/port/workload/topology.go
  - internal/port/workload/topology_test.go
  - internal/service/workload/handoff.go
  - internal/service/workload/serving_voters.go
  - internal/service/networking/services.go
  - internal/platform/resourceidentity/names.go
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
  - internal/port/workload/voter_version.go
  - internal/service/backup/manager_preconditions.go
  - internal/app/openbaocluster/operations.go
  - internal/app/openbaocluster/installation_version.go
  - internal/service/upgrade/rolling/completion.go
  - internal/app/openbaocluster/check_upgrade.go
  - internal/service/upgrade/rolling/snapshot_create.go
  - internal/service/upgrade/rolling/snapshot_job.go
  - internal/service/upgrade/rolling/snapshot_results.go
  - internal/service/upgrade/rolling/retry.go
  - internal/service/upgrade/rolling/transition.go
  - internal/service/upgrade/rolling/preparation.go
  - internal/service/upgrade/rolling/transition_integration_test.go
  - internal/service/upgrade/rolling/snapshot_job_test.go
  - internal/service/upgrade/rolling/snapshot_workflow.go
  - internal/service/upgrade/rolling/start.go
  - internal/service/upgrade/rolling/publication.go
  - internal/service/upgrade/rolling/read_replicas.go
  - api/v1alpha1/openbaocluster_status_types.go
  - internal/service/upgrade/rolling/manager.go
  - internal/service/upgrade/rolling/voters.go
  - internal/service/upgrade/rolling/publication_integration_test.go
  - internal/service/workload/on_delete.go
  - internal/service/workload/replacement.go
  - internal/service/workload/voter_publication.go
  - internal/service/workload/voter_rollout.go
  - internal/service/workload/voter_rollout_integration_test.go
  - internal/service/workload/voter_scale_down.go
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

Lifecycle records the serving voter identity in `status.controllerState.servingVoters`.
`ServingVoterPool` in `internal/port/workload` reads that identity independently of upgrade progress.
An empty revision identifies the original StatefulSet. A revision suffix survives a verified switch from
an earlier operator. Before registration, the old idle record can identify the expected pool for verification.
The requested version, image, and voter count cannot establish the identity of an existing pool.

Health checks the owned StatefulSet and its Pods together. The published replica count determines how many
serving voters must be Ready. Read replicas never contribute to this count. Workload and Lifecycle check
the requested replica count and the accepted operation target separately. Neither Pod readiness nor template
adoption authorizes a disruption. The controller checks live Raft state before releasing a voter in a
multi-voter rollout.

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
configuration in the pool's ConfigMap. It then publishes the StatefulSet template. Pods from the previous revision
can continue to mount the earlier source until their replacements converge.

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
all requested replicas as updated and Ready. Readers also require matching revisions and all replicas
at `currentRevision`. On an `OnDelete` voter StatefulSet, `currentRevision` can remain unchanged
after every Pod has been replaced. The service checks the live Pods in either case. Each must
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
the status update, Workload clears the error when the StatefulSet reports all replicas updated for
its current generation with no pending replacement. Scale-down still waits for voter readiness and Raft health.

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

The services share three contracts.

- `internal/service/configuration` renders the `config.hcl` source for the workload.
- `internal/platform/resourceidentity` defines names, labels, and selectors.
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

### Verify the switch from an earlier operator

A cluster that used BlueGreen must
[complete the switch to RollingUpdate](/next/docs/operate/upgrade-operator/#switch-to-rollingupdate-before-upgrading)
on a compatible operator. `RequireRollingUpdate` rejects retired options, incompatible accepted state,
and unfinished operations. When an idle record remains and the new controller has not registered a pool,
`CheckRollingHandoff` checks the live installation before adoption.

The previous operator must have observed the current generation, reported the requested version and
all voters Ready, and left no active operation or recovery hold. The controller verifies the sole owned
voter StatefulSet, its name, its `RollingUpdate` strategy, and each voter Pod's owner, revision, image,
and readiness. It checks the public and ACME challenge Services for ownership and the expected selectors.
It reads the StatefulSet again to detect a concurrent replacement or change.

The partition must be zero and every voter must run the update revision. After a switch, 0.7.1 can hold the
rolling template above all voters. Their Pods still use the settings of the retired pool, which let them join
as non-voters. The controller refuses that state, so the administrator restarts the voters with the
previous operator first. Registration preserves the revision suffix of the StatefulSet. After that, the pool rolls,
grows and upgrades like any other.

Workload adopts a settled voter StatefulSet with a conditional strategy patch that leaves the Pod
template intact. A held partition, unfinished upgrade or legacy repair requires recovery on the
previous controller. Changing the strategy while a partition still protects the serving voters
would let Kubernetes start an unapproved template after a node failure.

### Distinguish an image change from an upgrade

Only a different semantic version starts an upgrade. A leading `v` or another image for the installed version
is an ordinary rollout. Workload publishes the template and replaces one voter at a time after the
Raft checks. Admission rejects an edit that only adds or removes the leading `v`. If an earlier edit
left the two spellings in spec and status, `ServesRequestedVersion` treats them as equal.

Registration can omit the leading `v`. When the voter StatefulSet has converged, Lifecycle keeps the spelling
that Workload recorded with the template.

### Authorize the transition before publishing a pool

Lifecycle takes the operation lock and records the source and target versions, serving pool identity,
transition hash and recovery policy. Preparation tracks the snapshot Job by name and UID. A different
backup destination or executor requires a new Job. A schedule or retention edit does not affect the
recovery point. The operator waits for a superseded worker to stop before starting its replacement.

After preparation, one status write moves the authorization to `status.upgrade`. The inputs bind
the serving counts, resolved images, pool UIDs, template fingerprints, snapshot receipt and readiness
budget. The operator can revalidate voter resources and placement before publishing the voters.
It invalidates earlier conditional writes before it updates the proposed fingerprint. A change that
invalidates the transition requires fresh preparation or holds the attempt.

The owned StatefulSet stores the accepted template for each pool. Workload stages its configuration
before the conditional write. The target fingerprint, owner and StatefulSet UID let Lifecycle
distinguish a committed write with a lost reply from drift or a recreated pool. It keeps each
publication fixed through convergence or an authorized correction.

Readers use native `RollingUpdate`. Lifecycle confirms the reader revision, configuration, Pod UIDs
and OpenBao health before voter publication and before each voter disruption. Voters use `OnDelete`.
Kubernetes can use a published template immediately if a voter disappears for any reason.

Workload records the selected Pod UID on the voter StatefulSet. It replaces stale standbys first
and requests a leadership transfer before replacing a stale leader. It checks the remaining voters'
readiness, voting membership and fresh Autopilot progress. Deletion requires the observed Pod UID
and resource version. A restart or uncertain response leads to a fresh inventory. The controller
must resolve the previous selection before it can disrupt another voter.

Completion requires every voter to be Ready on the accepted revision. Lifecycle rechecks Pod UIDs
after its OpenBao probes. A failed upgrade requires a new retry token. Only a retry of an already
published voter target can authorize a correction with mixed revisions. A single unavailable voter
can be repaired after the remaining voters pass the Raft checks.

### Scale down during a voter rollout

If a scale-down request arrives during an ordinary rolling template change, the infrastructure step asks the workload
service to continue the published rollout at the StatefulSet's current replica count. This also applies before the
first Pod changes, when all voters can still be ready on the previous revision. Before releasing a voter, the service
checks the mounted ConfigMap against the published hash and verifies membership and fresh Raft health. If the map is
missing, the service can recreate it only from a matching render. The controller requeues without preparing a peer
removal. When the check recovers, the controller clears its `VoterScaleDownCheckFailed` error, even if the rollout
still needs another Raft observation. This check preserves errors from other workload steps.

An accepted upgrade keeps the serving counts through completion. A pending reduction cannot change
the voters required for the Raft check. A voter that needs a filesystem restart waits for a pending
template rollout to finish. Both checks use the observed serving pool.

### Coordinate voter and read-replica changes

If a version request also adds voters, the new ordinals join the serving version first.
If both pools shrink, the operator waits for Kubernetes to observe the voter decrement before
preparing a new reader removal. An interrupted replica write can resume only after the controller
confirms the retained members and the absence of the departing peer.

Infrastructure reads the current `OpenBaoCluster` before it asks the Raft adapter to prepare a reduction.
The adapter repeats the check after remote reads, before changing Autopilot, requesting a leader step-down,
or removing a peer. For both pools, this check also reads the live StatefulSet again. The spec, ownership,
readiness, and revisions must still match the observation that started the removal. For voters, it also
verifies the inputs that a remaining voter needs to restart. A retained Pod can identify the configuration key
needed to repair a legacy mount. That repair cannot authorize a voter restart.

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

The operator checks for an interrupted decrement before preparing a new removal. Both pools
must have settled revisions and no held partition. On an `OnDelete` StatefulSet the serving
revision is `status.updateRevision`. Recovery checks each retained Pod against that revision
and pins its UID across the Raft reads. See the [recovery prerequisites](../../../docs/operate/maintenance/#scale-with-the-parent-resource).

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
runtime policies bypasses this interval. The approval policy restricts writes to the exact built-in policy
contents. Only an administrator can replace an earlier approval that still permits a broader upgrade policy.
See [Approve changed capabilities](/next/docs/operate/operator-policies/#approve-changed-capabilities).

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
