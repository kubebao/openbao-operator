# Operate OpenBao

OpenBao Operator 0.7.x · Stable · 0.7.1 · Source 53872f1cc402ca9e7753554ee75dcf81cd28b520

[Canonical page](https://docs.kubebao.org/docs/operate/) · [Manual index](https://docs.kubebao.org/docs/llms.txt)

Back up, upgrade, maintain, troubleshoot, recover, and restore an OpenBao cluster.

Prepare routine operations before you need an incident response. A supportable cluster has a proven snapshot and
restore path, an upgrade policy, monitored conditions, and named owners for maintenance and recovery.

## Choose a task

Start with [Review production readiness](https://docs.kubebao.org/docs/operate/production-readiness/) before a cluster serves production traffic.

### Routine operations

| Goal | Start here |
| --- | --- |
| Create and retain Raft snapshots | [Back up a cluster](https://docs.kubebao.org/docs/operate/backups/) |
| Reintroduce state from a snapshot | [Restore a snapshot](https://docs.kubebao.org/docs/operate/restore/) |
| Change the OpenBao version | [Upgrade a cluster](https://docs.kubebao.org/docs/operate/upgrades/) |
| Change the operator version | [Upgrade the operator](https://docs.kubebao.org/docs/operate/upgrade-operator/) |
| Drain, scale, restart, or pause a cluster | [Run planned maintenance](https://docs.kubebao.org/docs/operate/maintenance/) |
| Repair approved built-in policies | [Reconcile operator policies](https://docs.kubebao.org/docs/operate/operator-policies/) |
| Delete a cluster intentionally | [Decommission a cluster](https://docs.kubebao.org/docs/operate/decommission/) |

### Migrations

| Goal | Start here |
| --- | --- |
| Move a 0.6 installation to the kubebao.org API group | [Migrate to the kubebao.org API group](https://docs.kubebao.org/docs/operate/api-group-migration/) |
| Replace the shared controller credential on an existing cluster | [Migrate controller JWT authentication](https://docs.kubebao.org/docs/operate/controller-jwt-migration/) |
| Rotate signing keys after self-init | [Migrate operator JWT verification to dynamic JWKS](https://docs.kubebao.org/docs/operate/operator-jwks-migration/) |
| Prepare seal and application plugins for OpenBao 2.7 | [Upgrade OpenBao to 2.7](https://docs.kubebao.org/docs/operate/openbao-270/) |

### Incidents and recovery

| Goal | Start here |
| --- | --- |
| Find the cause of a degraded service | [Troubleshoot a cluster](https://docs.kubebao.org/docs/operate/troubleshoot/) |
| Repair leadership or quorum | [Recover from no leader](https://docs.kubebao.org/docs/operate/recover-no-leader/) |
| Repair a sealed cluster | [Recover a sealed cluster](https://docs.kubebao.org/docs/operate/recover-sealed/) |
| Continue after a failed blue-green rollback | [Recover a failed rollback](https://docs.kubebao.org/docs/operate/recover-failed-rollback/) |
| Finish a restore that ended `Unknown` | [Recover an uncertain restore](https://docs.kubebao.org/docs/operate/restore/recover-uncertain/) |

## Start every incident with status

Status is the operator's latest observation. Events show how it got there. Inspect both before changing the cluster.

**inspect** · Collect the first cluster signals

```bash
kubectl -n <namespace> get openbaocluster <name> -o yaml
kubectl -n <namespace> get pods,pvc,services
kubectl -n <namespace> get events --sort-by=.lastTimestamp
```


Use the condition `reason` and `message`, not only `status.phase`. See [Status and events](https://docs.kubebao.org/docs/reference/status-and-events/)
for the observable contract.

> **WARNING · Choose repair before restore**
>
> Restore overwrites the target OpenBao Raft state. Use a symptom-specific recovery procedure first when the live
> cluster can still be repaired safely.
