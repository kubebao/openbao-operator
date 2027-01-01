<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="website/static/img/brand/kubebao-logo-dark.png" />
  <img src="website/static/img/brand/kubebao-logo.png" alt="KubeBao" width="320" height="320" />
</picture>

**Secure lifecycle management for OpenBao on Kubernetes.**

[![CI](https://github.com/kubebao/openbao-operator/actions/workflows/ci.yml/badge.svg)](https://github.com/kubebao/openbao-operator/actions/workflows/ci.yml)
[![OpenSSF Best Practices](https://www.bestpractices.dev/projects/15732/badge)](https://www.bestpractices.dev/projects/15732)
[![Go Version](https://img.shields.io/github/go-mod/go-version/kubebao/openbao-operator?filename=go.mod&label=Go&logo=go&logoColor=white)](https://github.com/kubebao/openbao-operator/blob/main/go.mod)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)
[![Docs](https://img.shields.io/badge/Docs-Live-green)](https://docs.kubebao.org/)
[![Artifact Hub](https://img.shields.io/badge/Artifact_Hub-Helm_OCI-417598?logo=artifacthub&logoColor=white)](https://artifacthub.io/packages/search?repo=openbao-operator)

[Get started](#get-started) • [Compatibility](#compatibility) • [Documentation](#documentation) • [Contributing](#contributing)

</div>

> [!WARNING]
> The API is `v1alpha1`. Minor releases can introduce breaking changes. The maintainers provide best-effort
> support for the latest stable release line. For production, use the `Hardened` profile, keep admission
> enforcement enabled, pin versions and test upgrades in staging.

---

OpenBao Operator is a Kubernetes operator for [OpenBao](https://openbao.org) that automates lifecycle management: provisioning, TLS, backups/restores, upgrades, horizontal read scaling, and multi-tenancy controls.

OpenBao Operator is maintained by [KubeBao](https://kubebao.org), an independent open-source project. It is not an official OpenBao project.

## Get started

Follow the **[Getting started guide](https://docs.kubebao.org/docs/get-started/)** to choose a deployment
model, install the operator, onboard a namespace, and create your first OpenBao cluster.

The documentation covers evaluation and production prerequisites, including platform-managed namespace security and
private registries.

If you run 0.6, do not upgrade in place. [Migrate to the 0.7 API group](https://docs.kubebao.org/docs/operate/api-group-migration/).
For other versions, see [Upgrade the operator](https://docs.kubebao.org/docs/operate/upgrade-operator/).
To remove an installation, [uninstall the operator](https://docs.kubebao.org/docs/get-started/install/#uninstall-the-operator).

## Documentation

Full documentation is available at **[docs.kubebao.org](https://docs.kubebao.org/)**.

| | |
| :---: | :---: |
| [![User Guide](https://img.shields.io/badge/User_Guide-007EC6?style=for-the-badge&logo=readthedocs&logoColor=white)](https://docs.kubebao.org/docs/get-started/) | [![Architecture](https://img.shields.io/badge/Architecture-326CE5?style=for-the-badge&logo=kubernetes&logoColor=white)](https://docs.kubebao.org/contribute/architecture/) |
| **Installation, Operations, Day-2 Tasks** | **Component Design, Boundaries, Flows** |
| [![Security](https://img.shields.io/badge/Security-000000?style=for-the-badge&logo=imou&logoColor=white)](https://docs.kubebao.org/docs/security/) | [![Contributing](https://img.shields.io/badge/Contributing-181717?style=for-the-badge&logo=github&logoColor=white)](https://docs.kubebao.org/contribute/) |
| **Threat Model, Hardening, RBAC** | **Dev Setup, Coding Standards, Release** |
| [![Compatibility](https://img.shields.io/badge/Compatibility-10b981?style=for-the-badge&logo=kubernetes&logoColor=white)](https://docs.kubebao.org/docs/reference/compatibility/) | [![Samples](https://img.shields.io/badge/Samples-9333ea?style=for-the-badge&logo=yaml&logoColor=white)](config/samples/) |
| **Stable release compatibility** | **Configuration examples to adapt** |

> [!WARNING]
> Choose one example and review its version, credentials and deletion policy. Do not apply the entire
> samples directory. The Kustomize collection includes a restore request. The
> [full example](config/samples/production/openbao_v1alpha1_openbaocluster_full.yaml) under `production/`
> uses `Development` and `DeleteAll`. Deleting the cluster can remove its persistent volume claims and unseal key.

Recommended entry points:

- [Deployment Decision Guide](https://docs.kubebao.org/docs/get-started/deployment-model/)
- [Operator Invariants](https://docs.kubebao.org/contribute/architecture/invariants-and-boundaries/)
- [Production Checklist](https://docs.kubebao.org/docs/operate/production-readiness/)

## Compatibility

Check the [stable compatibility matrix](https://docs.kubebao.org/docs/reference/compatibility/) for the
Kubernetes and OpenBao versions tested with the latest release. Select your operator version in the handbook
if you run an older release.

## CRDs (API Surface)

- `OpenBaoCluster`: Deploy and operate an OpenBao cluster (TLS, unseal, backups, upgrades).
- `OpenBaoRestore`: Restore a cluster from a backup (separate controller).
- `OpenBaoTenant`: Multi-tenant provisioning flow (multi-tenant mode).

## Features

- **Tenancy** — In multi-tenant mode, the Provisioner grants the controller access to tenant namespaces.
  Single-tenant mode runs without the Provisioner.
- **Initialization** — For new clusters, both [security profiles](https://docs.kubebao.org/docs/configure/security-profile/)
  require `spec.controllerJWTMode: Target`, self-initialization with OIDC and at least one self-init request.
- **TLS** — Use operator-managed certificates for evaluation. For `Hardened` clusters, supply external
  certificates or configure OpenBao to obtain them through ACME.
- **Backups and restores** — Schedule Raft snapshots in S3, Google Cloud Storage or Azure Blob Storage.
  Use `OpenBaoRestore` to request a restore.
- **OpenBao upgrades** — The 0.7 operator supports `RollingUpdate` (the default) and `BlueGreen`.
  [Review the upgrade requirements](https://docs.kubebao.org/docs/operate/upgrades/) before changing the server version.
- **Read scaling** — Add non-voting replicas and route reads through a dedicated Service.

## Security model

- The [threat model](https://docs.kubebao.org/docs/security/threat-model/) describes the operator's trust assumptions.
- [Tenant boundaries](https://docs.kubebao.org/docs/security/tenant-boundaries/) explain how the controller
  gets access to each namespace and what that isolation covers.
- [Admission policies](https://docs.kubebao.org/docs/security/admission/) describe which requests Kubernetes rejects.
- [Report security issues privately](SECURITY.md#reporting-a-vulnerability).

## Contributing

The [Next compatibility matrix](https://docs.kubebao.org/next/docs/reference/compatibility/) describes
unreleased changes on `main`.

We welcome contributions! Please see the [Contributing Guide](https://docs.kubebao.org/contribute/) for details on:

- Setting up your development environment.
- Running the PR-equivalent local gate (`devenv test` followed by the `operator:bootstrap`, `operator:doctor`, and
  `operator:ci-core` Devenv tasks).
- Our AI-Assisted Contribution Policy.

## Official OpenBao Documentation

- [OpenBao Documentation](https://openbao.org/docs/)
- [OpenBao Upgrade Guide](https://openbao.org/docs/upgrading/)

## License

Apache-2.0. See `LICENSE`.
