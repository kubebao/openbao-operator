---
title: Prepare for production operations
description: Establish access, backup, restore, monitoring, and safe upgrade procedures after creating the first cluster.
weight: 5
verifiedBy:
  - api/v1alpha1/openbaocluster_operations_types.go
  - api/v1alpha1/openbaorestore_types.go
  - api/v1alpha1/openbaocluster_status_types.go
  - internal/service/upgrade/rolling/voters.go
  - internal/service/workload/replacement.go
  - internal/service/workload/handoff.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - internal/service/upgrade/version.go
---

A running cluster proves the installation path. Complete these controls before teams depend on it as a production
service.

## Complete the production baseline

| Area | Required outcome |
| --- | --- |
| Security | A complete `Hardened` profile, external trust, non-static unseal, and reviewed delegated authority |
| Access | Tested operator lifecycle authentication and at least one tested human login |
| Durability | Explicit storage, retention, deletion, and failure-domain decisions |
| Recovery | Scheduled snapshots and a successful restore rehearsal |
| Exposure | Reviewed TLS, service, DNS, ingress or Gateway API, and NetworkPolicy boundary |
| Observability | Alerts for status conditions, sealing, leadership, storage, Jobs, and reconciliation failures |
| Change | A rehearsed rolling upgrade with backup, recovery, and post-change checks |
| Ownership | Named responders for Kubernetes, OpenBao administration, unseal, backup storage, and external dependencies |

Use the [configuration guide](../../configure/) to replace evaluation defaults. Use the
[security guide](../../security/) to review authority and trust boundaries.

## Test access before removing bootstrap options

- Confirm the controller can authenticate through its projected JWT and perform its maintenance calls.
- Test the human authentication method, role, policy, and network path with a real non-root identity.
- Confirm backup and restore Jobs use their own ServiceAccounts and policies.
- Store no root token or unseal material in tickets, shell history, logs, or unencrypted support bundles.

`ProductionReady=True` is not proof of a usable human login. The user-access condition is a heuristic, not an
end-to-end authentication test.

## Prove backup and restore

Configure the backup target, credentials or workload identity, schedule, retention, and required egress. Then verify:

1. The backup Job authenticates to OpenBao and reads a Raft snapshot.
2. The Job writes the expected object with the intended encryption and retention.
3. Monitoring records both success and failure.
4. A separate restore rehearsal reconstructs a cluster and verifies data, leadership, sealing, and client access.

A successful snapshot is not a completed recovery control until restore has been exercised.

## Establish the service boundary

Choose the external access mechanism together with its TLS mode, DNS owner, source restrictions, and failure behavior.
Review which controller owns each generated Service, Ingress, TLSRoute, certificate, and NetworkPolicy. Temporary
evaluation exposure must not become the production boundary by accident.

## Plan upgrades

Rehearse the [rolling upgrade](../../operate/upgrades/) with the production topology and integrations.
Test client behavior during a leader change and recovery from an interrupted rollout.

- Check the operator, Kubernetes, and OpenBao versions in the [compatibility matrix](../../reference/compatibility/).
  The operator blocks upgrades from OpenBao versions before 2.6 to 2.6 or newer.
- Check that the controller's OpenBao policy allows it to
  [transfer leadership](../../configure/operator-authorization/#authorize-rolling-upgrades).
- Take a snapshot and test the restore procedure. A failed rollout can require a retry or recovery from a snapshot.
- Verify the target version, voter readiness, Raft membership, and client access after the upgrade.

If an existing installation uses `BlueGreen`, keep the compatible operator in place until you
[verify the switch to RollingUpdate](../../operate/upgrade-operator/#switch-to-rollingupdate-before-upgrading).

## Monitor the operating contract

Alert on `Available`, `Degraded`, `ProductionReady`, TLS, storage, sealing, leadership, backup, restore, upgrade, and
operation-lock signals that apply to the cluster. Pair every alert with an owner, diagnostic entry point, and safe exit
condition.

Continue in the [operations guide](../../operate/) for routine changes, incidents, and recovery.
