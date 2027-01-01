# Security

OpenBao Operator 0.6.x · Previous stable · 0.6.3 · Page revision 483de2b6a3038bd282009dfec3728b60fd977713

Documentation for the 0.6 minor line through OpenBao Operator 0.6.3.

[Canonical page](https://docs.kubebao.org/0.6.x/docs/security/) · [Manual index](https://docs.kubebao.org/0.6.x/docs/llms.txt)

Review OpenBao Operator trust boundaries, security profiles, admission controls, workload posture, and tenant isolation.

The operator coordinates sensitive infrastructure; it does not make every identity trusted. Review who can express intent, who may approve dangerous controls, and which component owns each secret or resource.

## Security routes

- [Threat model](https://docs.kubebao.org/0.6.x/docs/security/threat-model/) · Assets, actors, boundaries, assumptions, and controls.
- [Tenant boundaries](https://docs.kubebao.org/0.6.x/docs/security/tenant-boundaries/) · Namespace introduction, controller authority, user bindings, and cleanup.
- [Secrets and credentials](https://docs.kubebao.org/0.6.x/docs/security/secrets/) · Generated bootstrap material, referenced credentials, retention, and access.
- [Cryptography policy](https://docs.kubebao.org/0.6.x/docs/security/cryptography/) · Key sizes, TLS ciphers, certificate validation, and provider boundaries.
- [Admission guardrails](https://docs.kubebao.org/0.6.x/docs/security/admission/) · Required policies, protected intent, and fail-closed behavior.
- [Workload security](https://docs.kubebao.org/0.6.x/docs/security/workload/) · Pod contexts, token projection, writable paths, and job limits.
- [Supply chain](https://docs.kubebao.org/0.6.x/docs/security/supply-chain/) · Signature verification, digest pinning, image credentials, and remaining gaps.


## Security profiles

`Hardened` requires explicit, reviewable production controls. `Development` permits a smaller evaluation setup and
must not be mistaken for an equivalent security posture. See [Choose a security profile](https://docs.kubebao.org/0.6.x/docs/configure/security-profile/)
for the enforced contract.

## Identity and admission

Creating a cluster does not automatically authorize every high-impact field. Delegated Kubernetes permissions protect
publication, custom images, trust roots, cloud identity references, restore controls, and other dangerous choices. See
[operator authorization](https://docs.kubebao.org/0.6.x/docs/get-started/operator-authorization/) for the grant procedure.

## Workload and tenant boundaries

The operator uses namespace-scoped delegation, managed-resource provenance, admission policy, security contexts, TLS, and network controls together. No single control substitutes for the rest.
Use [network policy](https://docs.kubebao.org/0.6.x/docs/configure/network/) and [service exposure and TLS](https://docs.kubebao.org/0.6.x/docs/configure/expose/) for the configuration
procedures; this section keeps only the security contracts that are not already owned there.

> **WARNING · OpenBao still owns its own authorization**
>
> Kubernetes admission and operator RBAC govern the infrastructure control plane. OpenBao policies, auth methods, and audit configuration govern access inside OpenBao.
