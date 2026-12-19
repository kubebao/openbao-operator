---
title: Upgrade the operator
description: Supported operator upgrade paths, CRD sequencing, verification, and downgrade stance.
eyebrow: Reference
weight: 3
verifiedBy:
  - internal/app/openbaocluster/statusops/tls_readiness.go
  - internal/platform/openbaotls/validation.go
  - cmd/api-migration/README.md
  - website/content/docs/get-started/install.md
  - charts/openbao-operator/README.md
  - internal/service/upgrade/version.go
  - internal/service/upgrade/rolling/lifecycle.go
  - internal/service/upgrade/rolling/snapshot_workflow.go
  - config/crd/bases/kubebao.org_openbaoclusters.yaml
  - config/policy/openbao-lock-managed-resource-mutations.yaml
  - config/policy/openbao-lock-managed-statefulset-scale.yaml
  - hack/ci/operator-upgrade-e2e.sh
  - .github/workflows/release.yml
  - internal/service/init/manager_reconcile.go
  - internal/service/bootstrap/config.go
  - internal/service/workload/static_unseal_source.go
  - internal/app/openbaocluster/storage_resize_restart.go
  - test/integration/selfinit_upgrade_test.go
---

Upgrade the CRDs before the controller whenever the target release changes the CRD bundle. This page covers the
operator installation. Changes to the OpenBao workload version use `spec.version` and the cluster upgrade strategy.

## Supported paths

| Operator path | Project stance | Action |
| --- | --- | --- |
| Stable patch, `0.Y.Z` to the next patch | Supported maintenance path | Review the release notes and upgrade |
| Stable minor, `0.Y.Z` to `0.(Y+1).0` | Supported with release-note review | Move sequentially and validate in staging |
| Skip multiple minor releases | Not recommended | Apply intermediate migrations in order |
| Routine operator downgrade | Unsupported | Prefer a forward fix; treat any rollback as recovery |

{{< callout type="warning" title="0.6 to 0.7 moves the API group" >}}
The 0.7 line serves `kubebao.org/v1alpha1` instead of `openbao.org/v1alpha1`. Move a 0.6 installation with
[the API group migration](../../operate/api-group-migration/), not with the Helm upgrade on this page.
{{< /callout >}}

{{< callout type="warning" title="Back up before changing the operator" >}}
Take and verify a current backup for every managed production cluster. An operator rollback is not a data rollback.
{{< /callout >}}

## Check initialization before upgrading from 0.7.0

