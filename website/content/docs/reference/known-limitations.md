---
title: Known limitations
description: Current unsupported paths, incomplete contracts, and operational boundaries in the pre-GA release line.
weight: 5
verifiedBy:
  - internal/port/workload/upgrade_compatibility.go
  - internal/service/workload/handoff.go
  - api/v1alpha1
  - config/crd/bases
  - internal/app/openbaocluster/deletionops
  - internal/app/openbaocluster/statusops/production_ready.go
  - internal/service/upgrade
  - internal/service/workload/statefulset_builder_containers.go
---

Review these limits before you design an upgrade, recovery, storage, or lifecycle workflow.

| Area | Current limit | Required response |
| --- | --- | --- |
| CRD versioning | Every CRD serves and stores only `kubebao.org/v1alpha1`; there is no conversion webhook | Review every minor release for API migrations |
| Cluster adoption | The operator does not import an arbitrary unmanaged OpenBao cluster | Create an operator-managed cluster and use backup and restore to move data |
| Operator and workload downgrade | Routine downgrades are unsupported; OpenBao version downgrades are blocked | Prefer a forward fix or follow a rehearsed recovery plan |
| External backup deletion | `DeleteAll` removes operator-owned PVCs but does not delete snapshots from object storage | Delete external backups explicitly during decommissioning |
| etcd encryption | The operator cannot prove that the Kubernetes API server encrypts Secret data at rest | Verify etcd encryption with the cluster platform owner |
| Helm CRD lifecycle | Helm does not upgrade or delete installed CRDs automatically | Apply the target release's `crds.yaml` before the chart upgrade |
| Audit file storage | Shipping records does not free space on the audit PVC. The operator does not rotate or remove individual audit files. | [Plan audit file capacity and monitor free space](../../configure/storage/#plan-audit-file-capacity) |
| Operator upgrade from BlueGreen | The current operator accepts only `RollingUpdate` and cannot finish a legacy upgrade or rollback | [Switch and verify on a compatible operator](../../operate/upgrade-operator/#switch-to-rollingupdate-before-upgrading) before updating the operator |
| OpenBao 2.6 crossing | Pre-2.6 voters cannot forward requests to a 2.6 or newer leader, so the operator rejects rolling upgrades across this boundary | Keep the current server version until a compatible upgrade path is qualified. See [Check version compatibility](../../operate/upgrades/#check-version-compatibility) |

{{< callout type="warning" title="DeleteAll is not an object-storage eraser" >}}
Inventory the backup prefix before deleting a cluster. Snapshot objects can outlive the Kubernetes resource and its
PVCs, even when `spec.deletionPolicy` is `DeleteAll`.
{{< /callout >}}
