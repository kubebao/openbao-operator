---
title: Security
description: Review OpenBao Operator trust boundaries, security profiles, admission controls, workload posture, and tenant isolation.
weight: 4
hideChildren: true
verifiedBy:
  - api/v1alpha1/openbaocluster_types.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - internal/platform/admission/check.go
  - internal/platform/hardenedcontract/contract.go
---

The operator coordinates sensitive infrastructure; it does not make every identity trusted. Review who can express intent, who may approve dangerous controls, and which component owns each secret or resource.

## Security routes

| Decision | Check |
| --- | --- |
| Who can introduce a namespace or change its controls? | [Tenant boundaries](tenant-boundaries/) and [admission checks](admission/) |
| Which credentials survive deletion? | [Secrets and credentials](secrets/) |
| Which processes can read tokens or write to disk? | [Workload security](workload/) |
| Which keys, ciphers and issuers can we use? | [Cryptography policy](cryptography/) |
| How do we verify an image before deployment? | [Supply chain](supply-chain/) |
| What happens if an identity or dependency is compromised? | [Threat model](threat-model/) |

## Security profiles

`Hardened` requires explicit, reviewable production controls. `Development` permits a smaller evaluation setup and
must not be mistaken for an equivalent security posture. See [Choose a security profile](../configure/security-profile/)
for the enforced contract.

## Identity and admission

Creating a cluster does not automatically authorize every high-impact field. Delegated Kubernetes permissions protect
publication, custom images, trust roots, cloud identity references, restore controls, and other dangerous choices. Check the
[tenant role bindings](tenant-boundaries/#bind-tenant-users-deliberately) and the
[permissions for the requested operation](admission/#understand-protected-intent).

## Workload and tenant boundaries

Use [network policy](../configure/network/) to restrict connections and
[service exposure and TLS](../configure/expose/) to establish the client's trust boundary.

{{< callout type="warning" title="Check authorization in both systems" >}}
Kubernetes RBAC and admission govern changes to the deployment. OpenBao auth methods and policies govern
access to data. Verify each identity in the system where it acts.
{{< /callout >}}
