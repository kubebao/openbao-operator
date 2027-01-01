# Operate OpenBao

OpenBao Operator 0.6.x · Previous stable · 0.6.3 · Page revision 483de2b6a3038bd282009dfec3728b60fd977713

Documentation for the 0.6 minor line through OpenBao Operator 0.6.3.

[Canonical page](https://docs.kubebao.org/0.6.x/docs/operate/) · [Manual index](https://docs.kubebao.org/0.6.x/docs/llms.txt)

Back up, upgrade, maintain, troubleshoot, recover, and restore an OpenBao cluster.

Prepare routine operations before you need an incident response. A supportable cluster has a proven snapshot and
restore path, an upgrade policy, monitored conditions, and named owners for maintenance and recovery.

## Choose a task

| Goal | Start here |
| --- | --- |
| Establish the production operating baseline | [Review production readiness](https://docs.kubebao.org/0.6.x/docs/operate/production-readiness/) |
| Create and retain Raft snapshots | [Back up a cluster](https://docs.kubebao.org/0.6.x/docs/operate/backups/) |
| Change the OpenBao version | [Upgrade a cluster](https://docs.kubebao.org/0.6.x/docs/operate/upgrades/) |
| Repair approved built-in policies | [Reconcile operator policies](https://docs.kubebao.org/0.6.x/docs/operate/operator-policies/) |
| Drain, scale, restart, or pause a cluster | [Run planned maintenance](https://docs.kubebao.org/0.6.x/docs/operate/maintenance/) |
| Find the cause of a degraded service | [Troubleshoot a cluster](https://docs.kubebao.org/0.6.x/docs/operate/troubleshoot/) |
| Delete a cluster intentionally | [Decommission a cluster](https://docs.kubebao.org/0.6.x/docs/operate/decommission/) |
| Repair a sealed cluster | [Recover a sealed cluster](https://docs.kubebao.org/0.6.x/docs/operate/recover-sealed/) |
| Repair leadership or quorum | [Recover from no leader](https://docs.kubebao.org/0.6.x/docs/operate/recover-no-leader/) |
| Continue after a failed blue-green rollback | [Recover a failed rollback](https://docs.kubebao.org/0.6.x/docs/operate/recover-failed-rollback/) |
| Reintroduce state from a snapshot | [Restore a snapshot](https://docs.kubebao.org/0.6.x/docs/operate/restore/) |

## Start every incident with status

Status is the operator's latest observation. Events show how it got there. Inspect both before changing the cluster.

**inspect** · Collect the first cluster signals

```bash
kubectl -n <namespace> get openbaocluster <name> -o yaml
kubectl -n <namespace> get pods,pvc,services
kubectl -n <namespace> get events --sort-by=.lastTimestamp
```


Use the condition `reason` and `message`, not only `status.phase`. See [Status and events](https://docs.kubebao.org/0.6.x/docs/reference/status-and-events/)
for the observable contract.

> **WARNING · Choose repair before restore**
>
> Restore overwrites the target OpenBao Raft state. Use a symptom-specific recovery procedure first when the live
> cluster can still be repaired safely.
