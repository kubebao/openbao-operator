---
title: Troubleshoot a cluster
description: Use conditions, events, workloads, and dependency checks to isolate an OpenBao failure before recovery.
weight: 30
verifiedBy:
  - api/v1alpha1/openbaocluster_types.go
  - cli/internal/cli/target_test.go
  - cli/internal/cli/native_observation_test.go
  - cli/internal/evidence/observation.go
  - cli/internal/cli/cluster_check.go
  - cli/internal/cli/control_recovery_test.go
  - cli/internal/cli/cluster_check_test.go
  - cli/internal/cli/observe_test.go
  - cli/internal/cli/bundle_test.go
  - internal/controller/openbaocluster/status_condition_builders.go
  - internal/controller/openbaocluster/status_tls.go
  - internal/controller/openbaocluster/status_api_server_network.go
  - internal/controller/openbaocluster/status_gateway_integration.go
  - internal/controller/openbaocluster/status_acme_integration.go
  - internal/service/networking
  - internal/service/workload/configuration.go
  - internal/service/workload/voter_scale_down.go
  - cmd/bao-config-init/render.go
  - test/integration/voter_startup_config_test.go
---

Diagnose the failing boundary before changing the resource. `status.phase` is a summary; condition `reason` and
`message`, Kubernetes Events, and the affected Pod or Job logs contain the actionable detail.

## Collect evidence

{{< command label="inspect" title="Capture status, events, and workloads" >}}
kubectl -n <namespace> get openbaocluster <name> -o yaml
kubectl -n <namespace> describe openbaocluster <name>
kubectl -n <namespace> get pods,pvc,services,networkpolicies -l openbao.org/cluster=<name> -o wide
kubectl -n <namespace> get jobs -l openbao.org/cluster=<name>
kubectl -n <namespace> get events --sort-by=.lastTimestamp
{{< /command >}}

Get logs from the failing container or Job, including the previous container when a Pod restarts:

{{< command label="inspect" title="Read current and previous logs" >}}
kubectl -n <namespace> logs <pod-name> -c openbao
kubectl -n <namespace> logs <pod-name> -c openbao --previous
kubectl -n <namespace> logs job/<job-name>
{{< /command >}}

## Inspect a cluster with kubebao-cluster

