# Configure storage

OpenBao Operator 0.7.x · Stable · 0.7.1 · Source a272afd9fc337c6c9ddbcc0cfe95749f67e2bced

[Canonical page](https://docs.kubebao.org/docs/configure/storage/) · [Manual index](https://docs.kubebao.org/docs/llms.txt)

Choose data and audit storage, expand PVCs safely, and understand the current workload-resource controls.

Choose the voter StorageClass and initial capacity before creating the `OpenBaoCluster`. The storage class cannot be
changed afterward, and capacity can only grow.

## Configure voter storage

`spec.storage.size` is required. `storageClassName` is optional, but omitting it delegates the decision to the default
StorageClass at PVC creation time.

**configure** · Set the data storage contract

```yaml
spec:
  storage:
    size: "50Gi"
    storageClassName: fast-encrypted
```


The operator creates one `ReadWriteOnce` data PVC for each voter. Before creating the cluster, verify that the chosen
StorageClass provides the required IOPS, latency, topology, encryption, expansion, backup, and failure-domain behavior.

The user applying an explicit StorageClass must have the delegated `use` permission on that StorageClass. This prevents
a tenant from selecting platform storage without authorization.

> **WARNING · StorageClass is immutable from cluster creation**
>
> Admission rejects changes to `spec.storage.storageClassName` after the `OpenBaoCluster` is created. Runtime reconciliation
> also rejects any requested class that differs from existing PVCs. Moving data to another class requires an explicit
> migration or restore procedure.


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

> **WARNING · Changing the startup budget can restart Pods**
>
> This setting changes the Pod template. For an affected existing cluster, pause the cluster and wait for the pause
> to be observed before upgrading the operator. Install the release's CRDs, set the longer startup budget while the
> cluster remains paused, then resume reconciliation. The operator renders the longer budget before replacing Pods.
> Schedule a maintenance window and verify quorum and client behavior during the rollout.


For a Pod already in a startup-probe restart loop, the StatefulSet can
[wait for that Pod to become Ready](https://kubernetes.io/docs/concepts/workloads/controllers/statefulset/#forced-rollback)
instead of replacing it. Confirm that the StatefulSet template contains the longer budget before recreating the
Pod through [authorized direct maintenance](https://docs.kubebao.org/docs/operate/maintenance/#authorize-direct-maintenance-only-when-required).
Retain the Pod's PVC. With a healthy quorum, recreate one affected Pod at a time and wait for it to rejoin. If the
cluster has no leader, start with [Recover from no leader](https://docs.kubebao.org/docs/operate/recover-no-leader/).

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

**apply** · Request a larger voter volume

```bash
kubectl -n <namespace> patch openbaocluster <name> --type merge \
  -p '{"spec":{"storage":{"size":"100Gi"}}}'
```


Some CSI drivers finish filesystem expansion only after the mounted Pod restarts. When a PVC reports
`FileSystemResizePending`, enable maintenance mode so the operator can perform a controlled restart:

**apply** · Allow controlled resize restarts

```bash
kubectl -n <namespace> patch openbaocluster <name> --type merge \
  -p '{"spec":{"maintenance":{"enabled":true}}}'
```


If the restart stalls, check the voter or reader Pod that mounts the pending claim.

- The OpenBao container mounts the claim as its `data` volume.
- The Pod has the labels `app.kubernetes.io/managed-by=openbao-operator` and `openbao.org/cluster=<cluster>`.
- The Pod's controller reference identifies the live StatefulSet by name and UID.
- The StatefulSet's controller reference and `openbao.org/owner-uid` annotation identify the current
  `OpenBaoCluster`.

If a migrated workload lacks that metadata, verify its origin and complete the
[migration](https://docs.kubebao.org/docs/operate/api-group-migration/) or use an authorized recovery procedure. Do not copy an old
cluster UID to a new workload.

The operator skips unverified Pods. It waits while a verified resize Pod is terminating. Kubernetes rejects a
restart if the selected Pod's UID or resource version changes before deletion.

If maintenance is disabled, the operator reports `StorageRestartRequired`. Disable maintenance again after the PVCs and
Pods converge.

> **WARNING · Expansion depends on Kubernetes and the CSI driver**
>
> The operator can request a larger PVC and coordinate a required restart. It cannot make a StorageClass expandable or
> guarantee that its backend expanded successfully. Inspect the PVC capacity and conditions.


## Configure voter and read-replica resources

Read replicas inherit voter storage unless `spec.readReplicas.storage` overrides it. A read-replica size cannot be
smaller than the voter size.

Set `spec.resources` for voter OpenBao containers. Read replicas use their separate template so each pool can be sized
for its role:

**configure** · Size voter and read-replica pools

```yaml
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
```


Resource settings do not change storage capacity or quorum. Validate Pod placement, namespace quota, disruption
budget, and node headroom with the rendered voter and read-replica StatefulSets.

## Configure audit file storage

Use `spec.auditFileStorage` when file audit devices need a shared collector handoff. It is separate from the Raft data
path and is not the authoritative retention archive.

### Let the operator create the audit PVC

**configure** · Create a managed audit PVC

```yaml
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
```


Managed mode creates one dedicated, sensitive-labeled `ReadWriteMany` PVC.

### Mount a platform-owned audit PVC

**configure** · Use an existing audit PVC

```yaml
spec:
  auditFileStorage:
    mode: ExistingPVC
    existingClaimName: openbao-audit
    mountPath: /openbao/audit
```


The claim must exist in the same namespace, be `Bound`, and include `ReadWriteMany`. The applying user needs delegated
`use` permission on the PVC. `size` and `storageClassName` are valid only in `ManagedPVC` mode.

On standard Kubernetes, generated Pods default to UID `100`, GID `1000`, and `fsGroup: 1000`. OpenShift leaves those
IDs unset for Security Context Constraints, and `spec.securityContext` can override them. Verify writable ownership
against the rendered Pod security context and the CSI driver's `fsGroup` behavior.

> **WARNING · Adding audit storage can require StatefulSet recreation**
>
> Volume and mount fields are locked on an existing StatefulSet. If `AuditFileStorageReady=False` reports
> `AuditFileStorageStatefulSetRecreateRequired`, recreate or replace the StatefulSet through a controlled maintenance
> workflow while preserving every data PVC.


### Plan audit file capacity

Each OpenBao Pod writes through the same mount path to its own pod-name subdirectory on the shared claim. A read-only
collector can read those files and ship records to an external log system or immutable archive for retention.
Shipping records does not free space on the claim. The operator does not rotate or remove individual audit files.
Manage rotation and removal separately from shipping.

> **WARNING · A full audit PVC can block requests**
>
> If the claim fills and no configured audit device can record an audited request, OpenBao cannot complete that
> request. Monitor free space on the claim and alert before it fills. Size the claim for the combined audit write rate
> across all Pods and the time files stay on the claim. Allow enough space for collector lag and replay.
> See [Blocked audit devices](https://openbao.org/docs/audit/#blocked-audit-devices).


## Verify storage

1. Inspect every cluster-owned PVC. The cluster label also selects audit and ACME cache claims, not only data PVCs.

   **inspect** · Inspect cluster PVCs

   ```bash
   kubectl -n <namespace> get pvc \
     -l openbao.org/cluster=<name> \
     -o wide
   ```


2. Inspect PVC capacity and resize conditions.

   **verify** · Check PVC capacity and conditions

   ```bash
   kubectl -n <namespace> get pvc <pvc-name> \
     -o jsonpath='{.spec.resources.requests.storage}{"\t"}{.status.capacity.storage}{"\n"}{range .status.conditions[*]}{.type}={.status}{"\t"}{.message}{"\n"}{end}'
   ```


3. Inspect the operator's storage conditions.

   **verify** · Check cluster storage conditions

   ```bash
   kubectl -n <namespace> get openbaocluster <name> \
     -o jsonpath='{range .status.conditions[*]}{.type}={.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
   ```


`StorageConfigured=True` confirms the effective voter StorageClass is resolved and consistent. It does not prove
requested capacity or filesystem expansion completed. `AuditFileStorageReady=True` confirms the audit claim is Bound,
RWX, and mounted by the generated workload. A configured audit claim that is not ready blocks Hardened
`ProductionReady`; it does not independently determine Pod availability.

Continue with [server runtime configuration](https://docs.kubebao.org/docs/configure/server/).
