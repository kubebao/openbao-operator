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
scheduled snapshots. Every cluster in `production/` uses OpenBao 2.7.4, `Hardened` and `Retain`.
Use the [provider examples](#choose-a-tls-or-seal-provider) to adapt a different seal or TLS configuration.

## Protect existing resources

Every production file now defines a **new cluster**. Changing the source revision can cause GitOps to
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
| Other production files | Keep each `openbaocluster-*` resource. The new `bao-*` names prevent an in-place jump from 2.4.4 to 2.7.4. Check for overlays that restore the old name. Follow the [upgrade procedure](../../website/content/docs/operate/upgrades.md) for existing data. |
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
   while the protected cluster is offline. Before retiring the Transit bootstrap credential, verify that
   the recovery operator can issue a separate token for the same wrapping key.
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
   [Test writes in the Pod subdirectory](../../website/content/docs/configure/storage.md#check-audit-writes-before-first-startup)
   before initialization. Arrange log rotation and send records to protected storage.
6. Replace the example addresses and selectors in [network policy](../../website/content/docs/configure/network.md).
   Check DNS, Kubernetes API access, Transit, issuer discovery and object storage. Verify the TLS trust
   chain for each endpoint.

After creation, [verify bootstrap and access](../../website/content/docs/configure/initialize.md#verify-bootstrap-and-access).
For **full**, use the human role to write a test value to the KV v2 record at API path `payments/data/checkout`.
Verify that the `payments-api` ServiceAccount can read that record and cannot write it or read a sibling.
For **backup**, verify that the `raft-reader` role can read Raft membership and cannot export a snapshot.
For either cluster, [verify a stored snapshot](../../website/content/docs/operate/backups.md#trigger-and-verify-a-backup).
Rehearse a restore into an isolated cluster with its own writable `/openbao/audit` volume.
For a fresh target or a scheduled test, [mount a separate recovery claim](../../website/content/docs/operate/restore/new-cluster.md#mount-a-destination-audit-claim)
and copy `spec.audit` into the template's `auditFileStorage.devices`. Verify audit records on the retained target.
For **full**, write a new version of the test record on the source after
the backup. Verify that the target returns the earlier version. For **backup**, arrange a separate
identity to write and read test data. The `raft-reader` role only inspects membership.
Complete the [production checks](../../website/content/docs/operate/production-readiness.md) before routing traffic.

## Choose a TLS or seal provider

The following files omit `metadata.namespace`. Choose an empty tenant namespace and set it before
creation. Each uses a human JWT role named `raft-reader`. Replace the issuer and subject and issue
tokens for the audience in `bound_audiences`. Arrange administrator access, recovery, audit storage
and network access as described [above](#prepare-a-hardened-cluster). Only the Hardened and ACME
files in this table include backups. Configure backups before creating the other clusters if you
want the operator to create the backup role.

OpenBao 2.7.4 includes Transit and KMIP. The cloud and PKCS#11 examples pin
[external plugins](../../website/content/docs/operate/openbao-270.md) by OCI manifest digest.
Verify the release and architecture, grant the author permission to configure custom executables
and allow access to the registry and its download endpoints. Check a fresh Pod can download the
plugin and unseal with the original key. A cached binary can hide missing egress.

| File | Prepare and verify |
| --- | --- |
| [Hardened](production/openbao_v1alpha1_openbaocluster_hardened.yaml) | Set up the AWS role below, external TLS and a separate S3 identity. Verify a stored snapshot. |
| [ACME](production/openbao_v1alpha1_openbaocluster_acme.yaml) | Supply the AWS role, S3 identity, trusted directory URL, domain and contact. Check [Gateway passthrough](../../website/content/docs/configure/gateway.md), challenge routing, shared cache and certificate renewal. |
| [Transit](production/openbao_v1alpha1_openbaocluster_transit.yaml) | Verify [independent unseal](../../website/content/docs/configure/unseal.md#configure-transit) and the separate server certificate. |
| [External TLS](production/openbao_v1alpha1_openbaocluster_external_tls.yaml) | Prepare Transit and a terminating Gateway. Check the client-facing certificate and backend TLS verification separately. |
| [AWS](production/openbao_v1alpha1_openbaocluster_awskms.yaml) | Bind the OpenBao ServiceAccount to an IAM role for the selected KMS key. Allow access to the token service and KMS. |
| [Azure](production/openbao_v1alpha1_openbaocluster_azure.yaml) | Register the [federated credential](../../website/content/docs/configure/unseal.md#azure-workload-identity-without-the-webhook) for the actual ServiceAccount. Replace both IDs and the vault and key names. |
| [Google Cloud](production/openbao_v1alpha1_openbaocluster_gcp.yaml) | Supply `gcp-kms` with `credentials.json` for the selected key, or configure workload identity and remove the Secret reference. |
| [OCI](production/openbao_v1alpha1_openbaocluster_oci.yaml) | Set the key OCID and both vault endpoints. Supply the SDK profile and key file in [`oci-kms`](../../website/content/docs/configure/unseal.md#meet-the-provider-credential-contract). |
| [KMIP](production/openbao_v1alpha1_openbaocluster_kmip.yaml) | Verify the [client certificate](../../website/content/docs/configure/unseal.md#configure-kmip), endpoint, server name and active wrapping key. |
| [PKCS#11](production/openbao_v1alpha1_openbaocluster_pkcs11.yaml) | Replace the example server image with a signed, digest-pinned [vendor build](../../website/content/docs/configure/unseal.md#configure-pkcs11) and its signing identity. Supply `BAO_HSM_PIN` in `pkcs11-runtime`. Check the library, token, mechanism, key and HSM network access. |

## Review Development settings

Use `basics/` for disposable clusters, `configuration/` for server settings and `integrations/` for access paths.
Some of these examples pin OpenBao 2.4.4.
Check [version compatibility](../../website/content/docs/reference/compatibility.md) and
[plugin requirements](../../website/content/docs/operate/openbao-270.md) before adapting them.
Replace broad administrator policies before use.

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

## Keep restore separate

Review the [restore example](basics/openbao_v1alpha1_openbaorestore.yaml) separately from installation.
Its all-zero digest is a placeholder. A submitted restore can overwrite the target's data and authentication
configuration. Follow [Restore a snapshot](../../website/content/docs/operate/restore/_index.md) to choose
the target, verify the original key and digest, isolate traffic and resolve any earlier request.
