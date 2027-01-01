---
title: Initialize the cluster
description: Define self-init requests, usable human access, operator JWT authentication, and recovery-key custody.
weight: 2
verifiedBy:
  - api/v1alpha1/openbaocluster_selfinit_types.go
  - api/v1alpha1/openbaocluster_status_types.go
  - cmd/bao-config-init/render.go
  - cmd/bao-config-init/main_test.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - internal/adapter/auth/oidc_discovery.go
  - internal/adapter/auth/oidc_failure_test.go
  - internal/adapter/config/builder.go
  - internal/adapter/openbao/client_health.go
  - internal/adapter/config/selfinit_render.go
  - internal/adapter/config/selfinit_gohcl.go
  - internal/app/openbaocluster/deletionops/handler.go
  - internal/app/openbaocluster/deletionops/retention.go
  - internal/app/openbaocluster/infra.go
  - internal/app/openbaocluster/infra_oidc.go
  - internal/app/openbaocluster/runtime_applications.go
  - internal/app/openbaocluster/statusops/user_access_bootstrap.go
  - internal/app/openbaocluster/workload.go
  - internal/controller/openbaocluster/oidc_retry_test.go
  - internal/controller/openbaocluster/split_reconcilers.go
  - internal/platform/resourceownership/ownership.go
  - internal/platform/resourceownership/self_init.go
  - internal/service/bootstrap/config.go
  - internal/service/init/manager_client.go
  - internal/service/init/manager_initialize.go
  - internal/service/init/manager_pods.go
  - internal/service/init/manager_reconcile.go
  - internal/service/init/manager_root_token.go
  - internal/service/workload/constants.go
  - internal/service/workload/statefulset_builder.go
  - internal/service/workload/statefulset_builder_common.go
  - internal/service/workload/statefulset_builder_containers.go
  - internal/service/workload/statefulset_builder_probe_volumes.go
  - internal/service/workload/statefulset_builder_spec.go
  - internal/port/auth/operator_jwt.go
  - test/integration/selfinit_discovery_test.go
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
secret engines, audit devices, or upstream workflow definitions. Before accepting bootstrap signals, the operator
checks that the current voter StatefulSet controls the first voter Pod and that the Pod was created from its
trusted template. Both self-init and standard initialization use these checks.

The operator records self-init completion when the verified voter reports that it is initialized and unsealed.
Pod readiness alone cannot confirm completion. The operator checks the Kubernetes service registration labels
on the first voter of the serving StatefulSet, including a StatefulSet with a retained revision suffix.

- If `openbao-initialized=true` and `openbao-sealed=false`, the operator records completion.
- If both labels are absent or both are `true`, the operator checks the voter's health over HTTPS. A delayed
  registration update can report that a voter is sealed after it has unsealed.
- If only one label is present, a value is invalid, or `openbao-initialized=false`, the operator waits for
  updated registration.

New restore targets use HTTPS until handoff because their configuration omits service registration.
For each HTTPS check, the voter's DNS name must resolve to an IP address in the Pod's status. One health
response must confirm both states. If the Pod changes during the check, the operator retries.
Legacy operator-driven initialization still requires an unrevisioned voter.

If the operator restarts after it marks the self-init ConfigMap complete but before it saves cluster status,
leave the ConfigMap in place. The operator preserves the marker even if you disabled self-init on an existing
Shared cluster. The operator must still verify the first voter and confirm its state before recording completion.
The voter count stays at one until the operator saves `status.initialized`.

{{< callout type="warning" title="A non-empty request list does not prove access" >}}
Admission checks that `selfInit.requests` is non-empty. It does not prove that a user, role, credential, policy binding,
or network path works. If the requests do not create usable access, recovery requires an established generate-root
procedure or cluster recreation.
{{< /callout >}}

## Finish existing bootstrap before upgrading

Finish bootstrap on the current operator. Confirm that the first voter is initialized and unsealed and that
the operator has set `status.initialized: true`. Use the method that initialized the cluster to decide which
checks apply. The current value of `spec.selfInit.enabled` can differ from the original setting.

