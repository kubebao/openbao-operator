---
title: Configure unseal
description: Choose the unseal trust root and meet the exact workload-identity, Secret, file, or HSM contract.
weight: 6
verifiedBy:
  - api/v1alpha1/openbaocluster_unseal_types.go
  - api/v1alpha1/openbaocluster_configuration_types.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - internal/service/bootstrap/config.go
  - internal/service/bootstrap/unseal_validation_cloud.go
  - internal/service/bootstrap/unseal_validation_hsm.go
  - internal/service/bootstrap/unseal_validation_secret_refs.go
  - internal/service/bootstrap/unseal_validation_transit.go
  - internal/service/workload/seal_wiring.go
  - internal/service/workload/static_unseal_source.go
  - internal/port/openbao/tls_contract.go
  - internal/adapter/config/render_seal.go
---

Choose an unseal provider whose root of trust survives loss or compromise of the Kubernetes cluster. `Hardened`
requires a non-static provider. `Development` can use the operator-managed static key.

## Choose the trust root

| Type | Use it when | Primary credential path |
| --- | --- | --- |
| `awskms`, `gcpckms`, `azurekeyvault` | The cloud platform provides the external key service | Prefer workload identity; use a Secret only when needed |
| `transit` | A separate OpenBao cluster owns the wrapping key | Namespace-local Secret for the token and optional mTLS files |
| `ocikms` | OCI KMS is the external trust source | Principal identity or an OCI SDK config Secret |
| `kmip` | An enterprise key manager exposes KMIP | Secret-mounted client certificate, key, and optional CA |
| `kms` | An OpenBao 2.6+ KMS plugin owns the wrapping operation | Declared KMS plugin; Hardened does not permit plugin configuration entries |
| `pkcs11` | An HSM and vendor library are available in the OpenBao image | Secret-backed PIN and runtime environment or configuration files |
| `static` | The cluster is disposable and uses `Development` | Operator-generated immutable Kubernetes Secret |

Supported types are `static`, `awskms`, `gcpckms`, `azurekeyvault`, `transit`, `kmip`, `kms`, `ocikms`, and `pkcs11`.

## Apply the universal Secret contract

When `spec.unseal.credentialsSecretRef` is set:

- the Secret must exist in the same namespace as the `OpenBaoCluster`;
- the user applying the cluster must be authorized to `get` that Secret;
- the name cannot match operator-managed system Secret suffixes such as `-unseal-key`, `-root-token`, `-tls-ca`, or
  `-tls-server`;
- every referenced file under `/etc/bao/seal-creds` maps to a Secret key with the same filename;
- missing, empty, invalid JSON, invalid PEM, or mismatched certificate material is rejected where the provider contract
  can validate it.

Use workload identity instead of long-lived cloud keys when the provider and platform support it. Inline credential
fields remain API-supported for `Development`, but they are stored in the `OpenBaoCluster` and therefore in etcd.

{{< command label="reference" title="Map mounted paths to Secret keys" >}}
spec:
  unseal:
    credentialsSecretRef:
      name: unseal-creds
    transit:
      tlsCACert: /etc/bao/seal-creds/ca.crt
      tlsClientCert: /etc/bao/seal-creds/client.crt
      tlsClientKey: /etc/bao/seal-creds/client.key
{{< /command >}}

This fragment requires `unseal-creds` keys named `ca.crt`, `client.crt`, and `client.key`.

## Keep Hardened credentials out of the custom resource

Hardened admission rejects these fields when they contain values:

| Provider | Rejected field | Use instead |
| --- | --- | --- |
| AWS KMS | `spec.unseal.awskms.secretKey` and `sessionToken` | Workload identity or `credentialsSecretRef` keys `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN` |
| Azure Key Vault | `spec.unseal.azureKeyVault.clientSecret` | Managed identity, workload identity, or the `AZURE_CLIENT_SECRET` key in `credentialsSecretRef` |
| Transit | `spec.unseal.transit.token` | The `token` key in `credentialsSecretRef` |
| PKCS#11 | `spec.unseal.pkcs11.pin` | The `BAO_HSM_PIN` key in `credentialsSecretRef` |
| KMS plugin | Any non-empty `spec.unseal.kms.config` map | Omit the map; use plugin defaults, external identity, or Secret files under `/etc/bao/seal-creds` |

