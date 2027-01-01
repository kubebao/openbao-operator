---
title: Assess an upgrade to 0.8
description: Check for blockers before you upgrade from OpenBao Operator 0.7.1 to 0.8.
weight: 13
verifiedBy:
  - hack/tools/upgrade_assessment/upgrade-assessment.sh
  - hack/tools/upgrade_assessment/project.jq
  - hack/tools/upgrade_assessment/assess.jq
  - internal/service/workload/handoff.go
  - api/v1alpha1/openbaocluster_status_types.go
  - api/v1alpha1/openbaorestore_types.go
  - config/policy
  - internal/platform/admission/check.go
  - internal/platform/admission/unsafe.go
  - internal/platform/constants/images.go
  - internal/port/openbao/audit_file_storage.go
  - internal/port/openbao/pkcs11.go
  - internal/service/backup/manager_preconditions.go
  - internal/service/workload/audit_file_storage.go
  - internal/app/openbaocluster/check_upgrade.go
  - internal/port/workload/topology.go
  - internal/adapter/config/audit_options.go
  - internal/service/bootstrap/unseal_validation_hsm.go
  - internal/service/restore/manager_validation.go
  - config/samples/README.md
  - config/samples/production/kustomization.yaml
  - config/samples/configuration/kustomization.yaml
---

Use this page before you [upgrade the operator](../upgrade-operator/) from 0.7 to 0.8. Run the assessment script, or do
the same checks by hand. Neither changes the cluster.

{{< callout type="warning" title="The result does not qualify the upgrade" >}}
The assessment can find reasons to wait. It cannot show that the upgrade is safe, and it always reports unknowns.
Complete the manual checks and rehearse the upgrade in staging.
{{< /callout >}}