- **Standard initialization.** If `status.initialized` is still pending,
  [recover the standard initialization result](#recover-interrupted-standard-initialization).
- **Self-init.** [Review the bootstrap requests](#check-self-init-before-an-operator-upgrade) and confirm
  `status.selfInitialized: true`.

The new operator adds a creation ID when it creates a bootstrap StatefulSet. It cannot verify the origin of
an existing Pod that lacks this ID, even if the self-init ConfigMap has a completion marker.

If you already upgraded and bootstrap is blocked, preserve the cluster data and the self-init ConfigMap.
Follow the [operator upgrade recovery procedure](../../operate/upgrade-operator/#recover-from-a-failed-operator-upgrade).
If no forward fix is available, finish bootstrap with the earlier operator only after you verify its
compatibility with the installed CRDs in staging. Do not copy a creation ID, create a marker or edit status
to force completion.

### Recover interrupted standard initialization

If OpenBao initialized but `status.initialized` is still pending, check whether the operator saved the
`<cluster-name>-root-token` Secret for this cluster. Resolve any Kubernetes API errors before concluding
that the Secret is missing.

If the operator saved the result, follow these steps:

1. Leave the Secret in place. If the operator cannot verify a result marked with the current cluster's UID,
   it leaves recovery pending. During self-init, it ignores a Secret retained from an earlier cluster
   with the same name.
2. [Resolve any reported bootstrap configuration errors](#resolve-bootstrap-configuration-errors).
   If `spec.selfInit.enabled` is `true` during recovery, a rendering error can block verification of the
   stored result. This applies even if you enabled self-init while standard initialization was running.
   To recover the result with self-init enabled, the operator checks the unrevisioned first voter over HTTPS.
   It records completion once the voter is initialized and unsealed. It does not repeat initialization.
3. Wait for `status.initialized: true`. Standard initialization does not set `status.selfInitialized`.

With standard initialization still selected, the operator waits for the Secret when the voter reports it is
already initialized. If the operator lost the result before saving it, retrying cannot recover it.
Preserve the cluster data and use your established access recovery procedure. Do not switch initialization
methods to clear the wait.

### Resolve bootstrap configuration errors

The operator can stop before it checks the first voter, even if it saved a standard initialization result.

- **Ownership error.** The operator checks any existing `<cluster-name>-config-init` ConfigMap before rendering
  requests. If the check fails, the operator leaves the ConfigMap unchanged. Check which cluster owns the
  ConfigMap. Editing requests cannot resolve an ownership error.
- **Rendering error.** If the ConfigMap is absent or passes the ownership check, the operator renders pending
  requests when self-init is enabled and neither completion status nor an owned marker exists.
  Correct the reported validation error in requests that have not run. Restarting the operator
  cannot resolve a request validation error. If you already upgraded and bootstrap is blocked,
  follow the [bootstrap recovery guidance](#finish-existing-bootstrap-before-upgrading).

## Define access before self-init

1. Choose the human authentication method and external identity owner.
2. Add requests that enable the auth method, configure it, create the policy, and bind a role or user to that policy.
3. Add requests for the secrets engines you need at first login. Declare
   [audit devices](../server/#configure-audit-devices) in `spec.audit` before you create the cluster.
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

## Give an application access to one record

For the [payments deployment](../../get-started/prepare-day-2/), use a dedicated Kubernetes ServiceAccount
named `payments-api` in `payments-app`. The application needs a token for the `payments-api` audience,
network access to the workload endpoint and the CA that verifies it. It needs no Kubernetes permissions
on the OpenBao cluster or its Secrets.

### Set up the application role

For a new cluster with self-init OIDC enabled, append these entries to `spec.selfInit.requests`.
Keep the human login and operator access configured above. This example uses a separate version 2
key-value (KV) mount for test records. On an initialized cluster, ask the OpenBao administrator to
configure the mount, policy and role through the live API. Editing self-init does not replay the requests.

{{< command label="configure" title="Append the payments access requests before initial startup" >}}
- name: enable-payments-check
  operation: update
  path: sys/mounts/payments-check
  secretEngine:
    type: kv
    options:
      version: "2"
- name: allow-one-payments-read
  operation: update
  path: sys/policies/acl/payments-check-read
  policy:
    policy: 'path "payments-check/data/allowed" { capabilities = ["read"] }'
- name: bind-payments-client
  operation: update
  path: auth/jwt-operator/role/payments-api
  data:
    role_type: jwt
    bound_subject: system:serviceaccount:payments-app:payments-api
    bound_audiences: [payments-api]
    user_claim: sub
    token_policies: [payments-check-read]
    token_no_default_policy: true
    token_ttl: 10m
    token_max_ttl: 10m
{{< /command >}}

Have the application owner project a token into the client Pod. Merge this fragment into its Pod spec.
Mount `login` only in the client container, read-only at `/var/run/payments`. If the Pod has other volumes,
preserve their entries.

```yaml
serviceAccountName: payments-api
volumes:
  - name: login
    projected:
      sources:
        - serviceAccountToken:
            audience: payments-api
            expirationSeconds: 600
            path: jwt
```

### Verify the access boundary

1. After initialization, use a separate authenticated administrator session with verified TLS to create two synthetic
   records. The check-and-set value `0` prevents overwriting an existing record. Stop if either write fails.

   {{< command label="apply" title="Create two test records in the dedicated mount" >}}
   bao kv put -cas=0 payments-check/allowed marker=before-backup &&
     bao kv put -cas=0 payments-check/unrelated marker=outside-policy
   {{< /command >}}

2. From a disposable client with `bao` and `jq` using the application identity, set `BAO_ADDR` to the intended HTTPS endpoint and
   `BAO_CACERT` to the trusted CA file. Use a fresh shell with no cached administrator login. Keep shell tracing
   disabled. Exchange the projected token without printing it.

   {{< command label="login" title="Sign in as the payments client" >}}
   BAO_TOKEN=$(bao write -field=token auth/jwt-operator/login role=payments-api jwt=- < /var/run/payments/jwt) &&
     test -n "$BAO_TOKEN" && export BAO_TOKEN
   {{< /command >}}

   Stop on a login error or an empty result. Check the ServiceAccount subject, issuer and audience.

3. Read the allowed record with the same client. Expect `before-backup`.

   {{< command label="verify" title="Read the synthetic marker" >}}
   bao read -format=json payments-check/data/allowed | jq -er '.data.data.marker'
   {{< /command >}}

4. Check the unrelated record without displaying its contents.

   {{< command label="verify" title="Check that the unrelated path is denied" >}}
   bao read payments-check/data/unrelated >/dev/null
   {{< /command >}}

   Expect HTTP 403. A missing record, connection failure or expired login does not demonstrate policy
   enforcement. If the read succeeds, stop and investigate the effective policies. Confirm that the audit
   destination records both requests under the application identity. Run `unset BAO_TOKEN` and close the shell.
   The issued token can remain valid until expiry.

For a [restore rehearsal](../../operate/restore/new-cluster/), take a verified backup before the administrator
updates the allowed marker. Check the original value on the isolated target and the later value on the source.
Use fresh logins for both checks. Remove the test access and data through your normal change process after the
rehearsal.

## Use the structured request fields

Each request has a unique `name`, an `operation`, and an OpenBao API `path`. Use at most 64 requests and keep each path
to 256 characters or fewer. Use paths without a leading slash. The renderer removes one optional leading slash from
requests that pass Kubernetes admission. The admission policy checks JWT mount and configuration paths as submitted.

| Field | Use it for |
| --- | --- |
| `authMethod` | Enable an auth mount through `sys/auth/*` |
| `policy` | Create or update an ACL policy through `sys/policies/*` |
| `secretEngine` | Enable a mount through `sys/mounts/*` |
| `auditDevice` | Represent an existing `sys/audit/*` request on a server that permits API audit creation |
| `data` | Send an object payload when no structured field exists |
| `dataFrom` | Supply top-level string fields from same-namespace Secret keys during first initialization |
| `headers` | Add request-specific HTTP headers as `map[string][]string` |
| `when` | Execute conditionally from a boolean or OpenBao profile value object |
| `allowFailure` | Continue initialization after an optional request fails |

Supported operations are `create`, `read`, `update`, `patch`, `delete`, and `list`.

{{< callout type="warning" title="Check for audit requests before first startup" >}}
OpenBao 2.7.4 rejects audit creation through the API by default. A required `sys/audit/*` request can
fail self-init and leave the first voter sealed. For a new cluster, move the device to `spec.audit`
and omit the request. Hardened rejects `unsafeAllowAPIAuditCreation`.

If initialization has started, preserve the volume and check which requests ran. Changing the request
list does not undo a partial initialization. Do not initialize the server again.
{{< /callout >}}

Use valid HCL identifiers, such as `default_role`, for top-level `data` keys. Nested object keys remain strings.
The operator rejects file-backed profile values in `data` and `when`. On OpenBao 2.6.0 or later, use `dataFrom`
to supply request data from Secrets. It does not supply conditions. On earlier versions, the operator has no
equivalent Secret-backed self-init input.

Use `allowFailure` only for genuinely optional state. An authentication, policy, audit, or recovery request that is
part of the access contract must fail the bootstrap when it cannot be applied.

### Check self-init before an operator upgrade

If the cluster used standard initialization, skip this checklist even if self-init is now enabled.
If that cluster still lacks `status.initialized: true`,
[recover the standard initialization result](#recover-interrupted-standard-initialization).

Review bootstrap requests for the following inputs before upgrading:

- Empty paths, including a lone slash, or paths with more than one leading slash.
- Slash-prefixed requests to structured endpoints that omit the corresponding structured field, even when the request
  has no payload.
- File-backed values in `data` or `when`, or invalid top-level data keys.
- File audit paths outside the configured audit mount or with surrounding whitespace. The destinations `stdout` and
  `discard` do not need a path under the mount.

The renderer checks request paths even when `when` would skip the request.

If OpenBao has finished self-init, leave the requests in place. Verify the resulting settings and wait for the
current operator to record completion.
If a ConfigMap or request error blocks recovery,
[resolve the bootstrap configuration error](#resolve-bootstrap-configuration-errors).

If self-init is in progress, let it finish before upgrading. Pending status alone cannot tell you whether
any requests ran. If the outcome is uncertain, defer the upgrade and have a cluster administrator check
the resulting state. Do not replay the requests.

#### Correct pending requests

The first voter Pod's `bao-config-init` container reads the `<cluster-name>-config-init` ConfigMap and writes
`/etc/bao/rendered-config/config.hcl` to a separate volume. Changing only the request content can update the
ConfigMap without replacing the Pod. An existing Pod can still start OpenBao with the earlier file.

Kubernetes can start OpenBao as soon as the init container finishes, even if you
[pause reconciliation](../../operate/maintenance/#pause-reconciliation-for-a-bounded-repair).
When the workload reconciler reads `spec.paused: true`, it skips the ConfigMap update.
A reconciliation that read the cluster before the pause can still publish the correction.

Use this procedure on the current operator only if your cluster administrator can let `bao-config-init`
finish while preventing OpenBao from starting. If you lose that control or cannot verify the correction,
stop the procedure. Defer the upgrade and have the administrator check which requests ran.

1. Have the administrator block OpenBao startup on the first voter and any replacement Pod.
   Keep the block in place while `bao-config-init` runs and you verify the rendered file.
2. Confirm that initialization has not started. If it might have started, stop here. Leave the requests
   unchanged and defer the upgrade.
3. If the first voter Pod exists, record its UID and check whether `bao-config-init` has finished.
4. Correct `spec.selfInit.requests` on the `OpenBaoCluster`. Use canonical paths and the structured fields for their
   endpoints. You cannot add `dataFrom` mappings to an existing cluster.
5. Verify that the operator published the correction in the ConfigMap's `config.hcl` entry. Check the changed
   request itself. A new ConfigMap resource version can also reflect an unrelated change.
6. Wait for `bao-config-init` to finish successfully on the first voter. Check the correction in that Pod's
   rendered file. For example, verify a changed, non-sensitive setting. Keep the full configuration out of
   logs and support tickets.
7. If the file contains the old requests, arrange a controlled Pod replacement with the administrator.
   Restarting only the OpenBao container can reuse the same file. A template change alone does not prove that
   Kubernetes replaced the Pod. Confirm that the Pod UID changed and repeat the file check. A new Pod UID alone
   cannot confirm which input the init container read.
8. Release the block only for the Pod whose file you verified. If the Pod changes or `bao-config-init`
   runs again before startup, verify the new file before allowing OpenBao to start.
9. Confirm that the first voter is initialized and unsealed and that the required settings took effect. Wait for
   both `status.initialized: true` and `status.selfInitialized: true` before upgrading. Neither field identifies
   which copy the voter used.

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

Review [operator authentication](../operator-authentication/) and
[operator authorization](../operator-authorization/) before replacing any generated role.

### Recover from an OIDC discovery denial

If discovery reports HTTP 401 or 403, check `status.workload.lastError.message` for the failed request. Before the
first voter StatefulSet exists, the operator schedules another lookup after five seconds. An unchanged denial keeps
its original timestamp.

An interruption can leave a self-init ConfigMap without a voter StatefulSet. The operator also retries in this
case if it can verify that the pending requests belong to this cluster. Leave the ConfigMap and its ownership
metadata intact. While discovery fails, the operator keeps those requests unchanged and waits to create the voter.

If another key source succeeds, bootstrap can proceed. If a public key request returns HTTP 403 and the Kubernetes
API fallback returns HTTP 404, the operator reports the public denial and retries. A denial from an optional issuer
metadata lookup alone does not trigger this retry.

- For HTTP 401, check authentication at the named endpoint.
- For HTTP 403 from the Kubernetes API, check the operator ServiceAccount's permission to read the indicated
  issuer or JSON Web Key Set (JWKS) endpoint. This check also applies to the Kubernetes API fallback.
- For HTTP 403 from a public JWKS publisher, check the publisher's access policy. This includes a public key
  lookup after issuer rediscovery. Kubernetes RBAC grants do not control that request.

After you restore access, wait for the next lookup. You do not need to edit the `OpenBaoCluster` to trigger it.
Check that the operator creates the voter StatefulSet and that initialization completes. If the endpoint returns
invalid content, correct the discovery document or key set before reconciling again.

If the voter StatefulSet already exists, the operator can still check whether the first voter completed the
published requests. A discovery outage alone does not establish completion. Leave the voter and its requests in
place while you restore access.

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

1. Check the initialization status. Replace `<namespace>` and `<name>` with the cluster's namespace and name.

   {{< command label="verify" title="Check initialization status" >}}
   kubectl -n <namespace> get openbaocluster <name> \
     -o jsonpath='{"initialized="}{.status.initialized}{"\nselfInitialized="}{.status.selfInitialized}{"\n"}'
   {{< /command >}}

   Wait for `initialized=true`. Only clusters that used self-init also require `selfInitialized=true`.
   After standard initialization, `selfInitialized` can be empty.

2. Inspect `UserAccessBootstrap`, `ProductionReady`, and the other status conditions.

   {{< command label="inspect" title="Inspect bootstrap conditions" >}}
   kubectl -n <namespace> get openbaocluster <name> \
     -o jsonpath='{range .status.conditions[*]}{.type}={.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
   {{< /command >}}

3. Sign in through the human authentication method with a non-bootstrap identity.
4. Read one allowed path and confirm one disallowed path is denied.
5. If operator OIDC is enabled, run a lifecycle authentication check before depending on backups or upgrades.
6. Complete and record the recovery-share custody test.

`status.selfInitialized: true` means the operator observed an initialized and unsealed cluster. The user-access
condition is a best-effort recognition signal. Neither one performs a real human login or authorization test.

Continue with [unseal](../unseal/).
