---
title: Configure storage
description: Choose data and audit storage, expand PVCs safely, and understand the current workload-resource controls.
weight: 7
verifiedBy:
  - cmd/bao-wrapper/preflight.go
  - api/v1alpha1/openbaocluster_workload_types.go
  - api/v1alpha1/openbaocluster_configuration_types.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - internal/adapter/config/builder.go
  - internal/adapter/raft/autopilot.go
  - internal/app/openbaocluster/storage.go
  - internal/app/openbaocluster/storage_pvc.go
  - internal/app/openbaocluster/storage_resize_restart.go
  - internal/app/openbaocluster/statusops/storage_readiness.go
  - internal/app/openbaocluster/statusops/condition_builders.go
  - internal/service/workload/data_claims.go
  - internal/service/bootstrap/audit_file_storage.go
  - internal/port/openbao/audit_file_storage.go
  - internal/service/workload/statefulset_builder_probe_volumes.go
  - internal/service/workload/statefulset_builder_containers.go
  - internal/service/workload/statefulset_builder_spec.go
  - internal/service/workload/voter_rollout_health.go
---

Choose the voter StorageClass and initial capacity before creating the `OpenBaoCluster`. The storage class cannot be
changed afterward, and capacity can only grow.

## Configure voter storage

`spec.storage.size` is required. `storageClassName` is optional, but omitting it delegates the decision to the default
StorageClass at PVC creation time.

{{< command label="configure" title="Set the data storage contract" >}}
spec:
  storage:
    size: "50Gi"
    storageClassName: fast-encrypted
{{< /command >}}

The operator creates one `ReadWriteOnce` data PVC for each voter. Before creating the cluster, verify that the chosen
StorageClass provides the required IOPS, latency, topology, encryption, expansion, backup, and failure-domain behavior.

The user applying an explicit StorageClass must have the delegated `use` permission on that StorageClass. This prevents
a tenant from selecting platform storage without authorization.

{{< callout type="warning" title="StorageClass is immutable from cluster creation" >}}
Admission rejects changes to `spec.storage.storageClassName` after the `OpenBaoCluster` is created. Runtime reconciliation
also rejects any requested class that differs from existing PVCs. Moving data to another class requires an explicit
migration or restore procedure.
{{< /callout >}}

## Allow more time for database startup

Large Raft databases and storage with slow random reads can take longer to open than the default startup probe
budget. The kubelet restarts the container if its startup probe keeps failing. Database size alone does not predict
startup time; rehearse a cold start with representative storage and data.

To extend the budget, set `spec.probes.startup.failureThreshold`:

```yaml
spec:
  probes:
    startup:
      failureThreshold: 180
```

The startup probe runs every 5 seconds after an initial 10-second delay. The default threshold is 60, approximately
5 minutes. The example allows approximately 15 minutes. Supported thresholds range from 60 to 720; the maximum
allows approximately 1 hour. This setting applies to voters and read replicas. Readiness and liveness probes do
not change.

{{< callout type="warning" title="Changing the startup budget can restart Pods" >}}
This setting changes the Pod template. For an affected existing cluster, pause the cluster and wait for the pause
to be observed before upgrading the operator. Install the release's CRDs, set the longer startup budget while the
cluster remains paused, then resume reconciliation. The operator renders the longer budget before replacing Pods.
Schedule a maintenance window and verify quorum and client behavior during the rollout.
{{< /callout >}}

