---
title: Operate OpenBao
description: Back up, upgrade, maintain, troubleshoot, recover, and restore an OpenBao cluster.
weight: 3
hideChildren: true
verifiedBy:
  - api/v1alpha1/openbaocluster_operations_types.go
  - api/v1alpha1/openbaocluster_status_types.go
  - api/v1alpha1/openbaorestore_types.go
  - internal/controller/openbaocluster
  - internal/service/backup
  - internal/service/restore
  - internal/service/upgrade
---

## Incidents and recovery

| Goal | Start here |
| --- | --- |
| Find the cause of a degraded service | [Troubleshoot a cluster](troubleshoot/) |
| Investigate an interrupted rollout | [Check a held upgrade](upgrades/#recover-a-held-rolling-failure) |
| Repair leadership or quorum | [Recover from no leader](recover-no-leader/) |
| Repair a sealed cluster | [Recover a sealed cluster](recover-sealed/) |
| Resolve an unfinished rollback before upgrading the operator | [Resolve a legacy BlueGreen rollback](recover-failed-rollback/) |
| Finish a restore that ended `Unknown` | [Recover an uncertain restore](restore/recover-uncertain/) |

## Start every incident with status

Use the workload namespace for `<namespace>` and the cluster name for `<name>`. Confirm the Kubernetes context
before you collect evidence. Keep credentials and sensitive event details out of incident reports.

{{< command label="inspect" title="Collect the first cluster signals" >}}
kubectl -n <namespace> get openbaocluster <name> -o yaml
kubectl -n <namespace> get pods,pvc,services
kubectl -n <namespace> get events --sort-by=.lastTimestamp
{{< /command >}}

Use the condition `reason` and `message`, not only `status.phase`. See [Status and events](../reference/status-and-events/)
for the observable contract.

{{< callout type="warning" title="Choose repair before restore" >}}
Restore overwrites the target OpenBao Raft state. Use a symptom-specific recovery procedure first when the live
cluster can still be repaired safely.
{{< /callout >}}

## Choose a task

Start with [Review production readiness](production-readiness/) before a cluster serves production traffic.

### Routine operations

| Goal | Start here |
| --- | --- |
| Create and retain Raft snapshots | [Back up a cluster](backups/) |
| Reintroduce state from a snapshot | [Restore a snapshot](restore/) |
| Change the OpenBao version | [Upgrade a cluster](upgrades/) |
| Check an existing installation before the redesign | [Assess upgrade readiness](upgrade-assessment/) |
| Change the operator version | [Upgrade the operator](upgrade-operator/) |
| Drain, scale, restart, or pause a cluster | [Run planned maintenance](maintenance/) |
| Repair approved built-in policies | [Reconcile operator policies](operator-policies/) |
| Delete a cluster intentionally | [Decommission a cluster](decommission/) |

### Migrations

| Goal | Start here |
| --- | --- |
| Move a 0.6 installation to 0.7 before this release | [Migrate to the kubebao.org API group](api-group-migration/) |
| Replace the shared controller credential on an existing cluster | [Migrate controller JWT authentication](controller-jwt-migration/) |
| Use dynamic signing keys after self-init | [Migrate operator JWT verification to dynamic JWKS](operator-jwks-migration/) |
| Prepare seal and application plugins for OpenBao 2.7 | [Upgrade OpenBao to 2.7](openbao-270/) |
