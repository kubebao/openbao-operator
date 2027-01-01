---
title: Configure operator authentication
description: Align Kubernetes identities, projected JWTs, OpenBao roles, and human access during bootstrap.
weight: 4
aliases:
  - /docs/get-started/operator-authentication/
  - /docs/operate/controller-jwt-mode/
verifiedBy:
  - internal/service/upgrade/rolling/step_down.go
  - charts/openbao-operator/templates/controller/deployment.yaml
  - charts/openbao-operator/values.yaml
  - cmd/bao-config-init/render.go
  - cmd/controller/runtime_setup.go
  - internal/port/openbao/client_config.go
  - internal/port/auth/operator_jwt.go
  - internal/adapter/openbao/auth.go
  - internal/adapter/auth/oidc_discovery.go
  - internal/adapter/auth/oidc_urls.go
  - internal/adapter/auth/oidc_server_test.go
  - internal/adapter/config/builder.go
  - internal/adapter/config/selfinit_gohcl.go
  - internal/adapter/config/selfinit_render.go
  - internal/app/openbaocluster/infra_oidc.go
  - internal/app/openbaocluster/infra_oidc_test.go
  - internal/service/bootstrap/config.go
  - internal/service/bootstrap/selfinit_inputs_test.go
  - api/v1alpha1/openbaocluster_selfinit_types.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - test/integration/controller_jwt_creation_test.go
  - test/integration/selfinit_discovery_test.go
---

The controller, OpenBao Pods, and lifecycle Jobs use different identities. Keep each Kubernetes ServiceAccount aligned
with its projected token, OpenBao JWT role, and policy.

## Map the identities

