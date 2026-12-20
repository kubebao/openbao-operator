---
title: Install the operator
description: Install OpenBao Operator 0.7.1 with Helm and verify the controllers, CRDs, and admission policies.
eyebrow: Get started · Step 2
weight: 2
verifiedBy:
  - charts/openbao-operator/Chart.yaml
  - charts/openbao-operator/values.yaml
  - charts/openbao-operator/templates/controller/deployment.yaml
  - charts/openbao-operator/templates/provisioner/deployment.yaml
  - charts/openbao-operator/templates/admission
  - config/default/kustomization.yaml
  - .github/workflows/release.yml
---

Install the pinned 0.7.1 release with Helm in the default multi-tenant mode, then verify it. Complete
[artifact verification](../../security/supply-chain/) first. To change names, namespaces, tenancy, Pod Security label
ownership, or the platform, see [Customize the installation](../../configure/installation/).

{{< callout type="warning" title="These commands are for a new installation" >}}
For an existing 0.7.0 installation, follow [Upgrade the operator](../../operate/upgrade-operator/).
For an existing 0.6 installation, follow the [API group migration](../../operate/api-group-migration/).
A direct chart or manifest upgrade from 0.6 leaves the `openbao.org` resources unmanaged.
{{< /callout >}}

## Before you begin

- Use Kubernetes 1.34 or newer and check the [compatibility requirements](../../reference/compatibility/).
  Functional CI targets Kubernetes 1.37 and also covers 1.35 and 1.36. The only functional check on
  Kubernetes 1.34 is the operator upgrade.
- Use an identity that can create cluster-scoped CRDs, RBAC, and ValidatingAdmissionPolicies.
- Install `kubectl` and Helm with OCI registry support.
- If the cluster cannot pull from public registries, [mirror runtime images and configure registry credentials](../../configure/air-gapped/)
  first.

## Install with Helm

1. Install the chart.

   {{< command label="apply" title="Install OpenBao Operator 0.7.1" >}}
   helm upgrade --install openbao-operator \
     oci://ghcr.io/kubebao/charts/openbao-operator \
     --version 0.7.1 \
     --namespace openbao-operator-system \
     --create-namespace \
     --wait
   {{< /command >}}

   The chart's `appVersion` selects the matching operator image. Add `--values operator-values.yaml` when you
   [customize the installation](../../configure/installation/).

2. Wait for the controller and the Provisioner.

   {{< command label="verify" title="Verify the Deployments" >}}
   kubectl -n openbao-operator-system rollout status \
     deployment/openbao-operator-controller --timeout=2m
   kubectl -n openbao-operator-system rollout status \
     deployment/openbao-operator-provisioner --timeout=2m
   {{< /command >}}

3. Verify the APIs and admission policies.

   {{< command label="verify" title="Verify cluster-scoped resources" >}}
   kubectl get crd \
     openbaoclusters.kubebao.org \
     openbaotenants.kubebao.org \
     openbaorestores.kubebao.org
   kubectl get validatingadmissionpolicies
   {{< /command >}}

   The CRDs must be `Established`, and the policy list must include the operator's policies.

4. Check the controller identity.

   {{< command label="inspect" title="Inspect the controller identity" >}}
   kubectl -n openbao-operator-system get deployment \
     openbao-operator-controller -o yaml
   {{< /command >}}

   The Deployment must use the `openbao-operator-controller` ServiceAccount and mount the projected `openbao-token`.
   New clusters authenticate the controller with a Pod-bound JWT for each cluster. Read
   [operator authentication](../../configure/operator-authentication/) before you create or migrate a cluster.

