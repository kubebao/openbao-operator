# Operate OpenBao

OpenBao Operator Next · Unreleased · Page revision c53c24c9138a88e708d573ad0495200f94fc8871

Tracks unreleased behavior on main. Do not use it as a stable production contract.

[Canonical page](https://docs.kubebao.org/next/docs/operate/) · [Manual index](https://docs.kubebao.org/next/docs/llms.txt)

Back up, upgrade, maintain, troubleshoot, recover, and restore an OpenBao cluster.

## Incidents and recovery

| Goal | Start here |
| --- | --- |
| Find the cause of a degraded service | [Troubleshoot a cluster](https://docs.kubebao.org/next/docs/operate/troubleshoot/) |
| Investigate an interrupted rollout | [Check a held upgrade](https://docs.kubebao.org/next/docs/operate/upgrades/#recover-a-held-rolling-failure) |
| Repair leadership or quorum | [Recover from no leader](https://docs.kubebao.org/next/docs/operate/recover-no-leader/) |
| Repair a sealed cluster | [Recover a sealed cluster](https://docs.kubebao.org/next/docs/operate/recover-sealed/) |
| Resolve an unfinished rollback before upgrading the operator | [Resolve a legacy BlueGreen rollback](https://docs.kubebao.org/next/docs/operate/recover-failed-rollback/) |
| Finish a restore that ended `Unknown` | [Recover an uncertain restore](https://docs.kubebao.org/next/docs/operate/restore/recover-uncertain/) |

## Start every incident with status

Use the workload namespace for `<namespace>` and the cluster name for `<name>`. Confirm the Kubernetes context
before you collect evidence. Keep credentials and sensitive event details out of incident reports.

**inspect** · Collect the first cluster signals

```bash
kubectl -n <namespace> get openbaocluster <name> -o yaml
kubectl -n <namespace> get pods,pvc,services
kubectl -n <namespace> get events --sort-by=.lastTimestamp
```


Use the condition `reason` and `message`, not only `status.phase`. See [Status and events](https://docs.kubebao.org/next/docs/reference/status-and-events/)
for the observable contract.

> **WARNING · Choose repair before restore**
>
> Restore overwrites the target OpenBao Raft state. Use a symptom-specific recovery procedure first when the live
> cluster can still be repaired safely.


## Choose a task

Start with [Review production readiness](https://docs.kubebao.org/next/docs/operate/production-readiness/) before a cluster serves production traffic.

### Routine operations

| Goal | Start here |
| --- | --- |
| Create and retain Raft snapshots | [Back up a cluster](https://docs.kubebao.org/next/docs/operate/backups/) |
| Reintroduce state from a snapshot | [Restore a snapshot](https://docs.kubebao.org/next/docs/operate/restore/) |
| Change the OpenBao version | [Upgrade a cluster](https://docs.kubebao.org/next/docs/operate/upgrades/) |
| Check an existing installation before the redesign | [Assess upgrade readiness](https://docs.kubebao.org/next/docs/operate/upgrade-assessment/) |
| Change the operator version | [Upgrade the operator](https://docs.kubebao.org/next/docs/operate/upgrade-operator/) |
| Drain, scale, restart, or pause a cluster | [Run planned maintenance](https://docs.kubebao.org/next/docs/operate/maintenance/) |
| Repair approved built-in policies | [Reconcile operator policies](https://docs.kubebao.org/next/docs/operate/operator-policies/) |
| Delete a cluster intentionally | [Decommission a cluster](https://docs.kubebao.org/next/docs/operate/decommission/) |

### Migrations

| Goal | Start here |
| --- | --- |
| Move a 0.6 installation to 0.7 before this release | [Migrate to the kubebao.org API group](https://docs.kubebao.org/next/docs/operate/api-group-migration/) |
| Replace the shared controller credential on an existing cluster | [Migrate controller JWT authentication](https://docs.kubebao.org/next/docs/operate/controller-jwt-migration/) |
| Use dynamic signing keys after self-init | [Migrate operator JWT verification to dynamic JWKS](https://docs.kubebao.org/next/docs/operate/operator-jwks-migration/) |
| Prepare seal and application plugins for OpenBao 2.7 | [Upgrade OpenBao to 2.7](https://docs.kubebao.org/next/docs/operate/openbao-270/) |
