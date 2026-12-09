---
title: Migrate operator JWT verification to dynamic JWKS
description: Test and switch the operator JWT mount from static keys to an HTTPS key endpoint after self-init.
weight: 22
verifiedBy:
  - internal/adapter/config/selfinit_gohcl.go
  - test/integration/controller_jwt_dynamic_jwks_test.go
---

Use this procedure on an initialized OpenBao cluster whose `jwt-operator` auth mount verifies Kubernetes JWTs
with static public keys. Dynamic verification lets OpenBao fetch public signing keys from a JSON Web Key Set (JWKS)
endpoint as keys rotate. It adds a network dependency for logins that need to fetch keys. This procedure does not
rerun self-init, change the cluster's controller JWT mode, or grant the controller permission to modify auth mounts.

OpenBao accepts only one verification source per JWT mount. Test a second mount first, then update the existing
mount in place so the operator and its Jobs keep using the same login path and roles. See the
[OpenBao JWT configuration API](https://openbao.org/docs/api/auth/jwt/#configure).

## Prepare the change

1. Migrate one cluster at a time. Finish active backup, restore, and upgrade Jobs before the cutover. Establish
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
5. In staging, rehearse signing-key rotation and a change of active OpenBao Pod. Verify that a fresh JWT signed
   with the new key works without rewriting the mount. Rehearse restoring static verification while the JWKS
   endpoint is unavailable.

## Switch the live mount

Write the candidate configuration to the existing mount using your independent administrator session. Do not
disable or remount `jwt-operator` and do not rewrite its roles.

~~~sh
bao write auth/jwt-operator/config - < jwt-dynamic.json
bao read auth/jwt-operator/config
~~~

Confirm the live mount reports the approved `jwks_url`. Verify fresh login and expected access for the controller
and each configured backup, restore, and upgrade JWT role that uses this mount. Test the authentication transports
your installation uses. An existing OpenBao session can still work when new logins fail. Do not count it as a
successful check. If a check fails, roll back before resuming scheduled Jobs.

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
chosen key source alongside the [restore authentication procedure](../restore/authentication/).
