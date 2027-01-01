# Get started

OpenBao Operator 0.6.x · Previous stable · 0.6.3 · Page revision 483de2b6a3038bd282009dfec3728b60fd977713

Documentation for the 0.6 minor line through OpenBao Operator 0.6.3.

[Canonical page](https://docs.kubebao.org/0.6.x/docs/get-started/) · [Manual index](https://docs.kubebao.org/0.6.x/docs/llms.txt)

Choose a deployment model, install OpenBao Operator, onboard a namespace, and create the first cluster.

Use this guide to install the operator with an explicit ownership model, create the first cluster, and identify the
controls required before production.

## Before you begin

You need:

- a Kubernetes cluster that meets the [compatibility requirements](https://docs.kubebao.org/0.6.x/docs/reference/compatibility/);
- cluster-admin access to install CRDs, RBAC, and admission policies;
- `kubectl` configured for the cluster;
- Helm with OCI registry support for the recommended multi-tenant install;
- ownership decisions for the operator namespace, target namespace, and OpenBao administration.

If the cluster cannot pull from public registries, follow [Use private registries](https://docs.kubebao.org/0.6.x/docs/configure/air-gapped/) to mirror
runtime images and configure registry credentials before installing the operator.

## Choose the outcome

| Outcome | Use this route | Exit condition |
| --- | --- | --- |
| Evaluate the operator | [Install the pinned release](https://docs.kubebao.org/0.6.x/docs/get-started/install/) in multi-tenant mode and create a disposable `Development` cluster | The tenant handoff exists and the cluster reports `Available=True` |
| Prepare production | [Choose the deployment model](https://docs.kubebao.org/0.6.x/docs/get-started/deployment-model/), then use stable documentation and a pinned release | Human access, external trust, storage, backup, restore, monitoring, and upgrade ownership are tested |
| Operate one dedicated namespace | [Render the single-tenant contract](https://docs.kubebao.org/0.6.x/docs/get-started/single-tenant/) with the pinned chart or maintained Kustomize overlay | Watched namespace, target RoleBinding, controller identity, and namespace all match |

> **WARNING · The executable quickstart is for evaluation**
>
> The quickstart uses the `Development` profile, operator-managed TLS, and static auto-unseal. These choices store
> sensitive material in Kubernetes Secrets and do not satisfy the `Hardened` profile contract.


## Choose the tenancy path

Start with [Choose a deployment model](https://docs.kubebao.org/0.6.x/docs/get-started/deployment-model/) to decide tenancy, security profile, bootstrap, TLS, and
installation ownership.

For multi-tenant evaluation:

1. [Install the pinned release](https://docs.kubebao.org/0.6.x/docs/get-started/install/) and verify the controller, Provisioner, CRDs, policies, and identities.
2. [Onboard a namespace](https://docs.kubebao.org/0.6.x/docs/get-started/onboard-namespace/) through `OpenBaoTenant` and verify the tenant RoleBinding.
3. [Create the first cluster](https://docs.kubebao.org/0.6.x/docs/get-started/create-cluster/).
4. [Prepare for production operations](https://docs.kubebao.org/0.6.x/docs/get-started/prepare-day-2/).

For one dedicated namespace:

1. [Render the single-tenant contract](https://docs.kubebao.org/0.6.x/docs/get-started/single-tenant/) and verify the watched namespace and controller identity.
2. Skip `OpenBaoTenant`; the Provisioner is not part of this model.
3. [Create the first cluster](https://docs.kubebao.org/0.6.x/docs/get-started/create-cluster/) in the watched namespace.
4. [Prepare for production operations](https://docs.kubebao.org/0.6.x/docs/get-started/prepare-day-2/).

## Review supporting decisions

- [Single-tenant mode](https://docs.kubebao.org/0.6.x/docs/get-started/single-tenant/) explains the controller-only Helm and Kustomize paths and their namespace
  contract.
- [Operator authentication](https://docs.kubebao.org/0.6.x/docs/get-started/operator-authentication/) maps ServiceAccounts, projected JWTs, OpenBao roles, and human
  bootstrap access.
- [Operator authorization](https://docs.kubebao.org/0.6.x/docs/get-started/operator-authorization/) records the distinct controller, backup, restore, and upgrade
  policies.
- [Compatibility](https://docs.kubebao.org/0.6.x/docs/reference/compatibility/) separates chart constraints from the versions exercised by current CI.

## Finish Get Started with

- a repeatable, version-pinned operator installation;
- an explicit multi-tenant or single-tenant namespace boundary;
- a verified first-cluster status and workload state;
- separate operator and human authentication paths;
- named owners and tested procedures for backup, restore, exposure, monitoring, and upgrade.
