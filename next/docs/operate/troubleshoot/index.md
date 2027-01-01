# Troubleshoot a cluster

OpenBao Operator Next · Unreleased · Page revision c53c24c9138a88e708d573ad0495200f94fc8871

Tracks unreleased behavior on main. Do not use it as a stable production contract.

[Canonical page](https://docs.kubebao.org/next/docs/operate/troubleshoot/) · [Manual index](https://docs.kubebao.org/next/docs/llms.txt)

Use conditions, events, workloads, and dependency checks to isolate an OpenBao failure before recovery.

Start with a read-only check. Preserve the cluster UID, request generation and relevant workload identities
before you change a resource.

| Symptom | First decision |
| --- | --- |
| A Pod stays sealed or exits during unseal | [Check the original unseal key, credentials and network path](https://docs.kubebao.org/next/docs/operate/recover-sealed/). |
| Pods are Ready but a client fails | [Trace the request from the affected client](#check-the-client-path). |
| Clients report no active server | [Check for a leader and a surviving quorum](https://docs.kubebao.org/next/docs/operate/recover-no-leader/). |
| A voter count stays above the request | [Identify the pending removal](https://docs.kubebao.org/next/docs/operate/maintenance/#investigate-a-pending-reduction). |
| A version change stops | [Check the active attempt and failure reason](https://docs.kubebao.org/next/docs/operate/upgrades/#recover-a-held-rolling-failure). |
| A backup appears overdue | [Locate the waiting stage](https://docs.kubebao.org/next/docs/operate/backups/#find-where-a-running-backup-is-waiting). |
| A restore ends in `Unknown` | [Preserve the hold and determine what ran](https://docs.kubebao.org/next/docs/operate/restore/recover-uncertain/). |

## Collect evidence

**inspect** · Capture status, events, and workloads

```bash
kubectl -n <namespace> get openbaocluster <name> -o yaml
kubectl -n <namespace> describe openbaocluster <name>
kubectl -n <namespace> get pods,pvc,services,networkpolicies -l openbao.org/cluster=<name> -o wide
kubectl -n <namespace> get jobs -l openbao.org/cluster=<name>
kubectl -n <namespace> get events --sort-by=.lastTimestamp
```


Get logs from the failing container or Job, including the previous container when a Pod restarts:

**inspect** · Read current and previous logs

```bash
kubectl -n <namespace> logs <pod-name> -c openbao
kubectl -n <namespace> logs <pod-name> -c openbao --previous
kubectl -n <namespace> logs job/<job-name>
```


## Check the serving voters

Compare `metadata.generation` with `status.observedGeneration` and the generation on each condition.
If they differ, wait for a fresh observation. Use `Available` to check the serving voters. During a resize,
`spec.replicas` can differ from the size of the serving pool. To check whether the requested rollout has
finished, see [OpenBaoCluster status](https://docs.kubebao.org/next/docs/reference/status-and-events/#openbaocluster-status).

## Check the client path

Record the failing operation, hostname, client identity, time and error. Use the same network and
identity for the final check. A successful port-forward or an administrator login tests a different path.

1. From the affected client, check DNS, TCP connectivity and TLS trust for its configured endpoint.
   Check the certificate name and chain where [TLS terminates](https://docs.kubebao.org/next/docs/configure/expose/#choose-where-tls-terminates).
   Keep certificate verification enabled.
2. Identify the Service behind that endpoint. For a Gateway or Ingress, check the route and backend
   port. Substitute the [client Service name](https://docs.kubebao.org/next/docs/configure/expose/#choose-the-entry-path) for
   `<service>`. Check its selector and the readiness of each endpoint.

   **inspect** · Check the main client Service and its endpoints

   ```bash
   kubectl -n <namespace> get service <service> -o wide
   kubectl -n <namespace> get endpointslices -l 'kubernetes.io/service-name=<service>' -o json |
     jq '.items[].endpoints[] | {pod: .targetRef.name, addresses, ready: .conditions.ready}'
   ```


3. If no backend is ready, check the selector, Pod readiness and leader. If connections time out,
   check client egress and server ingress. For HTTP 403, use the audit record to identify the caller
   and denied path. Check the login role and policy before changing access.
4. After the repair, sign in again as the affected client and read a known permitted record through
   its normal endpoint. Verify the expected value and the caller in the audit record. Where the
   client has a scoped policy, check that a known unrelated record still returns HTTP 403.
   If a write timed out, check whether it took effect before deciding whether to repeat it.

## Route by condition

| Signal | Check next |
| --- | --- |
| `TLSReady=False` | Check [generated TLS Secret ownership](https://docs.kubebao.org/next/docs/security/secrets/#know-the-generated-secrets) or External TLS Secret references. Check the certificate SANs, chain, expiry, and Pod `x509` errors. |
| `ACMEIntegrationReady=False` | Directory trust, shared cache, TLS-ALPN reachability on 443, and Gateway passthrough |
| `GatewayIntegrationReady=False` | Gateway, listener, and managed Route status; route-specific reasons identify rejected or unresolved attachment |
| `APIServerNetworkReady=False` | API service CIDR and endpoint IPs required by the CNI's pre- or post-NAT enforcement |
| `BackupConfigurationReady=False` | OpenBao auth, storage identity, Secret references, and Hardened Job egress |
| `CloudUnsealIdentityReady=False` | Workload ServiceAccount binding, cloud permission, credentials, and KMS reachability |
| `NodeSecurityCapabilityMismatch=True` | Requested AppArmor or other node hardening is unavailable on scheduled nodes |
| `OpenBaoSealed=True` | [Recover a sealed cluster](https://docs.kubebao.org/next/docs/operate/recover-sealed/) |
| `OpenBaoLeader=False` or no active leader | [Recover from no leader](https://docs.kubebao.org/next/docs/operate/recover-no-leader/) |
| The operator cannot verify the previous switch to `RollingUpdate` | [Check the live installation](https://docs.kubebao.org/next/docs/operate/upgrade-operator/#check-the-live-installation). If a legacy rollback failed, [resolve it on the compatible operator](https://docs.kubebao.org/next/docs/operate/recover-failed-rollback/). |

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
On Cilium, configure `spec.network.apiServerEgress` with `mode: Cilium` and the actual API backend port. Check [node identity matching](https://docs.kubebao.org/next/docs/configure/network/#restore-kubernetes-api-access-with-cilium),
even when `APIServerNetworkReady=True`.
See [Configure network policy](https://docs.kubebao.org/next/docs/configure/network/) and [Expose OpenBao](https://docs.kubebao.org/next/docs/configure/expose/).

## Recover a voter configuration source

If a voter or read replica reports `FailedMount` for a missing ConfigMap key or `bao-config-init` reports a
digest mismatch, keep the remaining Pods running. During a rollout, the affected Pod can use an earlier
revision than the StatefulSet template.

1. Find the affected Pod's revision, expected SHA-256 digest, ConfigMap and key. Replace `<namespace>` and
   `<pod>` with the Pod's namespace and name. The command requires `jq`.

   **inspect** · Identify the source selected by the Pod

   ```bash
   kubectl -n <namespace> get pod <pod> -o json | jq -r '
     (.spec.volumes[] | select(.name == "config") | .configMap) as $cm |
     [.metadata.labels["controller-revision-hash"], .metadata.annotations["openbao.org/config-hash"],
      $cm.name, ($cm.items[0].key // "config.hcl")] | @tsv'
   ```


2. Use the reported `<configmap>` and `<key>` to check the source. This command requires Python 3.
   It prints the digest without printing the HCL. A missing key produces a lookup error.

   **verify** · Hash the exact source before Pod-specific substitution

   ```bash
   kubectl -n <namespace> get configmap <configmap> -o json |
     python3 -c 'import hashlib,json,sys; print(hashlib.sha256(json.load(sys.stdin)["data"][sys.argv[1]].encode()).hexdigest())' '<key>'
   ```


3. If the Pod and StatefulSet template expect the same digest, revert pending configuration edits on the
   `OpenBaoCluster` to the last accepted settings. The operator can recreate a missing key when those settings
   reproduce the digest. Wait for the digest to match and the Pod to become Ready before retrying the edit.
4. If the missing source belongs to an earlier revision, or the digest still differs, preserve the current
   ConfigMap and locate the matching source in a verified backup. Escalate with the revision, key and digest.
   Do not copy the latest source into an earlier key or restart other voters to force progress.

All retained sources share the ConfigMap size limit of 1 MiB. If staging exceeds that limit, revert the pending
edit and reduce its size before retrying. Do not remove earlier keys to make room.

## Escalate deliberately

Move to recovery when you have identified a seal dependency, leadership failure, or need for a snapshot restore.
Avoid using restore as a diagnostic step. It overwrites current OpenBao state.

If you need to stop operator changes while preserving evidence, use a bounded [cluster pause](https://docs.kubebao.org/next/docs/operate/maintenance/). A pause
does not stop Kubernetes controllers or prove the workload is healthy.
