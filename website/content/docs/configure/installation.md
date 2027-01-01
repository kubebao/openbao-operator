---
title: Customize a multi-tenant or single-tenant installation
description: Set up a single-tenant operator, customize Helm values or render a manifest for your platform.
weight: 3
aliases:
  - /docs/get-started/single-tenant/
verifiedBy:
  - charts/openbao-operator/values.yaml
  - charts/openbao-operator/templates/_helpers.tpl
  - charts/openbao-operator/templates/controller/deployment.yaml
  - charts/openbao-operator/templates/rbac/single-tenant-clusterrole.yaml
  - charts/openbao-operator/templates/rbac/provisioner-clusterroles.yaml
  - charts/openbao-operator/templates/admission
  - cmd/controller/startup_helpers.go
  - cmd/controller/run_config.go
  - internal/service/provisioner/manager_tenant.go
  - mk/development.mk
---

Every installation setting is a Helm value. Install the chart with a values file, or render it with `helm template`
when Helm should not own the release. The published `install.yaml` is the default multi-tenant installation and
cannot be customized.

## Manage values

1. Select an edge chart as described in [Install the operator](../../get-started/install/#install-the-edge-chart),
   then read its defaults.

   {{< command label="inspect" title="Read the candidate's values" >}}
   helm show values "${EDGE_CHART}@${EDGE_CHART_DIGEST}"
   {{< /command >}}

   The complete reference is
   [`values.yaml`](https://github.com/kubebao/openbao-operator/blob/main/charts/openbao-operator/values.yaml).
   Edge charts pin the operator and helper images to the candidate's digests. Do not override `image` or
   `helperImages`.

2. Save your overrides in `operator-values.yaml`. The edge chart procedure passes the file to every install and
   upgrade.

3. Verify the installation as described in that procedure, using your namespace and names.

## Render the chart without Helm

Use a render when a GitOps controller or plain `kubectl` owns the resources.

{{< command label="inspect" title="Render the installation" >}}
helm template openbao-operator "${EDGE_CHART}@${EDGE_CHART_DIGEST}" \
  --namespace openbao-operator-system \
  --kube-version <kubernetes-version> \
  --include-crds \
  --values operator-values.yaml \
  > openbao-operator.yaml
{{< /command >}}

Before applying the render, check the controller and Provisioner ServiceAccounts, RoleBinding subjects,
admission-policy identity variables, images, and namespaces.

- Set `--kube-version` to the target cluster's version, such as `1.37.0`. Without it, Helm 3.18 and older use a
  default below the chart's 1.34 minimum.
- `helm template` omits CRDs unless you pass `--include-crds`.
- The render does not create the operator namespace. Create it first.
- `helm template` cannot detect OpenShift. Set the [platform](#select-the-platform) explicitly.
- Apply with `kubectl apply --server-side`, and let the CRDs become `Established` before you apply OpenBao custom
  resources. Configure the same ordering in a GitOps controller.

## Change names and namespaces

The release namespace is the operator namespace. Resource names come from the release name, or from
`fullnameOverride` when it is set: the chart names the controller `<fullname>-controller` and the Provisioner
`<fullname>-provisioner`.

```yaml
fullnameOverride: baoctl
```

The chart derives ServiceAccounts, RoleBinding subjects, and admission-policy identity variables from the same values,
so they stay consistent. Two settings outside the chart must follow a rename:

- OpenBao JWT roles that bind the controller's ServiceAccount. See
  [operator authentication](../operator-authentication/).
- Any platform policy or tooling that names the operator's ServiceAccounts or Deployments.

## Run in single-tenant mode

| Use multi-tenant mode when | Use single-tenant mode when |
| --- | --- |
| A platform team operates OpenBao for several namespaces. | One team owns one operator and one target namespace. |
| Namespace access must pass through `OpenBaoTenant`. | The team does not need the tenant-onboarding workflow. |
| The controller receives workload permissions only in onboarded namespaces. | The controller watches one namespace through `WATCH_NAMESPACE`. |

Single-tenant mode runs only the controller. It gives the controller direct permissions in the target namespace, so
the platform must own that RoleBinding explicitly.

1. Create the target namespace through the platform's normal workflow. The chart creates a RoleBinding in it.

   {{< command label="apply" title="Create the target namespace" >}}
   kubectl create namespace openbao
   {{< /command >}}

2. Set the tenancy values.

   ```yaml
   tenancy:
     mode: single
     targetNamespace: openbao
   ```

   When `targetNamespace` is empty, the controller watches the release namespace.

3. [Install the chart](../../get-started/install/#install-the-edge-chart) with these values, then verify the scope.

   {{< command label="verify" title="Verify single-tenant scope" >}}
   kubectl -n openbao-operator-system rollout status \
     deployment/openbao-operator-controller --timeout=2m
   kubectl -n openbao-operator-system get deployment \
     openbao-operator-controller \
     -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="WATCH_NAMESPACE")].value}{"\n"}'
   kubectl -n openbao get rolebinding openbao-operator-single-tenant -o yaml
   kubectl -n openbao-operator-system get deployments \
     -o 'custom-columns=NAME:.metadata.name,ACCOUNT:.spec.template.spec.serviceAccountName,IMAGE:.spec.template.spec.containers[0].image'
   {{< /command >}}

   The JSONPath command must print `openbao`. Check that the RoleBinding grants the `openbao-operator-single-tenant`
   ClusterRole to the controller's actual ServiceAccount in `openbao-operator-system`. This release must have
   no Provisioner. If any value differs, correct the chart values before you create a cluster.

Skip namespace onboarding and [create the cluster](../../get-started/create-cluster/) in the watched namespace.

To change the mode of an existing installation:

- From multi-tenant to single-tenant, remove every `OpenBaoTenant` dependency and verify the direct RoleBinding before
  you remove the Provisioner.
- From single-tenant to multi-tenant, onboard the namespace and verify the tenant handoff before you remove the direct
  RoleBinding.
- Do not leave both authorization models in place. A stale RoleBinding can keep authority that the new model did not
  intend.

## Set Pod Security label ownership

In multi-tenant mode, the Provisioner sets the namespace labels `pod-security.kubernetes.io/enforce`,
`pod-security.kubernetes.io/audit`, and `pod-security.kubernetes.io/warn` to `restricted`.

If a platform controller owns these labels or an admission policy restricts their updates, set external ownership
before you onboard a namespace:

```yaml
tenancy:
  namespacePodSecurityLabels:
    mode: external
```

The setting applies to every tenant namespace of the installation; it is not an `OpenBaoTenant` field. The chart
removes namespace update and patch permissions from the Provisioner and configures admission to deny its namespace
updates. Existing labels remain unchanged, and the platform team must apply the required Pod Security policy. The
operator still manages tenant RBAC, Secret allowlists, ResourceQuota, and LimitRange.

Rancher is one example: its webhook requires separate authorization to update Pod Security labels. See
[Rancher's namespace admission guidance](https://ranchermanager.docs.rancher.com/reference-guides/rancher-webhook#application-fails-to-deploy-due-to-rancher-webhook-blocking-access).

## Select the platform

The chart defaults to `platform: auto`. At install time, Helm renders OpenShift security contexts when the cluster
serves `security.openshift.io/v1`. At startup, the controller detects OpenShift through API discovery. A discovery
request that fails or exceeds 10 seconds blocks startup; check API server connectivity and discovery permissions
before you restart the controller.

Set `platform: openshift` or `platform: kubernetes` to skip detection, and always set it when you render the chart
with `helm template`. OpenShift mode omits fixed `runAsUser` and `fsGroup` IDs so the Security Context Constraint can
assign namespace-scoped IDs. Validate the result against the cluster's SCC and admission configuration.

The chart passes the value to the controller as the `OPERATOR_PLATFORM` environment variable, which takes precedence
over the deprecated `--platform` flag. Accepted values are `auto`, `kubernetes`, and `openshift`; other values block
startup.
