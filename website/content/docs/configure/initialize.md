---
title: Initialize the cluster
description: Define self-init requests, usable human access, operator JWT authentication, and recovery-key custody.
eyebrow: Configure · Bootstrap
weight: 2
verifiedBy:
  - api/v1alpha1/openbaocluster_selfinit_types.go
  - api/v1alpha1/openbaocluster_status_types.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - internal/adapter/config/selfinit_render.go
  - internal/adapter/config/selfinit_gohcl.go
  - internal/app/openbaocluster/statusops/user_access_bootstrap.go
  - internal/service/init/manager_reconcile.go
  - internal/port/auth/operator_jwt.go
  - cmd/bao-config-init/render.go
  - internal/adapter/openbao/client_bootstrap.go
  - internal/adapter/openbao/client_health.go
  - internal/adapter/openbao/client_raft.go
  - internal/adapter/openbao/transport.go
  - internal/app/openbaocluster/patch.go
  - internal/platform/resourceownership/self_init.go
  - internal/service/bootstrap/config.go
  - internal/service/init/manager_client.go
  - internal/service/init/manager_initialize.go
  - internal/service/init/manager_pods.go
  - internal/service/init/manager_root_token.go
  - test/integration/selfinit_completion_test.go
  - test/integration/selfinit_upgrade_test.go
---

Use self-init to apply one-time bootstrap requests and revoke the bootstrap root token. Before enabling it, define a
complete human login path and the recovery procedure for that path.

Self-initialization request `headers` and `when` require OpenBao 2.6.0 or newer. The operator rejects these
fields for older versions because those servers can ignore them, including a condition that prevents a request.

## Use self-init for new clusters

| Path | Use it when | Root-token behavior |
| --- | --- | --- |
| Self-init with OIDC | Required for every new cluster, regardless of profile | OpenBao revokes the bootstrap root token after the requests complete; the operator does not create a root-token Secret |
| Standard init | Existing Development clusters created before the Target requirement | The operator can store the root token in an immutable Kubernetes Secret |

The new requirement applies on CREATE. Existing clusters retain their initialization and authentication behavior
during ordinary updates. Follow [controller JWT migration](../../operate/controller-jwt-migration/) to opt in.

Self-init is a one-time bootstrap mechanism. It does not continuously reconcile OpenBao auth methods, policies,
secret engines, audit devices, or upstream workflow definitions.

{{< callout type="warning" title="A non-empty request list does not prove access" >}}
Admission checks that `selfInit.requests` is non-empty. It does not prove that a user, role, credential, policy binding,
or network path works. If the requests do not create usable access, recovery requires an established generate-root
procedure or cluster recreation.
{{< /callout >}}

## Check bootstrap before an operator upgrade