{{< callout type="warning" title="Migrate existing Hardened objects before upgrade" >}}
Create the replacement Secret or workload identity before you install the new admission policy. Submit one
`OpenBaoCluster` update that adds the replacement and removes each prohibited inline field. The API server rejects
later updates while any prohibited field remains in the submitted object.
{{< /callout >}}

## Meet the provider credential contract

| Provider | Secret keys or mounted-file requirements |
| --- | --- |
| AWS KMS | `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`; `AWS_SESSION_TOKEN` is optional. Omit the Secret for IRSA or the standard AWS credential chain. |
| GCP Cloud KMS | A valid JSON key, normally `credentials.json`, when not using Workload Identity or Application Default Credentials. |
| Azure Key Vault | `AZURE_TENANT_ID`, `AZURE_CLIENT_ID`, and `AZURE_CLIENT_SECRET`; optional environment and resource keys are also wired. Omit the Secret for managed identity or Azure Workload Identity. With `workloadIdentity`, a Secret needs none of the credential keys and supplies only `AZURE_ENVIRONMENT` and `AZURE_AD_RESOURCE`. |
| Transit | Hardened requires the `token` Secret key. Development can use an inline token. Add files referenced by `tlsCACert`, `tlsClientCert`, and `tlsClientKey`; the client certificate and key must be set together. |
| OCI KMS API key | `config` with a `[DEFAULT]` profile and the key file named by `key_file`. Both files must be under `/etc/bao/seal-creds`. |
| KMIP | Files named by `clientCert`, `clientKey`, and optional `caCert`. The client certificate and key must match. |
| KMS plugin | All Secret keys are mounted under `/etc/bao/seal-creds`. Hardened requires an empty `spec.unseal.kms.config`; the plugin must use defaults, external identity, or fixed Secret-file paths. |
| PKCS#11 | `BAO_HSM_PIN` when `pin` is omitted, plus every key referenced by `runtime.env` and `runtime.fileEnv`. |

## Configure a cloud KMS

{{< callout type="note" title="OpenBao 2.7 requires seal plugins" >}}
On OpenBao 2.7, the typed AWS, Azure, GCP, OCI, and PKCS#11 seal settings require a matching `kms` entry in
`spec.plugins`. The operator blocks these configurations without that plugin. Follow the
[2.7 migration procedure]({{< relref "/docs/operate/openbao-270" >}}) before you upgrade an existing cluster.
{{< /callout >}}

Use a workload identity on the OpenBao ServiceAccount and omit the credential Secret. This AWS fragment shows the
shape; GCP and Azure use their platform-specific ServiceAccount annotations or Pod labels.

{{< command label="configure" title="Use AWS KMS with workload identity" >}}
spec:
  serviceAccount:
    annotations:
      eks.amazonaws.com/role-arn: "arn:aws:iam::<account>:role/<openbao-kms-role>"
  unseal:
    type: awskms
    awskms:
      region: eu-west-1
      kmsKeyID: "arn:aws:kms:eu-west-1:<account>:key/<key-id>"
{{< /command >}}
For Azure Key Vault with Azure Workload Identity, set `authMethod: workload_identity`. Without it, OpenBao selects
managed identity whenever a client ID is present, either from `clientID` or from the `AZURE_CLIENT_ID` that the
workload identity webhook injects, and waits on the instance metadata service instead of exchanging the projected
ServiceAccount token.

`authMethod` requires OpenBao 2.6.0 or newer for the built-in Azure Key Vault seal; earlier versions ignore it. The
operator rejects it for older `spec.version` values, and during an upgrade until the running version is 2.6.0 or newer.

{{< command label="configure" title="Use Azure Key Vault with workload identity" >}}
spec:
  serviceAccount:
    annotations:
      azure.workload.identity/client-id: "<managed-identity-client-id>"
  podMetadata:
    labels:
      azure.workload.identity/use: "true"
  unseal:
    type: azurekeyvault
    azureKeyVault:
      vaultName: <vault-name>
      keyName: <key-name>
      tenantID: "<tenant-id>"
      clientID: "<managed-identity-client-id>"
      authMethod: workload_identity
{{< /command >}}

### Azure workload identity without the webhook

