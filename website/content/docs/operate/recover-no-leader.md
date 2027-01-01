---
title: Recover from no leader
description: Restore quorum with the original voters or recover a single survivor offline when the majority is lost.
eyebrow: Operate · Recovery
weight: 31
verifiedBy:
  - api/v1alpha1/openbaocluster_status_types.go
  - internal/adapter/config/builder.go
  - internal/adapter/config/render_storage.go
  - internal/adapter/raft/autopilot.go
  - internal/adapter/raft/autopilot_runtime_test.go
  - internal/platform/constants/filesystem.go
  - internal/platform/resourceidentity/names.go
  - config/policy/openbao-lock-managed-resource-mutations.yaml
  - config/rbac/openbaocluster_maintenance_role.yaml
  - internal/service/workload/maintenance.go
  - internal/app/openbaocluster/statusops/blocked_policy.go
---

When the cluster has no leader, first try to restore communication between the original voters. If you can
bring a majority back online with their original data, you can recover without rewriting Raft membership.

Use the namespace and name of the affected `OpenBaoCluster` for `<namespace>` and `<name>`. Run `kubectl` against
the intended Kubernetes context. Run `bao` from a trusted client with a verified TLS connection to the affected
cluster. Use an approved login with the required `sys/storage/raft` permissions for membership operations.

## Preserve evidence and check the live view

1. Record the Pods, volume claims, leader observation and conditions before making changes.

   {{< command label="inspect" title="Inspect the cluster and its storage" >}}
   kubectl -n <namespace> get pods -l openbao.org/cluster=<name> -o wide
   kubectl -n <namespace> get pvc
   kubectl -n <namespace> get openbaocluster <name> \
     -o jsonpath='{.status.activeLeader}{"\n"}{range .status.conditions[*]}{.type}={.status} {.reason}{"\n"}{end}'
   {{< /command >}}

2. Check each reachable voter directly. A Service can route successive requests to the same Pod.

   {{< command label="inspect" title="Check the selected voter" >}}
   bao status
   {{< /command >}}

   If a voter is sealed, [restore its existing unseal access](../recover-sealed/). Resolve crash loops,
   unavailable storage and invalid configuration before changing membership.

3. Check DNS and TCP port 8201 between voters. Inspect the headless Service, EndpointSlices, NetworkPolicies,
   node and zone connectivity, and service mesh rules. Use an approved diagnostic tool if the image lacks one.
   A timeout or an authorization error does not prove that a voter has lost its data.

4. If a leader is available, check the voter IDs and roles through an authenticated session.

   {{< command label="inspect" title="Read the live Raft configuration" >}}
   bao operator raft list-peers
   {{< /command >}}

   If the expected members are present and a client can read known data, stop here. If you cannot reach a
   leader, skip peer removal. Escalate to the service owner before considering manual recovery.

## Remove one confirmed stale peer

