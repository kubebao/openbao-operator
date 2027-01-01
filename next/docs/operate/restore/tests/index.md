# Schedule restore tests

OpenBao Operator Next · Unreleased · Page revision c53c24c9138a88e708d573ad0495200f94fc8871

Tracks unreleased behavior on main. Do not use it as a stable production contract.

[Canonical page](https://docs.kubebao.org/next/docs/operate/restore/tests/) · [Manual index](https://docs.kubebao.org/next/docs/llms.txt)

Restore the latest backup into a disposable target on a schedule and report whether it applied.

`spec.backup.restoreTest` restores the latest successful backup into a disposable
[new cluster](https://docs.kubebao.org/next/docs/operate/restore/new-cluster/) on a schedule or after a number of backups. The result is recorded on the source
cluster and exported as metrics.

> **NOTE · Guarantees and limits**
>
> - A test passes when the snapshot digest recorded by the backup matches before submission, and the target then
>   reports the source cluster ID, version, and healthy leadership.
> - It does not test logins or read stored secrets.
> - One test runs at a time. Status keeps the last result only, not a history.
> - The destination namespace is in the source's Kubernetes cluster. For another Kubernetes cluster, create a
>   [restore request there](https://docs.kubebao.org/next/docs/operate/restore/new-cluster/#restore-in-another-kubernetes-cluster).
> - Operator retention protects the snapshot under test. Bucket lifecycle rules and external retention tools do not
>   know about it.


## Before you begin

Check [where the source writes audit files](https://docs.kubebao.org/next/docs/operate/restore/#check-the-audit-paths-in-the-snapshot). If the device
uses a dedicated volume, [prepare a separate audit claim](https://docs.kubebao.org/next/docs/operate/restore/new-cluster/#mount-a-destination-audit-claim)
and set `spec.backup.restoreTest.clusterTemplate.auditFileStorage` on the source. Include the file
devices from `spec.audit` in `auditFileStorage.devices`. The person configuring the schedule needs
`use` on that PVC in the destination namespace. Each test leaves its Pod directory
on the claim after cleanup. Include those records in your retention and capacity planning.
Verify audit delivery separately on a retained target. A test can pass with an empty audit file.

1. Prepare and approve a destination namespace. See [Prepare a recovery namespace](https://docs.kubebao.org/next/docs/operate/restore/prepare-namespace/).
2. Prepare destination storage credentials and access to the original unseal key. The configured unseal provider must
   decrypt the source snapshot. Storage connection settings come from the source backup configuration; `credentialsSecretRef` selects
   the destination credentials. Backup writer roles and workload identity metadata are not inherited.
   Select destination `credentialsSecretRef` or an existing reader `serviceAccountName`, even when the backup uses ambient credentials.
   For S3, a test that selects only a reader Secret requires both `accessKeyId` and `secretAccessKey`.
   To use the reader ServiceAccount's cloud identity, set `serviceAccountName` even if you supply a Secret for the CA certificate.
3. Give the person configuring the test permission in the destination namespace to create restores and clusters,
   perform restores, `get` the referenced Secrets, and `use` the StorageClass and any ServiceAccount. Custom images
   and workload identities need their usual delegation permissions there.

For Azure, [verify the reader's effective endpoint, certificate chain and executor image](https://docs.kubebao.org/next/docs/operate/backups/#verify-https-for-hardened-azure-blob-jobs).
A Hardened source requires verified HTTPS and a declared storage method even when the disposable target uses
Development. The operator checks the reader before provisioning the target and again before placing a new hold.
If the reader Secret is empty or contains only a CA certificate, configure the reader's workload identity or
select its federated ServiceAccount with `serviceAccountName`. The generated default ServiceAccount alone
does not select workload identity.

Static credentials take precedence. The reader's `connectionString` can select a different endpoint from
the writer's. For shared keys and connection strings, add the reader's private CA to its own Secret under
`caCert`. Token credentials use the executor's system trust store and require a supported Azure endpoint.
Repairing a reader Secret does not restart the validation or preparation deadline.

The source must record the Azure test request UID before the target validation deadline. While the request
reports `AwaitingSourceBinding`, check whether source reconciliation is paused. If the deadline expires, the
request fails with `TargetBootstrapTimedOut` without creating a target.

The operator checks the source identity, profile and reserved snapshot before provisioning the Azure test
target. It checks them again before and after confirming the target hold. If a check detects a change or an
older scheduled test lacks the source profile, the test fails with `AzureRestoreTestSourceInvalid`. Check the
source reservation and let the updated operator schedule a new test. The source annotations are immutable.

For cloud workload identity, create a dedicated storage-reader ServiceAccount in the destination namespace and
configure its federation before enabling the test. Select it with `serviceAccountName`. The account name stays the
same across generated targets. The operator reads this account but does not create, modify, adopt, or delete it.
Configure `roleArn` for an S3 reader role or `workloadIdentity` for reader metadata. Any requested ServiceAccount
annotations must already exist on the account; `workloadIdentity.podLabels` applies to the executor Pod.

Tests inherit storage connection settings, including `target.s3.region` and `target.s3.usePathStyle`. They remove
both the top-level and nested backup writer roles before applying the independent `restoreTest.roleArn` reader
selection. A nested writer role cannot override the reader selection or survive when the reader uses another identity.

Grant the reader only the storage permissions needed to download the snapshot. Keep upload and retention deletion
permissions on the backup writer. Grant the configuring user `use` on the selected destination ServiceAccount and
`usecloudidentities` in the destination when configuring cloud identity metadata.

Each target has its own request-specific Role and RoleBinding. Cleanup removes those grants and leaves the reader
ServiceAccount in place. Use a separate reader account for each trust domain; runs using the same account share its
Kubernetes and cloud principal. Submission claims still require a Pod-bound token and the executor's original Job.

## Configure a trigger

Add `restoreTest` beneath `spec.backup`. Use either `everySuccessfulBackups` or a five-field UTC cron `schedule`.

Each test uses an 8 GiB snapshot limit by default. Set `restoreTest.maxSnapshotSizeBytes` to allow a larger object;
the operator copies the limit into each generated restore request and reserves matching scratch storage.
For example, `17179869184` permits up to 16 GiB and requests 18151 MiB of ephemeral storage. If the latest snapshot
exceeds the selected limit, the operator reports `SnapshotTooLarge` and does not create a test request. Increasing
this limit does not extend preparation deadlines. Rehearse the selected size and check destination capacity and quotas.

The backup must come from a stable OpenBao release from 2.7.0 onward. For an older source, upgrade it and create a
new backup before enabling restore tests.

Omit `clusterTemplate.version` to use the source version recorded with each successful backup. Each generated restore
request pins that version before it starts. A source upgrade does not require a separate restore-test configuration
change, and a running test keeps its original version. The current source cluster version does not replace the
version recorded with an older backup.

Snapshot metadata must contain a canonical version such as `2.7.2`, without a `v` prefix. A backup recorded as
`v2.7.2` is rejected even when the version pin is omitted. Use a source image that reports the canonical version
and create a new backup.

To pin a version, set `clusterTemplate.version`. The test waits with `NoCompatibleSnapshot` until the latest backup
has that exact version. Custom `clusterTemplate.image` values require a matching version pin. The operator checks
the target's reported version before submitting the snapshot; it does not rewrite custom image references.
Versions with build metadata, such as `2.7.2+build.1`, require an explicit image and matching version pin because
`+` cannot appear in a container image tag.

For any KMS seal plugin distributed as an OCI image, set
`spec.backup.restoreTest.clusterTemplate.configuration.plugin.autoDownload: true`. The operator copies these settings
to the generated restore request and target. The template does not inherit plugin settings from the source cluster.
See [Configure target plugin downloads](https://docs.kubebao.org/next/docs/operate/restore/new-cluster/#create-the-request) for registry and preinstalled-binary requirements.

To select the temporary target's client Service families, set `clusterTemplate.service.ipFamilyPolicy` and
`clusterTemplate.service.ipFamilies`. For example, `RequireDualStack` with `[IPv6, IPv4]` requires both families with
IPv6 first. The target uses these destination settings independently of the source cluster's Service configuration.
Omit `clusterTemplate.service` to keep the internal headless Service only, or set `service: {}` to create a client
Service with Kubernetes defaults. See [Select destination Service IP families](https://docs.kubebao.org/next/docs/operate/restore/new-cluster/#select-destination-service-ip-families).

```yaml
restoreTest:
  everySuccessfulBackups: 7
  # Alternatively: schedule: "0 4 * * 0"
  namespace: recovery-tests
  credentialsSecretRef:
    name: recovery-storage
  # For an existing reader account, including cloud workload identity:
  # serviceAccountName: snapshot-reader
  # roleArn: arn:aws:iam::123456789012:role/snapshot-reader
  cleanupAfterSeconds: 300
  clusterTemplate:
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

Targets get generated names and require `OperatorManaged` TLS. `cleanupAfterSeconds` keeps a target for inspection
after application is confirmed, up to 24 hours. The default is immediate cleanup. The operator also attempts
cleanup after a failure. If it cannot verify ownership of the remaining resources, a destination administrator
must [resolve blocked cleanup](https://docs.kubebao.org/next/docs/operate/restore/new-cluster/#resolve-blocked-cleanup).

Removing `restoreTest` stops new runs and removes the metrics. A running test still finishes cleanup, and the last
result stays in status.

## Change the source profile

For Azure, S3 and GCS, the restore execution admission policy blocks changes to the source cluster's
`spec.profile` while `status.backup.restoreTest.active` exists. The reservation starts before the operator
creates the restore request. Removing the schedule or the backup configuration does not release it.

Wait for cleanup to clear `active` before changing the profile. For `RequestMissing` or `RequestReplaced`,
follow [Release an uncertain run](#release-an-uncertain-run).

## Read the result

Replace `<source-namespace>` and `<source-cluster>` with the source namespace and cluster name.
Use `jq` to check which run the operator observed and whether a previous acknowledgement remains.

**inspect** · Identify the scheduled test and the source resource version

```bash
kubectl -n <source-namespace> get openbaocluster <source-cluster> -o json | jq '{
  uid: .metadata.uid, resourceVersion: .metadata.resourceVersion,
  acknowledgement: .metadata.annotations["openbao.org/restore-test-acknowledge"],
  test: .status.backup.restoreTest
}'
```


Match the destination and key to the snapshot you intended to test. A disposable request can report
`Unknown` with `status.target.appliedAt` set while cleanup runs. Check `spec.targetLifecycle` before
acting on a message about retained targets. Do not send `Resume` to a disposable target.

On the source cluster, wait for `status.backup.restoreTest.active` to clear. A passing result can appear
before the operator releases the reservation. Check these fields in `status.backup.restoreTest`.

- `last.outcome` is `Passed` or `Failed`. `last.reason` and `last.message` retain a bounded diagnostic after cleanup.
- `last.namespace`, `last.key`, and `last.digest` identify the destination and pinned snapshot. The digest is present
  when the test request was observed or its creation was definitively rejected.
- `lastSuccessTime` keeps the latest pass across later failures.
- `active` names the running test's `OpenBaoRestore` and the snapshot key.
- The `Passed` condition explains the current state.

| Metric | Meaning |
| --- | --- |
| `openbao_restore_test_success{namespace,name}` | 1 if the latest test passed, 0 if it failed |
| `openbao_restore_test_last_success_timestamp_seconds` | Time of the latest pass, or 0 |

Alert on the age of the last-success timestamp. A past pass does not show that tests still run.

| `Passed` reason | Meaning | Action |
| --- | --- | --- |
| `Running` | A test is in progress. | None. |
| `NoCompatibleSnapshot` | The latest backup lacks source metadata, has an unsupported source version, or does not match the template. | Upgrade older sources to a stable release from 2.7.0 onward and create a new backup. For supported backups, align the version pin and any custom image with the recorded version. Omit the pin only when no custom image is configured; build metadata requires both an explicit matching image and pin. |
| `InvalidSchedule` | The cron expression cannot be parsed. | Fix `schedule`. |
| `StorageIdentityRequired` | The test has no destination reader configuration. | Configure destination `credentialsSecretRef` or an existing reader `serviceAccountName`. Cloud metadata requires `serviceAccountName`. |
| `DestinationRejected` | Admission rejected the test request, for example a missing namespace approval or permission. A pre-check rejection consumes no run; a rejection at creation records `Failed`. | Fix the namespace or permissions. The next due run proceeds. |
| `CleanupBlocked` | The test target's cleanup failed. No further test starts. | Resolve it as in [Resolve blocked cleanup](https://docs.kubebao.org/next/docs/operate/restore/new-cluster/#resolve-blocked-cleanup). |
| `RequestMissing` | The operator could not confirm that the test request was created, for example after an API timeout. It never retries, so no further test starts and source deletion waits. | Inspect the destination, make sure no older controller is still running, then acknowledge the exact run as described below. |
| `RequestReplaced` | An object the operator did not create holds the test request's name. | Inspect the replacement and its owner, then acknowledge the exact run as described below. |

After the operator records the request UID, deletion or replacement ends the run. The operator keeps any result
it already saved for that run, including a pass. If it has no result, it records `Failed`. It leaves a replacement
request alone.

## Release an uncertain run

Use this procedure only for `RequestMissing` or `RequestReplaced`. You need patch access and the
`restore` verb on the source cluster, plus admission permissions for its configured resources.

1. [Read the source status](#read-the-result). Record the source UID and the active run's name, key and namespace.
   Inspect the destination for a late request or a replacement. Do not delete an object whose ownership is unclear.
2. Stop any older controller that could complete a delayed creation. Take responsibility for remaining destination
   resources. The acknowledgement cannot release cleanup of a recorded request or delete a replacement.
3. Read the source status again. Stop if the UID, active run or reason changed. Check any prior acknowledgement
   with the administrator who made it. Replace `<run-name>` with the verified `active.name` and use the latest
   `metadata.resourceVersion` from that same read.

   **recover** · Release only the reviewed restore test

   ```bash
   kubectl -n <source-namespace> annotate openbaocluster <source-cluster> \
     --resource-version='<resource-version>' 'openbao.org/restore-test-acknowledge=<run-name>/Release'
   ```


   If the resource changed or an acknowledgement already exists, stop and check the run again.
   A consumed acknowledgement cannot release a later run. Remove it only after confirming that release.
4. Check that the run cleared from `active` and that `last.name` matches the run with
   `last.reason=AdministratorReleased`. Release also works when testing is disabled or the source is being deleted.

An enabled schedule can start a later due run after release. Preserve external logs if you need detailed provider or
executor errors: the operator keeps only one sanitized result and deletes the test request and target.

To run a single test from a separate recovery cluster, create a disposable `OpenBaoRestore` with the source identity,
version, and digest as in [Restore into a new cluster](https://docs.kubebao.org/next/docs/operate/restore/new-cluster/).
