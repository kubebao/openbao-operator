---
title: Secrets and credentials
description: Understand which Kubernetes Secrets the operator creates or reads, who can access them, and what survives deletion.
eyebrow: Security · Fundamentals
weight: 3
verifiedBy:
  - internal/adapter/cluster/rbac.go
  - internal/app/openbaocluster/deletionops/handler.go
  - internal/service/bootstrap/config.go
  - internal/service/certs/manager.go
  - internal/service/certs/manager_secrets.go
  - internal/service/workload/revision_secrets.go
  - internal/service/workload/static_unseal_source.go
  - internal/platform/resourceownership/ownership.go
  - internal/service/init/manager_initialize.go
  - internal/service/init/manager_root_token.go
  - internal/service/provisioner/manager_secret_rbac.go
---

Kubernetes Secrets support bootstrap, TLS, external unseal, registry access, and lifecycle workflows. They are part of
the security boundary, not a substitute for OpenBao. Enable Kubernetes storage encryption, restrict Secret access,
and keep credentials out of manifests, logs, events, and status.

## Know the generated secrets

| Secret | Created when | Lifecycle |
| --- | --- | --- |
| `<cluster>-unseal-key` | Static unseal without a Secret reference | The operator creates an immutable Secret with a 32-byte static seal key |
| `<cluster>-root-token` | Standard initialization is used | Immutable; written only after a dry-run storage preflight |
| `<cluster>-tls-ca` and `<cluster>-tls-server` | TLS is `OperatorManaged` | Issued and rotated by the operator |

Self-init revokes its bootstrap root token and does not create `<cluster>-root-token`. A non-static unseal provider
holds the unseal key. Review the credentials that grant access to that provider separately. Hardened clusters
require both self-init and a non-static unseal provider.

Use [Initialize the cluster](../../configure/initialize/), [Configure unseal](../../configure/unseal/), and
[Expose OpenBao](../../configure/expose/) for those workflows.

## Check generated Secret ownership

Before upgrading, identify the Secret mounted by each static-seal workload. Older clusters can still mount a
generated key even when `spec.unseal.credentialsSecretRef` names a different Secret.

{{< command label="inspect" title="Identify the cluster and the static unseal mounts" >}}
kubectl -n <namespace> get openbaoclusters.kubebao.org <cluster> \
  -o jsonpath='{.metadata.uid}{"\n"}'
kubectl -n <namespace> get statefulsets -l openbao.org/cluster=<cluster> \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.spec.template.spec.volumes[?(@.name=="unseal")].secret.secretName}{"\n"}{end}'
{{< /command >}}

Check `<cluster>-unseal-key` if the cluster uses a generated key. For `OperatorManaged` TLS, also check
`<cluster>-tls-ca` and `<cluster>-tls-server`. Exclude administrator-provided keys and External TLS Secrets.
Use an authenticated Kubernetes API client with permission to get each Secret. Request
[only the metadata](https://kubernetes.io/docs/reference/using-api/api-concepts/#metadata-only-fetches).

```http
GET /api/v1/namespaces/<namespace>/secrets/<secret>
Accept: application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1
```

Verify both ownership records on each generated Secret in the cluster namespace. Inspect only the fields
below. Other annotations can contain a copy of the Secret.

- The `metadata.ownerReferences` entry with `controller: true` has `apiVersion: kubebao.org/v1alpha1`,
  `kind: OpenBaoCluster`, and the current cluster's name and UID.
- The `openbao.org/owner-uid` annotation equals that UID.

During a BlueGreen upgrade, the operator checks both records on the generated Secrets again before it
publishes the Green StatefulSet. If a required Secret is missing or fails either check, the operator
does not create the Green StatefulSet.

If either record is missing or incorrect, stop the upgrade and verify the Secret's origin. The operator leaves
the Secret unchanged. An ownership error on a managed TLS Secret sets `TLSReady=False` with reason `TLSSecretInvalid`.
An orphaned recovery key from a previous cluster can have the same name. Its old UID does not authorize reuse.

When managed-resource admission is enabled, only the operator and the Kubernetes control-plane identities recognized
by the policy can add or change `openbao.org/owner-uid`. Secret write permission and the custom `maintenance` verb do
not grant that authority. The operator does not adopt an unproven Secret or provide an in-place ownership repair
command.

For recovery in the same `OpenBaoCluster`, verify the origin of the Secret and use a platform recovery process
authorized to restore its original contents and the ownership metadata for the current cluster UID. Do not delete
or regenerate a static unseal key to clear an ownership error. See
[Recover the static-seal Secret](../../operate/recover-sealed/#recover-the-static-seal-secret). If no authorized
in-place path is available and you have a snapshot, use a supported [restore method](../../operate/restore/) for a
new cluster. You still need the original unseal material to decrypt the snapshot.

## Treat referenced secrets as external dependencies

The cluster and restore APIs can reference same-namespace Secrets for unseal credentials, backup and restore tokens
or object storage, image verification, Ingress TLS, and monitoring authentication. The controller reads only the
material its workflow needs; other references are consumed by kubelets, lifecycle Jobs, the edge, or the monitoring
system. The operator does not rotate user-provided credentials. Assign an owner, rotation procedure, expiry signal,
and recovery procedure to each reference.

`spec.imagePullSecrets` is a kubelet reference and requires the CR author to have `use` or `get`. Verification pull
Secrets are read by the controller and require `get`. See [Use private registries](../../configure/air-gapped/) for the
complete split.

## Understand access in multi-tenant mode

The base tenant Role has no Secret permissions. The provisioner derives separate, name-scoped reader and writer Roles
from the active `OpenBaoCluster` and `OpenBaoRestore` resources. Reader permissions are removed when no resource
references those Secret names.

Kubernetes RBAC cannot restrict Secret `create` by `resourceNames`; the writer Role therefore has collection-scoped
create while get, update, patch, and delete remain name-scoped. Admission restricts the controller to recognized,
operator-owned Secret names and provenance. Ordinary cluster-editor access must not include broad Secret reads.

## Plan deletion and recovery

`deletionPolicy: Retain` removes owner references from the generated unseal-key and root-token Secrets before cluster
cleanup. It does not retain every generated or referenced Secret. TLS Secrets and user-managed credential Secrets
follow their own owners and policies.

{{< callout type="warning" title="Retention preserves sensitive bootstrap material" >}}
Retaining an unseal key or root token improves recoverability but leaves a high-value credential in Kubernetes.
Inventory and remove retained material deliberately after recovery or decommissioning; do not assume cluster deletion
made it harmless.
{{< /callout >}}

{{< checklist title="Secret review" >}}
- confirm self-init means no root-token Secret is expected
- list every Secret referenced by the cluster, restore objects, monitoring, and registry verification
- test the effective controller and tenant-user permissions with `kubectl auth can-i`
- verify external credential rotation does not require editing generated workloads
- record which unseal and root-token Secrets must survive a retained deletion
{{< /checklist >}}
