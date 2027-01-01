# Choose a security profile

OpenBao Operator 0.6.x · Previous stable · 0.6.3 · Page revision 483de2b6a3038bd282009dfec3728b60fd977713

Documentation for the 0.6 minor line through OpenBao Operator 0.6.3.

[Canonical page](https://docs.kubebao.org/0.6.x/docs/configure/security-profile/) · [Manual index](https://docs.kubebao.org/0.6.x/docs/llms.txt)

Select Development for disposable evaluation or meet the enforced Hardened contract for production.

Set `spec.profile` explicitly. Use `Development` only for disposable evaluation. Use `Hardened` for production after
every required trust, identity, storage, and network dependency is ready.

## Compare the profiles

| Surface | `Development` | `Hardened` |
| --- | --- | --- |
| Intended use | Local evaluation, CI, and disposable environments | Production and production-like validation |
| Replicas | One or more | At least three voters |
| TLS | Operator-managed, External, or ACME | External or ACME, with TLS enabled |
| Unseal | Static or external | Explicit non-static provider |
| Initialization for new clusters | Self-init with OIDC and a non-empty request list | Self-init with OIDC and a non-empty request list |
| Controller JWT for new clusters | Target | Target |
| Root token for new clusters | Self-init revokes the bootstrap root token | Self-init revokes the bootstrap root token |
| Image verification | Optional; `Warn` or `Block` when enabled | Enabled for OpenBao and helper images; `Warn` and explicit disablement are rejected |
| Network and runtime escape hatches | Permitted where the API supports them | Broad or insecure forms are rejected |

`Development` is not a less complete spelling of `Hardened`. The profile changes admission, runtime readiness, image
verification, bootstrap credential handling, and Raft Autopilot defaults.

## Create a disposable evaluation cluster

Follow [Create the first cluster](https://docs.kubebao.org/0.6.x/docs/get-started/create-cluster/) for a complete Development manifest and an
authenticated client check. New Development clusters require Target and self-init OIDC, just like Hardened clusters.
The operator can still manage TLS and a static unseal key for evaluation. Protect Kubernetes Secrets, etcd encryption,
logs, support bundles, and backups.

Existing Development clusters that use standard initialization can retain their root-token Secret. Upgrading the
operator does not revoke that credential or initialize an existing cluster again.

> **WARNING · Do not promote an evaluation cluster in place**
>
> Changing only `profile: Development` to `profile: Hardened` does not establish the external trust, usable human access,
> storage, recovery, and network contracts required for production. Build and test the full baseline first.


## Meet the Hardened baseline

Before you create a `Hardened` cluster, define all of these fields and dependencies:

1. Set `profile: Hardened`, at least three voters, a supported OpenBao version, and persistent storage.
2. Set `tls.enabled: true` and choose `tls.mode: External` or `ACME`.
3. Configure an explicit non-static unseal provider. Use workload identity or a namespace-local Secret for credentials.
4. Set `controllerJWTMode: Target`, enable self-init and self-init OIDC, and provide at least one request.
5. Create a usable human authentication method, policy, and role before self-init revokes the bootstrap credential.
6. Verify operator OIDC discovery and the controller JWT role before relying on JWT authentication.
7. Configure external identity and egress for unseal, issuers, object storage, and other dependencies.
8. Test a real login, recovery-key custody, backup, restore, and loss of a voter before go-live.

The exact TLS and unseal fields depend on the provider. Use [initialize the cluster](https://docs.kubebao.org/0.6.x/docs/configure/initialize/) and
[configure unseal](https://docs.kubebao.org/0.6.x/docs/configure/unseal/) to build those parts. Do not publish an incomplete provider-neutral manifest as an
executable production example.

Existing clusters with an omitted or Shared controller JWT mode retain their authentication during an
operator upgrade. Follow [controller JWT migration](https://docs.kubebao.org/0.6.x/docs/operate/controller-jwt-migration/) before selecting Target.
The creation requirement does not force a role migration during an ordinary update.

## Understand enforced restrictions

Hardened admission rejects these configurations:

- TLS disablement, operator-managed TLS, and transit `tlsSkipVerify`;
- static unseal; inline transit tokens; inline AWS secret keys and session tokens; inline Azure client secrets; inline
  PKCS#11 PINs; and non-empty KMS plugin configuration maps;
- fewer than three voters;
- self-init without requests;
- disabled image verification or `failurePolicy: Warn` for OpenBao or operator helper images;
- root user or group overrides, root supplemental groups, unconfined seccomp, sysctls, and Windows pod options;
- listener TLS disablement and the dangerous runtime flags `detectDeadlocks`, `rawStorageEndpoint`,
  `introspectionEndpoint`, and `unsafeAllowAPIAuditCreation`;
- raw `network.ingressRules`, wildcard trusted peers, and egress rules without explicit peers and ports;
- backup storage without an explicit Secret, workload identity, or S3 role ARN;
- insecure backup or ServiceMonitor TLS, and Gateway backend HTTP unless TLS passthrough is enabled.

When backup or pre-upgrade snapshots are enabled, Hardened also requires non-empty egress rules. Custom image trust
roots and custom executables require their delegated API permissions.

> **WARNING · Migrate inline unseal credentials before upgrade**
>
> The API server evaluates the full `OpenBaoCluster` on each create or update. After this admission policy is installed,
> it rejects an update if the submitted Hardened object still contains a prohibited inline field. Create the replacement
> Secret or workload identity first. Then submit one update that adds the replacement and removes the inline field.


## Use image verification defaults deliberately

When both verification blocks are omitted from a Hardened cluster, the operator enables verification for the main
OpenBao image and operator helper images. Official images use the built-in official keyless identity defaults. Unknown
or mirrored repositories need an explicit public key or keyless issuer and subject.

Use separate configuration blocks because helper-image verification does not inherit the main-image settings:

**configure** · Set explicit image verification

```yaml
spec:
  imageVerification:
    enabled: true
    failurePolicy: Block
    issuer: "https://token.actions.githubusercontent.com"
    subject: "<expected OpenBao release workflow identity>"
  operatorImageVerification:
    enabled: true
    failurePolicy: Block
    issuer: "https://token.actions.githubusercontent.com"
    subject: "<expected operator release workflow identity>"
```


Only add explicit trust identities after verifying the exact image publisher. In Hardened, warning-only verification is
not a transition mode; admission rejects it.

## Add AppArmor only when the platform supports it

Set `spec.workloadHardening.appArmorEnabled: true` to request the runtime-default AppArmor profile on OpenBao
StatefulSets and the built-in backup and upgrade Jobs. Restore and custom validation-hook Jobs do not currently
receive this setting. It remains opt-in because unsupported nodes would leave the affected workload unschedulable;
use platform policy for the remaining Job surfaces.

## Verify the effective profile

**verify** · Inspect profile and readiness

```bash
kubectl -n <namespace> get openbaocluster <name> \
  -o jsonpath='{.spec.profile}{"\n"}{range .status.conditions[*]}{.type}={.status}{"\t"}{.reason}{"\n"}{end}'
```


Read the exact failed condition and admission message. `ProductionReady=True` is useful operator evidence, but it does
not prove that a human login or external dependency works end to end.

Continue with [initialization](https://docs.kubebao.org/0.6.x/docs/configure/initialize/).