Check the initialization method and status on each cluster. Version 0.7.1 requires evidence that
the first voter is initialized and unsealed before it confirms self-init. A Ready Pod alone is
insufficient. If initialization is pending, follow the
[bootstrap checks](../../configure/initialize/#check-bootstrap-before-an-operator-upgrade)
before replacing the controller. An updated ConfigMap does not prove that the current Pod uses
the corrected requests. Review [pending self-init requests](../../configure/initialize/#check-pending-requests)
for path, field and audit mount requirements before allowing the first voter to start.

## Check ownership before upgrading from 0.7.0

Check the [generated Secret metadata](../../security/secrets/#check-generated-secret-ownership) on each cluster.
Version 0.7.1 requires both a matching controller reference and the current cluster UID annotation before it
reuses a generated static key or operator-managed TLS Secret. If a static key reference and the mounted key
differ, verify the original key before changing any workload.

If a data volume has a pending filesystem resize, [check the Pod and StatefulSet](../../configure/storage/#expand-data-pvcs)
before relying on an automatic restart. Incomplete ownership records can prevent the restart.

## Check scaling and debugging before upgrading from 0.7.0

With admission enabled, 0.7.1 rejects direct scale requests for managed StatefulSets, including requests from
a HorizontalPodAutoscaler (HPA). List the targets before you update the policies.

```bash
kubectl get hpa --all-namespaces \
  -o custom-columns='NAMESPACE:.metadata.namespace,HPA:.metadata.name,KIND:.spec.scaleTargetRef.kind,TARGET:.spec.scaleTargetRef.name'
```

For each HPA that targets a managed StatefulSet, set the intended
[replica counts on the cluster](../../operate/maintenance/#scale-with-the-parent-resource)
and retire the HPA. Check scripts that call `kubectl scale` for the same targets.

Check that responders can obtain the [maintenance grant](../../operate/maintenance/#authorize-direct-maintenance-only-when-required)
and have the `patch` or `update` permission their client needs on `pods/ephemeralcontainers`.

## Plan for Pod registration when upgrading from 0.7.0

Install the 0.7.1 admission policies, controller and role-based access control (RBAC) rules together.
Include the provisioner in multi-tenant installations. If you maintain a single-tenant Kustomize overlay,
check that the controller's ClusterRole includes `register-pod` on `podregistrations.admission.kubebao.org`.
Kubernetes rejects the workload Role update if the controller lacks that permission.

The controller adds a [registration rule](../../security/admission/#constrain-pod-service-registration)
to each workload Role during reconciliation. Paused clusters keep their existing Roles until reconciliation
resumes. Preserve the pause until the cluster administrator approves resuming reconciliation.

## Check External TLS before upgrading from 0.7.0

If `spec.tls.mode` is `External`, check the `ca.crt` key in **both** `<cluster>-tls-ca` and `<cluster>-tls-server`.
The 0.7.0 guide omitted this key from the server Secret. The Pods use that bundle for probes and Raft join.
Each bundle must independently trust the current serving chain. If an existing Secret lacks `ca.crt` or its
bundle fails validation, the controller reports `TLSReady=False` with reason `TLSSecretInvalid` and waits for a
correction. Update the external issuer configuration before upgrading. Follow
[Supply external certificates](../../configure/expose/#supply-external-certificates) to stage a CA change.

## Preserve restore recovery requirements

- Finish in-flight restores before upgrading. Requests from older releases do not use the submission claim.
- A restore into an existing cluster now ends `Unknown` and waits for an administrator acknowledgement. The operator
  no longer drains read replicas or restarts voters automatically; `Resume` runs a managed restart instead. See
  [Recover an uncertain restore](../../operate/restore/recover-uncertain/).
- `status.restore` on `OpenBaoCluster` is deprecated and no longer written.
- `openbao_restore_state` adds values 4–7. An unresolved recovery takes precedence; otherwise the newest retained
  request determines the value. Update alerts that assume the previous values.
- Static-unseal clusters can use `spec.unseal.credentialsSecretRef` as their key source, and admission prevents
  changing it later. Earlier releases ignored this field for static clusters. A cluster that already has an
  operator-generated `<cluster>-unseal-key` keeps using that key, so an existing reference stays ignored.

## Upgrade a Helm installation

1. Replace `X.Y.Z` with the exact target release.
2. Apply the release CRDs with server-side apply. The `OpenBaoCluster` CRD exceeds the size limit for the
   client-side `last-applied-configuration` annotation. Check for field ownership conflicts first.

   ```bash
   crds=https://github.com/kubebao/openbao-operator/releases/download/X.Y.Z/crds.yaml
   kubectl apply --server-side --dry-run=server -f "$crds"
   ```

   If the check succeeds, run `kubectl apply --server-side -f "$crds"`.
   If Helm owns `spec.versions`, review the release schema and any local changes. Use the following command
   only if you intend to replace the conflicting fields with the release schema and transfer ownership to
   `kubectl`. Resolve any other conflicts with the field owner first.

   ```bash
   kubectl apply --server-side --force-conflicts -f "$crds"
   ```

   Confirm that all three CRDs applied successfully before upgrading the chart.

3. When upgrading from 0.7.0, verify that the API server exposes both rolling upgrade fields.
   The controller uses `status.upgrade.completedAt` to record completion and
   `status.upgrade.preUpgradeSnapshotJobName` to retain the snapshot result for a version prefix change.
   The command must print `date-time string`. If either value is missing, check the installed
   `OpenBaoCluster` CRD before you upgrade the controller.

   ```bash
   fields='.spec.versions[?(@.name=="v1alpha1")].schema.openAPIV3Schema.properties.status.properties.upgrade.properties'
   kubectl get crd openbaoclusters.kubebao.org \
     -o jsonpath="{${fields}.completedAt.format}{' '}{${fields}.preUpgradeSnapshotJobName.type}{'\\n'}"
   ```

4. Upgrade the chart. Replace `operator-values.yaml` with your updated values file. Pass each file with
   `--values` to preserve settings such as the tenant namespace and the approved synchronization callers.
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
   kubectl get crd openbaoclusters.kubebao.org \
     -o jsonpath='{.status.storedVersions}{"\n"}{.status.conditions}{"\n"}'
   ```

3. Inspect each managed cluster's phase, conditions, and recent events.

   ```bash
   kubectl get openbaocluster -A
   kubectl -n <namespace> describe openbaocluster <name>
   ```

4. After reconciliation, check a voter in each cluster. Use the actual Pod name, including any BlueGreen revision.
   Repeat the check for paused clusters after you resume them.

   ```bash
   ns='<namespace>'
   pod='<voter-pod>'
   sa=$(kubectl -n "$ns" get pod "$pod" -o jsonpath='{.spec.serviceAccountName}')
   kubectl -n "$ns" get role "${sa}-role" -o yaml
   kubectl -n "$ns" get rolebinding "${sa}-rolebinding" -o yaml
   kubectl -n "$ns" get pod "$pod" -L openbao-initialized,openbao-sealed,openbao-active,openbao-version
   ```

   Check that the Role grants `register-pod` on `podregistrations.admission.kubebao.org` with the ServiceAccount
   name in `resourceNames`. The RoleBinding must bind that Role to the same ServiceAccount in the Pod's namespace.
   For an initialized, unsealed voter, expect `openbao-initialized=true`, `openbao-sealed=false` and the running
   version. If a Service selects `openbao-active=true`, check that its EndpointSlices include the current leader.

## Recover from a failed operator upgrade

Prefer a forward fix on a newer stable release. If that is not possible, validate the exact older controller and CRD
combination in staging before changing production. A chart rollback leaves CRDs and workload state in place.
Use backup and restore procedures when the failure affects the OpenBao data path.

In a 0.7.0 recovery rehearsal, compare the installed admission policies and bindings with the original inventory.
Reapplying the older Kustomize manifests leaves newer objects in place. Account for the StatefulSet scale and
workload Pod registration policies and their bindings when restoring the original installation.

With 0.7.0 admission policies, a replacement Pod that uses a custom workload ServiceAccount can become Ready
while its registration requests fail with HTTP 422. Existing Pods can retain their labels and hide the problem.
Check registration and Service endpoints after replacement. If registration fails, restore the matching 0.7.1
components and verify the live endpoints again before replacing more Pods.
