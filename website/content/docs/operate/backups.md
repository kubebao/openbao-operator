---
title: Back up a cluster
description: Schedule Raft snapshots, choose storage and OpenBao identities, trigger a backup, and verify the result.
weight: 10
verifiedBy:
  - internal/service/upgrade/rolling/snapshot_workflow.go
  - cmd/bao-backup/backup_flow.go
  - cmd/bao-backup/storage_config.go
  - internal/adapter/storage/s3.go
  - internal/adapter/storageenv/azure_identity.go
  - internal/service/backup/config_storage.go
  - internal/service/workloadidentity/azure.go
  - internal/app/openbaocluster/prerequisite_status.go
  - internal/app/openbaocluster/statusops/blocked_policy.go
  - internal/app/openbaocluster/statusops/condition_contract.go
  - api/v1alpha1/openbaocluster_operations_types.go
  - api/v1alpha1/openbaocluster_status_types.go
  - api/v1alpha1/restore_test_types.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - internal/controller/openbaocluster/split_reconcilers.go
  - internal/service/backup/manager_reconcile.go
  - internal/service/backup/manager_effects.go
  - internal/service/backup/manager_status.go
  - internal/service/backup/attempt_receipt.go
  - internal/service/opslifecycle/job_ownership.go
  - internal/platform/resourceownership/ownership.go
  - internal/platform/constants/annotations.go
  - internal/port/backup/preupgrade.go
  - internal/service/backup/job.go
  - internal/service/backup/job_builder.go
  - internal/service/backup/jobenv/build.go
  - internal/service/backup/job_reservation.go
  - internal/service/backup/retention_reservation.go
  - internal/service/backup/manager_decision.go
  - internal/service/backup/manager_jobs.go
  - internal/service/backup/snapshot_summary.go
  - internal/service/backup/storage_endpoint_guard.go
  - internal/adapter/storage/credential_http.go
  - internal/adapter/storage/gcs.go
  - internal/adapter/storage/gcs_service_account.go
  - internal/adapter/storage/endpoint_request_guard.go
  - test/integration/backup_manager_test.go
  - test/integration/backup_submission_test.go
  - test/integration/backup_attempt_receipt_test.go
  - internal/service/backup/manager_trigger.go
  - internal/service/backup/retention_lifecycle.go
  - internal/service/backup/retention_job.go
  - cmd/bao-backup/main.go
  - cmd/bao-backup/retention_flow.go
  - internal/service/workloadidentity/readiness.go
  - internal/service/backup/manager_trigger_test.go
---

The operator creates a transient Job for each due or manually requested backup. The Job authenticates to OpenBao,
streams a Raft snapshot to object storage, and records the result on `status.backup`. Snapshot bytes do not pass
through the controller.

The stored object is a standard OpenBao Raft snapshot. Recovery can use an [operator-managed restore](../restore/)
or a [manual restore](../restore/manual/) into a separately provisioned cluster. An operator installation is not
required for the manual path.

## Before you begin

Prepare two independent identities:

1. An OpenBao identity that can read `sys/storage/raft/snapshot`. Prefer a JWT role bound to the generated
   `<cluster>-backup-serviceaccount`; use `tokenSecretRef` only as a compatibility path.
2. An object-storage identity. Use `credentialsSecretRef`, workload-identity metadata, or S3 `s3.roleArn`.

When both `spec.selfInit.enabled` and `spec.selfInit.oidc.enabled` are true, backups use the default
`openbao-operator-backup` role if you omit `jwtAuthRole`. The operator creates the role and policy during
bootstrap only if you configure `spec.backup` before initialization. If you add backups later, make sure the
role and policy exist in OpenBao.

Scheduled backups and pre-upgrade snapshots use the configured or default JWT role even if the Secret in
`tokenSecretRef` is missing. If neither role applies, you must supply an existing token Secret.

Hardened clusters also require explicit, port-scoped `spec.network.egressRules` and an explicit storage identity. See
[Configure network policy](../../configure/network/).

## Configure an S3 backup

