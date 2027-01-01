# Security

OpenBao Operator Next · Unreleased · Page revision c53c24c9138a88e708d573ad0495200f94fc8871

Tracks unreleased behavior on main. Do not use it as a stable production contract.

[Canonical page](https://docs.kubebao.org/next/docs/security/) · [Manual index](https://docs.kubebao.org/next/docs/llms.txt)

Review OpenBao Operator trust boundaries, security profiles, admission controls, workload posture, and tenant isolation.

The operator coordinates sensitive infrastructure; it does not make every identity trusted. Review who can express intent, who may approve dangerous controls, and which component owns each secret or resource.

## Security routes

| Decision | Check |
| --- | --- |
| Who can introduce a namespace or change its controls? | [Tenant boundaries](https://docs.kubebao.org/next/docs/security/tenant-boundaries/) and [admission checks](https://docs.kubebao.org/next/docs/security/admission/) |
| Which credentials survive deletion? | [Secrets and credentials](https://docs.kubebao.org/next/docs/security/secrets/) |
| Which processes can read tokens or write to disk? | [Workload security](https://docs.kubebao.org/next/docs/security/workload/) |
| Which keys, ciphers and issuers can we use? | [Cryptography policy](https://docs.kubebao.org/next/docs/security/cryptography/) |
| How do we verify an image before deployment? | [Supply chain](https://docs.kubebao.org/next/docs/security/supply-chain/) |
| What happens if an identity or dependency is compromised? | [Threat model](https://docs.kubebao.org/next/docs/security/threat-model/) |

## Security profiles

`Hardened` requires explicit, reviewable production controls. `Development` permits a smaller evaluation setup and
must not be mistaken for an equivalent security posture. See [Choose a security profile](https://docs.kubebao.org/next/docs/configure/security-profile/)
for the enforced contract.

## Identity and admission

Creating a cluster does not automatically authorize every high-impact field. Delegated Kubernetes permissions protect
publication, custom images, trust roots, cloud identity references, restore controls, and other dangerous choices. Check the
[tenant role bindings](https://docs.kubebao.org/next/docs/security/tenant-boundaries/#bind-tenant-users-deliberately) and the
[permissions for the requested operation](https://docs.kubebao.org/next/docs/security/admission/#understand-protected-intent).

## Workload and tenant boundaries

Use [network policy](https://docs.kubebao.org/next/docs/configure/network/) to restrict connections and
[service exposure and TLS](https://docs.kubebao.org/next/docs/configure/expose/) to establish the client's trust boundary.

> **WARNING · Check authorization in both systems**
>
> Kubernetes RBAC and admission govern changes to the deployment. OpenBao auth methods and policies govern
> access to data. Verify each identity in the system where it acts.
