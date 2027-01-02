# Choose a deployment model

OpenBao Operator 0.7.x · Stable · 0.7.1 · Source a272afd9fc337c6c9ddbcc0cfe95749f67e2bced

[Canonical page](https://docs.kubebao.org/docs/get-started/deployment-model/) · [Manual index](https://docs.kubebao.org/docs/llms.txt)

Choose tenancy, security, bootstrap, TLS, installation, and upgrade contracts for the environment.

## Decide the tenancy model

| Model | Use it when | Control-plane behavior | Namespace handoff |
| --- | --- | --- | --- |
| Multi-tenant | A platform team operates OpenBao for one or more namespaces | Runs the controller and Provisioner | Every target namespace is introduced through `OpenBaoTenant` |
| Single-tenant | One team owns one operator and one namespace | Runs only the controller with `WATCH_NAMESPACE` | A direct target RoleBinding replaces `OpenBaoTenant` |

The Helm chart defaults to multi-tenant mode. This is an implementation default, not a claim that every production
deployment must be shared. Use [single-tenant mode](https://docs.kubebao.org/docs/configure/installation/#run-in-single-tenant-mode) when its dedicated ownership boundary fits.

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
| Kustomize | You maintain an overlay for a custom identity or a dedicated namespace | The [custom identity](https://docs.kubebao.org/docs/get-started/install/#install-with-a-custom-raw-identity) or [single-tenant overlay](https://docs.kubebao.org/docs/get-started/single-tenant/#install-with-kustomize) from the release |

For chart settings, see [Customize the installation](https://docs.kubebao.org/docs/configure/installation/). The
chart defaults to multi-tenant mode. Set `tenancy.mode=single` and `tenancy.targetNamespace` for the dedicated
single-tenant path, which runs no Provisioner.

## Separate authentication decisions

Operator lifecycle access and human login are different contracts:

- `spec.selfInit.oidc.enabled` bootstraps projected-JWT authentication for the controller and lifecycle Jobs.
- `spec.selfInit.requests` must create at least one usable human authentication path before the root token is revoked.
- Later OpenBao permission changes require administrator approval. [Approved policy reconciliation](https://docs.kubebao.org/docs/operate/operator-policies/) can restore built-in policy contents after self-init.

Review [operator authentication](https://docs.kubebao.org/docs/configure/operator-authentication/) and [operator authorization](https://docs.kubebao.org/docs/configure/operator-authorization/)
before a production bootstrap or any custom controller identity.

## Decide whether BlueGreen is justified

Start with `RollingUpdate` when sequential Pod replacement and lower resource overhead are acceptable. Choose
`BlueGreen` when parallel validation, manual promotion, or a stronger cutover boundary justifies the extra workloads,
PVCs, states, and peer-management authority.

The operator can switch either strategy on an existing healthy, idle cluster. The strategy change must be a separate
request from any version, image, replica, storage, or restart change. See
[prepare for production operations](https://docs.kubebao.org/docs/get-started/prepare-day-2/#switch-an-idle-upgrade-strategy).

Continue with [installation](https://docs.kubebao.org/docs/get-started/install/) only when these choices are explicit.