The Azure Workload Identity webhook only exists where someone installs it, which AKS does and most other
distributions do not. With `workloadIdentity`, the operator does its part itself: it projects a ServiceAccount token
with the `api://AzureADTokenExchange` audience into the main OpenBao Pods, sets `AZURE_CLIENT_ID` and
`AZURE_FEDERATED_TOKEN_FILE`, and renders `auth_method = "workload_identity"`. No ServiceAccount annotation or Pod
label is needed. It requires `tenantID`, takes the client ID in place of `clientID`, and has the same OpenBao 2.6.0
requirement as `authMethod`. Like the other cloud identity settings, the author needs the `usecloudidentities` verb on
the `OpenBaoCluster`.

A `credentialsSecretRef` can still supply `AZURE_ENVIRONMENT` and `AZURE_AD_RESOURCE`, for example the resource of a
Managed HSM. Its credential keys are not wired, so they cannot compete with the workload identity.

The token is always exchanged with the Azure public cloud's Entra ID endpoint. `environment` and `AZURE_ENVIRONMENT`
only select the Key Vault endpoint, so sovereign clouds such as Azure Government or Azure China are not supported with
`workloadIdentity`.

Entra ID must hold a federated credential for the identity whose issuer is the cluster's ServiceAccount issuer and
whose subject is `system:serviceaccount:<namespace>:<serviceaccount>` of the OpenBao Pods. Azure fetches the issuer's
discovery document and keys, so they must be served publicly over HTTPS.

{{< command label="configure" title="Use Azure Key Vault with an operator-managed workload identity" >}}
spec:
  unseal:
    type: azurekeyvault
    azureKeyVault:
      vaultName: <vault-name>
      keyName: <key-name>
      tenantID: "<tenant-id>"
      workloadIdentity:
        clientID: "<managed-identity-client-id>"
{{< /command >}}

{{< callout type="warning" title="Adding or removing workloadIdentity requires StatefulSet recreation" >}}
Volume and mount fields are locked on an existing StatefulSet, so the token projection cannot be added to or removed
from it in place. When a StatefulSet does not match `workloadIdentity`, the operator leaves it and its seal
configuration unchanged and reports `CloudUnsealIdentityReady=False` with reason
`AzureWorkloadIdentityStatefulSetRecreateRequired`.
{{< /callout >}}

To apply the change, recreate every StatefulSet the condition message lists: the voters and, when configured, the read
replicas. The operator creates none of them again until all of them are deleted, because they share the seal
configuration. It retains data PVCs when a StatefulSet is deleted.