The inspection commands below read Kubernetes resources without changing cluster state or connecting to OpenBao.
For changes, see [Submit a guarded change](../maintenance/#submit-a-guarded-change-with-kubebao-cluster).
Use a trusted kubeconfig. Replace `<file>`, `<namespace>`, and `<name>` with the kubeconfig path, namespace,
and OpenBaoCluster name. These examples use `kubebao.org`. For a legacy installation, use `openbao.org`. If both
groups serve the resource, select one with `--api-group`.

List clusters in the namespace, then inspect one cluster.

{{< command label="inspect" title="Read cluster status" >}}
kubebao-cluster list -n <namespace> --api-group kubebao.org --kubeconfig <file>
kubebao-cluster status <name> -n <namespace> --api-group kubebao.org --kubeconfig <file>
{{< /command >}}

A complete status report exits 0 even when the cluster is unhealthy. Add `--watch -o json` to print one JSON
document per sample. The watch stops if the selected UID changes or the read fails.

Check whether the operator reports availability for the current generation. The wait prints one final report.

{{< command label="inspect" title="Check availability for the selected revision" >}}
kubebao-cluster check <name> -n <namespace> --api-group kubebao.org --kubeconfig <file> \
  --require available --wait --wait-timeout 2m -o json
{{< /command >}}

Exit 0 means the assertion holds. Exit 2 means it is unmet. Exit 3 means the evidence is incomplete. Exit 1 signals
a selection, setup, or output error. Use `--require latest-backup-tested` to check whether the last completed restore
test passed on the latest reported snapshot. This check compares complete digests. It does not establish application
recovery.

Run a diagnosis when you also need evidence from StatefulSets, Pods, and OpenBaoRestore resources. The collector
needs permission to list those resources in the selected namespace. Denied or partial reads leave gaps in the report.

{{< command label="inspect" title="Diagnose a live cluster and save evidence" >}}
kubebao-cluster doctor <name> -n <namespace> --api-group kubebao.org --kubeconfig <file>
kubebao-cluster support-bundle <name> -n <namespace> --api-group kubebao.org --kubeconfig <file> \
  --output-file cluster-support.tar.gz
{{< /command >}}

Choose an unused path. Review resource names and metadata before sharing the archive. It excludes logs and Secret
contents. A partial archive can still contain useful evidence. To analyze the recorded evidence and policy offline,
omit all live selection flags.

{{< command label="inspect" title="Replay a support bundle without credentials" >}}
kubebao-cluster doctor --bundle cluster-support.tar.gz
{{< /command >}}

Use the CLI that collected the bundle or another version that supports its archive format. The current CLI
reads both `v3` and `v4`. It writes `v4` when the capture includes structured voter observations or upgrade
records. Older readers reject these bundles. Other captures still use `v3`. Check `formatVersion` in the
JSON output of `support-bundle` before you share an archive.

To inspect a saved lifecycle request, replace `<request>` with its private request file and `<context>` with the
original Kubernetes context. Observation checks the saved identity and state without submitting the request. The file
alone does not prove that the API accepted a change.

{{< command label="inspect" title="Observe a saved request" >}}
kubebao-cluster observe --request-file <request> --context <context> --kubeconfig <file> --wait
{{< /command >}}

When the KubeBao host routes the Cluster extension, use `kubebao cluster` or `kubectl kubebao cluster` in place of
`kubebao-cluster`. Hosted live reads require `--kubeconfig <file>`. A named selection such as
`kubebao --target payments-prod cluster status --kubeconfig <file>` fixes the context, namespace, name, and API
group. Any supplied values must match. Omit `--target` for namespace lists and offline replay.

### Read a report in a script

Check `schemaVersion` before reading the JSON. The `list`, `status`, `check`, and `doctor` commands use
`v2`. A script that expects the earlier JSON layout must select the fields for this version.

- For `status`, read `observation`. For `list`, read `clusters[].observation` and check each row for a
  `validationPath` if the observation is missing.
- For `check`, read `exitCode`, `reason`, and `selected`. The backup check reports the digest comparison in
  `restoreTest.snapshotComparison`. Use `status` for the cluster observation.
- For `doctor`, read `findings` and `coverage`. Inspect `evidence.normalizedEvidence` for the input to the
  diagnosis and `evidence.associations` for live ownership checks.

For example, the cluster can report three ready voters and zero updated voters. Check `available` and
`voterTemplateCurrent` separately. For a count, read `value` only when `state` is `reported`. A missing
count does not mean zero.

{{< command label="inspect" title="Compare available and updated voters" >}}
kubebao-cluster status <name> -n <namespace> --api-group kubebao.org --kubeconfig <file> -o json |
  jq -e 'select(.schemaVersion == "v2" and .exitCode == 0) | .observation | select(. != null) |
    {available, voterTemplateCurrent, ready: .voters.ready, updated: .voters.active.updatedReplicas}'
{{< /command >}}

Use `activeUpgrade.executionID` to identify the current attempt. A result in `lastUpgrade` describes a
completed attempt that can predate the current one. See [OpenBaoCluster status](../../reference/status-and-events/#openbaocluster-status)
for the operator fields and freshness rules.

## Route by condition

| Signal | Check next |
| --- | --- |
| `TLSReady=False` | Check [generated TLS Secret ownership](../../security/secrets/#know-the-generated-secrets) or External TLS Secret references. Check the certificate SANs, chain, expiry, and Pod `x509` errors. |
| `ACMEIntegrationReady=False` | Directory trust, shared cache, TLS-ALPN reachability on 443, and Gateway passthrough |
| `GatewayIntegrationReady=False` | Gateway, listener, and managed Route status; route-specific reasons identify rejected or unresolved attachment |
| `APIServerNetworkReady=False` | API service CIDR and endpoint IPs required by the CNI's pre- or post-NAT enforcement |
| `BackupConfigurationReady=False` | OpenBao auth, storage identity, Secret references, and Hardened Job egress |
| `CloudUnsealIdentityReady=False` | Workload ServiceAccount binding, cloud permission, credentials, and KMS reachability |
| `NodeSecurityCapabilityMismatch=True` | Requested AppArmor or other node hardening is unavailable on scheduled nodes |
| `OpenBaoSealed=True` | [Recover a sealed cluster](../recover-sealed/) |
| `OpenBaoLeader=False` or no active leader | [Recover from no leader](../recover-no-leader/) |
| `Degraded=True` with break glass | [Recover a failed rollback](../recover-failed-rollback/) |

Observed `OpenBaoInitialized`, `OpenBaoSealed`, and `OpenBaoLeader` conditions come from OpenBao service-registration
labels on Pods. Confirm critical incidents with `bao status` from a reachable Pod.

## Check common integration boundaries

For External TLS, confirm the Secret names and keys match the selected configuration. For ACME with a private root,
confirm the configured CA bundle. Public ACME also requires external port 443 to reach OpenBao end to end; the
operator cannot prove the public firewall path.

For Gateway API, TLS termination in front of an ACME listener is not equivalent to TLS passthrough.
`GatewayRoutePending` means the current managed Route status is not available yet;
`GatewayRouteNotAccepted` and `GatewayRouteReferencesUnresolved` identify explicit attachment failures. Inspect the
Route parent status and backend policy for controller detail.

For Kubernetes API egress, some CNIs enforce NetworkPolicy after destination NAT. Add
`spec.network.apiServerEndpointIPs` when the service VIP is allowed but the control-plane endpoint is still blocked.
On Cilium, configure `spec.network.apiServerEgress` with `mode: Cilium` and the actual API backend port. Check [node identity matching](../../configure/network/#restore-kubernetes-api-access-with-cilium),
even when `APIServerNetworkReady=True`.
See [Configure network policy](../../configure/network/) and [Expose OpenBao](../../configure/expose/).

## Recover a voter configuration source

If a voter or read replica reports `FailedMount` for a missing ConfigMap key or `bao-config-init` reports a
digest mismatch, keep the remaining Pods running. During a rollout, the affected Pod can use an earlier
revision than the StatefulSet template.

1. Find the affected Pod's revision, expected SHA-256 digest, ConfigMap and key. Replace `<namespace>` and
   `<pod>` with the Pod's namespace and name. The command requires `jq`.

   {{< command label="inspect" title="Identify the source selected by the Pod" >}}
   kubectl -n <namespace> get pod <pod> -o json | jq -r '
     (.spec.volumes[] | select(.name == "config") | .configMap) as $cm |
     [.metadata.labels["controller-revision-hash"], .metadata.annotations["openbao.org/config-hash"],
      $cm.name, ($cm.items[0].key // "config.hcl")] | @tsv'
   {{< /command >}}

2. Use the reported `<configmap>` and `<key>` to check the source. This command requires Python 3.
   It prints the digest without printing the HCL. A missing key produces a lookup error.

   {{< command label="verify" title="Hash the exact source before Pod-specific substitution" >}}
   kubectl -n <namespace> get configmap <configmap> -o json |
     python3 -c 'import hashlib,json,sys; print(hashlib.sha256(json.load(sys.stdin)["data"][sys.argv[1]].encode()).hexdigest())' '<key>'
   {{< /command >}}

3. If the Pod and StatefulSet template expect the same digest, revert pending configuration edits on the
   `OpenBaoCluster` to the last accepted settings. The operator can recreate a missing key when those settings
   reproduce the digest. Wait for the digest to match and the Pod to become Ready before retrying the edit.
4. If the missing source belongs to an earlier revision, or the digest still differs, preserve the current
   ConfigMap and locate the matching source in a verified backup. Escalate with the revision, key and digest.
   Do not copy the latest source into an earlier key or restart other voters to force progress.

All retained sources share the ConfigMap size limit of 1 MiB. If staging exceeds that limit, revert the pending
edit and reduce its size before retrying. Do not remove earlier keys to make room.

## Escalate deliberately

Move to recovery when you have identified a seal dependency, leadership failure, failed rollback, or need for
snapshot restore. Do not use restore as a generic diagnostic action: it overwrites current OpenBao state.

If you need to stop operator changes while preserving evidence, use a bounded [cluster pause](../maintenance/). A pause
does not stop Kubernetes controllers or prove the workload is healthy.