To run one controller for one existing namespace instead, without `OpenBaoTenant` or the Provisioner, add
`--set tenancy.mode=single --set tenancy.targetNamespace=<namespace>` to the install command. Only the controller
runs, and you skip namespace onboarding. [Single-tenant mode](../../configure/installation/#run-in-single-tenant-mode)
describes when to choose it and how to verify the scope.

## Install without Helm

The release publishes the default multi-tenant installation as one manifest. Apply it with server-side apply, because
the CRDs exceed the size limit of the `last-applied-configuration` annotation:

{{< command label="apply" title="Apply the 0.7.1 manifest" >}}
kubectl apply --server-side -f \
  https://github.com/kubebao/openbao-operator/releases/download/0.7.1/install.yaml
{{< /command >}}

Run the verification steps above. The manifest uses the default namespace, names, and settings.
For custom settings, [render the chart](../../configure/installation/#render-the-chart-without-helm) or use
the matching Kustomize overlay. For a dedicated namespace, see [Install with Kustomize](../single-tenant/#install-with-kustomize).

## Install with a custom raw identity

Use `config/overlays/custom-identity` when the platform owns a different operator namespace or `namePrefix`.
Obtain the pinned release source before changing the overlay:

{{< command label="configure" title="Clone the 0.7.1 release source" >}}
git clone --branch 0.7.1 --depth 1 \
  https://github.com/kubebao/openbao-operator.git openbao-operator-0.7.1
cd openbao-operator-0.7.1
{{< /command >}}

In `config/manager/kustomization.yaml`, replace `newName` and `newTag` in the existing `controller` image entry
with the values in this YAML fragment:

```yaml
images:
- name: controller
  newName: ghcr.io/kubebao/openbao-operator
  newTag: 0.7.1
```

Set the existing `OPERATOR_VERSION` environment entry to `0.7.1` in both `config/manager/controller.yaml` and
`config/manager/provisioner.yaml`. This value selects the matching helper images.

The tagged source contains placeholder image and version values until these entries are changed. Render the overlay
after setting both:

{{< command label="inspect" title="Render the custom identity" >}}
kubectl kustomize config/overlays/custom-identity
{{< /command >}}

Before applying the overlay, confirm:

1. Controller and Provisioner Deployments use `ghcr.io/kubebao/openbao-operator:0.7.1`.
2. Both Deployments set `OPERATOR_VERSION` to `0.7.1`.
3. Controller and Provisioner ServiceAccounts have the intended names and namespace.
4. RoleBinding and ClusterRoleBinding subjects point at those ServiceAccounts.
5. Admission-policy variables use the same namespace and ServiceAccount names.
6. `OPENBAO_JWT_AUDIENCE` matches the projected `openbao-token` audience.
7. The OpenBao JWT role's bound subject matches the rendered controller identity.

Apply only after the render is internally consistent:

{{< command label="apply" title="Apply the custom identity overlay" >}}
kubectl apply --server-side -k config/overlays/custom-identity
{{< /command >}}

## Uninstall the operator

{{< command label="remove" title="Remove the Helm release" >}}
helm uninstall openbao-operator --namespace openbao-operator-system
{{< /command >}}

{{< callout type="warning" title="Helm retains all three CRDs" >}}
Deleting the CRDs also deletes their custom resources from the Kubernetes API and can trigger or bypass lifecycle
expectations depending on what remains. Inventory every `OpenBaoCluster`, `OpenBaoTenant`, and `OpenBaoRestore` before a
separate CRD-deletion operation.
{{< /callout >}}

## Troubleshoot installation

| Symptom | Check |
| --- | --- |
| `no matches for kind "OpenBaoCluster"` | The CRDs are installed and `Established` |
| Controller runs but the Provisioner is absent | The install did not set `tenancy.mode=single` |
| Tenant provisioning fails on a namespace label update | The platform restricts Pod Security labels; [set external label ownership](../../configure/installation/#set-pod-security-label-ownership) |
| Pods run but admission rejects ordinary resources | Policy bindings, rendered identity variables, and API server ValidatingAdmissionPolicy support |
| Custom names break reconciliation | Every ServiceAccount, RoleBinding subject, admission variable, and JWT bound subject |
| OpenShift rejects Pod security fields | [Platform selection](../../configure/installation/#select-the-platform) and SCC ownership |

In multi-tenant mode, continue with [namespace onboarding](../onboard-namespace/).
