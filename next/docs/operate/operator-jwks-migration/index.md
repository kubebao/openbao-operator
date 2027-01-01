# Migrate operator JWT verification to dynamic JWKS

OpenBao Operator Next · Unreleased · Page revision c53c24c9138a88e708d573ad0495200f94fc8871

Tracks unreleased behavior on main. Do not use it as a stable production contract.

[Canonical page](https://docs.kubebao.org/next/docs/operate/operator-jwks-migration/) · [Manual index](https://docs.kubebao.org/next/docs/llms.txt)

Test and switch the operator JWT mount from static keys to an HTTPS key endpoint after self-init.

Use this procedure on an initialized OpenBao cluster whose `jwt-operator` auth mount verifies Kubernetes JWTs
with static public keys. Dynamic verification lets OpenBao fetch public signing keys from a JSON Web Key Set (JWKS)
endpoint as keys rotate. It adds a network dependency for logins that need to fetch keys. This procedure does not
rerun self-init, change the cluster's controller JWT mode, or grant the controller permission to modify auth mounts.

OpenBao accepts only one verification source per JWT mount. Test a second mount first, then update the existing
mount in place so the operator and its Jobs keep using the same login path and roles. See the
[OpenBao JWT configuration API](https://openbao.org/docs/api/auth/jwt/#configure).

## Prepare the change

1. Migrate one cluster at a time. Finish active backup and restore Jobs and rolling upgrades before the cutover. Establish
   an OpenBao administrator session through a login path independent of `jwt-operator`. The session needs access to
   the live mount configuration and to enable, configure, and disable a temporary JWT mount. If another tool
   manages the mount, coordinate its writes so it does not overwrite the cutover.
2. Record the writable live mount configuration in a protected location. Inspect the active configuration and
   role names with the following commands. Use your configuration source of truth for the write payloads.
   The read response is not a write payload.

   ~~~sh
   bao read auth/jwt-operator/config
   bao list auth/jwt-operator/role
   ~~~

   Save `jwt-static.json` with the current `jwt_validation_pubkeys` and all other writable settings,
   including the exact issuer and algorithm list. Confirm a fresh controller JWT works with those keys. If the
   issuer rotates during the change, recheck the rollback keys against a newly issued token. Do not restore
   retired keys. If you cannot prepare a current, trusted static key set, postpone the cutover.
3. Identify the final HTTPS `jwks_uri` published for the Kubernetes issuer you already trust. Use an endpoint
   that serves public keys without Kubernetes credentials. Confirm that every OpenBao Pod that can become active
   can resolve and reach the endpoint under its egress policy. The TLS certificate must match the endpoint
   hostname and chain to a root trusted by OpenBao. Set `jwks_ca_pem` to the approved CA chain if it is not in the
   OpenBao workload's system trust store. Do not disable TLS validation or rely on controller connectivity.

   If you add the first `spec.network.egressRules` entry to a Development cluster, it removes the default
   HTTPS allowance for lifecycle Jobs. Add scoped rules for the storage and other destinations those Jobs already
   need as well as for the JWKS endpoint. Apply and verify egress changes before the cutover. See
   [Allow external dependencies](https://docs.kubebao.org/next/docs/configure/network/#allow-external-dependencies).

## Prove the candidate

1. Enable a temporary mount at an unused path.

   ~~~sh
   bao auth enable -path=jwt-jwks-canary jwt
   ~~~

2. Prepare `jwt-dynamic.json` as a complete write payload for the live mount. Keep the existing writable settings,
   including `bound_issuer` and `jwt_supported_algs`. Replace `jwt_validation_pubkeys` with the approved `jwks_url`
   and, if needed, `jwks_ca_pem`. Keep `skip_jwks_validation` false. Do not add an OIDC discovery URL or change role
   restrictions.
3. Use the same candidate payload on the temporary mount. Prepare `jwt-canary-role.json` with `role_type: jwt`,
   the controller role's user claim, subject, audience, and other bound claims, and a short token lifetime.
   Set `token_no_default_policy` to true and leave token policies empty. The issuer binding is set on the mount.

   ~~~sh
   bao write auth/jwt-jwks-canary/config - < jwt-dynamic.json
   bao write auth/jwt-jwks-canary/role/canary - < jwt-canary-role.json
   ~~~

4. Use a freshly issued JWT for the actual controller ServiceAccount and its expected audience to log in to the
   canary mount. A successful config write is not a login test. Verify that a JWT with an incorrect audience or
   subject is rejected. Handle test JWTs and returned OpenBao tokens as credentials. Do not print them, put them
   in command-line arguments, or retain them in logs. If a check fails, leave the live mount unchanged.
5. In staging, rehearse signing-key rotation and a change of active OpenBao Pod. Use the full key set the issuer
   plans to publish, including any mixed key types, on the OpenBao version you deploy. OpenBao must read the full
   set, even if your roles use only one signing algorithm. Keep static verification if the dynamic verifier cannot
   load it. See [key-set compatibility](https://docs.kubebao.org/next/docs/operate/restore/authentication/#rotate-static-jwt-signing-keys).
6. Verify that a fresh JWT signed with the replacement key works without rewriting the mount. After removing the
   old key from the endpoint, verify that every OpenBao endpoint that handles logins rejects a still-valid test JWT
   signed with that key. Removing the key from JWKS does not immediately clear OpenBao's cache. If fresh login still
   succeeds with the retired key, reapply the approved mount configuration and retest. Rehearse restoring static
   verification while the JWKS endpoint is unavailable.

## Switch the live mount

Choose a window that ends before the next backup can become due. Include time for verification and rollback.
Check `status.backup.nextScheduledBackup` and confirm that no backup is due, overdue, or queued by a manual
request. If necessary, [adjust the backup schedule](https://docs.kubebao.org/next/docs/operate/backups/#configure-an-s3-backup) before the window and
confirm the new deadline.

Immediately before writing the mount configuration, check that `status.operationLock` is unset and no lifecycle
Jobs are active. If either check fails, postpone the cutover until the work finishes.
[Pausing reconciliation](https://docs.kubebao.org/next/docs/operate/maintenance/#pause-reconciliation-for-a-bounded-repair) does not stop a reconcile
or Job that already started. Do not submit new lifecycle operations until fresh authentication passes.

Write the candidate configuration to the existing mount using your independent administrator session. Do not
disable or remount `jwt-operator` and do not rewrite its roles.

~~~sh
bao write auth/jwt-operator/config - < jwt-dynamic.json
bao read auth/jwt-operator/config
~~~

Confirm the live mount reports the approved `jwks_url`. Verify fresh login and expected access for the controller
and each configured backup and restore JWT role that uses this mount. A rolling upgrade uses the controller
for leadership transfer and the backup identity for the pre-upgrade snapshot. Test the authentication transports
your installation uses. An existing OpenBao session can still work when new logins fail. Do not count it as a
successful check. If a check fails, roll back before the next backup can start.

When verification passes, disable only the temporary mount. If you manage the live configuration through GitOps,
record the verified configuration there so reconciliation does not restore the former key source.

~~~sh
bao auth disable jwt-jwks-canary
~~~

## Roll back to static verification

Through the independent administrator session, apply the prepared full static config to the same live mount.
It must include public keys for the issuer's current signing keys and omit `jwks_url` and `jwks_ca_pem`. If the
saved keys no longer match, obtain current keys from a trusted copy or directly from the issuer before applying
the rollback. Do not restore an older cluster snapshot to change only the key source.

~~~sh
bao write auth/jwt-operator/config - < jwt-static.json
bao read auth/jwt-operator/config
~~~

Confirm the mount uses static keys. Repeat fresh controller and lifecycle Job authentication checks. The operator
does not automatically revert to previously fetched keys during a JWKS outage. For disaster recovery, record the
chosen key source alongside the [restore authentication procedure](https://docs.kubebao.org/next/docs/operate/restore/authentication/).
