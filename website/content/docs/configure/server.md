---
title: Configure the server runtime
description: Tune OpenBao server settings, audit devices, plugins, and Raft Autopilot after the baseline works.
weight: 8
verifiedBy:
  - internal/service/workload/voter_rollout.go
  - api/v1alpha1/openbaocluster_configuration_types.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - internal/adapter/config/builder.go
  - internal/adapter/config/plugin_compatibility.go
  - internal/adapter/config/listener_tls.go
  - internal/adapter/config/render_listener.go
  - test/e2e/tlskeyexchange/tls_test.go
  - internal/adapter/raft/autopilot.go
  - internal/service/workload/plugin_directory.go
  - internal/service/workload/statefulset_builder_spec.go
---

Keep the operator defaults until measured requirements justify a change. Server-runtime tuning is not a prerequisite
for the first cluster.

## Choose the correct configuration surface

| Surface | Controls |
| --- | --- |
| `spec.configuration` | UI, log level, cache, lease, listener, logging, Raft, and plugin-runtime settings |
| `spec.audit` | Declarative file, HTTP, syslog, or socket audit devices |
| `spec.plugins` | Declarative auth, secret, database, or KMS plugin declarations |
| `spec.configuration.raft.autopilot` | Raft health thresholds, quorum bounds, and dead-peer cleanup |