Finish initialization on the current operator before upgrading. Check the first voter and the
[initialization status](#verify-bootstrap-and-access). Confirm which method initialized the cluster.
An administrator can enable self-init on an existing cluster after standard initialization.

- For self-init, confirm that the first voter is initialized and unsealed. Wait for both `status.initialized`
  and `status.selfInitialized` to be `true`.
- For standard initialization, confirm `status.initialized: true` and check custody of the root token.
  `status.selfInitialized` can be absent.

If initialization is incomplete, keep the cluster data and the `<cluster>-config-init` ConfigMap.
Do not edit status or create a completion marker. The operator cannot reconstruct a lost initialization
result from Pod readiness.

### Verify the first voter

For self-init, version 0.7.1 checks the first voter of the stable StatefulSet, including a revisioned
BlueGreen StatefulSet. It checks that the StatefulSet belongs to this cluster and that the Pod belongs
to that StatefulSet. The operator uses the service registration labels on that Pod.

| `openbao-initialized` | `openbao-sealed` | Action |
| --- | --- | --- |
| `true` | `false` | Confirm initialization and unseal |
| `true` | `true` | Check live health over HTTPS in case registration is delayed |
| Absent | Absent | Check live health over HTTPS |
| `false` | Either value | Wait for initialization |

If a label is invalid or only one label is present, the operator waits for updated registration.

A new restore target uses HTTPS until handoff because it starts without service registration.
The voter's DNS name must resolve to an address in the Pod's status. The operator requires a single
health response that confirms both initialization and unseal. If the Pod changes during the check,
the operator retries.

If the ConfigMap exists, the operator replaces the one-time requests with a completion marker before
it saves self-init status.
If the controller restarts between these writes, it preserves the marker and checks the first voter again.
The voter count stays at one until Workload saves `status.initialized`. If you disable self-init on
an existing Shared cluster, the operator preserves the marker.

### Check pending requests

Before you inspect or correct pending requests, ask the cluster administrator to block OpenBao startup
on the first voter and any replacement Pod. Keep the block in place even if no Pod exists. The StatefulSet
controller can create a Pod while the operator is updating the ConfigMap. If you cannot control startup,
defer the upgrade.

A request edit can change `config.hcl` in `<cluster>-config-init` without changing the Pod template.
The `bao-config-init` init container writes a separate file to `/etc/bao/rendered-config/config.hcl`.
An existing Pod can still start OpenBao with the earlier file. Restarting only the OpenBao container
can reuse it. [Pausing reconciliation](../../operate/maintenance/#pause-reconciliation-for-a-bounded-repair)
does not stop Kubernetes from starting containers.

Version 0.7.1 validates request paths even for requests with `when: false`. Review each pending
request before you allow startup.

- Use a non-empty API path with at most one leading slash. A slash alone is invalid.
- For structured endpoints, supply the [corresponding field](#use-the-structured-request-fields).
  This also applies to slash-prefixed requests with no payload.
- Use valid HCL identifiers for top-level `data` keys. Do not use file-backed profile values in
  `data` or `when`.
- If you configure `spec.auditFileStorage`, set each file audit destination to a path under the mount,
  `stdout` or `discard`. Do not include leading or trailing whitespace.

1. Confirm that initialization has not started. If it might have started, stop and check which requests
   ran before making changes.
2. Correct the rejected requests on the `OpenBaoCluster`. You cannot add `dataFrom` mappings to an
   existing cluster. If a correction requires a new mapping, defer the upgrade and revise the
   bootstrap plan.
3. Check the changed request in the ConfigMap. A new resource version alone does not confirm the change.
4. When the first voter Pod exists, record its UID. After `bao-config-init` finishes, verify a non-sensitive
   part of the change in the rendered file on that Pod. Keep the full configuration out of logs and support tickets.
5. If the file contains the old request, arrange a controlled Pod replacement. Check the new Pod UID and
   verify the file again. Repeat the check if the Pod changes or the init container runs again.
6. Allow OpenBao to start only on the verified Pod. Confirm that the requested settings took effect and check access.
   The initialization flags do not identify which file OpenBao used.

### Recover interrupted standard initialization

If OpenBao initialized before the operator saved status, check whether the operator saved the
`<cluster>-root-token` Secret for this cluster. Resolve API read errors before concluding that it is missing.
Leave the stored result in place. If the operator lost the result before saving it, a retry cannot recreate it.
Use your established recovery procedure. Do not initialize the voter again or copy a Secret from another cluster.

If you enabled self-init after the operator stored the result, resolve any bootstrap configuration errors.
The operator checks that the Secret belongs to this cluster and that the unrevisioned first voter reports
initialized and unsealed over HTTPS. It records standard initialization without submitting another request.
A Secret retained from another cluster with the same name does not count as this cluster's result.

## Define access before self-init

Bootstrap these surfaces together:

1. Choose the human authentication method and external identity owner.
2. Add requests that enable the auth method, configure it, create the policy, and bind a role or user to that policy.
3. Add any secret engines and audit devices required at first login.
4. Set `controllerJWTMode: Target` and enable `selfInit.oidc` for controller authentication.
5. Configure initial recovery keys when a non-static auto-unseal cluster needs a generate-root recovery path.

`selfInit.oidc` is only for operator lifecycle access. It does not create a human login path.

This fragment shows the structured request forms. It is not a complete access configuration because every identity
provider has different issuer, claim, redirect, group, and role requirements.

{{< command label="configure" title="Build the self-init request list" >}}
spec:
  selfInit:
    enabled: true
    oidc:
      enabled: true
    requests:
      - name: enable-human-auth
        operation: update
        path: sys/auth/<human-auth-mount>
        authMethod:
          type: <jwt-or-kubernetes-or-other-supported-type>

      - name: create-platform-policy
        operation: update
        path: sys/policies/acl/platform-operator
        policy:
          policy: |
            <least-privilege-policy>

      - name: configure-human-auth
        operation: update
        path: auth/<human-auth-mount>/config
        data:
          <provider-specific-non-secret-configuration>

      - name: bind-human-role
        operation: update
        path: auth/<human-auth-mount>/role/<role-name>
        data:
          <provider-specific-role-and-policy-binding>
{{< /command >}}

Replace every placeholder. Test the same issuer, claims, group mapping, redirect URIs, and policy binding in a disposable
cluster before using the manifest for production.

{{< callout type="warning" title="Do not store credentials in request data" >}}
The `OpenBaoCluster` and its self-init request payloads are stored in Kubernetes etcd. Do not put passwords, tokens,
private keys, or unseal material in `data` or other request fields.
{{< /callout >}}

## Use the structured request fields

Each request has a unique `name`, an `operation`, and an OpenBao API `path`. Use at most 64 requests and keep each path
to 256 characters or fewer. Use paths without a leading slash. The renderer removes one optional leading slash from
requests that pass Kubernetes admission. The admission policy checks JWT mount and configuration paths as submitted.

| Field | Use it for |
| --- | --- |
| `authMethod` | Enable an auth mount through `sys/auth/*` |
| `policy` | Create or update an ACL policy through `sys/policies/*` |
| `secretEngine` | Enable a mount through `sys/mounts/*` |
| `auditDevice` | Enable an audit device through `sys/audit/*` |
| `data` | Send an object payload when no structured field exists |
| `dataFrom` | Supply top-level string fields from same-namespace Secret keys during first initialization |
| `headers` | Add request-specific HTTP headers as `map[string][]string` |
| `when` | Execute conditionally from a boolean or OpenBao profile value object |
| `allowFailure` | Continue initialization after an optional request fails |

Supported operations are `create`, `read`, `update`, `patch`, `delete`, and `list`.

Use valid HCL identifiers, such as `default_role`, for top-level `data` keys. Nested object keys remain strings.
The operator rejects file-backed profile values in `data` and `when`. On OpenBao 2.6.0 or later, use `dataFrom`
to supply request data from Secrets. It does not supply conditions. On earlier versions, the operator has no
equivalent Secret-backed self-init input.

Use `allowFailure` only for genuinely optional state. An authentication, policy, audit, or recovery request that is
part of the access contract must fail the bootstrap when it cannot be applied.

### Supply Secret inputs

OpenBao 2.6.0 and later can read bootstrap values from files. Use `dataFrom` to
project selected Secret keys into a raw self-init request:

```yaml
spec:
  selfInit:
    enabled: true
    requests:
      - name: enable-human-oidc
        operation: update
        path: sys/auth/human
        authMethod:
          type: oidc
      - name: configure-human-oidc
        operation: update
        path: auth/human/config
        data:
          oidc_discovery_url: https://login.microsoftonline.com/<tenant-id>/v2.0
          oidc_client_id: <application-id>
          default_role: platform-admin
        dataFrom:
          oidc_client_secret:
            secretKeyRef:
              name: openbao-entra-oidc
              key: client-secret
```

This fragment enables and configures the auth mount. Add the role, redirect URIs,
claim mappings, and policies required for your human login path.

Create the Secret in the `OpenBaoCluster` namespace. The identity that submits
the cluster must be authorized to `get` each referenced Secret. References to
operator system Secrets are rejected. The controller does not read Secret
values or receive additional Secret read permissions for these inputs.

Each `dataFrom` entry supplies one string without trimming whitespace or parsing
JSON. Field names must match `^[A-Za-z_][A-Za-z0-9_-]*$`. A field cannot occur in
both `data` and `dataFrom`; the operator rejects overlaps before creating the
workload. Use at most 64 inputs per request. Structured request fields and paths
under `sys/auth/`, `sys/audit/`, `sys/mounts/`, and `sys/policies/` do not support
`dataFrom`.

All requests together can reference at most two distinct Secrets. Multiple keys
and requests can share either Secret. This limit keeps name-scoped authorization
checks within Kubernetes' CEL evaluation budget.

Declare the mappings and enable self-init when you create the cluster. Keep
self-init enabled until initialization completes. The mappings, including their
request names, field names, Secret names, and keys, are immutable after cluster
creation. To repair a missing input, create or update the referenced Secret and
key. This preserves the file projections in the existing StatefulSet template.

The init container checks that every selected file is readable before OpenBao
starts initialization. Missing Secrets or keys block startup, including inputs
on requests with `when: false` or `allowFailure: true`. Keep the Secret unchanged
until bootstrap completes. OpenBao reads the values from read-only files; the
values do not enter the generated ConfigMaps or rendered configuration.

After initialization, the operator removes these projections from future Pod
templates. Completed bootstrap configuration also permits startup from a stale
Pod template when the Secret is absent. The operator does not delete the source
Secret. You can delete it after verifying successful bootstrap and human login.
Cluster updates that preserve the completed bootstrap request list do not require
read access to its bootstrap Secrets.

Updating the Secret after initialization does not rotate credentials in OpenBao.
Use an authenticated OpenBao configuration change for rotation. Deleting the
Kubernetes Secret does not revoke the credential at the identity provider.
OpenBao TRACE logging includes sensitive request and response data; use normal
log levels when bootstrapping credentials.

### Gate profile-engine requests

OpenBao 2.6.0 and later evaluate self-init through the profile engine. Use `headers` and `when` only with versions that
support those request fields:

{{< command label="configure" title="Gate an optional self-init request" >}}
- name: configure-optional-system
  operation: update
  path: sys/config/example
  headers:
    X-Bootstrap-Source:
      - operator
  when:
    eval_source: cel
    eval_type: bool
    expression: "true"
  data:
    enabled: true
{{< /command >}}

`when` can also be a JSON boolean. Admission rejects enabled requests that use either control with a `spec.version`
older than 2.6.0. These controls remain one-time bootstrap inputs; they do not make the operator an
owner of OpenBao workflow definitions.

## Configure operator JWT authentication

Every new cluster requires operator OIDC bootstrap and Target mode inside its complete specification:

{{< command label="configure" title="Add operator OIDC bootstrap" >}}
spec:
  controllerJWTMode: Target
  selfInit:
    enabled: true
    oidc:
      enabled: true
      # Optional compatibility overrides:
      # issuer: "https://<kubernetes-issuer>"
      # audience: "openbao-internal"
    requests:
      - <complete-human-access-request-set>
{{< /command >}}

The operator creates lifecycle roles for controller, backup, upgrade, and restore work as needed. Keep these values
aligned:

- The operator ServiceAccount must be allowed to read the Kubernetes OIDC discovery and JWKS non-resource URLs.
- `selfInit.oidc.audience`, when set, must match the installation-scoped `OPENBAO_JWT_AUDIENCE`. It cannot define a
  per-cluster audience. Use `spec.controllerJWTMode: Target` for target-specific controller credentials.
- Manually managed roles must bind the rendered controller and Job ServiceAccount identities, not guessed defaults.

Review [operator authentication](../../get-started/operator-authentication/) and
[operator authorization](../../get-started/operator-authorization/) before replacing any generated role.

If the controller reports `response body exceeds`, check the endpoint and any proxy between the controller and
OpenBao. The controller accepts up to 1 MiB for a JWT login response and 64 KiB for a Raft Autopilot configuration
read or write response. These limits apply to decoded response bodies, including error responses. Check the
response size without logging the body. A login response can contain a token.

## Create initial recovery keys

Use `spec.recoveryKeys.initial` only with self-init and a non-static unseal provider. Set `threshold` no higher than
`shares`, and provide exactly one recipient for every share.

{{< command label="configure" title="Declare initial recovery-key custody" >}}
spec:
  recoveryKeys:
    initial:
      shares: 3
      threshold: 2
      recipients:
        - name: platform-custodian
          fingerprint: "0123456789ABCDEF0123456789ABCDEF01234567"
          pgpPublicKey: "<base64-encoded-binary-openpgp-public-key>"
        - name: security-custodian
          fingerprint: "89ABCDEF0123456789ABCDEF0123456789ABCDEF"
          pgpPublicKey: "<base64-encoded-binary-openpgp-public-key>"
        - name: recovery-custodian
          fingerprint: "FEDCBA9876543210FEDCBA9876543210FEDCBA98"
          pgpPublicKey: "<base64-encoded-binary-openpgp-public-key>"
{{< /command >}}

The operator renders an authenticated `sys/rotate/recovery/init` request with `backup=true`. It does not distribute
encrypted shares, store decrypted shares, escrow key material, or run generate-root ceremonies.

Verify every fingerprint out of band. Retrieve the encrypted backup through an approved access path, confirm each
custodian can decrypt their share, record custody evidence, and remove the temporary backup from OpenBao.

## Verify bootstrap and access

1. Check the initialization flags. Replace `<namespace>` and `<name>` with the cluster's namespace and name.

   {{< command label="verify" title="Check initialization status" >}}
   kubectl -n <namespace> get openbaocluster <name> \
     -o jsonpath='{"initialized="}{.status.initialized}{"\nselfInitialized="}{.status.selfInitialized}{"\n"}'
   {{< /command >}}

   Wait for `initialized=true`. For a cluster that used self-init, also wait for `selfInitialized=true`.

2. Inspect `UserAccessBootstrap`, `ProductionReady`, and the other status conditions.

   {{< command label="inspect" title="Inspect bootstrap conditions" >}}
   kubectl -n <namespace> get openbaocluster <name> \
     -o jsonpath='{range .status.conditions[*]}{.type}={.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
   {{< /command >}}

3. Sign in through the human authentication method with a non-bootstrap identity.
4. Read one allowed path and confirm one disallowed path is denied.
5. If operator OIDC is enabled, run a lifecycle authentication check before depending on backup or upgrade Jobs.
6. Complete and record the recovery-share custody test.

`status.selfInitialized: true` means the operator observed an initialized and unsealed cluster. The user-access
condition is a best-effort recognition signal. Neither one performs a real human login or authorization test.

Continue with [unseal](../unseal/).
