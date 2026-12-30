---
title: Configure read replicas
description: Add a steady non-voter pool, choose its client endpoint, and operate its storage and lifecycle safely.
weight: 13
verifiedBy:
  - api/v1alpha1/openbaocluster_workload_types.go
  - api/v1alpha1/openbaocluster_status_types.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - internal/app/openbaocluster/infra_read_replica_cleanup.go
  - internal/app/openbaocluster/infra_scale_down.go
  - internal/app/openbaocluster/storage.go
  - internal/app/openbaocluster/statusops/observe.go
  - internal/app/openbaocluster/statusops/condition_builders.go
  - internal/service/workload/data_claims.go
  - internal/service/networking/services.go
  - internal/platform/resourceidentity/names.go
  - internal/service/upgrade/rolling/read_replicas.go
  - internal/service/workload/statefulset_builder.go
---

Read replicas are permanent Raft non-voters in a second StatefulSet. Use them for read capacity or independent
placement, not as another quorum tier. Test the request behavior and failure topology you intend to depend on; the
operator does not promise that every read is served locally or remains available without voter quorum.

## Add the read pool

{{< command label="configure" title="Create two read replicas" >}}
spec:
  replicas: 3
  storage:
    size: 10Gi
  readReplicas:
    replicas: 2
    service:
      enabled: true
      type: ClusterIP
    template:
      resources:
        requests:
          cpu: 250m
          memory: 512Mi
      scheduling:
        topologySpreadConstraints:
          - maxSkew: 1
            topologyKey: topology.kubernetes.io/zone
            whenUnsatisfiable: ScheduleAnyway
            labelSelector:
              matchLabels:
                openbao.org/cluster: prod-cluster
    storage:
      size: 10Gi
      storageClassName: fast-ssd
{{< /command >}}

Read-replica storage defaults to the voter storage contract. An explicit read size cannot be smaller than voter
storage, and the effective read StorageClass cannot change after read PVCs exist. A StorageClass reference requires
delegated `use` permission.

## Choose the endpoint

| Endpoint | Selection behavior | Limit |
| --- | --- | --- |
| `<cluster>-public` | Selects voters and read replicas | Requests can reach either pool |
| `<cluster>-read` | When enabled, selects only the steady read-replica StatefulSet | The operator does not create a Gateway or Ingress route for it |

The dedicated Service is an endpoint-selection tool, not a read-only enforcement boundary. The operator does not
inspect methods or paths, and write-class requests can still rely on OpenBao request forwarding. Keep the main
endpoint for general clients unless you have measured and tested a reason to split traffic.

See [Expose OpenBao](../expose/) before publishing either Service. The Gateway and Ingress integrations route only to
the main public Service.

## Read pool status

| Condition | Meaning |
| --- | --- |
| `ReadReplicasReady` | The desired number of read Pods is Ready |
| `ReadReplicaTemplateCurrent` | All requested readers run the current Pod template, or the operator has confirmed that no readers remain |
| `ReadServingAvailable` | At least one Ready read Pod reports a serving health state |
| `ReadReplicasRegistered` | Raft identifies every requested reader as a non-voter |
| `RaftMembershipReady` | The same check for existing clients, also true when no read replicas are requested |
| `ReadReplicasAutopilotHealthy` | Raft Autopilot reports the read peers healthy |
| `ReadReplicaStorageConfigured` | The read pool uses a consistent StorageClass selection |
| `ReadReplicaStorageReady` | Every requested reader has a bound data claim with enough capacity and no expansion or filesystem restart pending |

For each condition, compare `observedGeneration` with `metadata.generation`. Check the counts under
`status.readReplicas` against `spec.readReplicas.replicas`. The operator counts only the requested
reader ordinals. During a reduction, a departing reader cannot stand in for a missing one.

After a change to `spec.readReplicas.template`, a Pod can stay Ready on the previous revision.
An upgrade can also finish with the image and startup probe settings it accepted before your edit.
Wait for `ReadReplicaTemplateCurrent=True` before you rely on new settings. If the operator cannot
confirm which Pods belong to the published revision, the condition is `Unknown`. A Ready count can
still be available from the StatefulSet.

If you remove the read pool or set its size to zero, wait for `ReadReplicaTemplateCurrent=True` with
reason `ReadReplicasDisabled`.

With ACME, both pools can receive certificate challenges. Even one voter and one reader need
a shared cache. Keep the cache until all readers have stopped and only one voter remains.

The operator reports `readyReplicas`, `registeredReplicas` and `healthyReplicas` independently.
A zero count means no reader met that check. A missing count means the operator could not confirm the value,
or you requested no readers. For example, the Pods can be Ready while the operator cannot read Raft
membership. Registration alone cannot confirm voter membership or quorum.

{{< command label="inspect" title="Inspect read-replica status" >}}
kubectl -n <namespace> get openbaocluster <name> \
  -o json | jq '{
    generation: .metadata.generation,
    readers: .status.readReplicas,
    conditions: [.status.conditions[]? | select(.type | startswith("Read"))]
  }'
{{< /command >}}

If a check stays `Unknown`, inspect the read StatefulSet, Pods, claims, Raft membership and Autopilot
state before sending production traffic to the pool.

## Understand day-2 behavior

- Scale-down removes the departing non-voter from Raft before reducing the StatefulSet one ordinal at a time.
- Before replacing voters in a [rolling upgrade](../../operate/upgrades/), the operator waits for the read pool
  to reach the target revision. It checks the reader image, startup budget, Pod readiness, and OpenBao health.
  Ready readers never count toward voter quorum.
- Restores do not drain the read pool. After an administrator acknowledges `Resume`, the operator restarts voters and
  read replicas one at a time. See [Recover an uncertain restore](../../operate/restore/recover-uncertain/).
- Removing `spec.readReplicas` drains the pool, deletes the read StatefulSet and ConfigMap, and removes the optional
  read Service.

{{< callout type="warning" title="Scale-down deletes read-replica PVCs" >}}
The generated StatefulSet uses `WhenScaled: Delete`. Scaling the pool down, including disabling it, deletes PVCs for
removed ordinals after their Raft peers are removed. Deleting the StatefulSet without scaling retains its remaining
PVCs, but the normal disable workflow first scales to zero. Treat a later re-enable as a fresh read pool.
{{< /callout >}}

There is no fixed supported RTT budget for read replicas. Validate cross-zone or cross-region placement with the
actual latency, replication lag, Autopilot state, and client workload you expect to run.