External exposure, TLS, NetworkPolicy, and observability are separate service-boundary decisions. File audit storage is
owned by the [storage guide](../storage/#configure-audit-file-storage).

## Tune the core runtime

Use `spec.configuration` for a specific OpenBao requirement, not as a copied collection of arbitrary values.

{{< command label="configure" title="Set selected server options" >}}
spec:
  configuration:
    ui: true
    logLevel: info
    defaultLeaseTTL: "24h"
    maxLeaseTTL: "720h"
    raft:
      performanceMultiplier: 2
{{< /command >}}

| Field | Change it when |
| --- | --- |
| `ui` | The built-in UI is intentionally enabled or disabled; route exposure is configured elsewhere |
| `logLevel` and `logging` | Operational evidence requires a different level, format, file, or rotation policy |
| `cacheSize` and `disableCache` | Profiling and workload behavior justify changing cache behavior |
| `defaultLeaseTTL` and `maxLeaseTTL` | Application lease policy requires explicit bounds |
| `raft.performanceMultiplier` | Measured disk or network latency justifies slower Raft timing |
| `listener.proxyProtocolBehavior` | The selected load balancer sends PROXY protocol and the trust boundary is understood |
| `listener.proxyProtocolAuthorizedAddrs` | PROXY metadata must be trusted only from selected source IP addresses or CIDRs |

Supported PROXY protocol values are `use_always`, `allow_authorized`, and `deny_unauthorized`.
The legacy `allow_any` value remains in the CRD schema for compatibility, but the operator rejects it before generating
configuration. Replace it with a supported value. Keep listener TLS aligned with the external-access design, and do
not set `listener.tlsDisable: true` on Hardened clusters.

The Hardened profile also rejects `detectDeadlocks`, `rawStorageEndpoint`, `introspectionEndpoint`, and
`unsafeAllowAPIAuditCreation`. Those flags expose debugging or unsafe runtime surfaces rather than normal operations.

## Configure trusted PROXY protocol sources

Use `allow_authorized` to trust client-address metadata from selected proxies. Replace the example addresses with the
source IP addresses or CIDRs that OpenBao observes for your load balancers. Hostnames are not accepted.

{{< command label="configure" title="Trust selected proxy sources" >}}
spec:
  configuration:
    listener:
      proxyProtocolBehavior: allow_authorized
      proxyProtocolAuthorizedAddrs:
        - "192.0.2.10"
        - "2001:db8::/64"
{{< /command >}}

Both `allow_authorized` and `deny_unauthorized` require a nonempty address list. With `allow_authorized`, OpenBao uses
PROXY metadata from trusted sources and the peer IP address for other sources. Direct connections remain available;
use NetworkPolicy or firewall rules to control API access. `deny_unauthorized` rejects connections from other sources,
including operator clients and health probes unless their source addresses are authorized. `use_always` trusts PROXY
metadata from every source and does not require an address list.

These settings apply to the API listener. The dedicated metrics listener retains its existing configuration.

## Require post-quantum TLS key exchange

Use `spec.configuration.listener` to restrict TLS versions and key exchange groups on the API and dedicated metrics
listeners. Omitted fields retain OpenBao's defaults. These settings do not configure cluster traffic on port 8201.

Before configuring key exchange groups, complete the upgrade to OpenBao 2.7.0 or later. Verify that the operator,
helper images, application clients, and metrics scrapers support at least one selected group. Admission rejects key
exchange settings while `status.currentVersion` reports an older OpenBao version.

This specification fragment requires TLS 1.3 and hybrid post-quantum key exchange:

{{< command label="configure" title="Require hybrid post-quantum key exchange" >}}
spec:
  version: "2.7.0"
  tls:
    enabled: true
    mode: OperatorManaged
    rotationPeriod: "720h"
  configuration:
    listener:
      tlsMinVersion: tls13
      tlsMaxVersion: tls13
      tlsKeyExchangePreferences:
        - X25519MLKEM768
        - SecP256r1MLKEM768
        - SecP384r1MLKEM1024
{{< /command >}}

`tlsMinVersion` and `tlsMaxVersion` accept `tls12` or `tls13`. The maximum must be greater than or equal to the minimum.
The version defaults are `tls12` and `tls13`, respectively. TLS settings require `spec.tls.enabled: true` and cannot
be combined with `listener.tlsDisable: true`.

`tlsKeyExchangePreferences` accepts the three hybrid groups above and the classical groups `X25519`, `CurveP256`,
`CurveP384`, and `CurveP521`. Each group can appear once. The list controls allowed groups; Go uses its own preference
order. A list containing only hybrid groups requires `tlsMinVersion: tls13`. Adding a classical group permits classical
fallback. Pure `MLKEM1024` is not accepted because the operator's default clients do not enable it.

The policy applies in `OperatorManaged`, `External`, and `ACME` TLS modes. `OperatorManaged` uses ECDSA for the CA and
server certificates. With `External`, you can supply an ML-DSA certificate chain for TLS 1.3 server authentication.
[Supply external certificates](../expose/#supply-external-certificates)

{{< callout type="warning" title="Check clients before requiring hybrid key exchange" >}}
Clients that support only classical key exchange cannot connect after enforcement. This includes application clients,
metrics scrapers, and TLS proxies. When a Gateway or ingress terminates TLS, configure its client-facing and backend
TLS connections independently, or use TLS passthrough.
{{< /callout >}}

After applying the fragment, inspect the generated configuration, workload revision, and cluster conditions. Check a
new TLS connection and record both TLS 1.3 and the negotiated hybrid group. TLS 1.3 alone does not prove post-quantum
key exchange. Confirm that a classical-only TLS 1.3 client and a TLS 1.2 client both fail to connect.

Listener changes use the workload configuration update path and require server restarts. Certificate hot reload does
not apply changed key exchange settings. Monitor the
[rolling replacement](../../operate/upgrades/#wait-for-raft-catch-up-between-voter-replacements)
and verify each replica after it restarts. To permit classical clients again, add a classical group or remove the
key exchange list, then repeat the rollout checks.

## Configure audit devices

Declare audit devices in `spec.audit`. OpenBao 2.7.4 rejects `sys/audit/*` creation requests by default,
including [requests during self-init](../initialize/#use-the-structured-request-fields).

For a disposable cluster, send records to standard output. Restrict access to Pod logs. After a client
request, check the identity, request path and result in the audit records on the active voter.

{{< command label="configure" title="Send audit records to the container log" >}}
spec:
  audit:
    - type: file
      path: stdout
      fileOptions:
        filePath: stdout
{{< /command >}}

For a shared file destination, choose a storage class that supports the
[required access mode](../storage/#configure-audit-file-storage) and arrange collection and retention.

{{< command label="configure" title="Write file audit records to shared storage" >}}
spec:
  auditFileStorage:
    mode: ManagedPVC
    size: "20Gi"
    storageClassName: rwx-encrypted
  audit:
    - type: file
      path: secure-audit
      description: Secure audit logging
      fileOptions:
        filePath: /openbao/audit/audit.jsonl
        mode: "0600"
{{< /command >}}

Use `fileOptions.filePath` for the destination. Files on disk must be under
`spec.auditFileStorage.mountPath`, which defaults to `/openbao/audit`.

| Type | Structured fields |
| --- | --- |
| File | `filePath` and optional octal `mode` |
| HTTP | `uri` and optional `headers` shaped as `map[string][]string` |
| Syslog | Optional `facility` and `tag` |
| Socket | Optional `address`, `socketType`, and `writeTimeout` |

The operator rejects two settings that can copy secrets out of the OpenBao Pod, in the structured fields and in
`options`:

- **`log_raw`:** raw audit records contain secrets. Without this option, OpenBao hashes sensitive values.
- **`env:` and `file:` references** in the HTTP `uri` and `headers`: OpenBao replaces them with values from its own Pod.
  Use literal values. Anyone who can read the `OpenBaoCluster` can read a header value.

OpenBao does not start if you change the options of a declarative device in place. To remove a rejected option, declare
the device without it under a new `path` and remove the old entry in the same change.

The generic `options` object remains available for flat string-valued advanced options. Structured options take
precedence and reject nested objects or arrays except the typed HTTP headers field.

Audit storage is a collector handoff and replay buffer. It is not rotation, retention, tamper-proof archival, or a
complete collection pipeline.

## Register plugins

Use an OCI plugin when OpenBao can download the binary at startup. Use `command` only when the binary is already in the
runtime image or another deliberately managed path.

{{< command label="configure" title="Register an OCI plugin" >}}
spec:
  version: "2.6.2"
  configuration:
    plugin:
      autoDownload: true
      downloadBehavior: fail
  plugins:
    - type: secret
      name: example
      image: registry.example.com/openbao-plugin-secrets-example
      version: v1.0.0
      binaryName: openbao-plugin-secrets-example
      sha256sum: "<64-character-sha256>"
{{< /command >}}

{{< command label="configure" title="Register a preinstalled plugin" >}}
spec:
  plugins:
    - type: secret
      name: local-example
      command: openbao-plugin-secrets-example
      version: v1.0.0
      binaryName: openbao-plugin-secrets-example
      sha256sum: "<64-character-sha256>"
{{< /command >}}

Plugin requirements:

- `image` and `command` are mutually exclusive; one is required.
- Declarative plugins require OpenBao 2.5.0 or newer. KMS plugins require 2.6.0 or newer.
- Plugin download settings require OpenBao 2.5.0 or newer.
- `downloadBehavior: fail` stops startup after a failed download; `continue` logs the failure and continues.
- `args` and `env` are used only when `autoRegister` is enabled.
- OCI-downloaded binaries use a writable pod-local `emptyDir` at `/openbao/plugins`. It is a cache, not durable storage.
- OpenBao's runtime OCI client needs registry egress and its own authentication. Kubernetes `imagePullSecrets` cover
  Kubernetes image pulls, not necessarily plugin downloads inside the container.
- An identity selecting a plugin `image` or `command` needs delegated `usecustomexecutables` authority on the cluster.
- A plugin with `type: kms` can back `spec.unseal.type: kms` on OpenBao 2.6.0 and later. Its name must match
  `spec.unseal.kms.pluginName`; see [Configure unseal](../unseal/#configure-a-plugin-backed-kms-seal).

During an upgrade, declarations must work with both `spec.version` and `status.currentVersion`, when recorded.
For a 2.6-to-2.7 upgrade, retain `version`, `binaryName`, and `sha256sum` until `status.currentVersion` reaches 2.7.0
or newer. Keep `image` as an untagged repository and set its tag through `version` during that transition.
New 2.7 clusters and completed upgrades can use the supported metadata inference rules and image references with
embedded tags or digests.

## Understand Raft Autopilot defaults

After initialization, the operator reconciles these effective defaults:

| Setting | Effective default |
| --- | --- |
| `deadServerLastContactThreshold` | `5m` |
| `lastContactThreshold` | `10s` |
| `maxTrailingLogs` | `1000` |
| `serverStabilizationTime` | `10s` |
| Hardened `minQuorum` | `3` for three voters; all voters when replicas exceed three |
| Development `minQuorum` | Replica count, with a minimum of three when cleanup is enabled; otherwise one |
| `cleanupDeadServers` | `true` when an `autopilot` object is present; without that object, disabled for Development clusters with fewer than three voters |

The CRD requires a configured `minQuorum` to be at least three. When an `autopilot` object is present and
`cleanupDeadServers` is omitted, Kubernetes defaults it to `true`. The operator then derives
`minQuorum` as at least three, including for one- and two-voter clusters, so OpenBao accepts the configuration.
Autopilot does not prune peers below that minimum. Set `cleanupDeadServers: false` to disable cleanup while tuning
other fields on a small cluster.

Autopilot configuration rejections with HTTP status 400 appear in the operator's error logs. They are permanent
configuration errors; correct the rejected settings before retrying.

For self-init clusters, day-2 Autopilot reconciliation requires operator JWT bootstrap. Without
`selfInit.oidc.enabled`, legacy Shared clusters skip that authenticated reconciliation after initialization. Existing
standard-init clusters use the operator-managed root-token Secret. New clusters require Target and self-init OIDC.

Override Autopilot only after measuring the failure or latency behavior you need to change:

{{< command label="configure" title="Override Raft Autopilot" >}}
spec:
  profile: Hardened
  replicas: 5
  configuration:
    raft:
      autopilot:
        minQuorum: 4
        deadServerLastContactThreshold: "10m"
        lastContactThreshold: "30s"
        maxTrailingLogs: 2000
        serverStabilizationTime: "30s"
{{< /command >}}

If you set `cleanupDeadServers: false`, you take manual ownership of dead-peer removal. Treat that as a controlled
operational exception.

## Inspect the schema and rendered state

{{< command label="inspect" title="Inspect configuration fields" >}}
kubectl explain openbaocluster.spec.configuration
kubectl explain openbaocluster.spec.audit
kubectl explain openbaocluster.spec.plugins
{{< /command >}}

After an update, check the [current conditions](../../reference/status-and-events/#openbaocluster-status)
and the generated configuration. If the Pod template changes, follow the StatefulSet update revision and
each replacement Pod. Check events and OpenBao logs for rejected settings. Keep sensitive log entries
out of support requests.

Test the affected behavior directly. For a listener change, open a fresh connection with the expected TLS
settings. For an audit change, make a request and find its event at the destination. For a plugin change,
exercise the configured backend. Stop if the effect is missing or any voter has failed to restart.
