---
title: Choose a deployment model
description: Choose tenancy, security, bootstrap, TLS, installation, and upgrade contracts for the environment.
eyebrow: Get started · Step 1
weight: 1
verifiedBy:
  - charts/openbao-operator/values.yaml
  - api/v1alpha1/openbaocluster_types.go
  - api/v1alpha1/openbaocluster_networking_types.go
  - api/v1alpha1/openbaocluster_selfinit_types.go
  - api/v1alpha1/openbaocluster_operations_types.go
  - config/policy/openbao-validate-openbaocluster.yaml
---

## Decide the tenancy model

| Model | Use it when | Control-plane behavior | Namespace handoff |
| --- | --- | --- | --- |
| Multi-tenant | A platform team operates OpenBao for one or more namespaces | Runs the controller and Provisioner | Every target namespace is introduced through `OpenBaoTenant` |
| Single-tenant | One team owns one operator and one namespace | Runs only the controller with `WATCH_NAMESPACE` | A direct target RoleBinding replaces `OpenBaoTenant` |

The Helm chart defaults to multi-tenant mode. This is an implementation default, not a claim that every production
deployment must be shared. Use [single-tenant mode](../../configure/installation/#run-in-single-tenant-mode) when its dedicated ownership boundary fits.

## Choose the cluster contract

| Decision | Evaluation | Production recommendation | Actual default or requirement |
| --- | --- | --- | --- |
| Security profile | `Development` | `Hardened` | `spec.profile` is required and has no default |
| Replicas | One or more | At least three voters | API defaults to three; `Hardened` rejects fewer than three |
| TLS | `OperatorManaged` | `External` or `ACME` | TLS mode defaults to `OperatorManaged`; `Hardened` rejects it |
| Unseal | Static auto-unseal | External KMS, transit, KMIP, OCI KMS, or PKCS#11 | Omitted unseal defaults to static |
| Initialization | Operator-managed evaluation flow | Self-init with operator and human authentication | Self-init defaults to disabled; `Hardened` requires it |
| Upgrade | `RollingUpdate` | Start with `RollingUpdate`; choose `BlueGreen` for controlled cutover | Rolling update is the API default |
| Admission | Leave enabled | Leave enabled | Chart default is enabled |

Do not create a `Hardened` cluster until all required fields are complete. Admission requires External or ACME TLS,
non-static unseal, enabled self-init, and at least three replicas. Self-init also requires a non-empty request list.

## Choose the installation owner

| Owner | Use it when | Install with |
| --- | --- | --- |
| Helm | The platform wants a versioned, configurable release | The chart and a values file |
| GitOps or `kubectl` with custom settings | Another tool owns the resources, but names, namespaces, or tenancy differ from the defaults | A `helm template` render of the chart, committed or applied |
| `kubectl` with default settings | The default namespace, names, and multi-tenant mode fit | The published `install.yaml` |
| Kustomize | You maintain an overlay for a custom identity or a dedicated namespace | The [custom identity](../install/#install-with-a-custom-raw-identity) or [single-tenant overlay](../single-tenant/#install-with-kustomize) from the release |

For chart settings, see [Customize the installation](../../configure/installation/). The
chart defaults to multi-tenant mode. Set `tenancy.mode=single` and `tenancy.targetNamespace` for the dedicated
single-tenant path, which runs no Provisioner.

## Separate authentication decisions

Operator lifecycle access and human login are different contracts:

- `spec.selfInit.oidc.enabled` bootstraps projected-JWT authentication for the controller and lifecycle Jobs.
- `spec.selfInit.requests` must create at least one usable human authentication path before the root token is revoked.
- Later OpenBao permission changes require administrator approval. [Approved policy reconciliation](../../operate/operator-policies/) can restore built-in policy contents after self-init.

Review [operator authentication](../../configure/operator-authentication/) and [operator authorization](../../configure/operator-authorization/)
before a production bootstrap or any custom controller identity.

## Decide whether BlueGreen is justified

Start with `RollingUpdate` when sequential Pod replacement and lower resource overhead are acceptable. Choose
`BlueGreen` when parallel validation, manual promotion, or a stronger cutover boundary justifies the extra workloads,
PVCs, states, and peer-management authority.

The operator can switch either strategy on an existing healthy, idle cluster. The strategy change must be a separate
request from any version, image, replica, storage, or restart change. See
[prepare for production operations](../prepare-day-2/#switch-an-idle-upgrade-strategy).

Continue with [installation](../install/) only when these choices are explicit.
