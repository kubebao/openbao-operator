# Choose an OpenBao example

> [!WARNING]
> Select one manifest. The root and `basics/` Kustomize collections include a **restore request** that can
> overwrite data. If GitOps already tracks samples, [protect existing resources](#protect-existing-resources)
> before updating the source.

For a first deployment, follow [Create the first cluster](../../website/content/docs/get-started/create-cluster.md).
The [standalone evaluation manifest](evaluation.yaml) includes the ServiceAccount and cluster from that guide.
Use it in place of the two creation steps after preparing `openbao-demo` and checking API egress. For a different
namespace, update both `metadata.namespace` fields and `bound_subject`. Continue with the availability check,
client login and cleanup. The Helm chart's Artifact Hub cluster example uses the same `dev-cluster-client` identity.

For a new Hardened cluster, start with [full](production/openbao_v1alpha1_openbaocluster_full.yaml) for
human and application access or [backup](production/openbao_v1alpha1_openbaocluster_backup.yaml) for
scheduled snapshots. Both use OpenBao 2.7.4. All clusters in `production/` select `Hardened` and `Retain`.
Use [individual settings](#review-individual-settings) to compare other providers and configuration options.

## Protect existing resources

The full and backup files now define **new clusters**. Changing the source revision can cause GitOps to
prune the old objects. The old full cluster uses `DeleteAll`. Deleting it can remove its persistent volume
claims and static unseal key. The new cluster's `Retain` policy cannot protect the old one.

1. Pin the current revision and pause automatic sync and pruning before changing any sample reference.
2. Compare the old and new renders with your namespace, name transformations and patches. Check the
   resources below against the live inventory. Keep Secret values out of logs and version control.
3. Keep the existing definitions in your own deployment source, including the references to the original
   credentials and seal material. Verify backup and recovery access. Use a separate deployment for a new
   Hardened cluster. Do not change the existing cluster's profile or seal to match the example.
4. Preview the sync. Resume only when it preserves every resource you intend to keep and creates no
   unintended cluster or restore request.

| Previous source | Resources to keep under management |
| --- | --- |
| Full | In `openbaocluster-full`, the `openbaocluster-full` cluster, `bao-gateway-cert` Certificate and `rustfs-secret` Secret. Also check the `bao-gateway-cert-client` ServiceAccount in its deployed namespace. The replacement cluster is `payments-bao`. |
| Backup | The `openbaocluster-backup` cluster in its deployed namespace. The replacement is `snapshots-bao` in `snapshots`. |
| Structured configuration | The `openbaocluster-structured-config` cluster and `openbaocluster-structured-config-client` ServiceAccount moved to [configuration](configuration/openbao_v1alpha1_openbaocluster_structured_config.yaml). The root collection still includes both. The production collection omits them. |

## Prepare the namespace and access

1. Choose a namespace. For a shared operator, adapt the [central tenant request](openbao_v1alpha1_openbaotenant.yaml)
   and [verify the handoff](../../website/content/docs/get-started/onboard-namespace.md). For a dedicated operator,
   use its watched namespace.
2. Select individual [RBAC grants](RBAC/namespace_scoped_openbaocluster-rbac.yaml). The file includes a
   cluster-wide binding. Check the installed roles and each subject before granting access.
3. Set the actual namespace in every ServiceAccount subject before first initialization. Check the audience,
   policy and token lifetime. Replace sample administrator policies, issuers, credentials and network ranges.
   Set up [human access](../../website/content/docs/configure/initialize.md) before root token revocation.
4. Check deletion behavior and [storage retention](../../website/content/docs/configure/storage.md). Deleting a
   cluster can leave volumes and seal material or destroy the only copy of the data.

## Prepare a Hardened cluster

Use an empty tenant namespace. The full example uses `openbaocluster-full`. The backup example uses
`snapshots`. If you change the namespace or cluster name, update the tenant, certificate names,
`tls.extraSANs`, network rules and identity bindings together.

1. Supply the [external TLS Secrets](../../website/content/docs/configure/expose.md#supply-external-certificates).
   Include the internal cluster name and the client Service name from `tls.extraSANs` in the server certificate.
2. Prepare an [independent Transit service](../../website/content/docs/configure/unseal.md#configure-transit).
   Create the wrapping key named by `unseal.transit.keyName`. Put its scoped token and CA bundle in
   `payments-transit` or `snapshots-transit` under `token` and `ca.crt`. Verify that Transit can restart
   while the protected cluster is offline.
3. Replace the issuer URL and human subject. For **full**, register the OIDC client and loopback callback
   with the issuer. Supply `payments-oidc` with key `client-secret`. For **backup**, configure the issuer
   to mint a JWT for the `snapshots-bao` audience. Test the human role in staging. Configure separate
   administrator access and decide whether to create [initial recovery keys](../../website/content/docs/configure/initialize.md#create-initial-recovery-keys)
   before self-init. Neither sample grants unrestricted administration.
4. Prepare the HTTPS S3 endpoint and bucket. Supply `payments-s3` or `snapshots-s3` with `accessKeyId` and
   `secretAccessKey`. Scope access to the snapshot location, including listing and retention deletes.
   Keep `spec.backup` in the initial manifest so the operator creates the `openbao-operator-backup` JWT role.
5. Choose storage for Raft and replace `rwx-encrypted` with an encrypted `ReadWriteMany` class for
   [audit storage](../../website/content/docs/configure/storage.md#configure-audit-file-storage).
   Arrange collection, rotation and retention outside the audit volume.
6. Replace the example addresses and selectors in [network policy](../../website/content/docs/configure/network.md).
   Check DNS, Kubernetes API access, Transit, issuer discovery and object storage. Verify the TLS trust
   chain for each endpoint.

After creation, [verify bootstrap and access](../../website/content/docs/configure/initialize.md#verify-bootstrap-and-access).
For **full**, use the human role to write a test value to the KV v2 record at API path `payments/data/checkout`.
Verify that the `payments-api` ServiceAccount can read that record and cannot write it or read a sibling.
For **backup**, verify that the `raft-reader` role can read Raft membership and cannot export a snapshot.
For either cluster, [verify a stored snapshot](../../website/content/docs/operate/backups.md#trigger-and-verify-a-backup)
and rehearse an isolated restore before completing the [production checks](../../website/content/docs/operate/production-readiness.md).

## Review individual settings

Use `basics/` for disposable clusters, `configuration/` for server settings and `integrations/` for access paths.
The remaining `production/` examples illustrate specific TLS and seal choices. Some examples pin OpenBao 2.4.4.
Check [version compatibility](../../website/content/docs/reference/compatibility.md) and
[plugin requirements](../../website/content/docs/operate/openbao-270.md) before adapting them.
Replace broad administrator policies and remove local helper image overrides such as `openbao-backup:latest`.

For a new OpenBao 2.7.4 cluster, move any `sys/audit/*` requests from `spec.selfInit.requests` to
[`spec.audit`](../../website/content/docs/configure/server.md#configure-audit-devices) before first startup.
The default server rejects API audit creation and can remain sealed after a failed self-init.
Do not replay requests on an existing cluster.

The names below omit the `openbao_v1alpha1_openbaocluster` filename prefix.

| File | Prerequisite and check |
| --- | --- |
| [Basic](basics/openbao_v1alpha1_openbaocluster.yaml) | Legacy health policy. A public health response cannot prove login. Use the evaluation manifest for authenticated self-lookup. |
| [Self-init](basics/openbao_v1alpha1_openbaocluster_selfinit.yaml) | Legacy one-time requests. Verify the subject and policy before initialization. Use the evaluation manifest for a new cluster. |
| [Post-quantum TLS](basics/openbao_v1alpha1_openbaocluster_pq_tls.yaml) | Use a client that supports the required group. Check negotiation and rejection of an incompatible client. Select this file separately. |
| [Structured configuration](configuration/openbao_v1alpha1_openbaocluster_structured_config.yaml) | Development example. Check each option against the chosen server version. |
| [Gateway](integrations/openbao_v1alpha1_openbaocluster_gateway.yaml) and [Ingress](integrations/openbao_v1alpha1_openbaocluster_ingress.yaml) | Confirm publication authority, data-plane access, DNS and TLS. Test a new connection through the selected endpoint. |
| [Hardened](production/openbao_v1alpha1_openbaocluster_hardened.yaml) | Replace example egress and JWT settings. Verify external TLS and KMS access. Complete the [readiness checks](../../website/content/docs/operate/production-readiness.md). |
| [Transit](production/openbao_v1alpha1_openbaocluster_transit.yaml) and [external TLS](production/openbao_v1alpha1_openbaocluster_external_tls.yaml) | Prepare [independent unseal](../../website/content/docs/configure/unseal.md#configure-transit). Verify both Transit trust and server trust. |
| [ACME](production/openbao_v1alpha1_openbaocluster_acme.yaml) | Check challenge routing, issuer access, renewal and KMS access. |
| [AWS](production/openbao_v1alpha1_openbaocluster_awskms.yaml), [Azure](production/openbao_v1alpha1_openbaocluster_azure.yaml), [Google Cloud](production/openbao_v1alpha1_openbaocluster_gcp.yaml) and [OCI](production/openbao_v1alpha1_openbaocluster_oci.yaml) | Check the exact provider, key, identity and plugin. Rehearse a restart using the original key. |
| [KMIP](production/openbao_v1alpha1_openbaocluster_kmip.yaml) and [PKCS#11](production/openbao_v1alpha1_openbaocluster_pkcs11.yaml) | Verify device or endpoint access, credential mounts, runtime libraries and key custody. |

## Keep restore separate

Review the [restore example](basics/openbao_v1alpha1_openbaorestore.yaml) separately from installation.
Its all-zero digest is a placeholder. A submitted restore can overwrite the target's data and authentication
configuration. Follow [Restore a snapshot](../../website/content/docs/operate/restore/_index.md) to choose
the target, verify the original key and digest, isolate traffic and resolve any earlier request.
