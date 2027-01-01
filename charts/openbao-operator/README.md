# OpenBao Operator Helm Chart

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="https://raw.githubusercontent.com/kubebao/openbao-operator/main/website/static/img/brand/kubebao-logo-dark.png" />
  <img src="https://raw.githubusercontent.com/kubebao/openbao-operator/main/website/static/img/brand/kubebao-logo.png" alt="KubeBao" width="240" height="240" />
</picture>

This chart installs the OpenBao Operator and its cluster-scoped dependencies.

## Prerequisites

- Kubernetes `>=1.34.0-0`
- Helm `v3` or `v4`

## Install

Choose a [tenancy mode](https://docs.kubebao.org/docs/get-started/) before installation.
In multi-tenant mode, onboard the namespace. In single-tenant mode, verify the watched namespace and its RoleBinding.
The [installation procedure](https://docs.kubebao.org/docs/get-started/install/) covers Helm values,
namespace label ownership, CRDs, and verification.

The source chart keeps the previous release version until release preparation. For unreleased changes,
use a verified edge chart or set the manager and helper images to matching candidate builds.
For 0.5.1 and earlier, use the artifacts published under `dc-tec` for the installed release.

## Try the chart examples

The Artifact Hub examples assume multi-tenant mode. Create `openbao-demo` first and verify that the
`OpenBaoTenant` in `openbao-operator-system` grants the controller access there. Create the
`dev-cluster-client` ServiceAccount in `openbao-demo` before creating `dev-cluster`. Follow
[Create the first cluster](https://docs.kubebao.org/next/docs/get-started/create-cluster/) for the client
login, expected policies and cleanup. The example uses `Retain`. Deleting the cluster leaves recovery material.

For a dedicated operator, skip `OpenBaoTenant`. Set both the cluster namespace and the ServiceAccount
namespace in `bound_subject` to the watched namespace. Use the manual for the operator version you installed.

## Common Configuration

The examples below are Helm values fragments. Merge the settings you need into `operator-values.yaml` and use that
file with the installation procedure.

### Multi-tenant mode (default)

```yaml
tenancy:
  mode: multi
```

### Multi-tenant mode with platform-managed Pod Security labels

Use this when Rancher or another platform policy layer owns namespace labels. The chart keeps tenant RBAC and quota onboarding in the operator, removes namespace update/patch RBAC from the Provisioner, and configures admission policy to deny Provisioner namespace mutations.

```yaml
tenancy:
  mode: multi
  namespacePodSecurityLabels:
    mode: external
```

### Single-tenant mode

```yaml
tenancy:
  mode: single
  targetNamespace: openbao-system
```

### Single-tenant mode with custom Helm identity

Use the release name or `fullnameOverride` when you want a custom operator identity. The chart keeps the controller `ServiceAccount`, single-tenant `RoleBinding`, and admission-policy references aligned from the rendered fullname.

```yaml
fullnameOverride: team-bao-operator

tenancy:
  mode: single
  targetNamespace: openbao-system
```

### Pin default helper images

Set `helperImages.init` and `helperImages.backup` to complete image references when the
installation must pin default helpers by digest. Empty values use the configured repository and operator version.
Image fields on an `OpenBaoCluster` or `OpenBaoRestore` still take precedence over these defaults.

Edge packages populate these values and the manager digest from the verified candidate. See the
[edge installation instructions](https://docs.kubebao.org/next/docs/get-started/install/).

## Upgrade

For a stable release, follow [Upgrade the operator](https://docs.kubebao.org/docs/operate/upgrade-operator/).

Before installing this source revision, finish any BlueGreen operation and switch to RollingUpdate
on a compatible release. [Check the live installation](../../website/content/docs/operate/upgrade-operator.md#check-the-live-installation)
before applying CRDs. The Helm pre-upgrade Job repeats the check with the controller ServiceAccount.
Keep hooks enabled.

## Uninstall

Follow [Uninstall the operator](https://docs.kubebao.org/docs/get-started/install/#uninstall-the-operator)
for removal instructions and CRD-retention requirements.

## Values Reference

See:

- `charts/openbao-operator/values.yaml`
- `charts/openbao-operator/values.schema.json`

## More Information

- [Documentation](https://docs.kubebao.org/)
- [Compatibility matrix](https://docs.kubebao.org/docs/reference/compatibility/)
- [Source](https://github.com/kubebao/openbao-operator)