1. Enable [maintenance mode](../../operate/maintenance/#authorize-direct-maintenance-only-when-required) and wait for
   the `openbao.org/maintenance=true` annotation on each listed StatefulSet.
2. Delete each listed StatefulSet. OpenBao is unavailable until the new Pods unseal.

   {{< command label="apply" title="Delete a listed StatefulSet, keeping its PVCs" >}}
   kubectl -n <namespace> delete statefulset <statefulset-name>
   {{< /command >}}

3. Wait for the operator to create the StatefulSets again, then for `CloudUnsealIdentityReady=True` and every Pod to
   unseal.
4. Disable maintenance mode.

Removing `workloadIdentity` takes the token out of the Pods only after this recreation. To revoke the identity's
access, also delete its federated credential in Entra ID.

Grant only the KMS operations required by the provider. Confirm the workload identity can use the key before relying on
it for a production bootstrap. Lifecycle Jobs have separate ServiceAccounts and do not inherit the main Pod's cloud
identity automatically.

## Configure transit

The wrapping key must be available before the protected cluster can unseal. Keep the Transit service, its
storage, its own seal, its TLS credentials and its administrators independent of that cluster.

1. Choose a Transit service that can start during a workload outage. In an isolated lab, you can run a separate
   OpenBao instance with a static seal. Generate its key outside the repository and protect it separately from
   its persistent volume. A single lab instance can prevent all dependent clusters from starting if it fails.
2. Initialize the service once. Verify independent administrator access before you retire the initial privileged
   credential. Create a dedicated wrapping key. In this example the mount is `transit` and the key is `openbao-unseal`.
3. Grant the workload token only the operations it needs on `transit/encrypt/openbao-unseal` and
   `transit/decrypt/openbao-unseal`. Assign an owner to renew or replace the token before it expires.
   Deliver it and the CA certificate to `transit-unseal` in the workload namespace through your Secret manager.
4. Verify that an independent identity can issue a separate token for the
   [recovery target](../../operate/restore/new-cluster/#transit-example). Scope it to the same wrapping key.
   The workload token does not need permission to issue other tokens.
5. From the workload network, verify the TLS chain and encrypt and decrypt a test value. Confirm that the token
   cannot change the wrapping key. Save the test ciphertext outside the workload cluster.
6. In an isolated rehearsal, restart Transit on its original storage while the workload is unavailable.
   Decrypt the saved ciphertext. Repeat after restoring a copy of Transit from backup with its original seal.
   Retain all key versions needed by the workload and its snapshots.

{{< callout type="warning" title="Recover the original wrapping key first" >}}
A workload snapshot cannot recover Transit. A new key with the same name cannot decrypt existing data.
If the test ciphertext no longer decrypts, stop and [check the provider](../../operate/recover-sealed/)
before restarting another voter.
{{< /callout >}}

To practice without the operator, choose a [standalone Transit exercise][transit] on a workstation or in Kind.
Both exercises use a separate OpenBao server and verify recovery by decrypting the original test ciphertext.

[transit]: https://github.com/kubebao/openbao-reference/tree/594ef86fe2d3dbbdd63819259781b6a2e60f2e9d

Use this `OpenBaoCluster` fragment after you verify the provider.

Transit addresses must be absolute HTTPS URLs. The operator rejects userinfo, query strings, fragments, localhost,
loopback, link-local, unspecified, scoped-IP, and ambiguous numeric-host forms.

{{< command label="configure" title="Use transit with Secret-backed credentials" >}}
spec:
  unseal:
    type: transit
    credentialsSecretRef:
      name: transit-unseal
    transit:
      address: "https://transit.example.com:8200"
      keyName: openbao-unseal
      mountPath: transit
      tlsCACert: /etc/bao/seal-creds/ca.crt
{{< /command >}}

The Secret must contain `token` and `ca.crt`. Use an orphan or periodic token with only the transit encrypt and decrypt
permissions. Set both `tlsClientCert` and `tlsClientKey` when using client-certificate authentication.

## Configure a plugin-backed KMS seal

OpenBao 2.6.0 and later can use a plugin catalog entry with `type: kms` as the seal implementation. The unseal
configuration must reference the declared plugin by name. `Development` can pass plugin attributes through
`spec.unseal.kms.config`. The next fragment uses that Development-only path:

{{< command label="configure" title="Use a KMS seal plugin in Development" >}}
spec:
  profile: Development
  version: "2.6.2"
  configuration:
    plugin:
      autoDownload: true
      downloadBehavior: fail
  plugins:
    - type: kms
      name: corp-kms
      image: registry.example.com/openbao-kms-corp
      version: v0.1.0
      binaryName: openbao-kms-corp
      sha256sum: "<64-character-sha256>"
  unseal:
    type: kms
    credentialsSecretRef:
      name: corp-kms-runtime
    kms:
      pluginName: corp-kms
      config:
        endpoint: "https://kms-broker.example.com:8443"
        ca_file: "/etc/bao/seal-creds/ca.crt"
{{< /command >}}

Do not use this `kms.config` fragment with `Hardened`. A KMS plugin used with `Hardened` must work without entries in
that map. It can use plugin defaults, external identity, or fixed files mounted from `credentialsSecretRef` under
`/etc/bao/seal-creds`.

In `Development`, config keys must be valid HCL identifiers. The values are stored in the `OpenBaoCluster`. Use paths
to mounted Secret files for sensitive material. The operator verifies the plugin reference and renders string
attributes, but the plugin owns the meaning of its config. With a command-based plugin, the binary must already exist
in the OpenBao image before startup.

## Configure KMIP

Create and activate the wrapping key in the KMIP system before the OpenBao cluster starts. Grant the client identity
encrypt and decrypt operations. Issue a client certificate with `clientAuth` extended key usage and ensure the server
certificate matches `serverName`.

{{< command label="configure" title="Use KMIP with mTLS files" >}}
spec:
  unseal:
    type: kmip
    credentialsSecretRef:
      name: kmip-client
    kmip:
      endpoint: kmip.example.com:5696
      kmsKeyID: "1"
      clientCert: /etc/bao/seal-creds/client.crt
      clientKey: /etc/bao/seal-creds/client.key
      caCert: /etc/bao/seal-creds/ca.crt
      serverName: kmip.example.com
      encryptAlg: AES_GCM
{{< /command >}}

The Secret must contain `client.crt`, `client.key`, and `ca.crt`. Set `tls12Ciphers` only when the appliance requires a
specific TLS 1.2 suite.

## Configure PKCS#11

{{< callout type="note" title="OpenBao 2.7 requires seal plugins" >}}
On OpenBao 2.7, the typed AWS, Azure, GCP, OCI, and PKCS#11 seal settings require a matching `kms` entry in
`spec.plugins`. The operator blocks these configurations without that plugin. Follow the
[2.7 migration procedure]({{< relref "/docs/operate/openbao-270" >}}) before you upgrade an existing cluster.
{{< /callout >}}

Prepare the HSM and runtime before creating the cluster:

- build an OpenBao image with HSM support, the vendor PKCS#11 module, and dependent libraries;
- create the wrapping key through vendor tooling;
- choose `slot` or `tokenLabel`, but not both;
- choose a mechanism compatible with the HSM object type;
- store the PIN and vendor runtime material in `credentialsSecretRef`;
- use `runtime.libraryPath`, `runtime.env`, and `runtime.fileEnv` instead of a custom wrapper script.

{{< command label="configure" title="Wire a PKCS#11 runtime" >}}
spec:
  image: registry.example.com/openbao-hsm-vendor:2.6.2
  unseal:
    type: pkcs11
    credentialsSecretRef:
      name: pkcs11-runtime
    pkcs11:
      lib: /usr/local/lib/libpkcs11.so
      tokenLabel: OpenBao
      keyLabel: bao-root-key-aes
      mechanism: AES_GCM
      runtime:
        libraryPath: /usr/local/lib
        env:
          - name: CRYPTOSERVER
            secretKey: cryptoserver
        fileEnv:
          - name: CS_PKCS11_R3_CFG
            secretKey: cs_pkcs11_R3.cfg
{{< /command >}}

The Secret must contain `BAO_HSM_PIN`, `cryptoserver`, and `cs_pkcs11_R3.cfg`. Only `fileEnv` keys are mounted as files.
The wrapper fails early when the library is missing or points to a directory.

`lib` and each directory in `runtime.libraryPath` must be absolute paths in the image. The operator rejects paths that
contain `$` or are in a mounted volume, such as `/etc/bao`, `/bao`, `/openbao/audit`, `/openbao/plugins`, and `/tmp`.

`runtime.env` and `runtime.fileEnv` are for the variables of the HSM vendor. The operator rejects these names:

- `BAO_*`, `VAULT_*`, `HOSTNAME`, `POD_IP`, and `UMASK`, which configure OpenBao and its container;
- `PATH`, `SHELL`, `ENV`, `BASH_ENV`, `LD_*`, `GLIBC_TUNABLES`, `GCONV_PATH`, `GODEBUG`, `OPENSSL_CONF`,
  `OPENSSL_MODULES`, and `OPENSSL_ENGINES`, which affect the programs and libraries that a process loads.

## Protect the static key

When unseal is omitted, or set to `static` without `credentialsSecretRef`, the operator creates
`<cluster-name>-unseal-key` with data key `key`. The Secret is immutable and carries owner proof for the
`OpenBaoCluster`.

Do not pre-create, replace, patch, or delete that Secret. An unowned pre-existing Secret is rejected, and a replacement
key cannot decrypt existing data. Once a StatefulSet or status shows earlier use, the operator waits for the original
Secret instead of [creating another key](../../operate/recover-sealed/#recover-the-static-seal-secret). Back up and
retain the operator-owned Secret according to the disposable cluster's recovery requirements.

If you set `credentialsSecretRef` for a static seal, the operator does not create a generated Secret. A generated
Secret that already belongs to the cluster still takes precedence over the reference. The operator waits if the
selected Secret differs from the one that existing StatefulSets mount. See
[Resolve a static key mismatch](../../operate/recover-sealed/#resolve-a-static-key-mismatch).

## Account for private ACME trust

When `spec.configuration.acmeCARoot` points under `/etc/bao/seal-creds`, the unseal credentials Secret must also contain
`pki-ca.crt`. The operator and helper clients use that fixed filename to trust the private ACME issuer during probes and
day-2 operations.

## Verify unseal readiness

{{< command label="verify" title="Inspect unseal and identity conditions" >}}
kubectl -n <namespace> get openbaocluster <name> \
  -o jsonpath='{range .status.conditions[*]}{.type}={.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'

kubectl -n <namespace> get pods \
  -l openbao.org/cluster=<name>
{{< /command >}}

Fix the first provider, Secret, identity, TLS, or network prerequisite reported by the operator. Do not bypass a failed
unseal validation by weakening the profile.

Continue with [storage](../storage/).
