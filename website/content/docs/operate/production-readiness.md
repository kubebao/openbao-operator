---
title: Review production readiness
description: Establish the security, durability, observability, and recovery controls required before serving production traffic.
weight: 1
verifiedBy:
  - api/v1alpha1/openbaocluster_types.go
  - api/v1alpha1/openbaocluster_status_types.go
  - internal/app/openbaocluster/statusops/condition_builders.go
  - internal/app/openbaocluster/statusops/production_ready.go
  - internal/app/openbaocluster/statusops/production_ready_test.go
  - internal/platform/admission/check.go
  - internal/service/workload/pdb.go
---

Keep traffic off the new cluster until you can show that the requested configuration is running, a real
client can use it and the team can recover it. Use [the deployment plan](../../get-started/prepare-day-2/)
if you still need to choose identities, placement or trust roots.

## Check the production conditions {#meet-the-operator-known-gate}

For a Hardened cluster, `ProductionReady=True` means the controller's checks passed. They cover admission
guardrails and the configured security controls. Depending on the deployment, these include a non-static
seal and its identity, any required KMS plugin, External or ACME TLS, shared certificate storage, self-init,
network policy, audit storage and workload security. Check cloud permissions and client access separately.

Replace `<namespace>` and `<name>` with the workload namespace and cluster name. Use `kubectl` and `jq`
to compare the resource you submitted with the controller's observations.

{{< command label="inspect" title="Compare generations, conditions and voter counts" >}}
kubectl config current-context
kubectl -n <namespace> get openbaocluster <name> -o json | jq '{
  uid: .metadata.uid, requested: .metadata.generation, observed: .status.observedGeneration,
  version: .spec.version, installed: .status.currentVersion, desired: .spec.replicas, voters: .status.voters,
  lock: .status.operationLock, conditions: [.status.conditions[]? |
    select(.type | IN("Available","Degraded","ProductionReady","VoterTemplateCurrent","VoterStorageReady"))]
}'
{{< /command >}}

1. Confirm the context and cluster UID. Require `status.observedGeneration` and the `observedGeneration`
   of each condition to match `metadata.generation`. Wait if any observation is missing or stale.
2. Require `Available=True`, `Degraded=False`, `ProductionReady=True`, `VoterTemplateCurrent=True` and
   `VoterStorageReady=True`. If a check fails, use its [reason and message](../troubleshoot/).
3. Compare `status.currentVersion` with `spec.version`. Check the [voter counts](../../reference/status-and-events/#active-voters)
   against `spec.replicas`. Resolve any active operation before you take a baseline.

For file auditing, [verify a write on the active voter](../../configure/storage/#check-audit-writes-before-first-startup).
With `auditFileStorage` configured, `ProductionReady=True` requires all requested voters to be Ready
and `Degraded=False`. A bound claim alone cannot confirm write access. If a voter fails to start,
check the OpenBao container logs for the audit directory check. If a record is missing, check the
file permissions and log delivery before routing traffic.

## Capture a baseline

Check the running Pods and their persistent volume claims (PVCs). Verify the voter PodDisruptionBudget (PDB).

{{< command label="verify" title="Check placement, claims and disruption protection" >}}
kubectl -n <namespace> get pods -l openbao.org/cluster=<name> -o wide
kubectl -n <namespace> get pvc
kubectl -n <namespace> get pdb <name>-pdb -o yaml
{{< /command >}}

Use a separate authenticated `bao` session with verified TLS and permission to read the Raft configuration.
Target the same cluster. Keep credentials out of commands and evidence.

{{< command label="verify" title="Confirm leadership and membership" >}}
bao status
bao operator raft list-peers
{{< /command >}}

Confirm one leader and the expected voting peer IDs. Each voter must be Ready and unsealed with its own
bound claim. Check [read replicas](../../configure/read-replicas/#read-pool-status) separately. If the API
requests three voters but five still serve, [investigate the reduction](../maintenance/#investigate-a-pending-reduction).

## Prove the operating controls

{{< checklist title="Before production traffic" >}}
- Set an availability objective and alert on `Available`, `Degraded`, `OpenBaoSealed`, and `OpenBaoLeader`.
- Monitor storage capacity, PVC health, restart loops, reconciliation errors, certificate expiry, and unseal dependencies.
- Run a [scheduled backup](../backups/), verify the object and [restore it into an isolated target](../restore/).
  Compare the recovered data with a known record. Measure data loss and recovery time against your objectives.
- Record the backup identity, retention owner, recovery point objective, and recovery time objective.
- [Verify a fresh application login](../../configure/initialize/#verify-the-access-boundary), an allowed read,
  a denied read and delivery of the matching audit entries.
- [Test notification delivery](../../configure/monitor/#test-notification-delivery) and resolution with the on-call responder.
- Test the human authentication path and the emergency-access custody process without using a root token for routine work.
- Review the [compatibility matrix](../../reference/compatibility/). Rehearse a [rolling upgrade](../upgrades/),
  client retries during leader changes, and recovery from a verified snapshot.
- Confirm at least three voters across independent failure domains. Verify that every voter can reach the unseal provider.
- Verify that a node drain respects the managed PodDisruptionBudget.
{{< /checklist >}}

The service owner records the cluster UID, versions, voter IDs, test times, snapshot identity, restore duration
and alert recipients. Keep sensitive data and credentials out of that record. Repeat the affected checks after
an upgrade, maintenance window, restore or change of trust.
