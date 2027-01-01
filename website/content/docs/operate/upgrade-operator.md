---
title: Upgrade the operator
description: Upgrade from OpenBao Operator 0.7.1 to 0.8, check the CRDs and verify the running workloads.
weight: 13
aliases:
  - /docs/reference/operator-upgrades/
verifiedBy:
  - cmd/controller/check_upgrade.go
  - internal/service/workload/handoff.go
  - internal/port/workload/upgrade_compatibility.go
  - charts/openbao-operator/templates/controller/check-upgrade.yaml
  - website/content/docs/get-started/install.md
  - website/content/docs/configure/initialize.md
  - charts/openbao-operator/README.md
  - internal/service/upgrade/version.go
  - internal/service/upgrade/rolling/manager.go
  - internal/service/upgrade/rolling/start.go
  - internal/service/upgrade/rolling/publication.go
  - internal/service/upgrade/rolling/snapshot_workflow.go
  - internal/app/openbaocluster/check_upgrade.go
  - website/content/docs/operate/backups.md
  - internal/service/workloadidentity/azure.go
  - internal/service/backup/config_storage.go
  - cmd/bao-backup/main.go
  - config/crd/bases/kubebao.org_openbaoclusters.yaml
  - internal/service/workload/static_unseal_source.go
  - internal/service/workload/configuration.go
  - internal/service/workload/voter_publication.go
  - internal/service/workload/on_delete.go
  - internal/adapter/storage/gcs_service_account.go
  - config/policy/openbao-lock-controller-statefulset-mutations.yaml
  - .github/workflows/release.yml
---

Check every managed cluster before you change the operator or its custom resource definitions (CRDs).
If the release changes the CRDs, install them before the controller. To change the OpenBao version instead,
see [Upgrade OpenBao](../upgrades/).