For a Pod already in a startup-probe restart loop, the StatefulSet can
[wait for that Pod to become Ready](https://kubernetes.io/docs/concepts/workloads/controllers/statefulset/#forced-rollback)
instead of replacing it. Confirm that the StatefulSet template contains the longer budget before recreating the
Pod through [authorized direct maintenance](../../operate/maintenance/#authorize-direct-maintenance-only-when-required).
Retain the Pod's PVC. With a healthy quorum, recreate one affected Pod at a time and wait for it to rejoin. If the
cluster has no leader, start with [Recover from no leader](../../operate/recover-no-leader/).

When the threshold exceeds 60, the rolling-upgrade readiness deadline is one shared bound measured from
`status.upgrade.startedAt`. Preparation, read-replica waits, and earlier Pod rollouts count toward this bound;
it does not reset for each Pod. The bound is `(10 minutes + (failureThreshold - 60) × 5 seconds) × server Pods`,
counting voters and read replicas. For a threshold of 180, this gives 20 minutes per counted server Pod: 80 minutes
for three voters and one read replica. Clusters using the default budget retain the shared 10-minute deadline.
A longer deadline does not allow the operator to advance past an unhealthy voter.

For a fresh restore or scheduled restore test, configure the same `probes` block in `clusterTemplate`. Fresh-target
bootstrap and restore-application deadlines also allow the extended startup budget. Configure the migration CLI's
`--timeout` to cover the complete sequential rollout when migrating a cluster with a longer budget.

## Understand PVC retention

The voter StatefulSet uses these retention policies:

- deleting the StatefulSet retains its data PVCs;
- scaling the StatefulSet down deletes PVCs for removed replicas.

Do not treat a replica reduction as a reversible scheduling change. Confirm Raft membership, backup state, and the data
retention consequence before scaling down.

## Expand data PVCs

Increase `spec.storage.size` only after confirming that the StorageClass and CSI driver support expansion. The operator
patches each managed PVC request upward. It rejects a smaller requested size.

{{< command label="apply" title="Request a larger voter volume" >}}
kubectl -n <namespace> patch openbaocluster <name> --type merge \
  -p '{"spec":{"storage":{"size":"100Gi"}}}'
{{< /command >}}

Some CSI drivers finish filesystem expansion only after the mounted Pod restarts. When a PVC reports
`FileSystemResizePending`, enable maintenance mode so the operator can perform a controlled restart:

{{< command label="apply" title="Allow controlled resize restarts" >}}
kubectl -n <namespace> patch openbaocluster <name> --type merge \
  -p '{"spec":{"maintenance":{"enabled":true}}}'
{{< /command >}}

The operator restarts only Pods that belong to the cluster and mount the pending data PVC. If it cannot verify
ownership, it leaves the Pod in place. If a verified resize Pod is terminating, the operator waits before restarting
another Pod.

The operator checks the cluster operation lock before it acts. If a backup, restore, or upgrade holds the lock,
the restart waits. Resize does not acquire the lock. Avoid starting these operations during a resize because they
can acquire the lock after the check.

In a multi-voter cluster, resize waits for an active voter rollout to finish. The operator checks that the other
voters are Ready and that Raft membership matches the voter StatefulSet. It waits for fresh Autopilot observations
to confirm that the remaining followers have caught up. If the Pod and Raft disagree about which voter leads the
cluster, the operator waits. If the target leads Raft, the operator requests a step-down and checks the voters
again before restarting the Pod.

If a restart stalls in a multi-voter cluster, check voter readiness and Raft health. Verify that the operator can
authenticate and has `read` access to `sys/storage/raft/configuration` and `sys/storage/raft/autopilot/state`.
To step down a leader, the operator also needs `sudo` and `update` on `sys/step-down`.

Plan for an outage when restarting a voter in a one- or two-voter cluster. The remaining voters cannot form a quorum.

If maintenance is disabled, the operator reports `StorageRestartRequired`. Disable maintenance again after the PVCs and
Pods converge.

{{< callout type="warning" title="Expansion depends on Kubernetes and the CSI driver" >}}
The operator can request a larger PVC and coordinate a required restart. It cannot make a StorageClass expandable or
guarantee that its backend expanded successfully. Inspect the PVC capacity and conditions.
{{< /callout >}}

## Configure voter and read-replica resources

Read replicas inherit voter storage unless `spec.readReplicas.storage` overrides it. A read-replica size cannot be
smaller than the voter size.

Set `spec.resources` for voter OpenBao containers. Read replicas use their separate template so each pool can be sized
for its role:

{{< command label="configure" title="Size voter and read-replica pools" >}}
spec:
  resources:
    requests:
      cpu: "1"
      memory: 2Gi
    limits:
      cpu: "2"
      memory: 4Gi
  readReplicas:
    replicas: 2
    template:
      resources:
        requests:
          cpu: 500m
          memory: 1Gi
        limits:
          cpu: "1"
          memory: 2Gi
    storage:
      size: 100Gi
      storageClassName: fast-encrypted
{{< /command >}}

Resource settings do not change storage capacity or quorum. Validate Pod placement, namespace quota, disruption
budget, and node headroom with the rendered voter and read-replica StatefulSets.

## Configure audit file storage

Use `spec.auditFileStorage` when file audit devices need a shared collector handoff. It is separate from the Raft data
path and is not the authoritative retention archive.

For both PVC modes, omit `mountPath` to use `/openbao/audit`, or set it to that directory or one of its subdirectories.
The operator rejects other mount paths and `PATH` overrides in containers that mount audit storage. OpenBao uses
the executable search path provided by its image.

### Let the operator create the audit PVC

{{< command label="configure" title="Create a managed audit PVC" >}}
spec:
  auditFileStorage:
    mode: ManagedPVC
    size: "20Gi"
    storageClassName: rwx-encrypted
  audit:
    - type: file
      path: file
      fileOptions:
        filePath: /openbao/audit/audit.jsonl
{{< /command >}}

Managed mode creates one dedicated, sensitive-labeled `ReadWriteMany` PVC.

### Mount a platform-owned audit PVC

{{< command label="configure" title="Use an existing audit PVC" >}}
spec:
  auditFileStorage:
    mode: ExistingPVC
    existingClaimName: openbao-audit
    mountPath: /openbao/audit
{{< /command >}}

The claim must exist in the same namespace, be `Bound`, and include `ReadWriteMany`. The applying user needs delegated
`use` permission on the PVC. `size` and `storageClassName` are valid only in `ManagedPVC` mode.

### Check audit writes before first startup

For both PVC modes, each Pod mounts its own directory on the claim. With the example above, a write to
`/openbao/audit/audit.jsonl` in the container creates `<pod-name>/audit.jsonl` on the volume.
Before starting OpenBao, `bao-wrapper` creates, writes and removes a temporary file in the mounted
directory as the server user. A failed check stops startup before self-initialization. Check the
`openbao` container logs for `audit file storage preflight failed`. The check leaves existing audit
files untouched. A specific log file can still have incorrect permissions.

1. Check the Pod security context. Standard Kubernetes defaults for these Pods are UID `100`, GID `1000`
   and `fsGroup: 1000`. OpenShift assigns IDs through Security Context Constraints. Check for overrides
   in `spec.securityContext`.
2. Test the same storage class and mount settings on a disposable claim. Use the same non-root identity
   and a Pod name as the volume subdirectory. Verify that the process can create and append to a file
   **inside that directory**. A writable volume root can still contain a root-owned subdirectory.
3. If the check fails, correct the directory permissions or use a storage driver that applies the required
   group ownership. Repeat the check before creating the cluster.
4. After startup, send an authenticated request and verify its path and result in the active voter's audit
   records. If initialization failed, preserve the claims and inspect the server logs before taking further action.

The check runs at each container start with the updated wrapper. For an existing installation, verify
that replacement Pods use the updated helper image. Continue to monitor writes and available capacity.

{{< callout type="warning" title="Adding audit storage can require StatefulSet recreation" >}}
Volume and mount fields are locked on an existing StatefulSet. If `AuditFileStorageReady=False` reports
`AuditFileStorageStatefulSetRecreateRequired`, recreate or replace the StatefulSet through a controlled maintenance
workflow while preserving every data PVC.
{{< /callout >}}

### Migrate a custom audit mount

Before upgrading to a release that enforces the audit directory boundary, check the existing StatefulSet mounts and
the configured file audit device paths. Remove any PKCS#11 runtime `PATH` override from OpenBao containers that
mount audit storage. If a mount is outside `/openbao/audit`, schedule a maintenance window to migrate it before the
upgrade.

OpenBao does not update the options of an existing [declarative audit device](https://openbao.org/docs/configuration/audit/)
in place. Changing `fileOptions.filePath` under the same `spec.audit[].path` can prevent OpenBao from unsealing.
Keep an audit device available throughout the migration:

1. Configure another audit device that can record requests before and after the mount changes. Verify that it works
   on all OpenBao nodes that can become active.
2. With the old mount still available, retire the old audit device.
   - For a declarative device, remove its entry from `spec.audit` and apply the configuration.
   - For a device created through self-init, wait for `status.selfInitialized: true`, then remove the obsolete audit
     request from `spec.selfInit.requests`. Keep the request list non-empty while self-init is enabled. If the audit
     request is the only entry, replace it in the same update with a required bootstrap request, such as one that
     [sets up human access](../initialize/#define-access-before-self-init). In Target mode, keep
     `spec.selfInit.enabled` and `spec.selfInit.oidc.enabled` set to `true`.
     If any request uses `dataFrom`, the identity editing the list must have Kubernetes `get` permission on every
     referenced Secret, even if the Secret references do not change. Keep existing `dataFrom` mappings and their
     request names unchanged.
     Editing bootstrap requests does not change live OpenBao configuration. Have an authorized OpenBao administrator
     [disable the old device through the API](https://openbao.org/docs/api/system/audit/#disable-audit-device).
   - Verify that OpenBao no longer lists the old device and still records requests through the other device.
3. [Authorize direct maintenance](../../operate/maintenance/#authorize-direct-maintenance-only-when-required)
   before changing the mount. Keep reconciliation running and confirm that each affected StatefulSet has
   the `openbao.org/maintenance=true` annotation.
4. Set `spec.auditFileStorage.mountPath` to `/openbao/audit` or a subdirectory. Replace the affected StatefulSets
   through a controlled maintenance procedure that preserves the audit claim and every data PVC. The operator does
   not move an existing mount or recreate a StatefulSet automatically. Removing `spec.auditFileStorage` does not
   remove a locked mount from an existing template.
5. After the replacement Pods use the new mount, configure the replacement device with a file path under that
   mount. Verify that requests produce records in the expected files and that the collector receives them before
   removing any temporary audit device. Disable maintenance mode and verify that the annotation is gone.

### Plan audit file capacity

Each OpenBao Pod writes through the same mount path to its own pod-name subdirectory on the shared claim. A read-only
collector can read those files and ship records to an external log system or immutable archive for retention.
Shipping records does not free space on the claim. The operator does not rotate or remove individual audit files.
Manage rotation and removal separately from shipping.

{{< callout type="warning" title="A full audit PVC can block requests" >}}
If the claim fills and no configured audit device can record an audited request, OpenBao cannot complete that
request. Monitor free space on the claim and alert before it fills. Size the claim for the combined audit write rate
across all Pods and the time files stay on the claim. Allow enough space for collector lag and replay.
See [Blocked audit devices](https://openbao.org/docs/audit/#blocked-audit-devices).
{{< /callout >}}

## Verify storage

1. Inspect every cluster-owned PVC. The cluster label also selects audit and ACME cache claims, not only data PVCs.

   {{< command label="inspect" title="Inspect cluster PVCs" >}}
   kubectl -n <namespace> get pvc \
     -l openbao.org/cluster=<name> \
     -o wide
   {{< /command >}}

2. Inspect PVC capacity and resize conditions.

   {{< command label="verify" title="Check PVC capacity and conditions" >}}
   kubectl -n <namespace> get pvc <pvc-name> \
     -o jsonpath='{.spec.resources.requests.storage}{"\t"}{.status.capacity.storage}{"\n"}{range .status.conditions[*]}{.type}={.status}{"\t"}{.message}{"\n"}{end}'
   {{< /command >}}

3. Inspect the operator's storage conditions.

   {{< command label="verify" title="Check cluster storage conditions" >}}
   kubectl -n <namespace> get openbaocluster <name> \
     -o jsonpath='{range .status.conditions[*]}{.type}={.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
   {{< /command >}}

Check the conditions for the current generation.

- `StorageConfigured=True` confirms that the operator resolved a consistent voter StorageClass.
- `VoterStorageReady=True` confirms that every requested voter has a bound data claim that meets the
  class and capacity requirements. No expansion or filesystem restart is pending on these claims.
  A retained claim for a removed voter cannot satisfy the check for a missing voter.
- If you request read replicas, check `ReadReplicaStorageConfigured` and `ReadReplicaStorageReady`
  for that pool.
- `AuditFileStorageReady=True` confirms the audit claim is Bound, supports ReadWriteMany and is mounted
  by the generated workload. A configured audit claim that is still pending blocks Hardened
  `ProductionReady`. [Verify audit writes](#check-audit-writes-before-first-startup) separately.

Continue with [server runtime configuration](../server/).
