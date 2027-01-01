# Prepare for production operations

OpenBao Operator Next · Unreleased · Page revision f7a7ef181e9685f2c7ffb582aab16e484c7cbc1c

Tracks unreleased behavior on main. Do not use it as a stable production contract.

[Canonical page](https://docs.kubebao.org/next/docs/get-started/prepare-day-2/) · [Manual index](https://docs.kubebao.org/next/docs/llms.txt)

Plan a three-voter Hardened deployment with independent unseal, human access and a scoped application identity.

Plan a new cluster before you accept application data. The example uses `payments-bao` in `payments` and
a client called `payments-api` in `payments-app`. These names illustrate the ownership boundaries.
Use a pinned release and its matching manual for a production deployment.

To practice with synthetic data, use the [payments lab][payments] on a disposable Linux AMD64 guest.
Build the pinned 0.8 development revision, restore a backup and test application access during an upgrade.
The lab requires APIs that the 0.7 release lacks.

[payments]: https://github.com/kubebao/openbao-reference/tree/594ef86fe2d3dbbdd63819259781b6a2e60f2e9d

## Establish the dependencies first

1. Have the platform team prepare three failure domains, persistent volumes, DNS and an issuer for
   [External TLS](https://docs.kubebao.org/next/docs/configure/expose/#supply-external-certificates). Check the server names and trust
   bundles from the client network and the cluster network.
2. Have the key custodian [bootstrap a separate Transit service](https://docs.kubebao.org/next/docs/configure/unseal/#configure-transit).
   It must be possible to start that service while `payments-bao` is sealed. Rehearse recovery of the original
   wrapping key before storing application data.
3. [Authorize the namespace](https://docs.kubebao.org/next/docs/get-started/onboard-namespace/) for a shared operator. For a dedicated operator, verify that
   `payments` is its watched namespace. Allow the [required network paths](https://docs.kubebao.org/next/docs/configure/network/), including
   DNS, Kubernetes discovery, Transit and backup storage.
4. Assign an OpenBao administrator, a storage owner and an incident responder. Agree on the maximum acceptable
   data loss and outage. Set the backup schedule and retention to meet those objectives.

## Define the cluster and its users

1. Select [Hardened](https://docs.kubebao.org/next/docs/configure/security-profile/) with three voting replicas, `controllerJWTMode: Target`,
   External TLS and Transit unseal. Set voter resources, [persistent storage](https://docs.kubebao.org/next/docs/configure/storage/),
   placement and the deletion policy. Size any read replicas separately.
2. [Configure self-init](https://docs.kubebao.org/next/docs/configure/initialize/) with OpenID Connect (OIDC) and a non-empty request list.
   Establish human access before OpenBao revokes the bootstrap root token. Include the required
   [operator roles and policies](https://docs.kubebao.org/next/docs/configure/operator-authorization/) for the operations you intend to run.
3. [Give the application access to one record](https://docs.kubebao.org/next/docs/configure/initialize/#give-an-application-access-to-one-record).
   Bind its role to the `payments-api` ServiceAccount in `payments-app` and its intended token audience.
4. Configure [audit devices](https://docs.kubebao.org/next/docs/configure/server/#configure-audit-devices) in `spec.audit` before the first
   startup. Verify that the destination accepts records from every voter.

## Verify the three voters

During bootstrap, `Running` and `Available=True` can describe a single ready voter while the operator
is still adding the other two. Check the requested and published counts together.

**inspect** · Compare the requested voters with the running Pods and volumes

```bash
kubectl -n payments get openbaocluster payments-bao -o json | jq '{
  generation: .metadata.generation, observed: .status.observedGeneration,
  requested: .spec.replicas, voters: .status.voters,
  initialized: .status.initialized, selfInitialized: .status.selfInitialized
}'
kubectl -n payments get pods -l openbao.org/cluster=payments-bao,openbao.org/workload-pool=voter -o wide
kubectl -n payments get pvc
```


1. Require matching generations and both initialization fields set to `true`. For this example,
   `requested`, `publishedReplicas`, `readyReplicas` and `updatedReplicas` must all equal three.
   Verify three Ready voters on distinct nodes and a Bound data claim for each voter.
2. Sign in as the administrator. [Check live Raft membership](https://docs.kubebao.org/next/docs/operate/maintenance/#check-quorum-and-disruption-protection).
   Require three voters, one leader and an unsealed server on each node. A joining peer can appear in
   the membership list before it becomes a voter.
3. Test a new application login through its intended endpoint. Read the
   synthetic record as the application. Confirm the unrelated read returns a permission error. Check that the
   audit destination records the correct identity for both requests. Investigate any unexpected access before
   you add real data.

## Plan upgrades

Review [compatibility](https://docs.kubebao.org/next/docs/reference/compatibility/) and [assess the existing installation](https://docs.kubebao.org/next/docs/operate/upgrade-assessment/).
The operator blocks a direct OpenBao upgrade from a version before 2.6 to 2.6 or later. For a legacy `BlueGreen`
installation, keep the compatible operator until you
[verify the switch to RollingUpdate](https://docs.kubebao.org/next/docs/operate/upgrade-operator/#switch-to-rollingupdate-before-upgrading).

Use the [production readiness checklist](https://docs.kubebao.org/next/docs/operate/production-readiness/) to decide whether to open the
service to clients. Record the observed results and unresolved risks with the service owner.
