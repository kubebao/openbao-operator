# Known limitations

OpenBao Operator 0.6.x · Previous stable · 0.6.3 · Page revision 8b70b98ca262d476a1cc914128e72b702e1f470d

Documentation for the 0.6 minor line through OpenBao Operator 0.6.3.

[Canonical page](https://docs.kubebao.org/0.6.x/docs/reference/known-limitations/) · [Manual index](https://docs.kubebao.org/0.6.x/docs/llms.txt)

Current unsupported paths, incomplete contracts, and operational boundaries in the pre-GA release line.

Review these limits before you design an upgrade, recovery, storage, or lifecycle workflow.

| Area | Current limit | Required response |
| --- | --- | --- |
| CRD versioning | Every CRD serves and stores only `openbao.org/v1alpha1`; there is no conversion webhook | Review every minor release for API migrations |
| Cluster adoption | The operator does not import an arbitrary unmanaged OpenBao cluster | Create an operator-managed cluster and use backup and restore to move data |
| Operator and workload downgrade | Routine downgrades are unsupported; OpenBao version downgrades are blocked | Prefer a forward fix or follow a rehearsed recovery plan |
| External backup deletion | `DeleteAll` removes operator-owned PVCs but does not delete snapshots from object storage | Delete external backups explicitly during decommissioning |
| etcd encryption | The operator cannot prove that the Kubernetes API server encrypts Secret data at rest | Verify etcd encryption with the cluster platform owner |
| Helm CRD lifecycle | Helm does not upgrade or delete installed CRDs automatically | Apply the target release's `crds.yaml` before the chart upgrade |
| Audit file storage | Shipping records does not free space on the audit PVC. The operator does not rotate or remove individual audit files. | [Plan audit file capacity and monitor free space](https://docs.kubebao.org/0.6.x/docs/configure/storage/#plan-audit-file-capacity) |
| OpenBao 2.6 BlueGreen transition | Pre-2.6 and 2.6-or-newer peers cannot use the mixed-version Autopilot path | Switch an idle, healthy cluster to `RollingUpdate`, wait for acceptance, then upgrade |

## Switch the 2.6 upgrade strategy

Use this exception only while the cluster is healthy and no upgrade, backup, or restore owns the operation lock.

```bash
kubectl -n <namespace> patch openbaocluster <name> \
  --type merge \
  -p '{"spec":{"upgrade":{"strategy":"RollingUpdate"}}}'

kubectl -n <namespace> get openbaocluster <name> \
  -o jsonpath='{.status.acceptedUpgradeStrategy}{"\n"}'
```

Continue only after the command prints `RollingUpdate`. Fresh OpenBao 2.6 clusters and the validated rolling path do
not require this transition.

> **WARNING · DeleteAll is not an object-storage eraser**
>
> Inventory the backup prefix before deleting a cluster. Snapshot objects can outlive the Kubernetes resource and its
> PVCs, even when `spec.deletionPolicy` is `DeleteAll`.
