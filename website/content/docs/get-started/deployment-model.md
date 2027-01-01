---
title: Choose a deployment model
description: Choose tenancy, security, bootstrap, TLS, installation, and upgrade contracts for the environment.
weight: 1
verifiedBy:
  - internal/app/openbaocluster/statusops/user_access_bootstrap.go
  - internal/port/workload/upgrade_compatibility.go
  - internal/service/upgrade/rolling/voters.go
  - internal/service/workload/replacement.go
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

The chart defaults to multi-tenant mode. For a dedicated operator,
[set the watched namespace](../../configure/installation/#run-in-single-tenant-mode) before installation.

## Choose the cluster contract

| Decision | Evaluation | Production recommendation | Actual default or requirement |
| --- | --- | --- | --- |
| Security profile | `Development` | `Hardened` | `spec.profile` is required and has no default |
| Replicas | One or more | At least three voters | API defaults to three; `Hardened` rejects fewer than three |
| TLS | `OperatorManaged` | `External` or `ACME` | TLS mode defaults to `OperatorManaged`; `Hardened` rejects it |
| Unseal | Static auto-unseal | External KMS, transit, KMIP, OCI KMS, or PKCS#11 | Omitted unseal defaults to static |
| Initialization | Self-init with a disposable client | Self-init with human and operator access | Both profiles require `Target` and self-init with OpenID Connect (OIDC) on creation |
| Upgrade | `RollingUpdate` | Plan for voter replacement and client retries | `RollingUpdate` is the only supported strategy |
| Admission | Leave enabled | Leave enabled | Chart default is enabled |

For every new cluster, set `spec.controllerJWTMode: Target`, `spec.selfInit.enabled: true` and
`spec.selfInit.oidc.enabled: true`. Add at least one entry to `spec.selfInit.requests`.
Check the [profile requirements](../../configure/security-profile/) before you submit the manifest.

## Choose the installation owner

| Owner | Use it when | Install with |
| --- | --- | --- |
| Helm | The platform wants a versioned, configurable release | The chart and a values file |
| GitOps or `kubectl` with custom settings | Another tool owns the resources, but names, namespaces, or tenancy differ from the defaults | A `helm template` render of the chart, committed or applied |
| `kubectl` with default settings | The default namespace, names, and multi-tenant mode fit | The published `install.yaml` |

All customization goes through chart values; see [Customize the installation](../../configure/installation/). The
chart defaults to multi-tenant mode. Set `tenancy.mode=single` and `tenancy.targetNamespace` for the dedicated
single-tenant path, which runs no Provisioner.

## Separate authentication decisions

Plan access for each identity before initialization.

- Self-init OIDC configures authentication for the controller and lifecycle Jobs.
- The [disposable example](../create-cluster/) tests a ServiceAccount login. The operator can report
  `UserAccessUnverified` because the example omits human sign-in.
- For production, [configure human sign-in](../../configure/initialize/) through `spec.selfInit.requests`
  before self-init revokes the bootstrap root token. Verify that an administrator can sign in before accepting traffic.
- Later OpenBao permission changes require administrator approval.
  [Approved policy reconciliation](../../operate/operator-policies/) can restore built-in policies after self-init.

Review [operator authentication](../../configure/operator-authentication/) and [operator authorization](../../configure/operator-authorization/)
before a production bootstrap or any custom controller identity.

## Plan for rolling upgrades

The operator upgrades voters in place, one Pod at a time. One or two voters cannot maintain a write quorum
during replacement. With three or more voters, plan for clients to reconnect and retry requests during leader
changes. Test [the rollout and recovery plan](../prepare-day-2/#plan-upgrades) before serving production traffic.

Continue with [installation](../install/) only when these choices are explicit.
