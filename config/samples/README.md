# Choose an OpenBao example

For a first deployment, follow [Create the first cluster](../../website/content/docs/get-started/create-cluster.md).
The [standalone evaluation manifest](evaluation.yaml) includes the ServiceAccount and cluster from that guide.
Use it in place of the two creation steps after preparing `openbao-demo` and checking API egress. For a different
namespace, update both `metadata.namespace` fields and `bound_subject`. Continue with the availability check,
client login and cleanup. The Helm chart's Artifact Hub cluster example uses the same `dev-cluster-client` identity.

Use the files here to review individual settings. **Do not apply a directory as a deployment.**
The root and `basics` Kustomize collections include a **restore request**. Their existing resource lists remain
intact for consumers that prune missing objects. The evaluation manifest is outside those lists. The directory
name `production` does not select the Hardened profile. Some examples still use OpenBao 2.4.4.
Check [version compatibility](../../website/content/docs/reference/compatibility.md) and
[plugin requirements](../../website/content/docs/operate/openbao-270.md) before adapting an example.

For a new OpenBao 2.7.4 cluster, check the example for `sys/audit/*` in `spec.selfInit.requests`.
Move the device to [`spec.audit`](../../website/content/docs/configure/server.md#configure-audit-devices)
and omit the request before first startup. The default server rejects API audit creation and can remain
sealed after a failed self-init. Do not replay requests on an existing cluster.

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

## Select one example

The names below omit the `openbao_v1alpha1_openbaocluster` filename prefix.

| File | Prerequisite and check |
| --- | --- |
| [Basic](basics/openbao_v1alpha1_openbaocluster.yaml) | Legacy health policy. A public health response cannot prove login. Use the evaluation manifest for authenticated self-lookup. |
| [Self-init](basics/openbao_v1alpha1_openbaocluster_selfinit.yaml) | Legacy one-time requests. Verify the subject and policy before initialization. Use the evaluation manifest for a new cluster. |
| [Post-quantum TLS](basics/openbao_v1alpha1_openbaocluster_pq_tls.yaml) | Use a client that supports the required group. Check negotiation and rejection of an incompatible client. Select this file separately. |
| [Gateway](integrations/openbao_v1alpha1_openbaocluster_gateway.yaml) and [Ingress](integrations/openbao_v1alpha1_openbaocluster_ingress.yaml) | Confirm publication authority, data-plane access, DNS and TLS. Test a new connection through the selected endpoint. |
| [Hardened](production/openbao_v1alpha1_openbaocluster_hardened.yaml) | Replace example egress and JWT settings. Verify external TLS and KMS access. Complete the [readiness checks](../../website/content/docs/operate/production-readiness.md). |
| [Transit](production/openbao_v1alpha1_openbaocluster_transit.yaml) and [external TLS](production/openbao_v1alpha1_openbaocluster_external_tls.yaml) | Prepare [independent unseal](../../website/content/docs/configure/unseal.md#configure-transit). Verify both Transit trust and server trust. |
| [ACME](production/openbao_v1alpha1_openbaocluster_acme.yaml) | Check challenge routing, issuer access, renewal and KMS access. |
| [AWS](production/openbao_v1alpha1_openbaocluster_awskms.yaml), [Azure](production/openbao_v1alpha1_openbaocluster_azure.yaml), [Google Cloud](production/openbao_v1alpha1_openbaocluster_gcp.yaml) and [OCI](production/openbao_v1alpha1_openbaocluster_oci.yaml) | Check the exact provider, key, identity and plugin. Rehearse a restart using the original key. |
| [KMIP](production/openbao_v1alpha1_openbaocluster_kmip.yaml) and [PKCS#11](production/openbao_v1alpha1_openbaocluster_pkcs11.yaml) | Verify device or endpoint access, credential mounts, runtime libraries and key custody. |
| [Backup](production/openbao_v1alpha1_openbaocluster_backup.yaml) | Development example. Check the selected JWT role and verify the [stored snapshot](../../website/content/docs/operate/backups.md). |
| [Structured configuration](production/openbao_v1alpha1_openbaocluster_structured_config.yaml) | Development example. Check each option against the chosen server version. |
| [Full](production/openbao_v1alpha1_openbaocluster_full.yaml) | Review fields only. This Development example includes local images, sample credentials, broad permissions and `DeleteAll`. |

## Keep restore separate

Review the [restore example](basics/openbao_v1alpha1_openbaorestore.yaml) separately from installation.
Its all-zero digest is a placeholder. A submitted restore can overwrite the target's data and authentication
configuration. Follow [Restore a snapshot](../../website/content/docs/operate/restore/_index.md) to choose
the target, verify the original key and digest, isolate traffic and resolve any earlier request.