If an installation still uses `BlueGreen`, [switch and verify it on the compatible operator](#switch-to-rollingupdate-before-upgrading)
before changing CRDs. If a rollback, restore or rolling upgrade is unresolved,
[recover with the controller that owns the operation](#recover-from-a-failed-operator-upgrade) first.

## Supported paths

| Operator path | Project stance | Action |
| --- | --- | --- |
| Stable patch, `0.Y.Z` to the next patch | Supported maintenance path | Review the release notes and upgrade |
| Stable minor, `0.Y.Z` to `0.(Y+1).0` | Supported with release-note review | Move sequentially and validate in staging |
| Skip multiple minor releases | Not recommended | Apply intermediate migrations in order |
| Routine operator downgrade | Unsupported | Prefer a forward fix; treat any rollback as recovery |

Before upgrading from 0.7 to 0.8, [assess the installation](../upgrade-assessment/).

{{< callout type="warning" title="0.6 to 0.7 moves the API group" >}}
The 0.7 line serves `kubebao.org/v1alpha1` instead of `openbao.org/v1alpha1`. Move a 0.6 installation to
0.7 with [the API group migration](../api-group-migration/) first, not with the Helm upgrade on this page.
{{< /callout >}}

{{< callout type="warning" title="Back up before changing the operator" >}}
Take and verify a current backup for every managed production cluster. An operator rollback is not a data rollback.
{{< /callout >}}

If Jobs mount Google Cloud Storage keys, [check each writer and reader](../backups/#check-the-gcs-service-account-key)
before changing executor images. Replace keys that use custom token URLs and remove token redirects.
Let pending Jobs finish and check pinned executor images and mirrors. The controller does not rewrite
existing Jobs. Verify a new backup and a restore test with the updated executor. Rolling back the image
restores the previous token exchange behavior and leaves the updated Secrets in place.

[Finish any in-progress bootstrap](../../configure/initialize/#finish-existing-bootstrap-before-upgrading)
on the current operator. If the cluster used self-init, follow the
[self-init upgrade checks](../../configure/initialize/#check-self-init-before-an-operator-upgrade)
before upgrading to a release with stricter request validation.

For Hardened Azure storage, follow the [Azure backup upgrade procedure](../backups/#prepare-for-an-upgrade).
Check each writer and reader. The upgrade assessment does not inspect Secret contents. An empty or CA-only
Secret requires a declared workload identity. Finish active backup, retention, restore and restore-test Jobs.

The 0.7.1 and updated executors reject each other's Hardened Azure Job modes. Update the controller and
backup executor together, including mirrors and image overrides. If you update a pinned executor separately,
pause all affected clusters before the first change. Verify backup coverage after you resume reconciliation.

Wait for any voter rollout and OpenBao upgrade to finish. From 0.8, the controller transfers leadership itself.
[Remove the settings of the upgrade executor](#remove-the-upgrade-executor) before you upgrade the operator.

Install the matching admission policies with the controller. An older StatefulSet mutation policy
can reject the first configuration change.
For existing voters and read replicas, the controller preserves the installed volume until the HCL changes.
The next configuration rollout selects a digest-specific key in the same ConfigMap.
New pools select a digest-specific key from the start. Existing init images can still read the file at the original path.
Tools that read `data["config.hcl"]` directly must
[use the key selected by the Pod](../troubleshoot/#recover-a-voter-configuration-source).
After the rollout, an older controller that writes only `config.hcl` can remove the keys that Pods need.

If a cluster uses a static seal, check its key source before upgrading:

- **Generated key:** Without `spec.unseal.credentialsSecretRef`, verify that `<cluster>-unseal-key` exists and that
  both ownership records match the cluster. Otherwise, the operator waits for you to
  [recover the Secret](../recover-sealed/#recover-the-static-seal-secret).
- **Referenced key:** With `credentialsSecretRef`, verify that all StatefulSets
  [mount the original unseal Secret](../recover-sealed/#resolve-a-static-key-mismatch). The operator stops changes to a
  StatefulSet if the mounted Secret differs from the one it selects. A cluster that has only ever used the
  referenced Secret does not need a generated one.

## Switch to RollingUpdate before upgrading

This controller runs only rolling upgrades. It cannot finish a BlueGreen promotion or rollback.
A rolling pause gives you a chance to check a partial rollout. It does not provide a complete candidate
pool or undo changes to Raft data.

If a cluster uses BlueGreen, keep a compatible operator such as 0.7.1 running until the switch succeeds.
If the cluster has never used BlueGreen, go to [Check the live installation](#check-the-live-installation).

1. Finish or [recover the current operation](../recover-failed-rollback/) with the compatible release.
   Wait for the cluster to be healthy, with all voters ready at `spec.version`. Check that no operation
   holds the lock. Save the names and UIDs of the serving StatefulSet, its Pods and its data claims.
   Record the Service selectors and verify an application read.
2. In your deployment source, change only `spec.upgrade.strategy` to `RollingUpdate` and apply the change.
   Keep the same version, images, storage, replica counts and restart settings.
3. Wait for the controller to accept the change. Replace `team` and `vault` with your namespace and cluster name.

   ```bash
   kubectl -n team get openbaocluster vault \
     -o custom-columns='GENERATION:.metadata.generation,OBSERVED:.status.observedGeneration,ACCEPTED:.status.acceptedUpgradeStrategy,PHASE:.status.blueGreen.phase'
   ```

   The generations must match. `ACCEPTED` must be `RollingUpdate`. If a BlueGreen record remains,
   `PHASE` must be `Idle`. The StatefulSet must use `RollingUpdate` and continue to serve the same Pods.
   It can keep its revision suffix. Do not rename the StatefulSet or edit status.
4. Restart the voters. After the switch, 0.7.1 holds the new Pod template at a partition equal to the
   voter count, so the Pods still run with the BlueGreen settings. In a separate change, set
   `spec.runtime.restartAt` to a new UTC timestamp on the compatible operator. Wait for the observed
   generation to match that change. The operator replaces one voter
   at a time. For a single voter, schedule an outage. Do not lower the partition yourself.
5. Wait until every voter runs the new template.

   ```bash
   kubectl -n team get statefulsets -l app.kubernetes.io/instance=vault \
     -o custom-columns='NAME:.metadata.name,WANTED:.spec.replicas,READY:.status.readyReplicas,UPDATED:.status.updatedReplicas,PARTITION:.spec.updateStrategy.rollingUpdate.partition,CURRENT:.status.currentRevision,UPDATE:.status.updateRevision'
   ```

   `WANTED`, `READY` and `UPDATED` must match. `PARTITION` must be `0`, and `CURRENT` must equal `UPDATE`.
   The new operator refuses a cluster that does not meet these conditions.
6. Remove `spec.upgrade.blueGreen`, `spec.upgrade.requests.promote` and `spec.upgrade.requests.rollback`
   from the deployment source, if present. Apply the change and wait for the observed generation to catch up.
   Check the StatefulSet and storage UIDs, routing and application read again. Only the Pod UIDs may change. Stop if anything changed unexpectedly.

### Adopt the settled voter StatefulSet

Finish any pending upgrade, snapshot, template change or repair with the previous controller.
Check that the partition is zero and every voter is Ready on the update revision. The new controller
verifies the serving pool, then changes its strategy to `OnDelete` without changing the Pod template.
Readers retain `RollingUpdate`. If a legacy partition or repair blocks adoption, resume the previous
controller to finish or recover the operation. Do not clear the partition or edit status to force adoption.

## Remove the upgrade executor

Before 0.8, a Job with the `openbao-upgrade` image asked the leader to step down during a rolling upgrade.
0.8 has no such Job, image, ServiceAccount or JWT role. The controller uses its own role instead.

Before you upgrade the operator:

1. Finish every OpenBao upgrade with the current operator. The check refuses a cluster that still has `status.upgrade`.
2. If you manage the controller policy yourself, compare it with the
   [required policy](../../configure/operator-authentication/#configure-a-manual-controller-role). It needs `sudo` and
   `update` on `sys/step-down`. The policy from self-init already has these capabilities.
3. Remove these fields from every cluster and from your deployment source. The check refuses a cluster that sets one of
   them. After the CRD changes, Kubernetes drops the fields, and `kubectl apply` rejects a manifest that contains them.
   - `spec.upgrade.image`
   - `spec.upgrade.jwtAuthRole`
   - `spec.selfInit.oidc.additionalSubjects.upgrade`
4. Remove the Helm value `helperImages.upgrade`. Also remove `OPERATOR_UPGRADE_IMAGE` and
   `OPERATOR_UPGRADE_IMAGE_REPOSITORY` from `controller.extraEnv`.

After verifying the new operator, [remove the obsolete role and ServiceAccount](#remove-obsolete-upgrade-credentials).

## Check the live installation

Finish all restores before the upgrade. If a target has a restore lock or a recovery hold, use the
[restore recovery procedure](../restore/recover-uncertain/) with the previous controller. A lock from
0.7.1 identifies a restore by name only. The new controller cannot confirm which request owns that lock.
Do not start a restore between the check and the controller upgrade.

Run the target operator's read-only check **before you apply its CRDs**. Use the same Kubernetes context
and scope as the installation. For example, from the target source tree with the Go version in `go.mod`,
run the following command for a cluster-wide installation.

```bash
go run -mod=vendor ./cmd check-upgrade --kubeconfig "$HOME/.kube/config"
```

For a single-tenant installation, add `--namespace team` with the tenant namespace. The check needs
read access to OpenBaoClusters, StatefulSets, Pods and Services. Compare the reported namespace scope
and count with the clusters you manage. An empty scope cannot verify an existing deployment.

If the command fails, keep the previous controller running. Fix the reported problem and rerun the check.
If you cannot verify a switch, stop the upgrade. A spec edit alone does not establish which voters
serve the data. Keep the installation unchanged between the check and the upgrade.

Helm repeats the check in a pre-upgrade Job with the controller ServiceAccount. The Job runs after any
separate CRD installation. Keep hooks enabled. For GitOps or manifest-based installs, run the live check
as a required step before syncing the CRDs and controller.

## Upgrade a Helm installation

If the target release requires explicit CSI provisioner trust,
[configure the affected ServiceAccounts](../../security/admission/#trust-csi-provisioner-serviceaccounts)
in your Helm values before upgrading.

If the target release restricts audit file storage mounts, check any custom mount paths and follow
[the audit mount migration guidance](../../configure/storage/#migrate-a-custom-audit-mount) before upgrading.

1. [Check the live installation](#check-the-live-installation). In the commands below, replace `X.Y.Z` with the target release.
2. Apply the release CRDs with server-side apply. The `OpenBaoCluster` CRD is too large for the client-side
   `last-applied-configuration` annotation.

   Review the release CRD schema and any local changes before transferring field ownership.
   Helm can retain ownership of `spec.versions`.

   ```bash
   kubectl apply --server-side -f \
     https://github.com/kubebao/openbao-operator/releases/download/X.Y.Z/crds.yaml
   ```

   On a conflict, stop and [inspect the field owners](../../get-started/install/#resolve-field-ownership-conflicts).
   Use `--force-conflicts` only for an approved transfer of ownership. Confirm that all three CRDs apply
   successfully before upgrading the chart.

   For an upgrade with a snapshot, the controller records the successful pre-upgrade snapshot
   Job in `status.upgrade.preUpgradeSnapshotJobName`. If an older `OpenBaoCluster` CRD rejects or drops this
   field, the controller waits before replacing a voter.
   Apply the matching CRD and leave the successful Job in place.

3. Upgrade the chart. Replace `operator-values.yaml` with your updated values file. Pass each values file you
   use for this installation, including the CSI provisioner allowlist when required.
   To discard all previous overrides and use the new chart defaults, replace `--values operator-values.yaml`
   with `--reset-values`. Omitting `--values` can retain settings from the previous release.

   ```bash
   helm upgrade openbao-operator \
     oci://ghcr.io/kubebao/charts/openbao-operator \
     --version X.Y.Z \
     --namespace openbao-operator-system \
     --values operator-values.yaml
   ```

Helm does not upgrade CRDs stored in a chart's `crds/` directory. Applying the release bundle first prevents the new
controller from starting against an older schema.

## Verify the upgrade

1. Verify the operator workloads.

   ```bash
   kubectl -n openbao-operator-system get deployments,pods
   ```

2. Verify that the stored CRD version is `v1alpha1` and that the CRDs report `Established=True`.

   ```bash
   kubectl get crd openbaoclusters.kubebao.org openbaotenants.kubebao.org openbaorestores.kubebao.org \
     -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.storedVersions}{" "}{.status.conditions[?(@.type=="Established")].status}{"\n"}{end}'
   ```

3. Inspect each managed cluster's phase, conditions, and recent events.

   ```bash
   kubectl get openbaocluster -A
   kubectl -n <namespace> describe openbaocluster <name>
   ```

4. Compare the [observed generation and voter status](../../reference/status-and-events/#openbaocluster-status)
   with the requested generation and replica count. Check that the existing Pods and volumes still belong to
   the same cluster. An operator upgrade alone does not request an OpenBao version change.

The resource API remains `kubebao.org/v1alpha1`. Existing manifests in that API group need no conversion
for the new status fields. Apply the matching CRDs first. Older controllers can omit the new fields.
Do not copy status between resources or edit a checkpoint to make a pending operation appear complete.

## Remove obsolete upgrade credentials

As an OpenBao administrator, verify that the migration succeeded and no other identity uses the old role
or policy. The policy permits leader step-down and Raft snapshot reads. For a custom `spec.upgrade.jwtAuthRole`,
substitute the actual role and policy names in the commands below.

```bash
bao delete auth/jwt-operator/role/openbao-operator-upgrade
```

Confirm the role was removed and the policy has no remaining users. Then remove the policy.

```bash
bao policy delete openbao-operator-upgrade
```

If the cluster uses policy reconciliation,
[replace the approval](../operator-policies/#approve-changed-capabilities) as well.

Also delete the ServiceAccount of the old step-down Jobs. It has no Kubernetes permissions, but it stays in the
namespace even after you delete the cluster:

```bash
kubectl -n <namespace> delete serviceaccount <cluster>-upgrade-serviceaccount
```

Kubernetes removes finished step-down Jobs after an hour.

## Recover from a failed operator upgrade

Wait for `status.upgrade` to clear before you switch controllers. If the operator reports an unfinished
legacy rolling upgrade, changing `spec.version` cannot replace the recorded target. Restore the controller
version that started the upgrade to finish or recover it. Leave the voter partition, upgrade checkpoint,
operation lock and snapshot Job intact.

If `status.upgrade` is absent, you can
[withdraw the version change](../upgrades/#withdraw-a-version-change-before-the-upgrade-starts)
with the current operator. Before switching controllers, verify that the voter and reader StatefulSet templates
and their Pods use the intended image and that all requested replicas are ready.

Prefer a forward fix on a newer stable release. If that is not possible, validate the exact older controller and CRD
combination in staging before changing production. Use backup and restore procedures when the failure affects the
OpenBao data path; do not assume a chart rollback reverses CRD or workload state.