This `OpenBaoCluster` fragment schedules a daily snapshot at 03:00 UTC. It assumes self-init OIDC and an
S3 bucket in `us-east-1`. Replace the bucket, region, endpoint and prefix for your deployment. Review
[retention and deletion](#set-retention-and-pre-upgrade-snapshots) before using a bucket with existing data.

Have the storage owner create `s3-backup-credentials` in the workload namespace with `accessKeyId` and
`secretAccessKey`. Give the backup identity only the required bucket and prefix permissions.
Use an independent read-only identity for verification. See [storage options](#choose-a-storage-provider)
for temporary credentials, private endpoints and other providers.

{{< command label="configure" title="Schedule an S3 snapshot" >}}
spec:
  backup:
    schedule: "0 3 * * *"
    target:
      provider: s3
      endpoint: https://s3.amazonaws.com
      bucket: openbao-backups
      s3:
        region: us-east-1
      pathPrefix: clusters
      credentialsSecretRef:
        name: s3-backup-credentials
    retention:
      maxCount: 14
      maxAge: 336h
{{< /command >}}

Merge the fragment into the cluster manifest and submit it through the system that owns the resource.
Check [delegated permissions](#delegate-configuration-safely) if admission rejects the change.

The operator evaluates the five-field cron expression in `schedule` in UTC, including after a restart.
Set the provider explicitly. The default is `s3`.

The operator persists the first scheduled run in `status.backup.nextScheduledBackup` before it waits for that run.
The deadline survives reconciliation and controller restarts. Check `status.backup.lastBackupTime` and
`status.backup.lastBackupName` to verify that a scheduled backup succeeds.

When you change `spec.backup.schedule`, the operator selects the next occurrence of the current cron expression.
It preserves a persisted overdue deadline if that deadline also matches the current expression, so one missed
occurrence can still run after a restart or schedule edit. Changing the schedule does not replace an active backup Job.
You do not need a manual backup to activate a changed schedule.

## Trigger and verify a backup

Use `kubectl` and `jq` for the cluster checks. Replace `<namespace>` and `<name>` with the workload namespace
and cluster name. Use the same shell for this procedure. The operator creates Jobs directly.

1. Record the cluster UID, current backup time, object key and any outstanding request.

   {{< command label="inspect" title="Check readiness and outstanding backup work" >}}
   kubectl -n <namespace> get openbaocluster <name> -o json | jq '{
     uid: .metadata.uid, generation: .metadata.generation, observed: .status.observedGeneration,
     request: .metadata.annotations["openbao.org/trigger-backup"], lock: .status.operationLock,
     readiness: [.status.conditions[]? | select(.type=="BackupConfigurationReady")],
     backup: .status.backup
   }'
   {{< /command >}}

   Wait for `BackupConfigurationReady=True` at the current generation. If the cluster is paused, has a restore
   hold or shows an operation lock or pending request, resolve that work first. Do not overwrite another request.

2. Submit a unique request. Keep the printed value. If submission fails or times out, repeat step 1 before
   taking another action.

   {{< command label="apply" title="Request one manual backup" >}}
   trigger="manual-$(date -u +%Y%m%dT%H%M%SZ)-$$"
   printf '%s\n' "$trigger"
   kubectl -n <namespace> annotate openbaocluster <name> "openbao.org/trigger-backup=$trigger"
   {{< /command >}}

3. Repeat step 1. When `status.backup.lastHandledManualTrigger` matches `$trigger`, the controller has
   recorded an attempt. Find its Job while the receipt is still available.

   {{< command label="inspect" title="Match the request to its Job and object key" >}}
   kubectl -n <namespace> get jobs -l openbao.org/cluster=<name> -o json |
     jq --arg trigger "$trigger" '.items[] |
       select((.metadata.annotations["kubebao.org/backup-attempt"] | fromjson?).manualTrigger == $trigger) |
       {job: .metadata.name, uid: .metadata.uid, owner: .metadata.ownerReferences,
        key: .metadata.annotations["openbao.org/backup-key"], conditions: .status.conditions}'
   {{< /command >}}

   Match the controller owner UID to the cluster UID. Record the Job UID and key. Wait for `Complete=True`.
   On failure, inspect [the stage that stopped](#find-where-a-running-backup-is-waiting). If the Job is gone,
   [review the receipt and recovery rules](#interpret-manual-backup-receipts) before submitting another request.

4. Repeat step 1. Require a later `lastBackupTime` and a `lastBackupName` equal to the Job's key. Save the
   bucket, key and `latestSnapshot` together in a protected recovery record. It contains the source cluster ID,
   version, size and digest. A later backup can replace this evidence. Stop if the values are missing or refer
   to another backup. [Establish the source and digest independently](../restore/#find-the-snapshot-digest).

5. Verify the stored object. For the AWS example, use the AWS CLI with the reader identity. Replace `<bucket>`
   and `<key>` with the recorded values. Work on an approved encrypted volume with room for the snapshot.
   The download contains sensitive data.

   {{< command label="verify" title="Download the recorded object into a private directory" >}}
   snapshot_dir=$(mktemp -d ./snapshot-check.XXXXXXXX) &&
     aws s3api get-object --region us-east-1 --bucket '<bucket>' --key '<key>' "$snapshot_dir/backup.snap"
   {{< /command >}}

   Stop if the download fails. Compute the size and SHA-256 digest of the downloaded bytes.

   {{< command label="verify" title="Compare snapshot bytes with the saved source report" >}}
   wc -c < "$snapshot_dir/backup.snap"
   openssl dgst -sha256 "$snapshot_dir/backup.snap"
   {{< /command >}}

   Match the byte count to `latestSnapshot.size` and the hexadecimal hash to the part of `latestSnapshot.digest`
   after `sha256:`. If either differs, quarantine the copy and investigate. Never substitute a new digest to
   make a mismatch pass. Dispose of the local copy under your data-handling policy after verification.

6. Verify a separate scheduled run after `nextScheduledBackup`. Check its Job, key and stored object as above.
   [Choose an isolated target](../restore/#choose-a-restore-method) that supports the source audit paths.
   Restore the snapshot and verify a known record before relying on it for recovery.

## Choose a storage provider

| Provider | Required target fields | Secret keys |
| --- | --- | --- |
| S3 | `endpoint`, `bucket`; `s3.region` defaults through the compatibility field to `us-east-1` | `accessKeyId`, `secretAccessKey`; optional `sessionToken`, `region`, `caCert` |
| GCS | `bucket`; optional `gcs.project` and endpoint | `credentials.json` |
| Azure | `bucket`, `azure.storageAccount`; optional endpoint | `accountKey` or `connectionString` |

`bucket` is required for every provider. Azure uses it as the container name. The existing `azure.container` field
remains a compatibility alias; a nonempty value takes precedence over `bucket`. Use `bucket` alone in new manifests.

For S3, group `region`, `usePathStyle`, and `roleArn` under `target.s3`. Each configured nested field overrides its
top-level compatibility field. Omitted nested fields use the top-level value, including its existing CRD default.
The nested block has no defaults: `s3: {}` preserves the compatibility values, `s3.usePathStyle: false` overrides
top-level `true`, and `s3.roleArn: ""` disables the top-level role path. An empty `s3.region` uses `us-east-1`.
Existing top-level S3 manifests remain supported. The `s3` block is accepted only for `provider: s3`.

For S3 backups, including pre-upgrade snapshots, the executor tries to create the destination bucket if the
bucket check fails. Retention lists the existing bucket and never creates it. If the bucket is missing or the
storage identity cannot list it, retention fails without changing the backup result.

For Azure, `target.endpoint` is the complete Blob service URL. The operator uses it without adding the storage
account name. Omit it to use `https://<storageAccount>.blob.core.windows.net`, including when private DNS resolves
that hostname to a private endpoint. For Azurite, include the account path, for example
`http://azurite.azure.svc.cluster.local:10000/devstoreaccount1`. A credential Secret's `connectionString` supplies
its own endpoint and takes precedence over `target.endpoint`.

### Check the GCS service account key

Before upgrading the backup executor, check the Google Cloud Storage (GCS) keys for backups,
pre-upgrade snapshots, retention, restores and scheduled restore tests. In both Development and Hardened,
the updated executor checks a nonempty mounted `credentials.json` before it requests a token.
The controller can still create the Job with an invalid file.

1. Use a `service_account` key. Replace files that also contain a top-level `web` or `installed` OAuth client.
   Keep the file contents out of logs and terminal output.
2. Omit `token_uri`, set it to `""`, or specify exactly `https://oauth2.googleapis.com/token`. The first
   two forms use the same Google endpoint. The executor rejects duplicate or differently capitalized
   `token_uri` keys. It also rejects `null`, changes in URL case, whitespace, explicit ports (including
   `:443`), query strings and fragments.
3. Allow the Job to reach that endpoint directly over HTTPS using its system trust store. The token exchange
   rejects every redirect, including one back to the same URL. A storage endpoint or `caCert` cannot
   redirect the exchange or add trust roots for it.

If a file fails these checks, replace it in the referenced Secret and verify that the Job mounts the
intended nonempty file. A missing, unreadable or zero-length file can still select Application Default
Credentials (ADC). This change leaves ADC and anonymous emulators unchanged. Object requests follow
the separate storage rules below.

### Verify the storage endpoint and certificate

The updated executor verifies the storage certificate for GCS OAuth and Azure token credentials
against the executor's system trust store. Before upgrading, verify that the storage endpoint and any
redirects for object requests use the same HTTPS host on port 443:

- For authenticated GCS, omit the endpoint to use `storage.googleapis.com`, or specify that host or
  `storage.mtls.googleapis.com`. Anonymous GCS emulators can use a custom URL.
- For Azure token credentials, use the configured account's standard Blob host under `blob.core.windows.net`,
  `blob.core.usgovcloudapi.net`, or `blob.core.chinacloudapi.cn`. For private endpoints, use private DNS with
  the account's standard hostname. Azurite supports shared-key credentials.

For S3, anonymous GCS, and Azure shared-key or connection-string access, add a private storage CA under `caCert`
in the referenced storage Secret. The executor adds the PEM bundle to its system trust roots. The bundle is
separate from the OpenBao API CA. Keep `insecureSkipVerify` disabled.

A `caCert` entry alone does not select static credentials. Retain the required role or workload-identity configuration.
For AWS and Azure, the storage target's `caCert` and `insecureSkipVerify` settings apply only to storage requests.
HTTPS requests to credential providers verify certificates against the system trust store.

Before upgrading to a release that separates storage and credential trust, check that each HTTPS credential endpoint
serves a valid certificate for its hostname. If the endpoint uses a private CA, add that CA to the system trust store
of each backup, restore, or retention Job container that contacts it. Changing the controller's trust store does not
update the Job containers.

For S3, a nonempty `region` entry in the storage Secret takes precedence over the target region for backup, restore,
and retention Jobs. An absent or blank entry uses the configured target region, then `us-east-1` when no region is
configured. A region-only Secret does not select static authentication. The provider credential chain still applies.

For platform workload identity, set `target.workloadIdentity.serviceAccountAnnotations` and, when required,
`target.workloadIdentity.podLabels`. For S3 web identity, the effective `target.s3.roleArn` or compatibility
`target.roleArn` projects an STS token and configures the
Job explicitly.

{{< callout type="warning" title="Storage identity is separate from unseal identity" >}}
Backup Jobs use their own ServiceAccount. A cloud identity attached to the OpenBao workload is not inherited by the
backup Job. Bind the generated backup ServiceAccount or supply storage credentials deliberately.
{{< /callout >}}

## Verify HTTPS for Hardened Azure Blob jobs

Hardened clusters require verified HTTPS for Azure Blob Storage. This applies to scheduled
and manual backups, pre-upgrade snapshots, retention, and restores
into Hardened clusters. A [scheduled restore test](../restore/tests/) from a Hardened source keeps this requirement
even though the disposable target uses Development. Development clusters can use HTTP emulators with shared keys or connection strings.

### Select a storage identity

Before creating a Job, the operator checks the referenced storage Secret. It ignores blank values and selects
the first available method in this order.

1. A `connectionString` with an account key or a shared access signature (SAS).
2. A base64-encoded `accountKey`.
3. Workload identity declared by `target.workloadIdentity.serviceAccountAnnotations` or
   `target.workloadIdentity.podLabels`. Set at least one entry. A scheduled restore test can also select
   [its own reader ServiceAccount](../restore/tests/).

An empty Secret or a Secret with only `caCert` requires a workload identity declaration. If the selected
credential is malformed, the operator stops preparation. It does not try the next method. When
`BackupConfigurationReady=False` reports `CredentialsSecretInvalid`, check the account, container and
endpoint as well as the writer Secret. Correct the setting identified in the condition message.
The operator checks the local configuration only. Verify the Azure principal and its permissions
with a backup and a restore test.

The Job records the method and a digest of the configured account, effective Blob service URL and container.
The executor checks the mounted files against that selection before contacting storage. You can rotate a key
or SAS for the same destination. Changing methods, including switching between a key and a SAS in a connection
string, requires a new Job. Adding a higher-priority credential can also change the method. If execution
stops because the selection changed, check the operation's status before starting another operation.

### Prepare for an upgrade

Before upgrading a Hardened installation or creating an Azure restore request, complete these checks.

1. Check each writer and reader Secret separately. Use the configured `azure.storageAccount` for `AccountName`
   and any account-specific Blob host. Remove duplicate fields and conflicting credentials from the connection
   string. Keep the SAS in `SharedAccessSignature`. Use a service URL without user information, query or fragment.
2. Check the URL the SDK uses. If the storage Secret has a `connectionString`, use its `BlobEndpoint` or the endpoint
   derived from the connection string. Otherwise, use `target.endpoint` or the default Azure Blob URL. Update the
   connection string or target if it selects HTTP. Disable `insecureSkipVerify`.
3. From a workload subject to the Job's network policy, verify that the effective endpoint and every redirect use
   HTTPS with a certificate trusted by the executor. With shared-key or connection-string authentication, include
   the storage Secret's `caCert` if you use a private CA. With token credentials, install the CA in the executor's system trust store.
   Update the target cluster's port-scoped `spec.network.egressRules` for the HTTPS destinations and ports as needed.
4. Identify every executor image that must match the new controller. Check the operator's backup image, any
   registry mirror, `OpenBaoCluster.spec.backup.image` and `OpenBaoRestore.spec.image`. A scheduled restore test
   copies the source backup image override.
5. If you build your own executor, verify that it checks the storage selection and enforces verified HTTPS
   on every Blob request and redirect in `backup-azure-identity`, `restore-azure-identity` and
   `retention-azure-identity` modes. The operator cannot verify a custom binary from its image name.

The bundled 0.7.1 executor rejects the new modes before accessing storage. The updated executor rejects
the previous `*-azure-https` modes because those Job templates lack the storage selection. Existing Job
templates do not change. Let active operations finish with their original images.

If you update a pinned executor separately from the controller, a scheduled backup can start between the two
updates. The Job can fail and still count as the scheduled attempt. Plan the upgrade between scheduled backups.
A pause can delay a backup, and the controller does not replay every missed occurrence.

1. Verify a recent snapshot for each affected cluster. Stop submitting backup, restore and upgrade requests.
   Wait for active backups, retention, restores, restore tests and upgrades to finish.
   Record each cluster's UID, `spec.backup.schedule`, the upgrade window in UTC and any overdue
   `status.backup.nextScheduledBackup`. Save the evidence for step 5 privately now and as each Job finishes.
   Retention can remove snapshots. Jobs are eligible for cleanup one hour after completion.
   Keep full receipts, object keys, logs and credentials out of shared reports.
2. Before the first image change, [pause reconciliation](../maintenance/#pause-reconciliation-for-a-bounded-repair)
   for **all affected clusters**. Set `spec.paused` to `true` in the desired state. For each cluster, wait for
   `Available=Unknown` with reason `Paused` and an `observedGeneration` that matches `metadata.generation`.
3. Check again for active operations and Jobs. A reconciliation already in progress can still submit a Job.
   If a Job started on a cluster you just paused, resume that cluster with the original versions.
   Wait for completion, then repeat the pause and checks.
4. Keep the pause while you update the controller and image overrides. Verify the controller rollout and the
   selected executor images. Resume only the clusters you paused for this upgrade.
5. Record the actual pause and resume times. For each cluster, list every UTC occurrence from the start
   of the upgrade through the first scheduled time after you resume. Include any earlier overdue occurrence.
   Check each occurrence separately.

   - Find the backup Job in the cluster namespace. Its controller reference must match the `OpenBaoCluster`
     name and UID. The `openbao.org/owner-uid` annotation must match the same UID.
   - Read the JSON receipt in the Job's `kubebao.org/backup-attempt` annotation. Match `scheduledTime` to
     the due time. Exclude receipts with `manualTrigger`, even if the Job has the scheduled backup label.
   - Confirm the Job has `Complete=True`. Verify the stored snapshot in the account and container used by
     that Job. Its `openbao.org/backup-key` annotation gives the full object key, including any path prefix.
   - Match the Pod's controller reference to the Job UID. If several Pods ran, compare the snapshot's
     SHA-256 digest with `digest` in each successful backup container's termination message.
     Use the matching container's `startedAt` and `finishedAt` to check for delays. These times bound
     the transfer. The key timestamp records the attempt. None of these times gives the exact recovery point.

The latest status cannot prove coverage. `status.backup.lastAttemptScheduledTime` can advance even if the
Job fails. `status.backup.lastBackupTime` records when the controller processed a success, which also clears
the last failure.

For example, if you resume an hourly schedule at 11:15 UTC, the controller can run the overdue 10:00
backup and skip 11:00. The late snapshot cannot establish a 10:00 recovery point. A successful 12:00
backup can hide the gap in status.

If evidence is missing or you cannot identify the run, mark coverage for that occurrence as unverified.
If a backup failed or a recovery point is missing,
[request and verify a new backup](#trigger-and-verify-a-backup). It cannot recreate an earlier recovery point.

After the upgrade, verify a new backup, its retention result and a restore test.

## Use a static OpenBao token only when needed

If JWT auth is unavailable, create a same-namespace Secret whose `token` value can read the Raft snapshot endpoint,
then reference it:

{{< command label="configure" title="Reference a backup token" >}}
spec:
  backup:
    tokenSecretRef:
      name: openbao-backup-token
{{< /command >}}

`jwtAuthRole` takes precedence when both fields are present. Rotate and revoke a static token as a high-sensitivity
credential.

## Delegate configuration safely

The identity that changes the `OpenBaoCluster` needs:

- `get` on each referenced Secret
- `usecloudidentities` on the cluster when it sets an effective S3 role or workload-identity metadata
- `usecustomexecutables` on the cluster when it overrides `spec.backup.image` (`usehelperimages` remains a compatibility alias)

Admission rejects loopback and link-local storage endpoints. Hardened clusters also reject insecure TLS and ambient
storage identity.

Storage clients reject AWS metadata (`fd00:ec2::254`), EKS Pod Identity (`fd00:ec2::23`), and Google Cloud metadata
(`fd20:ce::254`) as storage destinations, including DNS answers and redirects. Other private IPv6 storage addresses
remain supported. Credential discovery
uses a separate HTTP client, so these destination checks do not block workload-identity providers.

## Interpret manual backup receipts

Use a distinct value of at most 1,024 UTF-8 bytes for each request. A retained Job receipt with the same
value identifies an existing attempt. Admission rejects larger new values but permits unchanged legacy values
and authorized API migration imports. The controller ignores oversized values and tries to clear them without
acknowledgement. Scheduled backups and owned Job completion continue if cleanup fails.

The controller reserves the backup operation before it prepares a new Job. When it records submission intent,
it checks that the reservation still belongs to that Job and the manual request still matches the prepared Job.
If you remove or replace the request before that write succeeds, the controller releases the unused reservation.
It processes a replacement request on the next reconciliation. A new manual request does not cancel a scheduled
backup.

If the cluster is deleting, paused or on hold for a restore, the controller releases its reservation and leaves the manual request pending. If another operation
took the lock, the controller leaves that lock in place. In both cases, the controller ends the pass before
scheduling a restore test. A later change to the cluster cannot cancel a submission already in progress.

For a new backup Job, the controller records the request value in `status.backup.lastHandledManualTrigger`
before clearing the annotation. After a restart, recovery verifies that the Job belongs to the current Cluster UID
and holds the backup operation lock for that Job. A different held operation blocks recovery.
Backup Jobs become eligible for collection one hour after completion. If the Job is gone and the request has no
acknowledgement, check backup status and object storage before requesting another backup. The controller acknowledges
only the request recorded in that Job's receipt. A different request value remains queued until the active Job finishes.

After the controller confirms a status update, it emits `BackupManualTriggerAccepted` for a new manual
acknowledgement and `BackupStarted` for a new attempt. If an older Job receipt matches a pending request,
the controller can acknowledge the request without changing the latest attempt or emitting another start event.
Reprocessing a completed Job for retention does not repeat either event when no matching request is pending.

The controller can emit these events during recovery after a lost Job creation response. If Kubernetes saves
the status update but the controller loses the response, cannot read back status, or stops before emitting
the events, recovery does not replay them. Event delivery is best effort. Use backup status and the Job to
verify the attempt.

If the controller loses the Job creation response, or stops just before it sends the request, it keeps the backup
operation lock and recovers the receipt when it observes the owned Job. If the Job is still absent two minutes
after submission, the controller checks that the lock has not been renewed or replaced. It then releases the
expired lock and retries the pending request or overdue schedule. A scheduled retry uses the same Job name.
In rare cases, such as a Job that ran and was collected while the operator was down, this creates one extra backup.
The operator records the Job name and submission intent in `status.controllerState.backup`. For older reservations
without these fields, it reads the Job name from `status.operationLock.message`.

A successful run advances `lastBackupTime` and `lastBackupName`. The operator records the duration and size when it has
that information. The operator checks that the reporting Pod names the backup Job as its controller and that
the Pod and Job template carry the operator's backup labels for the same cluster. If no valid report is
available, the operator leaves `lastBackupSize` unset. The controller does not query object storage for the size.

If an earlier controller recorded a different size, the operator uses the saved snapshot report to
repair `lastBackupSize` and refresh the size metric. If the repair fails while the operator holds
the backup lock or retention is active, the operator continues to process retention. If the operator
must first recover the backup lock, a failed repair can delay retention until the write succeeds.

Failure details are in `lastFailureReason`, `lastFailureMessage`, and `lastFailureTime`. Confirm the object
independently in storage before relying on it.

The operator records the UID, name, and creation time of the last failed Job it counted. If Kubernetes
deletes that Job, an older failure does not increment `consecutiveFailures` again. A successful backup
clears the failure count and the recorded Job identity.

If the snapshot stream fails during upload, the executor aborts the write, so the failed snapshot creates no object.
After upload, it checks that the stored object size matches the number of bytes streamed and deletes the object if they
differ. That deletion can fail on object-lock or write-only buckets, so check for leftover objects after a failed run.

### Find where a running backup is waiting

The backup executor logs a `backup progress` line when each phase starts and ends. While a phase is still running, it
repeats the elapsed time every 30 seconds, for up to one hour:

{{< command label="inspect" title="Show backup phases" >}}
kubectl -n <namespace> logs job/<job-name-from-operation-lock> | grep '^backup progress:'
{{< /command >}}

The snapshot is uploaded while it is downloaded, so `snapshot` and `upload` run at the same time. A local pipe inside
the executor connects them. `bytes` and `waiting_for` describe each phase's end of that pipe when the line was logged:

| Running phase | Meaning |
| --- | --- |
| `snapshot` with `waiting_for=openbao` | The OpenBao client is not writing to the pipe. |
| `snapshot` with `waiting_for=upload` | The OpenBao client has data, but the upload has not read it yet. |
| `upload` with `waiting_for=storage` | The storage client is not reading from the pipe. |
| `upload` with `waiting_for=snapshot` | The storage client is ready for data, but the pipe has none yet. |
| `object_metadata` | The upload finished. The executor is requesting the object's size to verify it. |

`waiting_for=openbao` and `waiting_for=storage` show where to look first, but do not prove that the service is at fault.
The client can be waiting for a network response or working on data it has buffered. In the same way, `bytes` counts
data that passed through the pipe, not data that OpenBao sent or object storage saved. Compare several lines, then
check the network and the service's own logs.

These lines contain no object names, addresses or error details. Other lines in the same log can.

## Set retention and pre-upgrade snapshots

`maxCount: 0` and an empty `maxAge` mean unlimited retention. The operator applies retention after a successful
upload and never turns a retention error into a failed snapshot. Retention always keeps the newest snapshot and the
snapshot recorded in `status.backup.lastBackupName`, even when they are older than `maxAge`. Snapshot object keys use
the time the backup Job was created, so a backup delayed past its schedule is not treated as old.

Retention manages only scheduled and manual snapshots stored directly under the cluster prefix.
It leaves pre-upgrade snapshots, snapshots from earlier upgrade workflows, nested objects, and other files
untouched. Manage those objects separately or with storage lifecycle rules.

Retention runs in a separate Job with the successful backup's writer ServiceAccount and storage credentials.
This supports credential Secrets, S3 web identity, and GCS or Azure workload identity. The storage identity needs
permission to list and delete snapshots in addition to the permissions needed to upload and verify them.

The operator records snapshot success before it reserves retention. It holds the backup operation lock during
retention, which can delay the next backup or upgrade. New restore-test reservations wait for retention; an existing
restore test's snapshot remains protected. The worker has an absolute four-minute deadline, and the Job has a
five-minute active deadline. A delayed start does not extend the worker deadline. There is one Create attempt per
successful source Job; retention failure does not change the snapshot result. The next successful backup can retry.

Check `status.backup.retention.active`, `status.backup.retention.last`, and the `RetentionSucceeded` condition under
`status.backup.retention.conditions`. `Succeeded`, `Failed`, and `Skipped` refer to cleanup, independently of
`status.backup.lastBackupName`. A failed batch can have partial effects; unknown partial deletions are not counted
as successful deletions. The worker uses the successful backup's frozen target and configuration generation.
A configuration change before submission skips that attempt. A submitted worker keeps its frozen plan.

### Upgrade the backup executor

Upgrade the backup executor with the operator, including any mirror or `spec.backup.image` override. Retention
reuses the successful backup Job's image reference and storage identity. Use immutable image references to keep
the same build available to both Jobs.

S3 retention continues to use `EXECUTOR_MODE=retention`. It does not require the snapshot report or compare
the Pod and Job image references.

For GCS and Azure, the operator checks the successful backup container's termination report before it records
retention submission. The executor must report the required `retentionMode` with the snapshot summary and accept
that value as its `EXECUTOR_MODE`. GCS and Development Azure backups use `retention-guarded-storage`.
Hardened Azure backups use `retention-azure-identity`. Older bundled executors reject unfamiliar modes at startup.

For GCS and Azure, the backup Pod and its Job template must use the same executor image reference. If an
admission webhook rewrites images, apply the same rewrite to the Job template. If the references differ or the
report is missing, inconsistent, or lacks the required mode, the operator skips cleanup and records
`RetentionModeUnsupported` in `status.backup.retention.last.reason`.

For Hardened Azure, keep the backup Pod's ServiceAccount, executor mode, storage settings and Secret mount
consistent with the Job template. A mismatch invalidates the report's retention mode. A source without
verified HTTPS reports `SourceAzureHTTPSRequired`. Before submitting retention, the operator checks that
the current credentials still select the successful writer's method and destination. If it cannot confirm
the selection, it skips cleanup with `SourceAzureIdentityChanged`.

The snapshot remains successful. Check the executor image and run another backup. Repeated skips can increase
storage use. If the operator already recorded submission before the upgrade, it continues to observe that Job
and does not submit another one.

{{< callout type="warning" title="Uncertain retention execution requires inspection" >}}
A missing or replaced submitted Job, missing Pod evidence, or a container whose termination cannot be observed
keeps the retention reservation active. A deadline or Kubernetes deletion does not prove that execution stopped.
This blocks new backups and restore-test reservations and keeps the source cluster's deletion finalizer.
Inspect executor termination and object-storage activity before an administrator records a failed or skipped last
outcome for the active `sourceJobUID` and clears `active` through the status subresource. Preserve the source Job UID
in the last outcome to prevent replay of that attempt. This disposition accepts any remaining process or provider
uncertainty.
{{< /callout >}}

### Require a pre-upgrade snapshot

Set `spec.upgrade.preUpgradeSnapshot: true` and configure `spec.backup` before you request a rolling upgrade.
The operator waits for the required snapshot to succeed before replacing a voter. If it fails,
[recover the snapshot Job](../upgrades/#recover-a-failed-rolling-snapshot) before continuing.

A backup is complete only after you [restore it into an isolated target](../restore/) and validate the recovered data.
Check the [audit paths](../restore/#check-the-audit-paths-in-the-snapshot) before you
[schedule restore tests](../restore/tests/). These tests check snapshot integrity and leader health.
Verify logins and data separately.
