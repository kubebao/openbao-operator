# Restore a snapshot

OpenBao Operator Next · Unreleased · Page revision c53c24c9138a88e708d573ad0495200f94fc8871

Tracks unreleased behavior on main. Do not use it as a stable production contract.

[Canonical page](https://docs.kubebao.org/next/docs/operate/restore/) · [Manual index](https://docs.kubebao.org/next/docs/llms.txt)

Choose a restore method or submit an OpenBaoRestore request for an existing cluster.

Operator backups contain standard OpenBao Raft snapshots. You can restore them through `OpenBaoRestore` or use the
OpenBao CLI on a cluster you provision yourself, including one without the operator.

## Choose a restore method

| Task | Page |
| --- | --- |
| Restore into an existing `OpenBaoCluster` | This page |
| Let the operator create the target | [Restore into a new cluster](https://docs.kubebao.org/next/docs/operate/restore/new-cluster/) |
| Restore with the OpenBao CLI, without `OpenBaoRestore` | [Restore a snapshot manually](https://docs.kubebao.org/next/docs/operate/restore/manual/) |
| A restore ended `Unknown` | [Recover an uncertain restore](https://docs.kubebao.org/next/docs/operate/restore/recover-uncertain/) |
| Keep operator and Job authentication working | [Restore authentication](https://docs.kubebao.org/next/docs/operate/restore/authentication/) |
| Prepare a namespace for new targets | [Prepare a recovery namespace](https://docs.kubebao.org/next/docs/operate/restore/prepare-namespace/) |
| Test backups on a schedule | [Schedule restore tests](https://docs.kubebao.org/next/docs/operate/restore/tests/) |

An `OpenBaoRestore` is an immutable request to download a snapshot and apply it. It uses a dedicated Job and
identity, owns the cluster operation lock while destructive work runs, and records the outcome.

> **DANGER · Restore overwrites OpenBao Raft state**
>
> The selected snapshot replaces the target's current logical state, including stored secrets, policies, auth
> configuration, and keys represented in that snapshot. Verify the namespace, cluster name, bucket, and object key with
> a second operator before applying the request.


> **NOTE · Guarantees and limits**
>
> - The operator submits a snapshot at most once per request. It never retries or recreates a committed restore.
> - The executor stages and size-checks the whole snapshot before submitting it. It also checks the SHA-256 digest in
>   `expectedDigest`. With `allowUnverifiedSnapshot: true`, you can leave out the digest, but then anyone who can write to
>   the storage can replace the object.
> - On an existing cluster, the operator can confirm that OpenBao accepted the snapshot, not that it finished applying.
>   Such a restore ends `Unknown` and keeps the cluster held until an administrator acknowledges recovery.
> - The hold stops operator management. It does not stop running processes or client traffic.
> - After administrator `Resume`, the operator restarts voters and read replicas. The administrator still validates
>   restored data and repairs trust when needed.


## Check the audit paths in the snapshot

OpenBao restores the audit device configuration from the snapshot. During unseal, it tries to open each
configured audit file. If the directory is missing or read-only, OpenBao can seal again after the restore
Job succeeds.

OpenBao can also disable a restored declarative device if the target configuration omits it.
Match the source device definitions as well as the file paths. An empty file can exist after
OpenBao disables the device.

If the source writes to a dedicated mount such as `/openbao/audit`, use a separate recovery claim
at the same path. Setting `force: true` does not change the target filesystem.

- For an existing target, configure [audit storage](https://docs.kubebao.org/next/docs/configure/storage/#configure-audit-file-storage)
  before creating the cluster. [Verify writes](https://docs.kubebao.org/next/docs/configure/storage/#check-audit-writes-before-first-startup)
  on the target before submitting the restore.
- For a fresh target or a scheduled restore test, [prepare a destination audit claim](https://docs.kubebao.org/next/docs/operate/restore/new-cluster/#mount-a-destination-audit-claim).
  The operator cannot infer the file paths from an encrypted snapshot.

## Before you begin

**Restore preflight**

- The target `OpenBaoCluster` exists in the same namespace as the restore request.
- Wait for voter and read-replica scaling to finish. Keep the requested counts unchanged through recovery.
- Select the target profile before starting the restore. While the restore hold is active, the
  `openbao-protect-restore-execution` admission policy prevents changes to `spec.profile`.
- The exact snapshot key exists and has been tested in an isolated restore rehearsal.
- You have the [SHA-256 digest of the snapshot](#find-the-snapshot-digest).
- The restore Job can reach object storage and the target cluster.
- For GCS OAuth or Azure token credentials, check that the source and its redirects use the same
  [approved storage host](https://docs.kubebao.org/next/docs/operate/backups/#verify-the-storage-endpoint-and-certificate).
- For Hardened Azure Blob Storage, [verify the effective endpoint and redirects](https://docs.kubebao.org/next/docs/operate/backups/#verify-https-for-hardened-azure-blob-jobs)
  before creating the immutable restore request.
- Stop application traffic to all target voter and read-replica endpoints for the restore and recovery window.
- A restore JWT role or labeled static-token Secret grants update on `sys/storage/raft/snapshot`. Grant update on
  `sys/storage/raft/snapshot-force` only when the identity must support `force: true`.
- The storage identity is bound to the generated `<cluster>-restore-serviceaccount` or supplied explicitly.
- Prevent an upgrade or backup from running concurrently.
- No restore from an older operator release is still in flight. Upgrade the operator and executor images together.


By default, OpenBao verifies that the snapshot is compatible with the target cluster's Shamir or auto-unseal
configuration. The target must also be initialized and must not have `Upgrading=True`.

Before placing the hold on an existing target, the operator checks the StatefulSet replica counts that
managed `Resume` requires. This check also applies to `force: true`. Disabled readers must drain to zero.
If a required pool is missing or its count differs, the request fails before Job creation. The operator
tries to release the operation lock. If that fails, cleanup retries the release on a later reconciliation.
Wait for the lock to clear and [scaling to finish](https://docs.kubebao.org/next/docs/operate/maintenance/#scale-with-the-parent-resource), then
create a new request.

For Hardened targets, configure explicit, port-scoped `spec.network.egressRules` on the target cluster and set
`credentialsSecretRef`, workload-identity metadata, or S3 `s3.roleArn` on the restore source.

If a Secret is the only S3 identity for a Hardened or disposable restore, it must contain both `accessKeyId`
and `secretAccessKey`. The operator checks both fields before creating the Job. The executor checks the mounted
files again. With a role or workload identity, the Secret can contain only the CA certificate.
When the executor needs the AWS SDK credential chain, use a matching controller and executor. A Job from an
older controller lacks the setting that permits the new executor to use that chain.

For S3, grant the restore identity read access to the snapshot and its metadata. The executor reads the object
directly without checking or creating the bucket. If the bucket or object is missing or unreadable, preparation
fails before the executor submits the snapshot to OpenBao.

For Azure restores into Hardened targets and scheduled Azure tests from Hardened sources, verify the
[reader identity, endpoint and executor image](https://docs.kubebao.org/next/docs/operate/backups/#verify-https-for-hardened-azure-blob-jobs).
The operator checks the reader before placing a new hold on the target. If `RestoreConfigurationReady=False`,
check the restore phase, reason and condition message.

- If the request is waiting with `CredentialsSecretInvalid`, correct the named reader Secret.
  A `connectionString` can supply a replacement endpoint for the configured account. An active restore
  can delay manual and scheduled backups.
- If no reader Secret can correct the error, the request fails with `CredentialsSecretInvalid`. A Secret
  cannot change the configured account or container. A workload identity with no reader Secret must use
  the account's default endpoint or specify a matching Blob endpoint. Submit a corrected request after cleanup.
- If a referenced Secret is missing, the operator reports `CredentialsSecretMissing`. Restore the Secret
  and submit a new request after cleanup.

If preparation was interrupted after the hold took effect, that hold can remain while the operator waits for
the repair. The original preparation deadline still applies. Before execution commitment, cancellation or
expiry releases the hold and operation lock. Once execution is committed, changing a Secret does not start
a replacement Job. Check the recorded outcome before requesting another restore.

The restore Job uses `OpenBaoRestore.spec.image` if set. Otherwise, it inherits the target cluster's
`spec.backup.image` or falls back to the operator's default backup executor. S3 JWT restores still accept
older overrides. Update those images too. In its original restore mode, the 0.7.0 executor tries to
create the source bucket if `HeadBucket` fails, including when S3 denies access. Do not grant
`s3:CreateBucket` to work around this error.

| Requirement | Value |
| --- | --- |
| Snapshot size | Up to 8 GiB by default; set `spec.source.maxSnapshotSizeBytes` for a different limit |
| Restore Pod ephemeral storage | Snapshot budget plus 10%, rounded up to MiB, plus 128 MiB; requested and limited |
| Preparation (scheduling, download, leader discovery) | About 30 minutes |
| Restore Job deadline | About 40 minutes, including image pulls |

### Restore larger snapshots

Set `spec.source.maxSnapshotSizeBytes` on each restore request. For example, `17179869184` permits a snapshot
object up to 16 GiB. This setting applies to existing and fresh targets. An omitted setting retains the 8 GiB limit.
The request is immutable, so choose the budget before you create it.

If you provide `spec.source.expectedSize`, it must not exceed `spec.source.maxSnapshotSizeBytes`.
When the budget is omitted, `expectedSize` must not exceed the 8 GiB default.

The limit measures the downloaded snapshot object, not the original database or the target's required PVC capacity.
The executor rejects objects above the limit before downloading them. It stages the complete object on disk and
verifies its size before submission. With a 16 GiB budget, the Job reserves 18023 MiB of scratch space and requests
and limits 18151 MiB of ephemeral storage. Check node capacity and namespace quotas before applying the request.

A larger size budget does not extend the 30-minute preparation deadline or the Job deadline. Rehearse the restore
with representative storage throughput, target capacity, and data. For scheduled tests, configure the separate
[`spec.backup.restoreTest.maxSnapshotSizeBytes`](https://docs.kubebao.org/next/docs/operate/restore/tests/) setting on the source cluster.

## Prepare a cross-cluster restore

The target must unwrap the restored barrier keys with a compatible seal: for Transit, the same key and equivalent
endpoint, trust, and credentials. Keep source and target on the same OpenBao version; cross-version restores are
unqualified. Prepare JWT trust before taking the snapshot, as described in
[Restore authentication](https://docs.kubebao.org/next/docs/operate/restore/authentication/).

For a planned cutover, keep traffic on the source until the target is unsealed, has its expected leader and Raft
membership, accepts a real login, and returns representative data. Cut over traffic manually.

## Choose restore authentication

Prefer JWT auth. When self-init OIDC bootstrap is enabled, an empty restore role resolves to
`openbao-operator-restore`, which is bound to the generated restore ServiceAccount during initial bootstrap.

If you use a static token, the same-namespace Secret must have both identity labels:

**configure** · Create a scoped restore-token Secret

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: restore-token
  namespace: <namespace>
  labels:
    openbao.org/cluster: <cluster>
    openbao.org/credential-purpose: restore-token
stringData:
  token: <openbao-token>
```


Reference the Secret in `spec.tokenSecretRef.name`. An explicit `spec.jwtAuthRole` or the default bootstrap
role takes precedence. With JWT, the Job ignores `spec.tokenSecretRef` and omits the `restore-token` volume.

Keep the static token in a separate Secret. The Job mounts every key in the Secret referenced by
`spec.source.target.credentialsSecretRef`, including any static token stored there.

Keep the target's authentication settings and the Secret stable until the Job finishes. Before placing the
restore hold, the operator compares the Job's JWT role with the role selected by the current target settings.
If they differ, the operator retries preparation. If the default role is no longer available and the request
specifies neither a role nor a token Secret, the restore fails before Job creation.

For a static OpenBao token with an S3, GCS, or Azure source, use the backup executor from the same
release as the controller. If you mirror images, configure the mirror in the operator Deployment.
Remove overrides or set the selected override to the exact image reference configured for the operator.
A mismatch fails the restore before execution commitment or Job creation. An interrupted preparation
can leave a hold from an earlier attempt. The operator retries cleanup if it cannot release the hold
and operation lock. Wait for both to clear, correct the image and create a new `OpenBaoRestore`.

Static-token S3 Jobs request `EXECUTOR_MODE=restore-read-only-source`. Static-token GCS Jobs and Development
Azure Jobs with static tokens request `EXECUTOR_MODE=restore-guarded-storage`. Hardened Azure restores use
`EXECUTOR_MODE=restore-azure-identity` with either authentication method. An older bundled executor that does
not support the requested mode exits at startup before contacting storage.

## Find the snapshot digest

Use `source.expectedDigest` to pin the bytes the executor may submit. The format is `sha256:` followed by
64 lowercase hexadecimal characters. Obtain the expected digest independently of the object you download.

- For the latest backup, match `status.backup.lastBackupName` to the selected key and copy `digest` from
  `status.backup.latestSnapshot`.
- For an older backup, use the protected record saved with that backup. The operator keeps only the
  latest summary.
- If the record is missing, verify a trusted copy through an isolated recovery and calculate its SHA-256
  digest. This identifies the copy you inspected. Hashing an unknown download alone cannot establish
  its origin.

> **DANGER · Stop if the snapshot identity is uncertain**
>
> If you cannot establish a trusted digest, seek a recovery decision from the data owner.
> Using `source.allowUnverifiedSnapshot: true` in place of `source.expectedDigest` accepts whichever object
> storage returns. Anyone who can replace it can choose the restored data and access policies.


## Create the restore request

Before submission, check that the caller has `restore` on the named target `OpenBaoCluster` and `get` on
referenced Secrets. Cloud identity metadata requires `usecloudidentities`. A custom restore image requires
`usecustomexecutables` or `usehelperimages`.

Save the manifest as `restore.yaml`. Use a unique request name. Replace the target, storage settings, key and
digest with the values you verified. After creation the spec is immutable.

**configure** · Restore an S3 snapshot

```yaml
apiVersion: kubebao.org/v1alpha1
kind: OpenBaoRestore
metadata:
  name: prod-restore-001
  namespace: security
spec:
  cluster: prod-cluster
  source:
    target:
      provider: s3
      endpoint: https://s3.amazonaws.com
      bucket: openbao-backups
      s3:
        region: us-east-1
      credentialsSecretRef:
        name: s3-restore-credentials
    key: clusters/security/prod-cluster/last-good.snap
    expectedDigest: sha256:<64 lowercase hexadecimal characters>
  jwtAuthRole: openbao-operator-restore
```


The target shape is shared with backups. GCS uses `provider: gcs`, `bucket` and optional `gcs.project`.
For a mounted GCS key, use `credentials.json` in the Secret.
Azure uses `provider: azure`, `bucket` as its container, `azure.storageAccount`, and an
`accountKey` or `connectionString` Secret. The existing `azure.container` compatibility alias takes precedence
when nonempty; `bucket` remains required.

If you mount a GCS key, [check the reader's service account key](https://docs.kubebao.org/next/docs/operate/backups/#check-the-gcs-service-account-key)
before you submit the restore. A successful backup verifies the writer only. If the reader fails to
obtain a token, correct its Secret and check the restore result and cleanup before requesting a new
restore. The controller cannot submit a second Job for a committed request.

S3 uses `source.target.s3` for `region`, `usePathStyle`, and `roleArn`. Configured nested fields override the
top-level compatibility fields independently, including `false` addressing and an empty role override.
Omitted nested fields retain the top-level values and defaults. See [storage target configuration](https://docs.kubebao.org/next/docs/operate/backups/).

> **DANGER · Confirm the destination before submission**
>
> Isolate the target from client writes. Confirm its Kubernetes context, namespace, name and UID, the recovery
> point and the original unseal key. If an earlier request might have run, [resolve its outcome](https://docs.kubebao.org/next/docs/operate/restore/recover-uncertain/)
> first. Revoking your permission after acceptance cannot cancel the restore.


Create the request once. If the response is lost, look it up by name. Do not create a second request.

**apply** · Start the restore

```bash
kubectl create -f restore.yaml
```


## Monitor the lifecycle

Replace `<restore-name>` with the request name and `<cluster>` with the target cluster name. Record the
request UID, the target UID and any Job identity. Repeat this check to follow the same execution.

**inspect** · Read restore, Job and cluster state

```bash
kubectl -n <namespace> get openbaorestore <restore-name> -o yaml
kubectl -n <namespace> get jobs -l openbao.org/cluster=<cluster>
kubectl -n <namespace> get openbaocluster <cluster> -o yaml
```


The request moves through `Pending`, `Validating`, and `Running`. A restore can stay `Running`
after the executor exits. The operator waits for a terminal Job condition and checks the executor Pods.
Save the Job logs before cleanup removes them.

`RestoreConfigurationReady` reports the authentication, storage, Secret, and egress prerequisites the operator
can check. If preparation retries with a different authentication method, the operator updates this condition
before committing to create the Job. Use these status fields to distinguish the stages of a restore.

| Evidence | Meaning |
| --- | --- |
| `status.execution` | Identifies the operation and its Job. After the operator commits to creating the Job, it never creates another one for this request. |
| `status.submissionClaim` | One executor reserved the submission. It can stop before sending the request. |
| `status.execution.terminalResult: Succeeded` | The executor reported that OpenBao accepted the request. OpenBao applies the snapshot asynchronously. |
| `status.target.appliedAt` | The new target's initialized, unsealed, active voter reported the expected source cluster ID and version. Check application access separately. |
| `status.administratorDisposition` | The operator recorded `Resume` or `Abandon`. Check the `RecoveryReleased` condition to confirm handoff. |
| `status.target.cleanup` | Reports `Pending`, `Complete`, or `Failed` for a disposable target. |

When the operator resumes a restore with a saved Job result, it checks the target and execution identity
first. If the original target is missing or has been replaced, the operator records `Unknown`. Once the
checks pass, the operator can rule out submission for a failed Job only if `status.execution.targetUID`
is present and `status.submissionClaim` is absent. Otherwise it records `Unknown`. Older requests can lack
both fields. The operator can use the saved result even if Kubernetes has removed the Job.

| Phase | Meaning | Next step |
| --- | --- | --- |
| `Failed` | The restore failed before submission, or a disposable run ended without confirmed application. If disposable cleanup fails and you acknowledge `Abandon`, the run ends `Failed` even when `status.target.appliedAt` confirms application. | Check `status.message`. Releasing the hold and lock can require another reconciliation. For a disposable target, check `status.target.cleanup` and [resolve blocked cleanup](https://docs.kubebao.org/next/docs/operate/restore/new-cluster/#resolve-blocked-cleanup) before retrying. |
| `Unknown` | Application is unconfirmed, or a new target awaits handoff or cleanup. Existing targets stay `Unknown` after release. A retained target stays `Unknown` after `Abandon`, even with confirmed application. | Check `status.target.appliedAt` for a new target. For existing or retained targets, check `status.administratorDisposition` and `RecoveryReleased` before [continuing recovery](https://docs.kubebao.org/next/docs/operate/restore/recover-uncertain/). For a disposable target, check `status.target.cleanup`. |
| `Completed` | The operator confirmed application on a new target and finished the selected lifecycle, or honored a `FollowThroughComplete` receipt from an older controller. | Verify the restored data and application access before resuming traffic on a cluster you keep. |

An existing-target or `Retain` request permits deletion after commitment only when it has failed before submission,
completed, or been acknowledged. Disposable cleanup retains its finalizer until cleanup completes or an administrator
accepts responsibility. Do not remove finalizers or the `openbao.org/restore-hold` annotation to bypass recovery.

## Understand authorization and cancellation

API acceptance authorizes one execution of the immutable request. The controller uses its own identity to prepare
and execute that work. Removing the submitter's `restore` permission or other delegated permissions does not cancel
an accepted request. The controller does not reauthorize the original submitter before creating the Job.

The request names a target in its namespace. During preparation, the controller records that target's UID in
`status.execution.targetUID`. It also binds the execution to the request UID, then records the Job and executor Pod
identities. A replacement target does not inherit a prepared execution. Before preparation, the named target can be
replaced. Referenced Secrets and ServiceAccounts are selected by name; API acceptance does not freeze their contents
or pin their UIDs. `expectedDigest` binds the request to the expected snapshot bytes.

To cancel accepted work, delete the request before `status.execution.stage` changes from `Prepared` to `Committed`.
You must have permission to delete the request. If deletion reaches the API server first, the stale commitment write
conflicts and the controller does not create the Job. If commitment wins, an existing-target or `Retain` restore can
proceed and admission rejects deletion until recovery permits it. A `Disposable` request permits deletion after
commitment, but its finalizer starts Job and target cleanup; that does not prove that snapshot submission was canceled.
Inspect the current request after either response. A client-side timeout does not prove cancellation.

If a lock acquisition can still succeed, the controller can record the request UID in
`status.restoreCancellationUID` on the target cluster to invalidate the pending write.
The UID can remain there after the request is gone. It does not indicate lock ownership
or confirm that cancellation finished.

Install the matching `OpenBaoCluster` custom resource definition (CRD) before upgrading the
controller. If the API server discards `status.restoreCancellationUID`, the controller keeps
the restore finalizer. Update the CRD so the controller can retry cancellation.

If you reuse a request name, compare the request's `metadata.uid` with `status.operationLock.requestUID`
on the target cluster. Older controllers can record the UID in `status.operationLock.message` instead.
The name alone cannot identify the original request. If neither field contains the UID, finish recovery
with the previous controller [before upgrading](https://docs.kubebao.org/next/docs/operate/upgrade-operator/#check-the-live-installation).
Do not edit the lock or the hold to force a release.

After commitment, use the [uncertain-restore recovery procedure](https://docs.kubebao.org/next/docs/operate/restore/recover-uncertain/) when execution cannot be proved.
Revoking permission, deleting the Job, or restarting the controller does not authorize another submission.

## Use a force restore

Set `force: true` only when disaster recovery cannot use the normal verified restore. It uses OpenBao's
`sys/storage/raft/snapshot-force` endpoint, which skips the snapshot's seal-consistency check, and skips the
controller checks that the target is initialized and not upgrading. It does not make incompatible seal material
usable; confirm seal compatibility through another trusted process first.

## Override a stuck operation lock

Use this only when disaster recovery cannot wait for an upgrade or backup lock to clear normally:

**configure** · Force restore ownership of the operation lock

```yaml
spec:
  force: true
  overrideOperationLock: true
```


`overrideOperationLock` requires `force: true`. The controller can replace a non-restore operation lock and records an
`OperationLockOverride` condition, Warning Event, and audit signal. Even with both options set, the operator
requires a compatible target. If the cluster previously used BlueGreen, the operator must first verify
[the switch to RollingUpdate](https://docs.kubebao.org/next/docs/operate/upgrade-operator/#switch-to-rollingupdate-before-upgrading).

After a forced restore, verify `bao status`, `bao operator raft list-peers`, declared replica readiness, client login,
and representative application data before returning traffic. If the target remains sealed or leaderless, continue
with the corresponding recovery page.

## Pages in this section

- [Recover a restore in the Unknown phase](https://docs.kubebao.org/next/docs/operate/restore/recover-uncertain/index.md) · Inspect a restore that ended Unknown, complete recovery, and release management with Resume or Abandon.
- [Restore into a new cluster](https://docs.kubebao.org/next/docs/operate/restore/new-cluster/index.md) · Let the operator create a single-voter target, restore a snapshot into it, and retain or delete the target.
- [Restore a snapshot manually](https://docs.kubebao.org/next/docs/operate/restore/manual/index.md) · Apply a standard Raft snapshot to a separately provisioned cluster without an OpenBaoRestore request.
- [Prepare a recovery namespace](https://docs.kubebao.org/next/docs/operate/restore/prepare-namespace/index.md) · Prepare and approve a namespace where the operator may create restore targets.
- [Schedule restore tests](https://docs.kubebao.org/next/docs/operate/restore/tests/index.md) · Restore the latest backup into a disposable target on a schedule and report whether it applied.
- [Restore authentication](https://docs.kubebao.org/next/docs/operate/restore/authentication/index.md) · Keep operator and lifecycle JWT trust working after a snapshot replaces the target's auth configuration.