| Actor | Kubernetes identity | OpenBao authentication | Boundary |
| --- | --- | --- | --- |
| Human administrator | Identity chosen by the platform | [Human login](../initialize/#define-access-before-self-init) | Administration and recovery |
| Application | Dedicated workload ServiceAccount | [Application role](../initialize/#give-an-application-access-to-one-record) | Only the permitted data paths |
| Provisioner | Provisioner ServiceAccount in the operator namespace | None | Kubernetes RBAC only |
| Controller | Controller ServiceAccount in the operator namespace | Shared or target-specific JWT bound to `openbao-operator` | Routine lifecycle, maintenance and leader step-down |
| OpenBao Pods | Per-cluster ServiceAccount | Runtime and unseal integrations | Server workload identity |
| Backup Job | Generated backup ServiceAccount | Projected JWT or backup token Secret | Snapshot read and object storage |
| Restore Job | Generated restore ServiceAccount | Projected JWT or restore token Secret | Destructive snapshot restore |

Changing JWT transport does not merge these identities. Each actor retains its own ServiceAccount, role, audience,
and policy.

## Select the controller credential

For every new cluster, set `spec.controllerJWTMode: Target` and enable self-init OIDC. This configuration fragment selects
short-lived credentials for the controller; keep your human access requests in `spec.selfInit.requests`.

```yaml
spec:
  controllerJWTMode: Target
  selfInit:
    enabled: true
    oidc:
      enabled: true
```

The controller requests a ten-minute Kubernetes ServiceAccount JWT with the sole audience
`urn:openbao:controller:<metadata.uid>`. The token is bound to the controller Pod. The controller caches it in memory
until one minute before the API server's returned expiration. Each cluster UID has a separate credential.
Self-init binds the `openbao-operator` role to this audience and the controller ServiceAccount subject.
A Cluster imported by the `openbao.org` to `kubebao.org` API migration keeps the identity of the Cluster it continues:
its audience uses the UID in its `migration.kubebao.org/source-uid` annotation, so the existing role keeps working.
Admission reserves that annotation for the migration and rejects any later change or removal.
Raft maintenance and approved policy reconciliation use the selected credential. Executor Jobs retain their existing
ServiceAccounts and installation-scoped audiences.

On existing clusters, `Shared`, or an omitted field, preserves the projected installation-wide credential. There is no CRD default or
mutating webhook that changes existing objects. An operator upgrade does not migrate OpenBao roles. Use the
[migration procedure](../../operate/controller-jwt-migration/) before selecting `Target` on an initialized cluster.
Enforced admission prevents removing `Target` or changing it to `Shared`. Authentication failures never trigger shared fallback.

The shipped admission policies apply these rules. The field stays optional in the CRD schema so that updates to
existing clusters keep working:

| Request | Admission behavior |
| --- | --- |
| CREATE with the mode omitted or set to `Shared` | Reject the request for either profile |
| CREATE with `Target` | Require self-init and self-init OIDC |
| UPDATE an existing cluster with an omitted or `Shared` mode | Preserve Shared compatibility; other validation still applies |
| UPDATE a `Target` cluster to `Shared` or remove its mode | Reject the request |

Existing GitOps manifests can keep omitting the field when they update the same object. Deleting and recreating the
object is a CREATE and requires `Target` with self-init OIDC.

The installation grants `create` on `serviceaccounts/token` only for the controller ServiceAccount in the operator
namespace. Custom installations must also provide `POD_NAME` and `POD_UID` through the Downward API, alongside
`POD_NAMESPACE` and `OPERATOR_SERVICE_ACCOUNT_NAME`.

## Select the JWT transport

In Shared mode, the controller Deployment uses a projected one-hour ServiceAccount token. Its audience and
`OPENBAO_JWT_AUDIENCE` both default to `openbao-internal`. OpenBao validates the JWT against the bound audience and
the controller ServiceAccount subject.

The default `inline` strategy sends the JWT in the request-specific OpenBao inline-auth headers. Use `standard` only
when a proxy or intermediary cannot carry those headers; it performs a JWT login and sends the resulting OpenBao token
as `X-Vault-Token`.

{{< command label="configure" title="Use the standard JWT transport" >}}
kubectl -n openbao-operator-system set env \
  deployment/openbao-operator-controller \
  OPENBAO_JWT_AUTH_STRATEGY=standard
{{< /command >}}

If you manage the controller through Helm or GitOps, persist the same setting there. Check the rollout
before testing a fresh login.

{{< command label="verify" title="Confirm that the controller rollout finished" >}}
kubectl -n openbao-operator-system rollout status \
  deployment/openbao-operator-controller --timeout=2m
{{< /command >}}

Leave the variable unset, or set it to `inline`, for the default path. The controller propagates the selected strategy
to JWT-backed backup and restore Jobs.

{{< callout type="warning" title="Redact inline-auth headers" >}}
`X-Vault-Inline-Auth-Parameter-jwt` contains the selected ServiceAccount credential. Redact it wherever you redact
`Authorization` and `X-Vault-Token`, including ingress, proxy, service-mesh, debug, and audit pipelines. Logging the
method, path, status, and duration is safe; logging complete request headers is not.
{{< /callout >}}

## Bootstrap operator and human access

`spec.selfInit.enabled: true` makes OpenBao execute the initialization requests and revoke the root token.
`spec.selfInit.oidc.enabled: true` adds the operator JWT auth method, role, and policies to that bootstrap. It does not
create human access.

{{< callout type="warning" title="Create human access before self-init revokes the root token" >}}
Add at least one human authentication method and its usable role or policy to `spec.selfInit.requests`. Without it, the
operator can maintain the cluster while people remain permanently locked out.
{{< /callout >}}

Self-init is one-shot. Later policy changes require administrator action. Optional
[approved policy reconciliation](../../operate/operator-policies/) can restore built-in policy contents within an
administrator-approved grant. Auth methods and JWT roles remain administrator-managed after initialization.

## Configure a manual controller role

Use manual JWT configuration to maintain an existing cluster that did not bootstrap operator OIDC.
New clusters require self-init OIDC and Target. The following compatibility example uses Shared mode. Render the operator installation first, then substitute the actual namespace,
ServiceAccount, and audience. For Target mode on an initialized cluster, follow the migration procedure instead.

{{< command label="configure" title="Bind a custom controller identity" >}}
bao write auth/jwt-operator/role/openbao-operator \
  role_type=jwt \
  bound_audiences=openbao-internal \
  user_claim=sub \
  bound_subject=system:serviceaccount:platform-security:demo-openbao-operator-controller \
  token_policies=openbao-operator \
  token_ttl=1h \
  token_max_ttl=1h \
  token_no_default_policy=true
{{< /command >}}

The controller policy needs the steady-state maintenance paths:

{{< command label="configure" title="Define the controller policy" >}}
path "sys/health" {
  capabilities = ["read"]
}

path "sys/step-down" {
  capabilities = ["sudo", "update"]
}

path "sys/storage/raft/configuration" {
  capabilities = ["read"]
}

path "sys/storage/raft/remove-peer" {
  capabilities = ["update"]
}

path "sys/storage/raft/autopilot/configuration" {
  capabilities = ["read", "update"]
}

path "sys/storage/raft/autopilot/state" {
  capabilities = ["read"]
}
{{< /command >}}

Do not add backup or restore permissions to this policy. Those belong to job-specific roles.

## Verify a custom installation

Check these values together:

1. The rendered controller ServiceAccount name and operator namespace.
2. The selected `controllerJWTMode`; omission means Shared.
3. For Shared mode, the projected audience and `OPENBAO_JWT_AUDIENCE`; for Target, the cluster UID audience and token issuance RBAC.
4. The JWT role's `bound_audiences` and `bound_subject`.
5. The public keys on the JWT auth mount, or OpenBao's access to the configured discovery or JWKS endpoint.
6. The separate ServiceAccounts and JWT roles generated for lifecycle Jobs.

## Troubleshoot authentication

| Symptom | Likely cause | Check first |
| --- | --- | --- |
| Controller receives `permission denied` immediately | Audience or bound-subject mismatch | Rendered controller identity and JWT role |
| Self-init finishes but operator auth does not settle | Discovery or JWKS cannot be reached or validated | Issuer, discovery URL, CA, and network path |
| Backup or restore auth fails while the controller works | Job-specific identity or role is missing | The Job's ServiceAccount and JWT role |
| A custom namespace or prefix breaks auth | OpenBao still trusts the default subject | All rendered identity references and `bound_subject` |

### Check issuer discovery and signing keys

The controller uses the Kubernetes API server selected at startup for both initial and subsequent discovery.
Configure an HTTPS server URL and a trusted certificate chain. A kubeconfig can specify a CA bundle or CA file.
If the server uses a proxy path prefix, include the prefix in the server URL. Authenticated requests and redirects
must stay on that server and within that prefix. The controller does not use a mounted ServiceAccount CA as a
fallback for another API server.

The operator preserves the advertised issuer. When the selected server matches the in-cluster Service IP and
port and has no path prefix, the controller requests keys advertised at `https://kubernetes.default.svc`
through that IP. OpenBao can still use the Service DNS name. For an API address specific to the controller,
bootstrap uses the fetched keys so OpenBao does not need to reach a kubeconfig proxy.

For a JSON Web Key Set (JWKS) publisher outside the selected API, the controller fetches the public keys without
Kubernetes credentials. For HTTPS, the certificate must chain to a root in the controller's system trust store.
The controller does not use the Kubernetes API server CA for that request. If the lookup succeeds, bootstrap
uses the fetched keys for static verification.

If the public lookups fail and the advertised key URL uses a standard Kubernetes JWKS path, the controller can
fetch the keys from the selected Kubernetes API server. With no CA bundle configured for that server, automatic
bootstrap now uses the fetched keys as `jwt_validation_pubkeys` and preserves the advertised `bound_issuer`.
OpenBao does not need to reach the Kubernetes discovery URL or the public publisher for this fallback.

If JWT login succeeds but a specific request is denied, continue with [operator authorization](../operator-authorization/).

### Upgrade while self-init is pending

Before upgrading, check that the controller can read the issuer metadata and current signing keys.
Defer planned signer changes until self-init finishes.

After successful automatic discovery at startup, the controller repeats discovery before each render of
pending requests in two cases.

- Discovery returned keys without an OIDC discovery or JWKS URL. This includes a successful Kubernetes API
  fallback without a configured CA.
- Discovery retained an OIDC discovery or JWKS URL with a CA configured for that URL, and self-init uses
  `jwt_validation_pubkeys`. Ordinary clusters can still use a JWKS URL with its own CA for dynamic verification.

In both cases, a failed lookup before the first voter StatefulSet exists leaves pending requests unchanged
and blocks voter creation. The [five-second retry](../initialize/#recover-from-an-oidc-discovery-denial)
applies only to HTTP 401 or 403 when the self-init ConfigMap is absent or the controller can verify that the
pending requests belong to this cluster. Correct a permanent 404 or invalid response before trying again.

If discovery retains the issuer and a URL without a corresponding configured CA, the controller skips this
refresh. Self-init can reuse startup keys when the JWKS URL uses the Kubernetes Service alias
`kubernetes.default.svc` and the issuer uses a different host. A fresh restore target requires static keys
and can also reuse startup keys.

If the signer changed after startup, verify that the issuer publishes the current keys. Restart the controller
and confirm successful discovery before creating or restoring the cluster.

The controller can still refresh the ConfigMap while the first voter starts. An update does not replace the
file that `bao-config-init` already wrote or prove which keys OpenBao used. Refresh stops when the controller
observes self-init completion or initialization.

### Maintain signing keys after bootstrap

Upgrading the operator does not change the JWT auth mount of an initialized cluster. Check
`auth/jwt-operator/config` through an independent administrator session. If the mount uses
`jwt_validation_pubkeys`, OpenBao does not refresh those keys automatically.

Before a planned signer change,
[rotate the static keys](../../operate/restore/authentication/#rotate-static-jwt-signing-keys).
Install the replacement public key alongside the current key. Preserve the issuer and role restrictions.
After the switch, verify fresh controller and lifecycle Job logins. Retire the old key after its JWTs expire,
including any expiration leeway.

To let OpenBao fetch keys after self-init,
[migrate to dynamic JWKS verification](../../operate/operator-jwks-migration/).
First verify that OpenBao can reach the trusted endpoint and load the issuer's full key set.
