# Install in single-tenant mode

OpenBao Operator 0.7.x · Stable · 0.7.1 · Source a272afd9fc337c6c9ddbcc0cfe95749f67e2bced

[Canonical page](https://docs.kubebao.org/docs/get-started/single-tenant/) · [Manual index](https://docs.kubebao.org/docs/llms.txt)

Run one controller for one existing namespace with Helm or the Kustomize overlay.

Single-tenant mode runs only the controller and limits its workload permissions to one existing namespace. It does
not run the Provisioner or use `OpenBaoTenant`.

## Choose single-tenant mode

| Use multi-tenant mode when | Use single-tenant mode when |
| --- | --- |
| A platform team operates OpenBao for several namespaces. | One team owns one operator and one target namespace. |
| Namespace access must pass through `OpenBaoTenant`. | The team does not need the tenant-onboarding workflow. |
| The controller discovers clusters across the platform and receives workload permissions only in onboarded namespaces. | The controller watches one namespace through `WATCH_NAMESPACE`. |

Single-tenant mode reduces the shared-platform machinery. It also gives the dedicated controller direct permissions
in the target namespace, so the platform must own that RoleBinding explicitly.

> **WARNING · Migrate an existing installation**
>
> These commands install a new operator. For an existing 0.6 installation, use the
> [API group migration](https://docs.kubebao.org/docs/operate/api-group-migration/) instead of a direct chart upgrade.


## Install with Helm

Use the pinned 0.7.1 chart. Complete [artifact verification](https://docs.kubebao.org/docs/security/supply-chain/) before
installation.

1. Create the target namespace through the platform's normal workflow. The chart must create a RoleBinding in this
   namespace during installation.

   **apply** · Create the target namespace

   ```bash
   kubectl create namespace openbao
   ```


2. Install the operator.

   **apply** · Install a single-tenant operator

   ```bash
   helm upgrade --install openbao-operator \
     oci://ghcr.io/kubebao/charts/openbao-operator \
     --version 0.7.1 \
     --namespace openbao-operator-system \
     --create-namespace \
     --set tenancy.mode=single \
     --set tenancy.targetNamespace=openbao
   ```


When `tenancy.targetNamespace` is omitted, the chart watches its release namespace and `--create-namespace` creates
that namespace.

3. Verify that the rendered Deployment contains `WATCH_NAMESPACE=openbao`, the target RoleBinding is in `openbao`, and
   no Provisioner resources exist. Custom release names or `fullnameOverride` values change the controller identity;
   keep manually managed JWT roles aligned with the rendered ServiceAccount.

   **verify** · Verify single-tenant scope

   ```bash
   kubectl -n openbao-operator-system rollout status \
     deployment/openbao-operator-controller --timeout=2m
   kubectl -n openbao-operator-system get deployment \
     openbao-operator-controller \
     -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="WATCH_NAMESPACE")].value}{"\n"}'
   kubectl -n openbao get rolebinding openbao-operator-single-tenant
   kubectl -n openbao-operator-system get deployment
   ```


   The JSONPath command must print `openbao`. The Deployment list must contain the controller and no Provisioner.

## Install with Kustomize

1. Create the operator and target namespaces through your normal platform workflow.

   **apply** · Create the example namespaces

   ```bash
   kubectl create namespace openbao-operator-system
   kubectl create namespace openbao
   ```


2. Obtain the matching published operator source.

   **configure** · Clone the operator source

   ```bash
   git clone https://github.com/kubebao/openbao-operator.git
   cd openbao-operator
   git checkout 0.7.1
   ```


3. Set the manager image and `OPERATOR_VERSION` to the verified 0.7.1 release, as described in
   [Install with a custom raw identity](https://docs.kubebao.org/docs/get-started/install/#install-with-a-custom-raw-identity).

4. Set the operator namespace in `config/overlays/single-tenant/kustomization.yaml`.

   The shipped value is `openbao-operator-system`. Change both the `namespace` field and the namespace resource when
   your platform uses another namespace.

5. Set `data.WATCH_NAMESPACE` in `config/overlays/single-tenant/target_namespace_config.yaml`.

   The overlay uses this value for both the controller environment and the target RoleBinding namespace. The shipped
   value is `openbao`.

6. Render the overlay before applying it.

   **inspect** · Render the single-tenant install

   ```bash
   kubectl kustomize config/overlays/single-tenant
   ```


   Confirm that:

   - the controller Deployment contains the intended `WATCH_NAMESPACE`;
   - the `openbao-operator-single-tenant` RoleBinding is in that namespace;
   - the RoleBinding subject names the rendered controller ServiceAccount and operator namespace;
   - no Provisioner Deployment, ServiceAccount, Service, or binding remains.

7. Apply the overlay with server-side apply.

   **apply** · Install the single-tenant operator

   ```bash
   kubectl apply --server-side -k config/overlays/single-tenant
   ```


8. Verify the controller and namespace scope.

   **verify** · Verify single-tenant mode

   ```bash
   kubectl -n openbao-operator-system rollout status \
     deployment/openbao-operator-controller --timeout=2m
   kubectl -n openbao-operator-system get deployment \
     openbao-operator-controller \
     -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="WATCH_NAMESPACE")].value}{"\n"}'
   kubectl -n openbao get rolebinding openbao-operator-single-tenant
   ```


   The JSONPath command must print the target namespace. No Provisioner Pod must be running.

## Customize the Kustomize controller identity

Use `config/overlays/single-tenant-custom-identity` when you also need a custom namespace or `namePrefix`. That overlay
updates the controller ServiceAccount, target RoleBinding, controller environment, and admission-policy identity
variables together.

Render the overlay and verify every identity reference before applying it:

**inspect** · Render the custom-identity variant

```bash
kubectl kustomize config/overlays/single-tenant-custom-identity
```


Also update any manually managed OpenBao JWT role so its `bound_subject` matches the rendered ServiceAccount. See
[operator authentication](https://docs.kubebao.org/docs/configure/operator-authentication/).

## Change tenancy modes carefully

- Before moving from multi-tenant to single-tenant, remove every `OpenBaoTenant` dependency and verify the new direct
  RoleBinding before removing the Provisioner.
- Before moving from single-tenant to multi-tenant, onboard the namespace and verify the tenant handoff before removing
  the direct single-tenant RoleBinding.
- Do not leave both authorization models in place. Stale RoleBindings can preserve authority that the new model did
  not intend.

After verification, [create the cluster](https://docs.kubebao.org/docs/get-started/create-cluster/) in the watched namespace. Skip the onboarding step.
