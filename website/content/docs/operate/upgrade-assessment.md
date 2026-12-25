---
title: Assess an upgrade to 0.8
description: Check a 0.7 installation for blockers and open questions before you upgrade the operator to 0.8.
weight: 13
verifiedBy:
  - hack/tools/upgrade_assessment/upgrade-assessment.sh
  - hack/tools/upgrade_assessment/project.jq
  - hack/tools/upgrade_assessment/assess.jq
  - api/v1alpha1/openbaocluster_status_types.go
  - api/v1alpha1/openbaorestore_types.go
  - config/policy
---

Use this page before you [upgrade the operator](../upgrade-operator/) from 0.7 to 0.8. Run the assessment script, or do
the same checks by hand. Neither changes the cluster.

{{< callout type="warning" title="The result does not qualify the upgrade" >}}
The assessment can find reasons to wait. It cannot show that the upgrade is safe, and it always reports unknowns.
Complete the manual checks and rehearse the upgrade in staging.
{{< /callout >}}

## Run the assessment

You need `kubectl`, `jq`, and permission to list the resources in [Check by hand](#check-by-hand). The script uses only
`kubectl get`. It never requests Secrets or ConfigMaps.

1. Get the source of the target release. Replace `X.Y.Z` with the exact version.

   ```bash
   git clone --branch X.Y.Z --depth 1 https://github.com/kubebao/openbao-operator.git
   cd openbao-operator
   ```

2. Collect an inventory. Name the context explicitly.

   ```bash
   ./hack/tools/upgrade_assessment/upgrade-assessment.sh collect \
     --context <context> \
     --output inventory.jsonl
   ```

   If the operator does not run in `openbao-operator-system`, add `--operator-namespace <namespace>`. If you cannot list
   resources in all namespaces, add `--namespace <namespace>` for each one that you can read.

3. Assess the inventory. This step does not contact the cluster.

   ```bash
   ./hack/tools/upgrade_assessment/upgrade-assessment.sh assess inventory.jsonl
   ```

The inventory contains names, UIDs, versions, counts, and known states. It omits other values, such as self-init
requests, environment values, annotations, image names, and status messages. Names can still be sensitive, so keep the
file private and delete it when you finish.

## Read the result

| Result | Meaning | Action |
| --- | --- | --- |
| `blocker` | The inventory shows a problem | Resolve it before the upgrade |
| `review` | The inventory shows something that needs a decision | Compare it with the linked guidance |
| `unknown` | The evidence is missing, incomplete, or cannot answer the question | Check by hand, or accept the risk explicitly |
| `no issue found` | The check found nothing in this inventory | Read the limit that follows it |

A denied or failed read, a damaged file, or a limit to some namespaces gives `unknown`. So does a successful read that
does not return the operator controller, a cluster, or an expected StatefulSet, and an inventory that is more than one
hour old. That age is only advice for this assessment. The state can change sooner, so collect again
immediately before the upgrade.

The command exits with 2 if it finds a blocker and with 3 otherwise. It exits with 1 if it cannot run. It never exits
with 0, so automation cannot use it as an approval.

## Check by hand

Use these commands without the script, or to follow up on a finding. They print names, states, paths,
and image references, but no Secret data. Add `--context <context>` to each command. If you cannot list all namespaces,
replace `--all-namespaces` with `-n <namespace>` and record which namespaces you checked. Treat an error or an empty
result as unknown, not as a pass. An empty list of restores or Jobs is normal if the command succeeds.

### Installation

```bash
kubectl get crd openbaoclusters.kubebao.org openbaorestores.kubebao.org openbaotenants.kubebao.org \
  -o custom-columns='NAME:.metadata.name,STORED:.status.storedVersions,ESTABLISHED:.status.conditions[?(@.type=="Established")].status'
kubectl -n openbao-operator-system get deployments \
  -o custom-columns='NAME:.metadata.name,IMAGE:.spec.template.spec.containers[*].image,VERSION:.spec.template.spec.containers[*].env[?(@.name=="OPERATOR_VERSION")].value,READY:.status.readyReplicas,UPDATED:.status.updatedReplicas,WANTED:.spec.replicas,GENERATION:.metadata.generation,OBSERVED:.status.observedGeneration,DELETING:.metadata.deletionTimestamp,MANAGED-BY:.metadata.labels.app\.kubernetes\.io/managed-by'
kubectl get validatingadmissionpolicies \
  -o custom-columns='POLICY:.metadata.name,FAILURE:.spec.failurePolicy'
kubectl get validatingadmissionpolicybindings \
  -o custom-columns='POLICY:.spec.policyName,ACTIONS:.spec.validationActions'
kubectl get openbaotenants.kubebao.org --all-namespaces \
  -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,PROVISIONED:.status.provisioned'
```

- **CRDs:** All three exist, store only `v1alpha1`, and are established. Compare any local schema changes with the
  release. If only `openbao.org` CRDs exist, use [the API group migration](../api-group-migration/).
- **Version:** The image tag and `OPERATOR_VERSION` name the same 0.7 release. If the image has only a digest, find its
  release in your deployment records. From 0.7.0, also follow the upgrade notes for 0.7.1. The controller Deployment is
  present, both generations are equal, all replicas are ready and updated, and no Deployment is being deleted. An empty
  list means that you checked the wrong namespace, not that the operator passes.
- **Installation method:** Run `helm list --namespace openbao-operator-system`. A rendered chart has the same `Helm`
  label but no release. For an installation from manifests or Kustomize, see
  [Compare a manifest installation](#compare-a-manifest-installation).
- **Admission:** The [release policy set](../../security/admission/#keep-the-release-policy-set-intact) is present, and
  each policy has a binding with `Deny`. Before 0.8, list the
  [CSI provisioner ServiceAccounts](../../security/admission/#trust-csi-provisioner-serviceaccounts) that update managed
  claims. The default trusts none.
- **RBAC:** Every tenant is provisioned. Compare custom Roles and bindings with the release. The script cannot check
  effective permissions.

### Clusters and active operations

```bash
kubectl get openbaoclusters.kubebao.org --all-namespaces \
  -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,GENERATION:.metadata.generation,OBSERVED:.status.observedGeneration,DELETING:.metadata.deletionTimestamp,PHASE:.status.phase,INITIALIZED:.status.initialized,SELF-INIT:.status.selfInitialized,LOCK:.status.operationLock.operation,UPGRADE-TO:.status.upgrade.targetVersion,BLUE-GREEN:.status.blueGreen.phase,VERSION:.status.currentVersion,WANTED:.spec.version,PAUSED:.spec.paused'
kubectl get openbaoclusters.kubebao.org --all-namespaces \
  -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,VOTERS:.spec.replicas,READERS:.spec.readReplicas.replicas,TLS:.spec.tls.mode,BREAK-GLASS:.status.breakGlass.active,RESTORE-TEST:.status.backup.restoreTest.active.startedAt,RETENTION:.status.backup.retention.active.startedAt,IMAGE:.spec.image,INIT-IMAGE:.spec.initContainer.image,BACKUP-IMAGE:.spec.backup.image,UPGRADE-IMAGE:.spec.upgrade.image,AUDIT-MOUNT:.spec.auditFileStorage.mountPath,AUDIT-FILES:.spec.audit[*].fileOptions.filePath'
kubectl get openbaorestores.kubebao.org --all-namespaces \
  -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,PHASE:.status.phase,CLEANUP:.status.target.cleanup,IMAGE:.spec.image'
kubectl get statefulsets --all-namespaces -l app.kubernetes.io/managed-by=openbao-operator \
  -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,GENERATION:.metadata.generation,OBSERVED:.status.observedGeneration,DELETING:.metadata.deletionTimestamp,WANTED:.spec.replicas,READY:.status.readyReplicas,UPDATED:.status.updatedReplicas,PARTITION:.spec.updateStrategy.rollingUpdate.partition,CURRENT:.status.currentRevision,UPDATE:.status.updateRevision,AUDIT-MOUNT:.spec.template.spec.containers[*].volumeMounts[?(@.name=="audit-file-storage")].mountPath'
kubectl get jobs --all-namespaces -l app.kubernetes.io/managed-by=openbao-operator
```

- **Operations:** Every cluster is `Running`, with equal generations and versions. No lock, upgrade, blue-green phase
  other than `Idle`, restore test, retention run, restore, or Job is active. Every StatefulSet has equal generations and
  a finished rollout, its partition is 0 or empty, and it is not being deleted.
  [Recover an uncertain restore](../restore/recover-uncertain/) first. Keep a pause in place until its owner approves
  resuming.
- **Bootstrap:** `status.initialized` is `true` on every cluster. For self-init,
  [check the requests](../../configure/initialize/#check-self-init-before-an-operator-upgrade). Status does not show
  which requests ran.
- **Image overrides:** Decide whether each override suits the target release. Also check the
  `OPERATOR_INIT_IMAGE`, `OPERATOR_BACKUP_IMAGE`, and `OPERATOR_UPGRADE_IMAGE` settings, and their `_REPOSITORY`
  variants, on the operator Deployments.
- **External TLS:** For `External`, check the keys, serving chain, and expiry in `<cluster>-tls-ca` and
  `<cluster>-tls-server`. See [Supply external certificates](../../configure/expose/#supply-external-certificates).
- **Restarts:** Assume that the upgrade restarts every cluster. The inventory cannot show otherwise. A single voter is
  unavailable during its restart. A cluster with two voters loses quorum while either one restarts.

### Ownership and storage

```bash
kubectl get statefulsets,persistentvolumeclaims --all-namespaces -l app.kubernetes.io/managed-by=openbao-operator \
  -o custom-columns='NAMESPACE:.metadata.namespace,KIND:.kind,NAME:.metadata.name,CLUSTER:.metadata.labels.openbao\.org/cluster,CONTROLLER-API:.metadata.ownerReferences[?(@.controller==true)].apiVersion,CONTROLLER-KIND:.metadata.ownerReferences[?(@.controller==true)].kind,CONTROLLER:.metadata.ownerReferences[?(@.controller==true)].name,CONTROLLER-UID:.metadata.ownerReferences[?(@.controller==true)].uid,OWNER-UID:.metadata.annotations.openbao\.org/owner-uid,DELETING:.metadata.deletionTimestamp,PHASE:.status.phase,CONDITIONS:.status.conditions[*].type,VOLUME:.spec.volumeName,CLASS:.spec.storageClassName'
kubectl get openbaoclusters.kubebao.org --all-namespaces \
  -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,UID:.metadata.uid'
```

- **Ownership:** The controller of each StatefulSet has the API version `kubebao.org/v1alpha1`, the kind
  `OpenBaoCluster`, and the name and UID of its cluster. Any other or missing controller is a blocker. The owner UID
  also equals the cluster's UID. Claims have only the owner UID. An earlier release can leave out the owner UID, so
  review those objects before you continue. Check both records, because a missing owner UID does not excuse a missing
  controller.
- **Storage:** Every replica has a bound claim that is not being deleted, and no resize is pending. Record the volumes
  and classes to compare after the upgrade. Audit mounts and file paths must be under `/openbao/audit`. Otherwise,
  [migrate the audit mount](../../configure/storage/#migrate-a-custom-audit-mount).
- **Secrets:** The script never reads them. Check the owners of the
  [generated Secrets](../../security/secrets/#know-the-generated-secrets) and keep the original seal key available. Even
  if `kubectl get secret` prints only metadata, it downloads the contents. Use an identity that is allowed to read them.
- **Backups:** Verify a recent backup and its restore procedure. Status shows only that a backup ran.

## Compare a manifest installation

0.8 does not include the Kustomize overlays of 0.7. Plan the move to a
[rendered chart](../../configure/installation/#render-the-chart-without-helm), and rehearse it in staging first.

To find local changes, render the 0.7 source that you installed, with the same image tag and `OPERATOR_VERSION`:

```bash
kubectl kustomize config/overlays/<overlay>
```

Some Kustomize versions cannot render this source. For example, standalone 5.8.3 fails when it removes
`/metadata/namespace`. In that case, use Kustomize 5.7.1, the version that 0.7.1 pins, on the original source. Use the
render only to compare it with the installed objects. If you no longer have the source, or it still does not render,
record the comparison as unknown.
