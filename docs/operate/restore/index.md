# Restore a snapshot

OpenBao Operator 0.7.x · Stable · 0.7.1 · Source 53872f1cc402ca9e7753554ee75dcf81cd28b520

[Canonical page](https://docs.kubebao.org/docs/operate/restore/) · [Manual index](https://docs.kubebao.org/docs/llms.txt)

Choose a restore method or submit an OpenBaoRestore request for an existing cluster.

Operator backups contain standard OpenBao Raft snapshots. You can restore them through `OpenBaoRestore` or use the
OpenBao CLI on a cluster you provision yourself, including one without the operator.

## Choose a restore method

| Task | Page |
| --- | --- |
| Restore into an existing `OpenBaoCluster` | This page |
| Let the operator create the target | [Restore into a new cluster](https://docs.kubebao.org/docs/operate/restore/new-cluster/) |
| Restore with the OpenBao CLI, without `OpenBaoRestore` | [Restore a snapshot manually](https://docs.kubebao.org/docs/operate/restore/manual/) |
| A restore ended `Unknown` | [Recover an uncertain restore](https://docs.kubebao.org/docs/operate/restore/recover-uncertain/) |
| Keep operator and Job authentication working | [Restore authentication](https://docs.kubebao.org/docs/operate/restore/authentication/) |
| Prepare a namespace for new targets | [Prepare a recovery namespace](https://docs.kubebao.org/docs/operate/restore/prepare-namespace/) |
| Test backups on a schedule | [Schedule restore tests](https://docs.kubebao.org/docs/operate/restore/tests/) |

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
> - The executor stages and size-checks the whole snapshot before submitting it. With `expectedDigest`, it also
>   checks the SHA-256 digest. Without a digest, a key-only source can be replaced by another object.
> - On an existing cluster, the operator can confirm that OpenBao accepted the snapshot, not that it finished applying.
>   Such a restore ends `Unknown` and keeps the cluster held until an administrator acknowledges recovery.
> - The hold stops operator management. It does not stop running processes or client traffic.
> - After administrator `Resume`, the operator restarts voters and read replicas. The administrator still validates
>   restored data and repairs trust when needed.


## Before you begin

**Restore preflight**

- The target `OpenBaoCluster` exists in the same namespace as the restore request.
- Select the target profile before starting the restore. While a restore hold is active, the
  `openbao-protect-restore-execution` admission policy blocks changes to `spec.profile`.
- The voter and read-replica pools have [finished scaling](https://docs.kubebao.org/docs/operate/maintenance/#scale-with-the-parent-resource).
- The exact snapshot key exists and has been tested in an isolated restore rehearsal.
- The restore Job can reach object storage and the target cluster.
- For Hardened Azure Blob Storage, [verify the effective endpoint and redirects](https://docs.kubebao.org/docs/operate/backups/#verify-https-for-hardened-azure-blob-jobs)
  before creating the immutable restore request.
- Stop application traffic to all target voter and read-replica endpoints for the restore and recovery window.
- A restore JWT role or labeled static-token Secret grants update on `sys/storage/raft/snapshot`. Grant update on
  `sys/storage/raft/snapshot-force` only when the identity must support `force: true`.
- The operator can [authenticate after the restore](https://docs.kubebao.org/docs/operate/restore/authentication/) and read Raft membership. A static token
  authenticates only the restore Job. If the operator cannot read membership, `Resume` keeps the cluster on hold.
- The storage identity is bound to the generated `<cluster>-restore-serviceaccount` or supplied explicitly.
- Prevent an upgrade or backup from running concurrently.
- No restore from an older operator release is still in flight. Upgrade the operator and executor images together.


For S3, grant the restore identity read access to the snapshot and its metadata. The 0.7.1 executor reads
the object directly. If it cannot read the object, preparation fails before submission. Only backup Jobs
can create missing S3 buckets with this executor.

Before you submit a request, check `OpenBaoRestore.spec.image`. If it is empty, the Job inherits
`OpenBaoCluster.spec.backup.image` from the target. If both fields are empty, the Job uses the
operator's default backup executor.

For Azure restores into Hardened targets and scheduled Azure tests from Hardened sources, use an executor
that supports `restore-azure-https`. The 0.7.0 executor rejects this mode before it reads the snapshot.
Verify the [image and connection settings](https://docs.kubebao.org/docs/operate/backups/#verify-https-for-hardened-azure-blob-jobs) for each reader.

For an S3 restore with a static OpenBao token, configure the 0.7.1 backup executor in the operator
Deployment. This includes mirrored images. Remove overrides or set the selected override to the exact
same image reference.

A mismatch fails the restore before execution commitment or Job creation. An interrupted preparation
can leave a hold from an earlier attempt. The operator retries cleanup if it cannot release the hold
and operation lock. Wait for both to clear, correct the image and create a new `OpenBaoRestore`.

These Jobs request `EXECUTOR_MODE=restore-read-only-source`. If the Deployment still selects the
0.7.0 executor, it rejects this mode at startup before contacting S3. S3 JWT restores still accept older
overrides. Update those images too. In its original restore mode, the 0.7.0 executor tries to create
the source bucket if `HeadBucket` fails, including when S3 denies access. Do not grant
`s3:CreateBucket` to work around this error.

By default, OpenBao verifies that the snapshot is compatible with the target cluster's Shamir or auto-unseal
configuration. The target must also be initialized and must not have `Upgrading=True`.

Before placing a restore hold on an existing cluster, the operator checks the StatefulSets that managed
`Resume` uses. This check also applies to `force: true`. The cluster must own each required StatefulSet.
Each must have the requested `spec.replicas` count and must not be terminating. If you disabled readers,
any remaining reader StatefulSet owned by the cluster must request zero replicas.

The operator keeps the operation lock and retries temporary API errors. It also retries a `Forbidden`
response when reading a restore token or storage Secret. In multi-tenant mode, the provisioner can
grant the controller access to the named Secret after validation starts. If access remains blocked,
check the provisioner and the controller's Secret permissions. To release the lock, [cancel the
request before commitment](#understand-authorization-and-cancellation).

If a required Secret is missing or fails validation, Kubernetes denies a required StatefulSet read,
or a required pool is missing or fails a check, the restore enters `Failed` before Job creation.
The operator then tries to release the operation lock and retries during cleanup if needed. Wait for the
lock to clear. Correct any access or workload errors and let scaling finish before you create a new
`OpenBaoRestore`.

For Hardened targets, configure explicit, port-scoped `spec.network.egressRules` on the target cluster and set
`credentialsSecretRef`, workload-identity metadata, or S3 `s3.roleArn` on the restore source.

For a Hardened target or a [disposable restore test](https://docs.kubebao.org/docs/operate/restore/tests/), a Secret that supplies the only S3
identity must contain both `accessKeyId` and `secretAccessKey`. This applies to both JWT and static-token
authentication. The operator checks both keys before creating the Job. The 0.7.1 executor checks
the mounted files again. When a role or workload identity supplies the credentials, the Secret can
contain only the CA certificate.

If you use the AWS SDK credential chain, upgrade the controller and executor together. Jobs from the
0.7.0 controller lack the setting that permits the 0.7.1 executor to use that chain.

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
[`spec.backup.restoreTest.maxSnapshotSizeBytes`](https://docs.kubebao.org/docs/operate/restore/tests/) setting on the source cluster.

## Prepare a cross-cluster restore

The target must unwrap the restored barrier keys with a compatible seal: for Transit, the same key and equivalent
endpoint, trust, and credentials. Keep source and target on the same OpenBao version; cross-version restores are
unqualified. Prepare JWT trust before taking the snapshot, as described in
[Restore authentication](https://docs.kubebao.org/docs/operate/restore/authentication/).

For a planned cutover, keep traffic on the source until the target is unsealed, has its expected leader and Raft
membership, accepts a real login, and returns representative data. Cut over traffic manually.

## Choose restore authentication

Prefer JWT authentication. If you omit `spec.jwtAuthRole` and self-init OIDC bootstrap is enabled, the restore
Job uses `openbao-operator-restore`. If the cluster bootstrapped a custom role with `spec.restore.jwtAuthRole`,
set `spec.jwtAuthRole` on the restore request to that role. Verify that the role accepts the
[restore ServiceAccount](https://docs.kubebao.org/docs/operate/restore/authentication/). With either a configured or a default JWT role, the Job ignores
`spec.tokenSecretRef` and omits the `restore-token` volume.

Keep the static token in a separate Secret. The Job mounts every key in the Secret referenced by
`spec.source.target.credentialsSecretRef`, including any static token stored there.

For an S3 restore to an existing cluster without a JWT role, you can use a static token. Create the Secret in
the restore namespace with both identity labels and a `token` key. Use JWT for other storage providers.
[New clusters](https://docs.kubebao.org/docs/operate/restore/new-cluster/) use a generated JWT role.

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


Set `spec.tokenSecretRef.name` to the Secret name. The Job passes the mounted file path
`/etc/bao/restore/token/token` to the executor in `BACKUP_TOKEN_PATH`. The operator rechecks the Secret's
identity labels before it commits a static-token Job. If the effective JWT role changes while the operator
prepares the Job, the operator retries with the current settings. If the default role is no longer available
and there is no token reference, the restore fails before Job creation. Keep the Secret and authentication
settings stable until the Job finishes.

## Create the restore request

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
  jwtAuthRole: openbao-operator-restore
```


The target shape is shared with backups. GCS uses `provider: gcs`, `bucket`, optional `gcs.project`, and a
`credentials.json` Secret. Azure uses `provider: azure`, `bucket` as its container, `azure.storageAccount`, and an
`accountKey` or `connectionString` Secret. The existing `azure.container` compatibility alias takes precedence
when nonempty; `bucket` remains required.

S3 uses `source.target.s3` for `region`, `usePathStyle`, and `roleArn`. Configured nested fields override the
top-level compatibility fields independently, including `false` addressing and an empty role override.
Omitted nested fields retain the top-level values and defaults. See [storage target configuration](https://docs.kubebao.org/docs/operate/backups/).

Apply the request once:

**apply** · Start the restore

```bash
kubectl apply -f restore.yaml
```


Admission requires the caller to have `restore` on the named target `OpenBaoCluster`. Referenced Secrets require
`get`; cloud identity metadata requires `usecloudidentities`; a custom restore image requires
`usecustomexecutables` or `usehelperimages`. The spec cannot be edited after creation; create a new request to change
restore intent.

## Understand authorization and cancellation

API acceptance authorizes one execution of the immutable request. The controller uses its own identity to prepare
and execute that work. Removing the submitter's `restore` permission or other delegated permissions does not cancel
an accepted request. The controller does not reauthorize the original submitter before creating the Job.

The request names a target in its namespace. During preparation, the controller records that target's UID in
`status.execution.targetUID`. It also binds the execution to the request UID, then records the Job and executor Pod
identities. A replacement target does not inherit a prepared execution. Before preparation, the named target can be
replaced. Referenced Secrets and ServiceAccounts are selected by name; API acceptance does not freeze their contents
or pin their UIDs. Set `expectedDigest` to bind the request to expected snapshot bytes.

To cancel accepted work, delete the request before `status.execution.stage` changes from `Prepared` to `Committed`.
You must have permission to delete the request. If deletion reaches the API server first, the stale commitment write
conflicts and the controller does not create the Job. If commitment wins, an existing-target or `Retain` restore can
proceed and admission rejects deletion until recovery permits it. A `Disposable` request permits deletion after
commitment, but its finalizer starts Job and target cleanup; that does not prove that snapshot submission was canceled.
Inspect the current request after either response; a client-side timeout does not prove cancellation.

After commitment, use the [uncertain-restore recovery procedure](https://docs.kubebao.org/docs/operate/restore/recover-uncertain/) when execution cannot be proved.
Revoking permission, deleting the Job, or restarting the controller does not authorize another submission.

## Monitor the lifecycle

**verify** · Watch restore and cluster state together

```bash
kubectl -n <namespace> get openbaorestore <restore-name> -w
kubectl -n <namespace> get openbaorestore <restore-name> -o yaml
kubectl -n <namespace> get jobs -l openbao.org/cluster=<cluster>
kubectl -n <namespace> get openbaocluster <cluster> -o yaml
```


`status.phase` moves through `Pending`, `Validating`, and `Running`, then ends at one of:

| Phase | Meaning | Next step |
| --- | --- | --- |
| `Failed` | Validation or the executor failed before submitting the snapshot. The hold is released. | Fix the cause and create a new request. |
| `Unknown` | The snapshot was submitted, or the outcome cannot be determined. The cluster stays held until recovery is released. | [Recover an uncertain restore](https://docs.kubebao.org/docs/operate/restore/recover-uncertain/). |

`RestoreConfigurationReady` reports the authentication, storage, Secret, and egress prerequisites the operator
can check. If preparation retries with a different authentication method, the operator updates this condition
before committing to create the Job.

`status.execution` records the operation ID and Job identity, and `status.submissionClaim` records the executor that
submitted. The operator retains the Job for inspection.

An existing-target or `Retain` request permits deletion after commitment only when it has failed before submission,
completed, or been acknowledged. Disposable cleanup retains its finalizer until cleanup completes or an administrator
accepts responsibility. Do not remove finalizers or the `openbao.org/restore-hold` annotation to bypass recovery.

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
`OperationLockOverride` condition, Warning Event, and audit signal. It does not acknowledge
`status.breakGlass`; that is a separate rollback-recovery decision.

After a forced restore, verify `bao status`, `bao operator raft list-peers`, declared replica readiness, client login,
and representative application data before returning traffic. If the target remains sealed or leaderless, continue
with the corresponding recovery page.

## Pages in this section

- [Recover an uncertain restore](https://docs.kubebao.org/docs/operate/restore/recover-uncertain/index.md) · Inspect a restore that ended Unknown, complete recovery, and release management with Resume or Abandon.
- [Restore into a new cluster](https://docs.kubebao.org/docs/operate/restore/new-cluster/index.md) · Let the operator create a single-voter target, restore a snapshot into it, and retain or delete the target.
- [Restore a snapshot manually](https://docs.kubebao.org/docs/operate/restore/manual/index.md) · Apply a standard Raft snapshot to a separately provisioned cluster without an OpenBaoRestore request.
- [Prepare a recovery namespace](https://docs.kubebao.org/docs/operate/restore/prepare-namespace/index.md) · Prepare and approve a namespace where the operator may create restore targets.
- [Schedule restore tests](https://docs.kubebao.org/docs/operate/restore/tests/index.md) · Restore the latest backup into a disposable target on a schedule and report whether it applied.
- [Restore authentication](https://docs.kubebao.org/docs/operate/restore/authentication/index.md) · Keep operator and lifecycle JWT trust working after a snapshot replaces the target's auth configuration.
