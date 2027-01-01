# Restore into a new cluster

OpenBao Operator Next · Unreleased · Page revision c53c24c9138a88e708d573ad0495200f94fc8871

Tracks unreleased behavior on main. Do not use it as a stable production contract.

[Canonical page](https://docs.kubebao.org/next/docs/operate/restore/new-cluster/) · [Manual index](https://docs.kubebao.org/next/docs/llms.txt)

Let the operator create a single-voter target, restore a snapshot into it, and retain or delete the target.

Set `spec.clusterTemplate` on an `OpenBaoRestore` to have the operator create a new target cluster and restore into
it. Because the target starts empty, the operator can confirm that the snapshot applied.

To provision the target yourself, use a [restore request for an existing cluster](https://docs.kubebao.org/next/docs/operate/restore/) or follow
[Restore a snapshot manually](https://docs.kubebao.org/next/docs/operate/restore/manual/).

> **NOTE · Guarantees and limits**
>
> - The operator never adopts an existing cluster or data PVC, and never retries an uncertain target creation.
> - Check `status.target.appliedAt` for confirmation that the operator observed the expected source cluster ID
>   and version on a healthy leader. `expectedDigest` pins the exact snapshot bytes.
> - Deleting a disposable target removes Kubernetes objects. It does not fence processes on unreachable nodes.
> - The operator does not create network isolation. See [Prepare a recovery namespace](https://docs.kubebao.org/next/docs/operate/restore/prepare-namespace/).


## Before you begin

- [Check the audit paths in the snapshot](https://docs.kubebao.org/next/docs/operate/restore/#check-the-audit-paths-in-the-snapshot). If a file audit
  device requires a dedicated mount, [prepare its claim](#mount-a-destination-audit-claim).
- The namespace is enrolled with the operator and approved for restore targets. See
  [Prepare a recovery namespace](https://docs.kubebao.org/next/docs/operate/restore/prepare-namespace/).
- The required unseal, storage, and TLS credentials are available in that namespace.
- The original unseal key material decrypts the source snapshot. `force: true` bypasses OpenBao's seal-consistency check; it does not
  make an incompatible key usable.
- The profile is one voter running a stable OpenBao release from **2.7.0 onward**, matching the snapshot source
  version, with `OperatorManaged` or `External` TLS. See
  [Restore version support](https://docs.kubebao.org/next/docs/reference/compatibility/#restore-version-support).
  `unseal` uses the same provider
  configuration as `OpenBaoCluster`. Supply required KMS plugins, credentials, workload identity, and network access,
  and rehearse your provider before relying on it.
- You know the source cluster's native ID and version, and the
  [digest of the snapshot](https://docs.kubebao.org/next/docs/operate/restore/#find-the-snapshot-digest). Record the size as well when available.
  Copy `status.backup.latestSnapshot` from the source cluster before an outage. A successful backup can lack
  this metadata if no valid executor report is available or successful reports disagree. In that case, verify
  the source details independently before creating the request.
- You have `create` on `openbaoclusters`, `get` on the referenced unseal and image pull Secrets, and `use` on the
  StorageClass, any ServiceAccount and the audit claim if you specify one.

Admission requires these fields whenever `spec.clusterTemplate` is set:

- `targetLifecycle` and `force: true`.
- `source.expectedClusterID`, and `source.expectedVersion` equal to `clusterTemplate.version`.
- `source.expectedDigest`, or `source.allowUnverifiedSnapshot: true`.
- No `jwtAuthRole`, `tokenSecretRef`, or `overrideOperationLock`; the operator bootstraps the target itself.

## Restore in another Kubernetes cluster

Create the `OpenBaoRestore` in the recovery Kubernetes cluster. Its operator creates and manages the target locally.
The source Kubernetes API does not need to be available after you have the snapshot and its metadata.

1. Install the operator in the recovery cluster and prepare an approved recovery namespace.
2. Provide access to the snapshot object and the original unseal key independently of the source cluster.
   Record the snapshot key, native cluster ID, version, digest, and size before an outage.
3. Apply the request below through the recovery cluster's kubeconfig. Use destination-local Secret references and
   endpoint addresses that the recovery workloads can reach.
4. For `Disposable`, wait for application confirmation and target cleanup. It does not require restored JWT trust
   repair.
5. For `Retain`, inspect the restored data through an administrator login that works without the source Kubernetes API.
   Repair [controller and lifecycle JWT trust](https://docs.kubebao.org/next/docs/operate/restore/authentication/), then acknowledge `Resume`.
   Wait for the managed restart and check the retained target before admitting application traffic.

Scheduled `spec.backup.restoreTest` runs within one Kubernetes cluster. A test in another Kubernetes cluster starts
with an administrator-created `OpenBaoRestore`; the operator does not discover remote backups or schedule remote runs.

## Create the request

For KMS plugins distributed as OCI images, set `spec.clusterTemplate.configuration.plugin.autoDownload: true`.
This applies to AWS, Azure, GCP, OCI, PKCS#11, and custom KMS plugins. Declaring `plugins` alone does not download
their binaries: [OpenBao defaults automatic downloads to false](https://openbao.org/docs/configuration/plugins/#plugin_auto_download).
The target needs registry access and a compatible seal key. Images with preinstalled plugin binaries can use
`command` declarations and leave automatic downloads disabled.

Add this fragment beside `clusterTemplate.plugins` when the target downloads its plugins:

```yaml
spec:
  clusterTemplate:
    configuration:
      plugin:
        autoDownload: true
```

The plugin settings use the same fields as `OpenBaoCluster.spec.configuration.plugin`. Other server configuration
fields are not exposed by the restore template.

### Mount a destination audit claim

If the source declares file audit devices under `/openbao/audit`, create a separate `ReadWriteMany`
persistent volume claim (PVC) in the recovery namespace. Reserve it for recovery. Never mount the
source claim. Grant the person creating the restore `use` on the named destination PVC.

Copy the file devices from the source cluster's `spec.audit` into `auditFileStorage.devices`. Match
the original device paths, file options and mount path. Replace the claim name in this example.

```yaml
spec:
  clusterTemplate:
    auditFileStorage:
      mode: ExistingPVC
      existingClaimName: recovery-audit
      mountPath: /openbao/audit
      devices:
        - type: file
          path: secure-audit
          fileOptions:
            filePath: /openbao/audit/audit.jsonl
            mode: "0600"
```

The template supports `ExistingPVC` and declarative file devices with structured `fileOptions`.
Use an isolated, separately provisioned cluster if you need other device types or options. Each Pod uses
its own subdirectory. [Test writes as the server user](https://docs.kubebao.org/next/docs/configure/storage/#check-audit-writes-before-first-startup)
before the rehearsal. Prepare any nested directories that the audit file paths require.

The operator records `status.target.auditPVCUID` before creating the target. A claim that waits for its
first consumer can bind after Pod creation. The operator waits for the claim to bind and rejects a
replacement during validation. Disposable cleanup leaves the audit PVC in place. Protect the records,
monitor capacity and apply your retention policy separately.

On a retained target, sign in and read a known record. Find the matching request and response in
`<pod-name>/audit.jsonl` on the claim before releasing the hold. A successful restore Job and a
healthy leader do not confirm audit delivery.

### Select destination Service IP families

Set `spec.clusterTemplate.service` to create an optional ClusterIP Service for the target. For example, this fragment
requires both Service IP families with IPv6 first:

```yaml
spec:
  clusterTemplate:
    service:
      ipFamilyPolicy: RequireDualStack
      ipFamilies: [IPv6, IPv4]
```

Choose families supported by the recovery Kubernetes cluster. The operator does not inherit the source cluster's
Service settings or restore its allocated Service IPs. If you omit `service`, the target has only its internal headless
Service, which publishes both families when the cluster supports them. An empty `service: {}` creates a client Service
with Kubernetes defaults. These fields do not change Pod IP allocation.

Select the primary family before target creation. Kubernetes does not permit changing an existing Service's primary
family. See [IPv6 and dual-stack networks](https://docs.kubebao.org/next/docs/configure/network/#use-ipv6-and-dual-stack-networks).

### Transit example

First [choose how long to keep the target](#choose-a-lifecycle). This example retains the target for inspection.
Use a separate recovery namespace. Supply a new, scoped Transit token and the trusted CA in `recovery-transit`.
Verify that this token can use the **original** wrapping key and that the isolated target can reach Transit.
Do not create a replacement key with the same name.

Replace the source ID, snapshot key, digest and storage settings. Set both version fields to the source version.
Save the request as `restore.yaml` and review the destination context and namespace before submission.

```yaml
apiVersion: kubebao.org/v1alpha1
kind: OpenBaoRestore
metadata:
  name: recovery-20261005
  namespace: recovery
spec:
  cluster: recovery-20261005
  targetLifecycle: Retain
  force: true
  source:
    target:
      provider: s3
      endpoint: https://storage.example.com
      bucket: snapshots
      credentialsSecretRef:
        name: recovery-storage
    key: clusters/production/snapshot.snap
    expectedClusterID: REPLACE_WITH_SOURCE_NATIVE_CLUSTER_ID
    expectedVersion: "2.7.2"
    expectedDigest: sha256:<64 lowercase hexadecimal characters>
    # Optional: expectedSize: <snapshot bytes>
  clusterTemplate:
    version: "2.7.2"
    storage:
      size: 10Gi
    tls:
      enabled: true
      mode: OperatorManaged
      rotationPeriod: 720h
    unseal:
      type: transit
      credentialsSecretRef:
        name: recovery-transit
      transit:
        address: https://seal.example.com:8200
        mountPath: transit
        keyName: production-unseal
        tlsCACert: /etc/bao/seal-creds/ca.crt
```

Submit the reviewed request once. If the response is lost, look up the request by name before taking another
action. Use the [restore checks](https://docs.kubebao.org/next/docs/operate/restore/#monitor-the-lifecycle) to follow its UID and target.

**apply** · Create the isolated restore request

```bash
kubectl create -f restore.yaml
```


By default, the operator allows 30 minutes for the new cluster to bootstrap. The restore executor then
reserves submission. The application deadline is 10 minutes after `status.submissionClaim.claimedAt`.
Increasing the startup probe budget extends both deadlines.

To confirm that OpenBao applied the snapshot, the operator checks that the target's single voter is
initialized, unsealed, and active. That voter must report the expected source cluster ID and version.
While these checks continue, the operator can record `status.target.appliedAt` even after the deadline.
The deadline does not stop OpenBao or authorize a second submission.

If the health check fails or the identity does not match at or after the deadline, the next step depends
on the [target lifecycle](#choose-a-lifecycle).

- For `Disposable`, the operator starts cleanup. Once it records `status.target.cleanup` as `Pending`, it stops
  checking whether OpenBao applied the snapshot, even if the cluster still exists.
- For `Retain`, the operator waits for administrator recovery. It can still confirm application on the
  original target while the hold remains in place and the managed restart has not started.

Before `Resume`, the target server has no Kubernetes API token, service registration or peer discovery.
The operator creates a headless Service and skips normal network policies. Check for any requested client
Service. Keep application traffic blocked even if the target has a DNS address.

During `Resume`, the operator prepares the normal configuration and Kubernetes API token mount under the restore hold.
It keeps automatic rollouts stopped and replaces the target Pod through the managed restart. It releases the hold only
after the replacement uses the prepared template and passes readiness, health, and controller authentication checks.
Normal reconciliation then resumes without a second Pod rollout.

## Verify a retained target after Resume

When the restore reports `RecoveryReleased=True` with reason `Resumed`, check the target
`OpenBaoCluster`. Wait for the operator to observe its current generation. Verify that one voter
is Ready and updated, `VoterTemplateCurrent=True`, and `Degraded=False`. Check the
[effective network policies](https://docs.kubebao.org/next/docs/operate/restore/prepare-namespace/#prepare-the-network-boundary) again.

If the target stays degraded, keep it isolated. Inspect the condition message and events even if
the restore reports `Completed` and the data is readable. Do not edit the StatefulSet or remove
rollout annotations to clear the error.

After a retained target is available, use an identity valid in the snapshot. Check a record written before
the backup and confirm a later change is absent. Verify that the source still contains the later change.
Keep client routing isolated until you decide which cluster will serve traffic. Record the target UID and
[remove retained resources deliberately](https://docs.kubebao.org/next/docs/operate/decommission/) when the rehearsal ends.

## Choose a lifecycle

| `targetLifecycle` | Outcome |
| --- | --- |
| `Retain` | Keeps the cluster and storage. Inspect it, repair controller JWT trust if needed, then acknowledge as in [Recover an uncertain restore](https://docs.kubebao.org/next/docs/operate/restore/recover-uncertain/). `Resume` on a confirmed target ends `Completed`. `Abandon` keeps the phase `Unknown` and the cluster paused. A failure before submission leaves the target paused for you. |
| `Disposable` | Deletes the restore Job, the target, and its data PVC once the restore finishes or fails. Set `cleanupAfterSeconds` (up to 86400) to keep a confirmed target for inspection first. `Resume` is not supported. `status.target.cleanup` reports `Pending`, `Complete`, or `Failed`. |

## Resolve blocked cleanup

Cleanup ends `Failed` when a recorded cluster or data PVC was replaced, or a data PVC lacks proof that the target created it.
The operator still deletes the cluster it created; it leaves the refused PVC for inspection.

1. Compare the live objects with the UIDs in `status.target`.
2. Delete or retain those resources yourself.
3. Annotate the request with `openbao.org/restore-acknowledge=<restore-UID>/Abandon`.

The request ends `Failed`, and the operator permits deleting it. Replacement resources stay untouched, and cleanup
stays `Failed`.
