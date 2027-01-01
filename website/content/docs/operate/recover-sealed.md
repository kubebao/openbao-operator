---
title: Recover a sealed cluster
description: Isolate seal, credential, trust, and network failures without replacing recovery material.
weight: 32
verifiedBy:
  - api/v1alpha1/openbaocluster_controller_state.go
  - internal/app/openbaocluster/installation_version.go
  - internal/platform/resourceownership/data.go
  - api/v1alpha1/openbaocluster_unseal_types.go
  - api/v1alpha1/openbaocluster_types.go
  - internal/service/bootstrap/config.go
  - internal/service/bootstrap/config_test.go
  - internal/service/bootstrap/static_unseal_test.go
  - internal/platform/resourceownership/statefulset.go
  - internal/platform/resourceownership/statefulset_test.go
  - internal/port/workload/strategy.go
  - internal/port/workload/topology.go
  - internal/service/workload/static_unseal_source.go
  - internal/service/workload/seal_wiring.go
  - internal/app/openbaocluster/statusops/observe.go
  - internal/service/workload/static_unseal_source_test.go
  - internal/service/workload/statefulset_builder.go
  - internal/service/workload/finalization.go
  - internal/app/openbaocluster/infra_static_unseal_test.go
  - internal/app/openbaocluster/infra_static_unseal_scale_down_test.go
  - internal/app/openbaocluster/workload.go
  - internal/service/workload/maintenance.go
  - internal/service/workload/voter_rollout.go
  - test/integration/static_unseal_source_test.go
  - internal/service/bootstrap/unseal_validation.go
  - internal/service/workloadidentity/cloud_unseal.go
  - internal/app/openbaocluster/cloud_unseal_identity.go
---

A running but sealed Pod cannot serve requests. Identify the configured seal first, then repair its existing credential,
trust, or network path. Do not create new seal material as a trial fix.

## Confirm the failure

{{< command label="inspect" title="Read seal and dependency signals" >}}
kubectl -n <namespace> get openbaocluster <name> \
  -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}{"\n"}{.message}{"\n"}{end}'
kubectl -n <namespace> get openbaocluster <name> \
  -o jsonpath='{.spec.unseal.type}{"\t"}{.spec.unseal.credentialsSecretRef.name}{"\n"}'
kubectl -n <namespace> get pods -l 'openbao.org/cluster=<name>,openbao.org/workload-pool=voter' \
  -L openbao-sealed,openbao-active
{{< /command >}}

