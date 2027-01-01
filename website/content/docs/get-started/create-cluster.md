---
title: Create the first cluster
description: Create a disposable Development cluster and verify a scoped OpenBao login in either tenancy mode.
weight: 4
verifiedBy:
  - api/v1alpha1/openbaocluster_networking_types.go
  - internal/port/openbao/tls_contract.go
  - internal/adapter/config/selfinit_render.go
  - test/e2e/helpers/bao_helpers.go
  - test/e2e/suites.yaml
  - charts/openbao-operator/Chart.yaml
  - api/v1alpha1/openbaocluster_types.go
  - api/v1alpha1/openbaocluster_unseal_types.go
  - api/v1alpha1/openbaocluster_selfinit_types.go
  - api/v1alpha1/openbaocluster_status_types.go
  - config/policy/openbao-validate-openbaocluster.yaml
  - internal/controller/openbaocluster/security_events.go
  - internal/app/openbaocluster/statusops/user_access_bootstrap.go
---

Use this example to create a disposable, single-voter OpenBao cluster and verify a read with a
short-lived client token. For production, [prepare a separate Hardened cluster](#prepare-a-hardened-cluster).

## Before you begin

Verify the controller is available. Choose the row for your installation before creating any resources.

| Installation | Required checks | Example namespace |
| --- | --- | --- |
| [Multi-tenant](../onboard-namespace/) | The Provisioner is available, `OpenBaoTenant.status.provisioned` is `true` and the tenant RoleBinding names the controller. | `openbao-demo` |
| [Single-tenant](../../configure/installation/#run-in-single-tenant-mode) | The controller's `WATCH_NAMESPACE` matches the target namespace and its RoleBinding exists. Skip the Provisioner and `OpenBaoTenant` checks. | `openbao` |

Set `namespace` in the shell you use for the rest of this page. For the single-tenant example, use
`namespace=openbao` instead. If your installation uses a different namespace, use its actual name.

{{< command label="configure" title="Select the evaluation namespace" >}}
namespace=openbao-demo
{{< /command >}}

Check the current Kubernetes context, storage and permissions. You also need to read the cluster,
Pods, persistent volume claims and Services in this namespace.

{{< command label="inspect" title="Check the evaluation prerequisites" >}}
kubectl config current-context
kubectl get storageclass
kubectl -n "$namespace" auth can-i create openbaoclusters.kubebao.org
kubectl -n "$namespace" auth can-i create serviceaccounts
kubectl -n "$namespace" auth can-i create serviceaccounts --subresource=token
kubectl -n "$namespace" auth can-i create pods --subresource=exec
{{< /command >}}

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
The [controller identity](../../configure/operator-authentication/#select-the-controller-credential) is
separate from the evaluation client.

{{< callout type="warning" title="Protect the unseal key and retained data" >}}
The default static seal stores its key in a Kubernetes Secret. Protect Secret access, etcd, logs and backups.
Self-init revokes the bootstrap root token. The example uses `Retain`, so deleting the cluster leaves data
and recovery material in the namespace.
{{< /callout >}}

## Create an evaluation cluster

1. Create the client ServiceAccount. If the name is already in use, stop.

   {{< command label="apply" title="Create the evaluation client identity" >}}
   kubectl -n "$namespace" create serviceaccount dev-cluster-client
   {{< /command >}}

2. Save the manifest as `cluster.yaml`. It pins OpenBao 2.7.4. The namespace in `bound_subject` must match
   `$namespace`. For the single-tenant example, change the subject to
   `system:serviceaccount:openbao:dev-cluster-client` before creating the cluster.

   {{< command label="configure" title="Declare the evaluation cluster" >}}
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
   {{< /command >}}

   The role accepts a token for the selected ServiceAccount and the `openbao-evaluation` audience.
   It grants the evaluation client permission to look up its own token.

   Check [Kubernetes API egress](../../configure/network/#configure-dns-and-kubernetes-api-egress)
   before creating the cluster. If Cilium filters traffic to a control-plane node, confirm the
   [API server backend port](../../configure/network/#restore-kubernetes-api-access-with-cilium).
   For the Cilium example below, the backend listens on TCP 6443. Merge this fragment into the
   existing `spec` in `cluster.yaml` only when your platform requires it. Use the actual backend port.

   {{< command label="configure" title="Allow the Kubernetes API on a Cilium cluster" >}}
   spec:
     network:
       apiServerEgress:
         mode: Cilium
         port: 6443
   {{< /command >}}

3. Create the cluster in the selected namespace.

   {{< command label="apply" title="Create the cluster" >}}
   kubectl -n "$namespace" create -f cluster.yaml
   {{< /command >}}

4. Wait for availability. If the wait times out, [diagnose the first reconcile](#troubleshoot-the-first-reconcile)
   before making another change.

   {{< command label="verify" title="Wait for cluster availability" >}}
   kubectl -n "$namespace" wait --for=condition=Available openbaocluster/dev-cluster --timeout=10m
   {{< /command >}}

5. Compare the current request with the observed status, Pod and storage.

   {{< command label="verify" title="Verify the running cluster and its storage" >}}
   kubectl -n "$namespace" get openbaocluster dev-cluster -o yaml
   kubectl -n "$namespace" get pods,pvc,services -l openbao.org/cluster=dev-cluster
   {{< /command >}}

   Check that `status.observedGeneration` matches `metadata.generation`, the phase is `Running` and
   both `Available` and `TLSReady` are `True`. Require `status.voters.readyReplicas=1` and `VoterTemplateCurrent=True`.
   Verify that `dev-cluster-0` is Ready and its persistent volume claim is Bound.

6. Request a short-lived Kubernetes token and exchange it for an OpenBao token. Read only the policy names
   from the authenticated session. Keep the pipeline together so the token goes directly to the client.

   {{< command label="login" title="Sign in and read the evaluation client's policies" >}}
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
   {{< /command >}}

   Expect `[dev-evaluation]`. The OpenBao token expires within ten minutes. If login fails, check the
   namespace in `bound_subject`, the audience and the
   [JWT configuration](../../configure/operator-authentication/). Self-init runs once. Editing its
   requests on an initialized cluster does not update the live role.

   The operator can still report `UserAccessUnverified`. It checks the self-init requests for a
   human sign-in method. The client login tests a ServiceAccount.

This verifies a login and an authenticated read inside the Pod. Test [client access](../../configure/expose/)
separately before relying on an external route.

## Remove the evaluation cluster

Follow [Decommission a cluster](../../operate/decommission/) with `deletionPolicy: Retain`. Wait for
`dev-cluster` and its Pod to disappear. Account for the retained claim and unseal key before reusing
the namespace. Deleting the namespace can destroy both.

Remove only the client ServiceAccount you created for this exercise.

{{< command label="remove" title="Remove the evaluation client" >}}
kubectl -n "$namespace" delete serviceaccount dev-cluster-client
{{< /command >}}

Expect a deletion confirmation. The short-lived OpenBao token can remain valid until it expires.

## Prepare a Hardened cluster

Before creating a separate production cluster, complete these steps.

1. Set `profile: Hardened`, `controllerJWTMode: Target`, and at least three replicas.
2. Configure `tls.mode: External` or `ACME` and verify the issuer, Secret, domain, and termination boundary.
3. Configure a non-static unseal provider and its workload identity or Secret references.
4. Enable self-init and provide a non-empty request list.
5. Enable self-init OIDC for controller authentication.
6. Create at least one usable human authentication path in `selfInit.requests` before root-token revocation.
7. Set persistent storage, voter resources, and deletion policy explicitly. Size read replicas separately when used.
8. Configure and test backup identity, object storage, and restore before the first risky change.
9. Define network egress for external unseal, backup, issuer, or discovery dependencies.

Check the [production readiness criteria](../../operate/production-readiness/) before you accept traffic.

{{< callout type="warning" title="ProductionReady does not prove human access" >}}
`UserAccessBootstrap` is a best-effort recognition signal. `ProductionReady=True` does not prove that a human auth
method, role, identity, or network path works. Test a real human login before declaring the service ready.
{{< /callout >}}

## Troubleshoot the first reconcile

| Symptom | Check first |
| --- | --- |
| No workload resources appear | Tenant handoff RoleBinding or single-tenant `WATCH_NAMESPACE` |
| Admission rejects the profile | Required `Hardened` TLS, unseal, self-init, requests, or replica fields |
| Pods remain Pending | StorageClass, PVC events, resource availability, and placement rules |
| Raft discovery times out while listing Pods | Check [Kubernetes API egress](../../configure/network/#configure-dns-and-kubernetes-api-egress). On Cilium, check for policy drops to the API backend. |
| Pods crash or remain sealed | Generated configuration, unseal Secret or identity, TLS mounts, and events |
| `Available=False` with some Ready Pods | Ready Pods in the serving StatefulSet and each Pod’s conditions |
| `ProductionReady=False` | The exact condition reason; do not infer it from Pod readiness alone |

Continue with [production operations](../prepare-day-2/).