Proceed only if a healthy leader answers Raft requests and the service owner confirms that the member is
permanently gone. Check that the peer is outside any pending operator-managed membership change.
For a planned reduction, [scale the parent resource](../maintenance/#scale-with-the-parent-resource).

Replace `<dead-server-id>` with the exact ID from the live peer list. Never infer it from an IP address.

{{< command label="apply" title="Remove the confirmed stale peer" >}}
bao operator raft remove-peer <dead-server-id>
{{< /command >}}

Read the peer list again. Confirm that only the intended member left, a leader remains and clients can read data.
Stop if any check fails. Do not use manual quorum recovery to complete a routine removal.

## Use peers.json only when normal quorum is impossible

{{< callout type="danger" title="Rewriting membership can lose data" >}}
A stale survivor can lack committed writes. Recovery can also commit previously uncommitted entries.
Proceed only if the original quorum cannot return and the service owner accepts the recovery point.
If no volume is trustworthy, use a [verified snapshot](../restore/).
{{< /callout >}}

This procedure covers one surviving voter. The platform owner must be able to stop every server, prevent
automatic restarts and mount the selected volume offline. If you cannot enforce those conditions, stop.
Check the recovery procedure for your installed OpenBao version. The
[manual recovery example][raft-recovery] describes the file format and the risk of uncommitted entries.

[raft-recovery]: https://openbao.org/docs/2.5.x/concepts/integrated-storage/#manual-recovery-using-peersjson

### Confirm maintenance access

1. Record the cluster UID, current maintenance and pause settings, Pod UIDs, StatefulSet owners and claim
   names. Identify the survivor by its original voter ID and data volume. Isolate client traffic and suspend
   external writers, including GitOps reconciliation. Resolve any active restore or upgrade with its owner.

2. Obtain the custom `maintenance` verb on this cluster and the Kubernetes permissions for each planned action.
   Request [maintenance access](../maintenance/#authorize-direct-maintenance-only-when-required) before pausing.

   {{< command label="apply" title="Request maintenance access" >}}
   kubectl -n <namespace> patch openbaocluster <name> --type merge -p \
     '{"spec":{"maintenance":{"enabled":true}}}'
   {{< /command >}}

3. Check the actual resources. This check uses `jq`. Compare the output with your inventory.

   {{< command label="inspect" title="Check each maintenance annotation" >}}
   kubectl -n <namespace> get statefulsets,pods -l openbao.org/cluster=<name> -o json | \
     jq -r '.items[] | [.kind, .metadata.name, .metadata.uid,
       (.metadata.annotations["openbao.org/maintenance"] // "absent")] | @tsv'
   {{< /command >}}

   Stop if a required resource is missing, its UID changed or its annotation is not `true`.
   Setting `spec.maintenance.enabled` alone does not grant access.

4. Pause reconciliation.

   {{< command label="apply" title="Pause the affected cluster" >}}
   kubectl -n <namespace> patch openbaocluster <name> --type merge -p '{"spec":{"paused":true}}'
   {{< /command >}}

5. Wait for the status reconciler to observe the pause.

   {{< command label="inspect" title="Check the pause and the observed generation" >}}
   kubectl -n <namespace> get openbaocluster <name> -o json | \
     jq '{generation: .metadata.generation, paused: .spec.paused,
       available: [.status.conditions[]? | select(.type == "Available")]}'
   {{< /command >}}

   Require `paused: true` and `Available=Unknown` with reason `Paused` for the current generation.
   In-flight writes can still finish. Kubernetes can still recreate Pods.

### Recover one volume offline

1. Have the platform owner block automatic startup and stop all OpenBao processes for this cluster.
   Prevent disconnected nodes from serving or rejoining. Verify that no process can write to the original
   volumes. A Pod deletion, a network timeout or the operator pause alone cannot establish this.

2. Take storage snapshots of every surviving data volume. Check that each snapshot is ready and record the
   volume IDs. Keep the original data and unseal material. Stop if the snapshot or survivor identity is uncertain.

3. Mount only the selected claim on an isolated recovery host. Compare its identity with the recorded claim.
   Prepare a local `peers.json` using the original voter ID and advertised cluster address. In the default
   configuration, replace `<survivor-pod>` with the Pod hostname and `<service>` with its headless Service name.

   ```json
   [
     {
       "id": "<survivor-pod>",
       "address": "<survivor-pod>.<service>.<namespace>.svc:8201",
       "non_voter": false
     }
   ]
   ```

4. Have a second operator check the ID, address, volume and recovery point. If an earlier `peers.json` is
   present, stop and investigate the previous attempt. On the offline volume, place the reviewed file in
   `raft/peers.json` relative to the data directory that OpenBao mounts at `/bao/data`. Allow the OpenBao
   process to read and remove the file. Verify its contents and unmount the volume.

5. Start only the selected survivor with its original claim and seal. Keep all other servers stopped.
   Check the startup logs for successful recovery and removal of `peers.json`. If recovery fails, preserve
   the evidence and stop. Do not automatically write the file again.

### Verify the survivor before resuming

Connect directly to the survivor and sign in with an authorized account.

{{< command label="verify" title="Verify the recovered survivor" >}}
bao status
bao operator raft list-peers
{{< /command >}}

Require an unsealed, active server and exactly one voter with the expected ID and address. Verify a known
application record against the accepted recovery point. If any check fails, keep traffic isolated and
reconciliation paused.

1. Agree on a replacement and join procedure for each missing member. Keep old data volumes isolated.
   Use clean storage for replacements. Verify membership, leadership and data after each join.
   Keep reconciliation paused until the topology matches the intended workload and controllers can act safely.

2. End temporary direct access. Resume reconciliation when the service owner approves.

   {{< command label="apply" title="Resume reconciliation" >}}
   kubectl -n <namespace> patch openbaocluster <name> --type merge -p '{"spec":{"paused":false}}'
   {{< /command >}}

3. Disable the temporary maintenance grant.

   {{< command label="apply" title="Close the maintenance window" >}}
   kubectl -n <namespace> patch openbaocluster <name> --type merge -p \
     '{"spec":{"maintenance":{"enabled":false}}}'
   {{< /command >}}

4. Repeat the annotation check. Verify that all expected resources are present and the annotations are absent.
   Remove temporary role bindings. Check Raft membership, cluster health and an authenticated application read
   before restoring client traffic and external reconciliation.
