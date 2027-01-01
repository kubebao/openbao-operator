# OpenBao Operator

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="website/static/img/brand/kubebao-logo-dark.png" />
  <img align="right" src="website/static/img/brand/kubebao-logo.png" alt="KubeBao" width="88" height="88" />
</picture>

OpenBao Operator runs [OpenBao](https://openbao.org/) on Kubernetes. Define an `OpenBaoCluster` resource
to provision a cluster, manage TLS certificates, schedule Raft snapshots and coordinate upgrades.

[KubeBao](https://kubebao.org/) maintains the operator independently of the OpenBao project.

## Get started

- **Evaluate the operator.** [Install the operator and create a disposable cluster](https://docs.kubebao.org/docs/get-started/).
  Verify that a client can sign in.
- **Plan a production deployment.** [Check compatibility](https://docs.kubebao.org/docs/reference/compatibility/)
  and [review production readiness](https://docs.kubebao.org/docs/operate/production-readiness/).
  Use the `Hardened` profile, keep admission enforcement enabled and pin the versions you deploy.
- **Operate an existing cluster.** [Back up, restore or troubleshoot OpenBao](https://docs.kubebao.org/docs/operate/).
  Select the manual for your installed operator version.

The API is `v1alpha1`. Minor releases can introduce breaking changes. The maintainers provide best-effort
support for the latest stable release line. Test upgrades in staging.

## Upgrade OpenBao or the operator

To change the server version, follow [Upgrade OpenBao](https://docs.kubebao.org/docs/operate/upgrades/).
To change the operator, read [Upgrade the operator](https://docs.kubebao.org/docs/operate/upgrade-operator/)
in the manual for the target release. Check these prerequisites before changing the custom resource definitions
(CRDs) or the controller.

- **From 0.6 to 0.7**, do not upgrade in place. [Migrate the API group](https://docs.kubebao.org/docs/operate/api-group-migration/)
  from `openbao.org` to `kubebao.org` with the 0.7 migration tool.
- **From 0.7 to 0.8**, start with the [upgrade assessment in this checkout](website/content/docs/operate/upgrade-assessment.md).
  If any cluster uses `BlueGreen`,
  [switch to `RollingUpdate` and verify the switch](website/content/docs/operate/upgrade-operator.md#switch-to-rollingupdate-before-upgrading)
  while the compatible 0.7 operator still manages the cluster. Then follow the
  [0.8 upgrade procedure](website/content/docs/operate/upgrade-operator.md).

## What the operator manages

- `OpenBaoCluster` defines a cluster, including its storage, TLS, seal, backup schedule and upgrade strategy.
- `OpenBaoTenant` authorizes the controller to manage an existing namespace in multi-tenant mode.
  A single-tenant installation runs without the Provisioner and watches one namespace.
- `OpenBaoRestore` requests a restore from a snapshot. Review the
  [restore prerequisites](https://docs.kubebao.org/docs/operate/restore/) before creating the resource.

For new clusters, both [security profiles](https://docs.kubebao.org/docs/configure/security-profile/) require
`spec.controllerJWTMode: Target`, self-initialization with OIDC and at least one self-init request.
Plan how administrators will sign in before self-initialization revokes the initial root token.

## Use the examples

For a first deployment from this checkout, start with the [installation and evaluation guide](website/content/docs/get-started/_index.md).
For a new Hardened cluster, review the [full example](config/samples/production/openbao_v1alpha1_openbaocluster_full.yaml)
and [prepare its dependencies](config/samples/README.md#prepare-a-hardened-cluster) before creation.

> [!WARNING]
> Select [one example](config/samples/README.md). The root and `basics/` collections include a restore request.
> If GitOps tracks the samples, [protect existing resources](config/samples/README.md#protect-existing-resources)
> before updating the source. Pruning the previous full example can delete its data and unseal key.

## Security and contributions

Review the [threat model](https://docs.kubebao.org/docs/security/threat-model/) and
[tenant boundaries](https://docs.kubebao.org/docs/security/tenant-boundaries/).
[Report security issues privately](SECURITY.md#reporting-a-vulnerability).

Read the [contributor guide](CONTRIBUTING.md) to set up a workstation and run tests.
The [Next handbook](https://docs.kubebao.org/next/docs/) tracks unreleased changes on `main`.
For a different branch, use the [handbook in this checkout](website/content/docs/).

Licensed under [Apache 2.0](LICENSE).
