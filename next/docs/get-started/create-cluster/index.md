# Create the first cluster

OpenBao Operator Next · Unreleased · Page revision c53c24c9138a88e708d573ad0495200f94fc8871

Tracks unreleased behavior on main. Do not use it as a stable production contract.

[Canonical page](https://docs.kubebao.org/next/docs/get-started/create-cluster/) · [Manual index](https://docs.kubebao.org/next/docs/llms.txt)

Create a disposable Development cluster and verify a scoped OpenBao login in either tenancy mode.

Use this example to create a disposable, single-voter OpenBao cluster and verify a read with a
short-lived client token. For production, [prepare a separate Hardened cluster](#prepare-a-hardened-cluster).

## Before you begin

Verify the controller is available. Choose the row for your installation before creating any resources.

| Installation | Required checks | Example namespace |
| --- | --- | --- |
| [Multi-tenant](https://docs.kubebao.org/next/docs/get-started/onboard-namespace/) | The Provisioner is available, `OpenBaoTenant.status.provisioned` is `true` and the tenant RoleBinding names the controller. | `openbao-demo` |
| [Single-tenant](https://docs.kubebao.org/next/docs/configure/installation/#run-in-single-tenant-mode) | The controller's `WATCH_NAMESPACE` matches the target namespace and its RoleBinding exists. Skip the Provisioner and `OpenBaoTenant` checks. | `openbao` |

Run only the block for your installation. If your target namespace differs from the example, substitute
its name. Use the same shell for the remaining steps.

**configure** · Multi-tenant · Select the onboarded namespace

```bash
namespace=openbao-demo
```


**configure** · Single-tenant · Select the watched namespace

```bash
namespace=openbao
```


Check the current Kubernetes context, storage and permissions. You also need to read the cluster,
Pods, persistent volume claims and Services in this namespace.

**inspect** · Check the evaluation prerequisites

```bash
kubectl config current-context
kubectl get storageclass
kubectl -n "$namespace" auth can-i create openbaoclusters.kubebao.org
kubectl -n "$namespace" auth can-i create serviceaccounts
kubectl -n "$namespace" auth can-i create serviceaccounts --subresource=token
kubectl -n "$namespace" auth can-i create pods --subresource=exec
```


Verify the context, one default StorageClass and permission for each operation. Use a disposable namespace.
If `dev-cluster`, its data claims or `dev-cluster-client` already exist, stop and check ownership.
Run this exercise as a trusted operator. Executing a command in the voter Pod grants more access
than the evaluation client needs for its OpenBao request.

## Choose the profile

| Profile | Intended use | Requirements |
| --- | --- | --- |
| `Development` | Disposable evaluation | Permits operator-managed TLS and static auto-unseal |
| `Hardened` | Production | Requires external or ACME TLS, a non-static seal and at least three voters |

Both profiles require `controllerJWTMode: Target` and self-init with OpenID Connect (OIDC) for new clusters.
The [controller identity](https://docs.kubebao.org/next/docs/configure/operator-authentication/#select-the-controller-credential) is
separate from the evaluation client.

> **WARNING · Protect the unseal key and retained data**
>
> The default static seal stores its key in a Kubernetes Secret. Protect Secret access, etcd, logs and backups.
> Self-init revokes the bootstrap root token. The example uses `Retain`, so deleting the cluster leaves data
> and recovery material in the namespace.


## Create an evaluation cluster

1. Create the client ServiceAccount. If the name is already in use, stop.

   **apply** · Create the evaluation client identity

   ```bash
   kubectl -n "$namespace" create serviceaccount dev-cluster-client
   ```


2. Save the manifest as `cluster.yaml`. It pins OpenBao 2.7.4. The namespace in `bound_subject` must match
   `$namespace`. For the single-tenant example, change the subject to
   `system:serviceaccount:openbao:dev-cluster-client` before creating the cluster.

   **configure** · Declare the evaluation cluster

   ```yaml
   apiVersion: kubebao.org/v1alpha1
   kind: OpenBaoCluster
   metadata:
     name: dev-cluster
   spec:
     version: "2.7.4"
     replicas: 1
     profile: Development
     controllerJWTMode: Target
     selfInit:
       enabled: true
       oidc:
         enabled: true
       requests:
         - name: create-evaluation-policy
           operation: update
           path: sys/policies/acl/dev-evaluation
           policy:
             policy: 'path "auth/token/lookup-self" { capabilities = ["read"] }'
         - name: create-evaluation-role
           operation: update
           path: auth/jwt-operator/role/dev-evaluation
           data:
             role_type: jwt
             user_claim: sub
             bound_audiences: [openbao-evaluation]
             bound_subject: system:serviceaccount:openbao-demo:dev-cluster-client
             token_policies: [dev-evaluation]
             token_no_default_policy: true
             token_ttl: 10m
             token_max_ttl: 10m
     tls:
       enabled: true
       mode: OperatorManaged
       rotationPeriod: "720h"
     storage:
       size: "10Gi"
     deletionPolicy: Retain
   ```


   The role accepts a token for the selected ServiceAccount and the `openbao-evaluation` audience.
   It grants the evaluation client permission to look up its own token.

   Check [Kubernetes API egress](https://docs.kubebao.org/next/docs/configure/network/#configure-dns-and-kubernetes-api-egress)
   before creating the cluster. If Cilium filters traffic to a control-plane node, confirm the
   [API server backend port](https://docs.kubebao.org/next/docs/configure/network/#restore-kubernetes-api-access-with-cilium).
   For the Cilium example below, the backend listens on TCP 6443. Merge this fragment into the
   existing `spec` in `cluster.yaml` only when your platform requires it. Use the actual backend port.

   **configure** · Allow the Kubernetes API on a Cilium cluster

   ```yaml
   spec:
     network:
       apiServerEgress:
         mode: Cilium
         port: 6443
   ```


3. Check that the role names the client you created. The first line shows the expected subject.

   **inspect** · Compare the ServiceAccount subject with the manifest

   ```bash
   printf 'Expected subject: system:serviceaccount:%s:dev-cluster-client\n' "$namespace"
   grep 'bound_subject:' cluster.yaml
   ```


   Stop if the subject is missing or differs from the expected value. Correct `cluster.yaml` before
   creating the cluster. Self-init runs once.

4. Create the cluster in the selected namespace.

   **apply** · Create the cluster

   ```bash
   kubectl -n "$namespace" create -f cluster.yaml
   ```


5. Wait for availability. If the wait times out, [diagnose the first reconcile](#troubleshoot-the-first-reconcile)
   before making another change.

   **verify** · Wait for cluster availability

   ```bash
   kubectl -n "$namespace" wait --for=condition=Available openbaocluster/dev-cluster --timeout=10m
   ```


6. Compare the current request with the observed status, Pod and storage.

   **verify** · Verify the running cluster and its storage

   ```bash
   kubectl -n "$namespace" get openbaocluster dev-cluster -o yaml
   kubectl -n "$namespace" get pods,pvc,services -l openbao.org/cluster=dev-cluster
   ```


   Check that `status.observedGeneration` matches `metadata.generation`, the phase is `Running` and
   both `Available` and `TLSReady` are `True`. Require `status.voters.readyReplicas=1` and `VoterTemplateCurrent=True`.
   Verify that `dev-cluster-0` is Ready and its persistent volume claim is Bound.

7. Request a short-lived Kubernetes token and exchange it for an OpenBao token. Read only the policy names
   from the authenticated session. Keep the pipeline together so the token goes directly to the client.

   **login** · Sign in and read the evaluation client's policies

   ```bash
   kubectl -n "$namespace" create token dev-cluster-client \
     --audience=openbao-evaluation --duration=10m | \
     kubectl -n "$namespace" exec -i -c openbao dev-cluster-0 -- sh -ec '
       export BAO_ADDR=https://127.0.0.1:8200
       export BAO_CACERT=/etc/bao/tls/ca.crt
       export BAO_TLS_SERVER_NAME=openbao-cluster-dev-cluster.local
       BAO_TOKEN="$(bao write -field=token auth/jwt-operator/login role=dev-evaluation jwt=-)"
       export BAO_TOKEN
       bao token lookup -field=policies
     '
   ```


   Expect `[dev-evaluation]`. The OpenBao token expires within ten minutes. If login fails, check the
   namespace in `bound_subject`, the audience and the
   [JWT configuration](https://docs.kubebao.org/next/docs/configure/operator-authentication/). Self-init runs once. Editing its
   requests on an initialized cluster does not update the live role.

   The operator can still report `UserAccessUnverified`. It checks the self-init requests for a
   human sign-in method. The client login tests a ServiceAccount.

This verifies a login and an authenticated read inside the Pod. Test [client access](https://docs.kubebao.org/next/docs/configure/expose/)
separately before relying on an external route.

## Remove the evaluation cluster

Follow [Decommission a cluster](https://docs.kubebao.org/next/docs/operate/decommission/) with `deletionPolicy: Retain`. Wait for
`dev-cluster` and its Pod to disappear. Account for the retained claim and unseal key before reusing
the namespace. Deleting the namespace can destroy both.

Remove only the client ServiceAccount you created for this exercise.

**remove** · Remove the evaluation client

```bash
kubectl -n "$namespace" delete serviceaccount dev-cluster-client
```


Expect a deletion confirmation. The short-lived OpenBao token can remain valid until it expires.

## Prepare a Hardened cluster

Keep the evaluation cluster disposable. For production, [plan a new Hardened deployment](https://docs.kubebao.org/next/docs/get-started/prepare-day-2/)
with an independent trust root and a working human login. Use the
[production readiness checklist](https://docs.kubebao.org/next/docs/operate/production-readiness/) before you route traffic.

## Troubleshoot the first reconcile

| Symptom | Check first |
| --- | --- |
| No workload resources appear | Tenant handoff RoleBinding or single-tenant `WATCH_NAMESPACE` |
| Admission rejects the profile | Required `Hardened` TLS, unseal, self-init, requests, or replica fields |
| Pods remain Pending | StorageClass, PVC events, resource availability, and placement rules |
| Raft discovery times out while listing Pods | Check [Kubernetes API egress](https://docs.kubebao.org/next/docs/configure/network/#configure-dns-and-kubernetes-api-egress). On Cilium, check for policy drops to the API backend. |
| Pods crash or remain sealed | Generated configuration, unseal Secret or identity, TLS mounts, and events |
| `Available=False` with some Ready Pods | Ready Pods in the serving StatefulSet and each Pod’s conditions |
| `ProductionReady=False` | The exact condition reason; do not infer it from Pod readiness alone |

Continue with [production operations](https://docs.kubebao.org/next/docs/get-started/prepare-day-2/).
