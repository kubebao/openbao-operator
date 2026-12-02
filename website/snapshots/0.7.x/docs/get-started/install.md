---
title: Install the operator
description: Install OpenBao Operator 0.7.0 with Helm and verify the controllers, CRDs, and admission policies.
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

Install the pinned 0.7.0 release with Helm in the default multi-tenant mode, then verify it. Complete
[artifact verification](../../security/supply-chain/) first. To change names, namespaces, tenancy, Pod Security label
ownership, or the platform, see [Customize the installation](../../configure/installation/).

{{< callout type="warning" title="These commands are for a new installation" >}}
For an existing 0.6 installation, follow the [API group migration](../../operate/api-group-migration/).
Applying the new chart or manifests directly leaves the old API resources unmanaged.
{{< /callout >}}

## Before you begin

- Use Kubernetes 1.34 or newer and check the [compatibility requirements](../../reference/compatibility/).
- Use an identity that can create cluster-scoped CRDs, RBAC, and ValidatingAdmissionPolicies.
- Install `kubectl` and Helm with OCI registry support.
- If the cluster cannot pull from public registries, [mirror runtime images and configure registry credentials](../../configure/air-gapped/)
  first.

## Install with Helm

1. Install the chart.

   {{< command label="apply" title="Install OpenBao Operator 0.7.0" >}}
   helm upgrade --install openbao-operator \
     oci://ghcr.io/kubebao/charts/openbao-operator \
     --version 0.7.0 \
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

{{< command label="apply" title="Apply the 0.7.0 manifest" >}}
kubectl apply --server-side -f \
  https://github.com/kubebao/openbao-operator/releases/download/0.7.0/install.yaml
{{< /command >}}

Then run the verification steps above. The manifest always uses the default namespace, names, and settings. For
anything else, [render the chart](../../configure/installation/#render-the-chart-without-helm) and apply the result.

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