The inventory can identify incompatible upgrade settings. It cannot verify the Pods and Service selectors
of a voter pool that used BlueGreen. Before you apply the new CRDs, [check the live installation](../upgrade-operator/#check-the-live-installation).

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
requests, environment values, annotations, image names, audit file paths, and status messages. It does include the
policy name prefix from the operator settings. Names can still be sensitive, so keep the file private and delete it when
you finish.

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
immediately before the upgrade. If an earlier version of the script created the inventory, every check
includes an `unknown` result, because that inventory does not contain all the evidence. Collect it again with the
current version.

An `unknown` result does not cancel the other findings of a check. If one namespace or record cannot be used, the report
still shows the blockers from the others. Resolve those blockers, and collect again to replace the missing evidence.

The command exits with 2 if it finds a blocker and with 3 otherwise. It exits with 1 if it cannot run. It never exits
with 0, so automation cannot use it as an approval.

## Check by hand

Use these commands without the script, or to follow up on a finding. They print names, states, paths, image references,
and the operator settings for admission. The names include the ConfigMaps and Secrets that the operator settings
refer to, but the commands print no Secret data. Treat an error or an empty result as unknown, not as a pass. An empty
list of restores or Jobs is normal if the command succeeds.

Before you run the commands, adapt them to your installation:

- Add `--context <context>` to each `kubectl` command. For `helm`, the same option is `--kube-context <context>`.
- If the operator does not run in `openbao-operator-system`, replace that namespace.
- If you cannot list all namespaces, replace `--all-namespaces` with `-n <namespace>` and record which namespaces you
  checked.

### Installation

```bash
kubectl get crd openbaoclusters.kubebao.org openbaorestores.kubebao.org openbaotenants.kubebao.org \
  -o custom-columns='NAME:.metadata.name,STORED:.status.storedVersions,ESTABLISHED:.status.conditions[?(@.type=="Established")].status'
kubectl -n openbao-operator-system get deployments \
  -o custom-columns='NAME:.metadata.name,IMAGE:.spec.template.spec.containers[*].image,VERSION:.spec.template.spec.containers[*].env[?(@.name=="OPERATOR_VERSION")].value,READY:.status.readyReplicas,UPDATED:.status.updatedReplicas,TOTAL:.status.replicas,WANTED:.spec.replicas,GENERATION:.metadata.generation,OBSERVED:.status.observedGeneration,DELETING:.metadata.deletionTimestamp,MANAGED-BY:.metadata.labels.app\.kubernetes\.io/managed-by'
kubectl -n openbao-operator-system get deployments \
  -o custom-columns='NAME:.metadata.name,PREFIX:.spec.template.spec.containers[*].env[?(@.name=="OPERATOR_NAME_PREFIX")],SERVICE-ACCOUNT:.spec.template.spec.containers[*].env[?(@.name=="OPERATOR_SERVICE_ACCOUNT_NAME")],UNSAFE-ADMISSION:.spec.template.spec.containers[*].env[?(@.name=="OPENBAO_UNSAFE_ADMISSION_DISABLED")],ENV-FROM:.spec.template.spec.containers[*].envFrom'
kubectl get validatingadmissionpolicies \
  -o custom-columns='POLICY:.metadata.name,FAILURE:.spec.failurePolicy'
kubectl get validatingadmissionpolicybindings \
  -o custom-columns='BINDING:.metadata.name,POLICY:.spec.policyName,ACTIONS:.spec.validationActions'
kubectl get openbaotenants.kubebao.org --all-namespaces \
  -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,PROVISIONED:.status.provisioned'
```

- **CRDs:** All three exist, store only `v1alpha1`, and are established. Compare any local schema changes with the
  release. If only `openbao.org` CRDs exist, [move the installation to 0.7](../api-group-migration/) first.
- **Version:** The image tag and `OPERATOR_VERSION` name the same 0.7 release. If the image has only a digest, find its
  release in your deployment records. From 0.7.0, also follow the upgrade notes for 0.7.1. The controller Deployment is
  present, both generations are equal, and no Deployment is being deleted. `READY`, `UPDATED`, `TOTAL`, and `WANTED`
  show the same number, and it is greater than zero. These counts do not include Pods that are terminating. If `TOTAL`
  is greater than `UPDATED`, old Pods remain. If only `WANTED` is lower, extra updated Pods remain. An empty list means
  that you checked the wrong namespace, not that the operator passes.
- **Installation method:** Run `helm list --kube-context <context> --namespace <operator-namespace>`. A rendered chart
  has the same `Helm` label but no release. For an installation from manifests or Kustomize, see
  [Compare a manifest installation](#compare-a-manifest-installation).
- **Admission:** Check the policies of this installation, as described in
  [Match the admission policies](#match-the-admission-policies). Before 0.8, list the
  [CSI provisioner ServiceAccounts](../../security/admission/#trust-csi-provisioner-serviceaccounts) that update managed
  claims. The default trusts none.
- **Unsafe admission:** If `UNSAFE-ADMISSION` shows the value `true`, in upper or lower case, the operator works without
  its [fail-closed gate](../../security/admission/#use-fail-closed-mode). An empty value keeps the gate. If the value is
  [not visible](#find-settings-from-other-sources), treat it as unknown.
- **RBAC:** Every tenant is provisioned. Compare custom Roles and bindings with the release. The script cannot check
  effective permissions.

#### Find settings from other sources

The Deployment does not show the value of an operator setting in these cases:

- The value comes from another object, or contains a reference such as `$(NAME)`.
- The setting is missing, and a source in `ENV-FROM` can supply it.

A source adds its `prefix` to each of its keys. It can supply a setting only if the name of the setting starts with the
prefix and is longer than the prefix. For example, `OTHER_` can supply none of the settings on this page, and
`OPERATOR_INIT_IMAGE` can supply only `OPERATOR_INIT_IMAGE_REPOSITORY`. A source without a prefix can supply every
missing setting. A setting in `env` replaces one from a source, even if it is empty.

The script applies the same rules, but it does not read the sources. Check them with an identity that is allowed to
read them.

#### Match the admission policies

The operator finds its policies by name. Policies of another installation do not count, even if they are correct. Get
the name prefix of each operator Deployment from the first setting that has a value. Ignore spaces around the value.

| Setting | Prefix |
| --- | --- |
| `OPERATOR_NAME_PREFIX` | The value, with one `-` at the end |
| `OPERATOR_SERVICE_ACCOUNT_NAME`, if it ends with `controller` | The value without `controller` |
| Neither | First `openbao-operator-`, then no prefix |

The operator adds no `-` to a prefix from the ServiceAccount. For example, `bankcontroller` gives `bankopenbao-<policy>`,
and `bank-controller` gives `bank-openbao-<policy>`.

Only a visible `OPERATOR_NAME_PREFIX` that is not empty takes precedence. If it is empty or contains only spaces in
`env`, `ENV-FROM` cannot supply it, and the operator uses `OPERATOR_SERVICE_ACCOUNT_NAME`. If a value that the operator
needs for this choice is [not visible](#find-settings-from-other-sources), treat the prefix as unknown.

If neither setting gives a prefix, the operator looks for the binding of each policy separately. It tries
`openbao-operator-openbao-<policy>-binding` first, and then `openbao-<policy>-binding`. It uses the first binding that
exists, even if that binding is wrong. A correct binding without a prefix does not help in that case. Check the binding
that the operator uses, and the policy with the same prefix.

For each policy in the [release policy set](../../security/admission/#keep-the-release-policy-set-intact):

- The policy `<prefix>openbao-<policy>` exists, and its failure policy is `Fail`.
- The binding `<prefix>openbao-<policy>-binding` exists, names that policy, and has the action `Deny`.

These names do not show that the policies are intact. The script does not compare their rules or parameters, or the
scope of the bindings. The operator does, and with its default
[fail-closed mode](../../security/admission/#use-fail-closed-mode) it is not ready if they differ from its release.

### Clusters and active operations

```bash
kubectl get openbaoclusters.kubebao.org --all-namespaces \
  -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,GENERATION:.metadata.generation,OBSERVED:.status.observedGeneration,DELETING:.metadata.deletionTimestamp,PHASE:.status.phase,INITIALIZED:.status.initialized,SELF-INIT:.status.selfInitialized,LOCK:.status.operationLock.operation,UPGRADE-TO:.status.upgrade.targetVersion,BLUE-GREEN:.status.blueGreen.phase,VERSION:.status.currentVersion,WANTED:.spec.version,PAUSED:.spec.paused'
kubectl get openbaoclusters.kubebao.org --all-namespaces \
  -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,VOTERS:.spec.replicas,READERS:.spec.readReplicas.replicas,TLS:.spec.tls.mode,BREAK-GLASS:.status.breakGlass.active,RESTORE-TEST:.status.backup.restoreTest.active.startedAt,RETENTION:.status.backup.retention.active.startedAt,IMAGE:.spec.image,INIT-IMAGE:.spec.initContainer.image,BACKUP-IMAGE:.spec.backup.image,UPGRADE-IMAGE:.spec.upgrade.image,TEST-IMAGE:.spec.backup.restoreTest.clusterTemplate.image,TEST-INIT-IMAGE:.spec.backup.restoreTest.clusterTemplate.initContainer.image'
kubectl get openbaorestores.kubebao.org --all-namespaces \
  -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,PHASE:.status.phase,CLEANUP:.status.target.cleanup,COMPLETED:.status.completionTime,DISPOSITION:.status.administratorDisposition,RELEASED:.status.conditions[?(@.type=="RecoveryReleased")].status,RELEASED-FOR:.status.conditions[?(@.type=="RecoveryReleased")].observedGeneration,GENERATION:.metadata.generation,IMAGE:.spec.image,TARGET-IMAGE:.spec.clusterTemplate.image,TARGET-INIT-IMAGE:.spec.clusterTemplate.initContainer.image'
kubectl get statefulsets --all-namespaces -l app.kubernetes.io/managed-by=openbao-operator \
  -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,GENERATION:.metadata.generation,OBSERVED:.status.observedGeneration,DELETING:.metadata.deletionTimestamp,WANTED:.spec.replicas,READY:.status.readyReplicas,UPDATED:.status.updatedReplicas,TOTAL:.status.replicas,PARTITION:.spec.updateStrategy.rollingUpdate.partition,CURRENT:.status.currentRevision,UPDATE:.status.updateRevision'
kubectl get jobs --all-namespaces -l app.kubernetes.io/managed-by=openbao-operator
```

- **Upgrade strategy:** [Switch to RollingUpdate](../upgrade-operator/#switch-to-rollingupdate-before-upgrading)
  on a compatible operator first. A previous BlueGreen record must be idle. If a full partition holds the
  voters after the switch, restart them as that procedure describes. Do not lower the partition yourself.
- **Operations:** Every cluster is `Running`, with equal generations and versions. No lock, upgrade, restore test,
  retention run, restore or Job is active. Every StatefulSet has equal generations and no deletion timestamp.
  The rollout is complete and the partition is 0 or empty.
  `WANTED`, `READY`, and `TOTAL` show the
  same number. If `TOTAL` differs, Kubernetes still adds or removes Pods, even when the revisions match. A StatefulSet
  can want zero Pods. `TOTAL` is then 0, and an empty `READY` also means 0.
  Keep a pause in place until its owner approves resuming.
- **Restores with an unknown outcome:** A restore keeps the phase `Unknown` after an administrator releases it. It is
  released only if it has a completion time, its disposition is `Resume` or `Abandon`, `RELEASED` is `True`, and
  `RELEASED-FOR` equals `GENERATION`. Otherwise, [recover it](../restore/recover-uncertain/) before the upgrade. A
  release does not show that the snapshot was restored. After `Resume`, check the restored data. After `Abandon`,
  confirm that the manual recovery is complete.
- **Bootstrap:** `status.initialized` is `true` on every cluster. For self-init,
  [check the requests](../../configure/initialize/#check-self-init-before-an-operator-upgrade). Status does not show
  which requests ran.
- **Image overrides:** Decide whether each override suits the target release. Include the images for restore tests and
  restore targets. Also check the
  `OPERATOR_INIT_IMAGE` and `OPERATOR_BACKUP_IMAGE` settings, and their `_REPOSITORY`
  variants, on the operator Deployments. `ENV-FROM` in the Deployment commands can
  [supply missing settings](#find-settings-from-other-sources). The script reports those as unknown.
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
kubectl get openbaoclusters.kubebao.org --all-namespaces -o json | jq '
  .items[]
  | (.spec.unseal | .type == "pkcs11" and .credentialsSecretRef != null
      and any(.pkcs11.runtime | (.env, .fileEnv)[]?; .name == "PATH")) as $mapsPath
  | select(.spec.auditFileStorage or $mapsPath) | {
    cluster: "\(.metadata.namespace)/\(.metadata.name)",
    auditStorage: (.spec.auditFileStorage != null),
    mapsPath: $mapsPath,
    mount: .spec.auditFileStorage.mountPath,
    devices: [.spec.audit[]? | {type, file: .fileOptions.filePath, olderFile: .options.file_path}],
    selfInit: .spec.selfInit.enabled,
    initialized: .status.initialized,
    selfInitialized: .status.selfInitialized,
    requests: [.spec.selfInit.requests[]? | select(.auditDevice)
      | {path, type: .auditDevice.type, file: .auditDevice.fileOptions.filePath}]
  }'
kubectl get statefulsets --all-namespaces -l app.kubernetes.io/managed-by=openbao-operator -o json | jq -r '
  ["NAMESPACE", "NAME", "CONTAINER", "AUDIT-MOUNT", "SETS-PATH"],
  (.items[] | .metadata as $set | .spec.template.spec | (.initContainers, .containers)[]? | . as $container
    | .volumeMounts[]? | select(.name == "audit-file-storage")
    | [$set.namespace, $set.name, $container.name, .mountPath, any($container.env[]?; .name == "PATH")])
  | @tsv'
```

- **Ownership:** The controller of each StatefulSet has the API version `kubebao.org/v1alpha1`, the kind
  `OpenBaoCluster`, and the name and UID of its cluster. Any other or missing controller is a blocker. The owner UID
  also equals the cluster's UID. Claims have only the owner UID. An earlier release can leave out the owner UID, so
  review those objects before you continue. Check both records, because a missing owner UID does not excuse a missing
  controller.
- **Storage:** Every replica has a bound claim that is not being deleted, and no resize is pending. Record the volumes
  and classes to compare after the upgrade.
- **Audit storage:** The third command prints only the clusters with audit storage or with `mapsPath: true`. If
  `auditStorage` is `true`, the mount is `/openbao/audit` or a directory below it. An empty mount means
  `/openbao/audit`. Otherwise, [migrate the audit mount](../../configure/storage/#migrate-a-custom-audit-mount). The
  path of each `file` device is below that mount, not the mount itself. The operator uses `file` first, and then
  `olderFile`. The values `stdout` and `discard` are also valid. If a `file` device shows no path, inspect the cluster.
- **Audit requests:** If self-init is enabled, the same path rule applies to `file` requests that start with
  `sys/audit/`, even after self-init is complete. Two more rules apply only while neither `initialized` nor
  `selfInitialized` is `true`. The rule then includes requests that start with `/sys/audit/`, and the file path must
  have no spaces at the start or end. These two rules depend on whether self-init still has to run. The operator can
  record that in a ConfigMap before it updates the status, and the script does not read ConfigMaps. In both cases,
  finish bootstrap before the upgrade.
- **Audit containers:** The last command lists every container and init container that mounts audit storage. Each mount
  path follows the same rule and has no trailing slash. No listed container sets `PATH`. If no container mounts
  audit storage, the command prints only the header.
- **PKCS#11 variables:** `mapsPath` is `true` if the `pkcs11` seal has a `credentialsSecretRef` and sets `PATH` in
  `runtime.env` or `runtime.fileEnv`. This is a blocker. [Remove the mapping](#change-settings-that-08-rejects) before
  the upgrade, even if no container sets `PATH` yet. A change can wait for reconciliation, for example during a pause.
- **Secrets:** The script never reads them. Check the owners of the
  [generated Secrets](../../security/secrets/#know-the-generated-secrets) and keep the original seal key available. Even
  if `kubectl get secret` prints only metadata, it downloads the contents. Use an identity that is allowed to read them.
- **Backups:** Verify a recent backup and its restore procedure. Status shows only that a backup ran.

## Change settings that 0.8 rejects

Release 0.8 rejects settings that 0.7 accepted. The [live check](../upgrade-operator/#check-the-live-installation) names
each affected cluster and setting. The assessment script checks only the PKCS#11 `PATH` variable and the upgrade executor fields. Change these settings
with the 0.7 operator, before the upgrade. If you skip this, OpenBao keeps running after the upgrade, but the operator
reports `Degraded=True` and stops applying changes to the cluster.

| Rejected setting | Change |
| --- | --- |
| More than 15 voters in `spec.replicas`, or more than 100 in `spec.readReplicas.replicas` | [Scale down](../maintenance/#scale-with-the-parent-resource) to the limit |
| `log_raw` in `spec.audit[].options` | [Declare the audit device](../../configure/server/#configure-audit-devices) without it under a new `path`, and remove the old entry |
| An `env:` or `file:` reference in the `uri` or `headers` of an HTTP audit device | Use literal values under a new `path`, and remove the old entry |
| A [reserved variable](../../configure/unseal/#configure-pkcs11) in `runtime.env` or `runtime.fileEnv` of a PKCS#11 seal | Remove it. Put programs, libraries and their settings in the OpenBao image |
| `lib` or a `runtime.libraryPath` directory of a PKCS#11 seal that is relative, contains `$`, or is in a mounted volume | Put the library in the OpenBao image and use its absolute path |

0.8 also rejects a new `OpenBaoRestore` without `source.expectedDigest`, unless it sets
`source.allowUnverifiedSnapshot: true`. Update your restore manifests and tools, and record the
[digest of each snapshot](../restore/#find-the-snapshot-digest). A request that already finished is not affected. The
operator marks a request without a digest that has not started as `Failed`. `check-upgrade` does not list restore requests.

0.8 removes the upgrade executor and its fields. The check refuses clusters that still set them.
[Remove these settings](../upgrade-operator/#remove-the-upgrade-executor) and finish any OpenBao upgrade first.

## Compare a manifest installation

{{< callout type="warning" title="Check GitOps sources that include samples" >}}
If you track files under `config/samples`, pin the current revision and pause automatic sync and pruning
before changing it. The full and backup examples use new cluster names in 0.8. The structured configuration
example moved from `production/` to `configuration/`. Pruning the 0.7 full example with `DeleteAll` can
delete its persistent volume claims and unseal key.

Compare both rendered inventories, including supporting resources. Keep existing resources in your own
deployment source. Review the migration steps in `config/samples/README.md` before resuming sync.
{{< /callout >}}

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