`OpenBaoSealed` reflects the label on voter 0. Another voter can fail before it publishes a label.
If the server responds, run `bao status` against that voter with its trusted CA and TLS name.
If the container restarts, inspect its [previous logs](../troubleshoot/#collect-evidence).
Keep logs private. They can include audit records. If the cluster is unsealed but has no leader,
switch to [Recover from no leader](../recover-no-leader/).

## Diagnose the selected seal

| Seal | Check first |
| --- | --- |
| `static` or omitted | Exact generated `<cluster>-unseal-key` Secret, its ownership, and its `key` data |
| `transit` | Credentials Secret, transit policy and key, HTTPS trust and SNI, DNS, and egress |
| `awskms`, `gcpckms`, `azurekeyvault`, `ocikms` | `CloudUnsealIdentityReady`, workload ServiceAccount binding, decrypt permission, DNS, and egress |
| `kmip` | Client certificate, key and CA files, server name, and endpoint reachability |
| `pkcs11` | Vendor library and dependent library paths, token or slot, PIN material, and device access |

For external seals, compare the Secret keys and mounted file paths with [Configure unseal](../../configure/unseal/).
Look for `permission denied`, `x509`, `AccessDenied`, and timeout errors before rotating any credential.

## Recover a voter that cannot use Transit

If a replacement enters `CrashLoopBackOff`, stop further maintenance. Record its Pod UID, restart count
and the current `spec.runtime.restartAt`. Keep the healthy voters running.

1. Check the last server error. A timeout calls for DNS and network checks. For an `x509` error, verify the
   CA bundle and server name. HTTP 403 on `transit/encrypt/<key>` or `transit/decrypt/<key>` means the
   request reached a server. Verify the endpoint, mount, key name, token lifetime and policy.
2. Ask the Transit administrator to verify the original key by decrypting a saved test ciphertext.
   If this fails with known working access, recover the original key and its versions before proceeding.
3. If the credential failed, verify a replacement against the same key. Update the `token` entry in the
   [referenced Secret](../../configure/unseal/#configure-transit) through its owner. Preserve the CA and
   any client certificate files. Do not print the token.
4. The server reads this token from its environment at container start. If Kubernetes is already retrying
   the container, watch the same Pod for a successful start. Wait for the operator to continue the
   original rollout. Do not change the timestamp again or delete a second voter.

## Recover the static-seal Secret

The default static seal uses an operator-generated immutable Secret named `<cluster>-unseal-key`. Its `key` contains
32 random bytes mounted at the configured static-seal path.

{{< callout type="danger" title="Do not replace the static-seal key" >}}
A newly generated value cannot decrypt state sealed by the original value. The Secret is immutable by design. Restore
the exact original Secret bytes from your protected recovery copy; do not run `kubectl create secret` with a new key.
{{< /callout >}}

Inspect metadata and presence without printing Secret data into terminal history:

{{< command label="inspect" title="Check the static-seal Secret" >}}
kubectl -n <namespace> get secret <name>-unseal-key -o json | \
  jq '{name: .metadata.name, immutable: .immutable, keys: (.data | keys)}'
{{< /command >}}

Without `spec.unseal.credentialsSecretRef`, the operator creates this key only for a new cluster. If the Secret is
missing, the operator does not create another key when any of these show earlier use:

- Status records initialization, self-initialization, an installed version, or an upgrade. A completed self-init
  marker also counts.
- The serving voter StatefulSet exists.
- A read-replica StatefulSet has [verified or conflicting ownership records](#resolve-a-static-key-mismatch)
  for this cluster, whichever Secret it mounts.
- A data PVC remains for the voter StatefulSet. Before initialization the operator also checks for reader PVCs,
  the original voter PVCs, and revisioned data PVCs with the cluster's owner UID annotation.

The operator leaves the workloads unchanged and reports `PrerequisitesMissing` in `status.workload.lastError`.
Restore the original Secret before continuing. If status is missing, inventory all StatefulSets and PVCs
first. An earlier pool can have a revision suffix. Never infer that a cluster is new from a missing
StatefulSet named `<cluster>`.

If the Secret is missing, pause the cluster before restoring it. If the Secret exists but reconciliation rejects its
ownership, leave the original key in place while you verify its origin. Recovery in the same `OpenBaoCluster` requires
the original key bytes, an exact controller reference to that cluster, and a matching `openbao.org/owner-uid`
annotation. Use a platform recovery process authorized to restore the reserved metadata. The `maintenance` verb and
Secret write permission do not authorize changing that annotation when admission is enabled. See
[Generated Secret ownership](../../security/secrets/#know-the-generated-secrets).

If no authorized in-place path exists, [restore the snapshot into a new cluster](../restore/) with the original
unseal material. If the key is lost, a Raft snapshot alone does not recreate it.

## Resolve a static key mismatch

A static seal can also use the Secret named in `spec.unseal.credentialsSecretRef`. A generated `<cluster>-unseal-key`
Secret that belongs to the current cluster takes precedence over that reference. If the cluster sets the reference,
the operator compares the selected Secret with existing mounts before it publishes a voter or read-replica
StatefulSet. If they differ, or if only one ownership record on the generated Secret matches the cluster, it stops
before changing that StatefulSet.

Without the reference, the operator requires the generated Secret and both ownership records, but does not compare
mounts. Compare the mounts yourself with the command below.

If the voter StatefulSet is missing, the operator checks who owns the remaining read-replica StatefulSet.

| Ownership records | Result |
| --- | --- |
| Exact controller reference and matching `openbao.org/owner-uid` annotation | Used as evidence of the original key |
| Exact controller reference, no annotation, and both the `app.kubernetes.io/managed-by` and `openbao.org/cluster` labels of this cluster | Used as evidence. Earlier releases did not write the annotation |
| Conflicting or incomplete: only some records identify this cluster. Examples are a matching annotation with a controller reference to another cluster, or an exact controller reference with the `app.kubernetes.io/managed-by` label and another `openbao.org/*` label, but without this cluster's `openbao.org/cluster` label | The operator waits, even if the mounted Secret matches |
| No record of this cluster's UID, or a controller reference without the annotation and without the labels that admission protects: `app.kubernetes.io/managed-by: openbao-operator` together with any `openbao.org/*` label | Ignored |

Check `status.workload.lastError` for the cause.

- For a mount mismatch, the error names the StatefulSet, the selected Secret, and the mounted Secret.
- For incomplete ownership, the error names the generated Secret or the StatefulSet. The operator checks ownership
  before it compares mounts, so the error does not show whether the mounts match.

With `credentialsSecretRef` set, an existing read-replica StatefulSet also waits while the active voter
StatefulSet is missing. It keeps its current template until the voter returns.

Before a scale down removes a Raft peer, the operator checks the source for the StatefulSet that is shrinking. With
`credentialsSecretRef` set, the required mounts depend on the change:

| Change | Mounts that must match the selected Secret |
| --- | --- |
| Fewer voters | The voter StatefulSet. A mismatch in only the read replicas does not stop this change |
| Fewer read replicas | Both the read-replica StatefulSet and the active voter StatefulSet |
| Removing `spec.readReplicas` | Only the active voter StatefulSet, because the operator never applies the read-replica template |

In all three cases, the scale down also waits if only one ownership record on the generated Secret matches the cluster.
Without the reference, the operator requires the generated Secret and both ownership records, but does not compare
mounts.

During a voter reduction, startup checks can pause the operation before the mount check. If
`status.workload.lastError` shows no new error, check the ownership records and mounts directly. For example, a
generated Secret that the voters mount can lack the controller reference to this cluster. See
[Scale with the parent resource](../maintenance/#scale-with-the-parent-resource) for the startup checks.

If a check fails, the operator does not remove the next peer of that StatefulSet. After a confirmed removal, it still
lowers the replica count unless the cluster has been paused, held for a restore, or changed in the meantime. When a pool
of two voters shrinks to one, an absent second voter does not confirm the removal, so the operator waits for manual
recovery.

The operator retries after you correct the problem. It never changes the mounted Secret of an existing StatefulSet.

### Resume a voter template change behind a held read-replica reduction

The operator handles a pending read-replica reduction before it publishes the voter Pod template. While a mount
mismatch holds that reduction, a change to the voter template, such as new resource requests, waits with it.

A change to the voter count is separate. The operator handles a voter reduction first, and a mismatch in only the read
replicas does not hold it.

First, compare the requested count, the StatefulSet, and Raft:

{{< command label="inspect" title="Check how far the reduction has progressed" >}}
kubectl -n <namespace> get openbaocluster <name> \
  -o jsonpath='requested={.spec.readReplicas.replicas}{"\n"}lastError={.status.workload.lastError}{"\n"}'
kubectl -n <namespace> get statefulset <name>-read \
  -o jsonpath='spec={.spec.replicas} status={.status.replicas} generation={.metadata.generation} observed={.status.observedGeneration}{"\n"}'
{{< /command >}}

Use an authenticated `bao` session for this cluster with access to the Raft configuration.

{{< command label="inspect" title="Match the read replicas to Raft members" >}}
bao operator raft list-peers
{{< /command >}}

The operator removes the read
replica with the highest ordinal first. If the StatefulSet has three replicas, that is `<name>-read-2`.

| What you see | State |
| --- | --- |
| `requested` is lower than `spec`, `spec` equals `status`, `generation` equals `observed`, and Raft lists every read replica of the StatefulSet | The reduction is held before removal. Continue with the next table |
| The same counts, but Raft no longer lists the read replica with the highest ordinal | The removal has happened. Do not raise `requested`. The operator lowers the StatefulSet to match Raft. Check again when `spec` equals `status` |
| Anything else, or you cannot read the membership | Unknown. Do not change the count. Establish the state first |

For a reduction that is held before removal, list the mounts with the command in the next section and
[confirm the original key](#confirm-the-original-key-and-correct-the-source). `lastError` names only the first mismatch,
so check both StatefulSets:

| Mounted Secrets | How to resume |
| --- | --- |
| The voters mount the confirmed original, which is also the Secret that the operator selects. Only the read replicas mount a different one | Withdraw the reduction. No source matches both StatefulSets, so restoring a source cannot release this hold |
| The voters and the read replicas both mount the confirmed original, but the operator selects a different Secret or cannot verify the ownership of the original | [Restore the original source](#confirm-the-original-key-and-correct-the-source). The reduction then continues, followed by the voter template change. Withdrawing the reduction does not help, because the voters are held too |
| Anything else, or the original key is not confirmed | Do not change the count or the source. Use your authorized recovery procedure |

To withdraw the reduction, read the Raft membership again. If it still lists every read replica, set
`spec.readReplicas.replicas` to the current `spec` count of the `<name>-read` StatefulSet, not to another value. The
operator then publishes the voter template without removing a peer. If you plan to recreate the `<name>-read`
StatefulSet, withdraw the reduction first. A recreation at the lower count skips the Raft removal.

Do not remove `spec.readReplicas` to release the voter template change. That removes every read replica.

A published template does not show that the voters use it. The read replicas keep their template, and their mismatch
stops each reconciliation before the voter rollout. With more than one voter, all voters can stay on the old template
until you repair the read replicas. Do not wait for new voter Pods first. Do not change the StatefulSet strategy or
delete voter Pods to force the rollout.

After you withdraw the reduction:

1. Read the serving voter identity recorded by the current operator.

   {{< command label="inspect" title="Read the recorded voter revision" >}}
   kubectl -n <namespace> get openbaocluster <name> -o json | \
     jq '{uid: .metadata.uid, servingVoters: .status.controllerState.servingVoters}'
   {{< /command >}}

   If `servingVoters` is absent or `null`, stop.
   [Check the live installation](../upgrade-operator/#check-the-live-installation)
   before making changes. An empty `servingVoters.revision` identifies the StatefulSet named `<name>`.
   A nonempty revision identifies `<name>-<revision>`. In the mounts you listed, verify that this StatefulSet's
   controller is the `OpenBaoCluster` with the UID shown above.

2. Check the published template and list the Raft peers again. Replace `.resources` with the field that you changed.

   {{< command label="inspect" title="Check the published voter template" >}}
   kubectl -n <namespace> get statefulset <voter-statefulset> -o json | \
     jq '{uid: .metadata.uid, generation: .metadata.generation, observed: .status.observedGeneration,
       change: (.spec.template.spec.containers[] | select(.name == "openbao") | .resources),
       strategy: .spec.updateStrategy.type, updateRevision: .status.updateRevision}'
   {{< /command >}}

   Continue only if `change` shows the requested value, `generation` equals `observed`, and Raft still lists every
   voter and read replica. Otherwise, establish the state again before you change anything.

3. Repair the read-replica mount before you wait for the voter rollout. The mounted Secret is locked, so follow
   the conditions for a controlled recreation in
   [the next section](#confirm-the-original-key-and-correct-the-source). Keep the withdrawn count. If you cannot repair
   the mount yet, leave the count as it is. The voter change stays pending.

4. List the mounts again. When both StatefulSets mount the selected Secret, the operator can continue with the voter
   rollout. `lastError` can still show the old mismatch until the rollout finishes, so check the mounts and not only
   the error.

5. Wait for the voter rollout. Run the command from step 2 again, because `updateRevision` can change. Then list every
   Pod in the namespace. The command does not filter by label, because a Pod of this cluster can lack its labels.

   {{< command label="verify" title="Check the running Pods" >}}
   kubectl -n <namespace> get pods \
     -o custom-columns='POD:.metadata.name,CONTROLLER:.metadata.ownerReferences[?(@.controller==true)].name,CONTROLLER-UID:.metadata.ownerReferences[?(@.controller==true)].uid,REVISION:.metadata.labels.controller-revision-hash,READY:.status.conditions[?(@.type=="Ready")].status'
   {{< /command >}}

   The voter Pods are those with the name and `uid` of the voter StatefulSet as their controller. Their number must equal
   the voter count, and each `REVISION` must equal `updateRevision`. Find the read replicas in the same way. If a Pod or
   its revision is missing, the rollout is not confirmed. If the voters keep the old revision, check `lastError` and the
   cluster events for another cause.

Request the reduction again only when all of these are true:

- Every voter Pod is Ready and runs `updateRevision`, and every read replica is Ready.
- Raft lists every voter and read replica.
- Both StatefulSets and all their Pods mount the selected Secret.

### Confirm the original key and correct the source

{{< callout type="danger" title="Confirm the original key first" >}}
Keep every candidate Secret, data PVC, and working Pod. Seal state and creation times do not prove which key a Secret
holds now. A referenced Secret can change in place, and a running Pod can still use a key that it loaded earlier. If
you cannot confirm the original key, stop and use your authorized recovery procedure.
{{< /callout >}}

First, collect the evidence without changing the cluster:

1. List the unseal Secret that each StatefulSet and Pod in the namespace mounts, with its ownership records. The command
   does not filter by label, because a StatefulSet that lost its cluster label can still hold the operator. Use the
   names, controllers, and labels to find the workloads of this cluster. An empty `mounted` list on one of them means
   that it mounts no unseal Secret, which is also a mismatch. A Pod can predate the current template.

   {{< command label="inspect" title="Compare the mounted unseal Secrets" >}}
   kubectl -n <namespace> get statefulsets,pods -o json | \
     jq '.items[] |
       {resource: (.kind + "/" + .metadata.name),
        mounted: [(.spec.template.spec // .spec).volumes[]? | select(.name == "unseal") | .secret.secretName // empty],
        controller: ([.metadata.ownerReferences[]? | select(.controller) | {kind, name, uid}] | first),
        ownerUID: .metadata.annotations["openbao.org/owner-uid"],
        labels: ((.metadata.labels // {}) | with_entries(select(.key == "app.kubernetes.io/managed-by" or
          (.key | startswith("openbao.org/")))))}'
   {{< /command >}}

2. Confirm the original key independently. Use your protected recovery records to verify which Secret held the key when
   the cluster was initialized, and that the Secret still has the same contents. Do not print key data.
3. Check for an active upgrade or restore in the cluster status. Verify Raft membership and quorum, a current backup,
   and access to the recovery material.

Then correct the source that disagrees with the confirmed key:

- If the original is `<cluster>-unseal-key`, restore its contents and both ownership records. Follow
  [Recover the static-seal Secret](#recover-the-static-seal-secret).
- If the original is the referenced Secret, a generated Secret with current ownership still takes precedence. Resolve
  that conflict through your authorized recovery procedure, and keep a protected copy of both Secrets.
- If the selected Secret is correct but a StatefulSet mounts a different one, that StatefulSet needs a new template. The
  mounted Secret is locked, so only a controlled recreation can change it.

Treat recreation as a separate recovery decision with its own authorization. Before you approve it:

- Read `spec.persistentVolumeClaimRetentionPolicy` on the live StatefulSet. The operator requests `whenDeleted: Retain`,
  but the live policy can differ. Do not proceed unless you have verified that deletion retains every data PVC.
- Keep a working quorum. If the voters with the wrong mount are needed for quorum, plan the outage and the restore path
  first.
- Resolve any [active upgrade](../upgrades/) first. If you find an unfinished legacy upgrade or a second voter
  StatefulSet, stop. [Verify the switch](../upgrade-operator/#switch-to-rollingupdate-before-upgrading)
  on the compatible operator before you remove or recreate any StatefulSet.
- Use [maintenance mode](../maintenance/#authorize-direct-maintenance-only-when-required) to authorize the change. The
  operator keeps maintenance annotations current while it waits, even if the StatefulSet or its Pods lost an identity
  label. The StatefulSet still needs the exact controller reference and a matching `openbao.org/owner-uid` annotation,
  and each Pod needs that StatefulSet as its controller. Read
  [the limits of maintenance mode](#check-the-limits-of-maintenance-mode) first.

With `credentialsSecretRef` set, the operator does not recreate a missing voter StatefulSet while a remaining
read-replica StatefulSet mounts a different Secret or has conflicting ownership records. The operator
never repairs those records. Establish which cluster the StatefulSet belongs to before you correct or remove it.

If no StatefulSet remains, no mount identifies the original key. Confirm the selected Secret before you allow the
operator to recreate the voters. If you cannot meet these conditions,
[restore a snapshot into a new cluster](../restore/) with the confirmed original key.

### Check the limits of maintenance mode

A maintenance annotation is not enough to authorize a change. Admission also needs the cluster name from the stored
object. It reads the `openbao.org/cluster` label, or `app.kubernetes.io/instance` if that label is absent. If both are
absent, maintenance mode cannot authorize a change to that object, including one that restores the labels. Use a
separate recovery process that is authorized to restore the metadata. The operator never repairs these labels on a Pod.

Disabling maintenance mode does not prove that every annotation is gone. The operator removes an annotation only while
it can still verify the owner. The StatefulSet must have the exact controller reference to the cluster and a matching
`openbao.org/owner-uid` annotation. A Pod, including one that was kept when its StatefulSet was deleted or replaced,
must have that verified StatefulSet as its exact controller. If ownership changed during the repair, the annotation can
remain.

Before you close the maintenance window:

1. End debug sessions, disable maintenance mode, and remove the temporary access.
2. If reconciliation is paused, resume it when safe. After the operator reconciles the cluster, list the remaining
   annotations. The command does not filter by label, so it can include other clusters in the namespace.

   {{< command label="verify" title="Find remaining maintenance annotations" >}}
   kubectl -n <namespace> get statefulsets,pods -o json | \
     jq '.items[] | select(.metadata.annotations["openbao.org/maintenance"]) |
       {resource: (.kind + "/" + .metadata.name),
        controller: ([.metadata.ownerReferences[]? | select(.controller) | {kind, name, uid}] | first),
        ownerUID: .metadata.annotations["openbao.org/owner-uid"],
        cluster: (.metadata.labels["openbao.org/cluster"] // .metadata.labels["app.kubernetes.io/instance"])}'
   {{< /command >}}

3. If an object of this cluster is listed, or you cannot tell which cluster an object belongs to, the cleanup is not
   confirmed. Escalate it. Do not remove the annotation or change the owner on an assumption.

## Verify recovery

If an operation is in progress, check its recovery first. With no rollout in progress, use a
[rolling restart](../maintenance/#request-a-rolling-restart) only if a running process must reload the
repaired material and the cluster meets the restart prerequisites. Then verify every voter.
For TLS, replace `<server-name>` with a name on the server certificate. The example uses the mounted
CA file. If your deployment uses a different trust bundle, substitute its path.

{{< command label="verify" title="Confirm unseal and service state" >}}
kubectl -n <namespace> get pods -l 'openbao.org/cluster=<name>,openbao.org/workload-pool=voter'
kubectl -n <namespace> exec <pod-name> -c openbao -- env \
  BAO_ADDR=https://127.0.0.1:8200 BAO_CACERT=/etc/bao/tls/ca.crt \
  BAO_TLS_SERVER_NAME=<server-name> bao status
{{< /command >}}

Use an authenticated `bao` session with permission to read the Raft configuration.

{{< command label="verify" title="Confirm a leader and the expected Raft membership" >}}
bao operator raft list-peers
{{< /command >}}

Read a known record as the application through its normal endpoint. Confirm that the on-call responder
received the original alert and its resolution.

Finish when all intended voters are unsealed and Ready, a leader exists, and `Available=True`. A manual
`bao operator unseal` prompt is not a generic escape hatch for the operator's auto-seal modes; repair the configured
seal or recover its original material.
