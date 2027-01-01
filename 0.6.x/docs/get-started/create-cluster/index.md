# Create the first cluster

OpenBao Operator 0.6.x · Previous stable · 0.6.3 · Page revision 483de2b6a3038bd282009dfec3728b60fd977713

Documentation for the 0.6 minor line through OpenBao Operator 0.6.3.

[Canonical page](https://docs.kubebao.org/0.6.x/docs/get-started/create-cluster/) · [Manual index](https://docs.kubebao.org/0.6.x/docs/llms.txt)

Create and verify a Development cluster, or complete the full Hardened contract before production.

Create a disposable Development cluster for evaluation. Do not create a production cluster until its entire
`Hardened` contract is complete.

## Before you begin

- Verify the controller and Provisioner are available.
- In multi-tenant mode, confirm `OpenBaoTenant.status.provisioned: true` and the tenant RoleBinding.
- In single-tenant mode, confirm that the controller's `WATCH_NAMESPACE` equals the target namespace.
- Confirm a default StorageClass exists for evaluation. Choose the StorageClass and capacity explicitly for
  production.
- Decide whether the cluster is disposable or intended for production before the first reconcile.

**verify** · Verify evaluation storage

```bash
kubectl get storageclass
```


For evaluation, the output must identify one default StorageClass. Stop and configure storage when no default exists.

## Choose the profile

| Profile | Intended use | Security behavior |
| --- | --- | --- |
| `Development` | Local evaluation, CI, and disposable environments | Permits operator-managed TLS and static auto-unseal; requires Target and self-init OIDC |
| `Hardened` | Production | Requires External or ACME TLS, non-static unseal, self-init, and at least three replicas |

Declare `spec.profile`, `spec.controllerJWTMode: Target`, and self-init OIDC for every new cluster. Both profiles use
the same controller authentication requirement. The evaluation manifest creates a separate, read-only client role;
self-init revokes its bootstrap root token. See [controller JWT authentication](https://docs.kubebao.org/0.6.x/docs/operate/controller-jwt-mode/).

Changing the word `Development` to `Hardened` does not complete the production contract.

## Create an evaluation cluster

1. Save this manifest as `cluster.yaml`.

   **configure** · Declare the evaluation cluster

   ```yaml
   apiVersion: openbao.org/v1alpha1
   kind: OpenBaoCluster
   metadata:
     name: dev-cluster
     namespace: openbao-demo
   spec:
     version: "2.6.2"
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
             policy: 'path "sys/health" { capabilities = ["read"] }'
         - name: create-evaluation-role
           operation: update
           path: auth/jwt-operator/role/dev-evaluation
           data:
             role_type: jwt
             user_claim: sub
             bound_audiences: [openbao-evaluation]
             bound_subject: system:serviceaccount:openbao-demo:dev-cluster-client
             token_policies: [dev-evaluation]
             token_ttl: 10m
     tls:
       enabled: true
       mode: OperatorManaged
       rotationPeriod: "720h"
     storage:
       size: "10Gi"
     deletionPolicy: Retain
   ---
   apiVersion: v1
   kind: ServiceAccount
   metadata:
     name: dev-cluster-client
     namespace: openbao-demo
   ```


   Replace both `openbao-demo` namespace fields and the role's `bound_subject` together when choosing another authorized namespace. Version 2.6.x is the primary
   current validation line; the manifest pins the concrete version exercised by current CI.

2. Apply the manifest.

   **apply** · Create the cluster

   ```bash
   kubectl apply -f cluster.yaml
   ```


3. In a separate terminal, optionally watch the custom resource converge. Stop the watch with `Ctrl-C` after the
   availability condition becomes true.

   **inspect** · Watch cluster creation

   ```bash
   kubectl -n openbao-demo get openbaocluster dev-cluster -w
   ```


4. Wait for the availability condition.

   **verify** · Wait for cluster availability

   ```bash
   kubectl -n openbao-demo wait \
     --for=condition=Available \
     openbaocluster/dev-cluster \
     --timeout=10m
   ```


5. Inspect the final status and storage.

   **verify** · Verify status and persistent storage

   ```bash
   kubectl -n openbao-demo get openbaocluster dev-cluster -o yaml
   kubectl -n openbao-demo get pods,pvc,services \
     -l openbao.org/cluster=dev-cluster
   ```


   Confirm:

   - `status.phase` is `Running`;
   - `status.readyReplicas` equals `spec.replicas`;
   - `Available=True` and `TLSReady=True`;
   - every voter Pod is Ready and its PVC is Bound;
   - the TLS mode and storage match the declared configuration.

6. Prove that the evaluation credential can authenticate to OpenBao from inside the cluster.

   **verify** · Run an authenticated OpenBao check

   ```bash
   kubectl -n openbao-demo create token dev-cluster-client \
     --audience=openbao-evaluation --duration=10m | \
     kubectl -n openbao-demo exec -i -c openbao dev-cluster-0 -- sh -ec '
       IFS= read -r jwt
       export BAO_ADDR=https://127.0.0.1:8200
       export BAO_CACERT=/etc/bao/tls/ca.crt
       export BAO_TLS_SERVER_NAME=openbao-cluster-dev-cluster.local
       BAO_TOKEN="$(printf "%s" "$jwt" | bao write -field=token auth/jwt-operator/login role=dev-evaluation jwt=-)"
       export BAO_TOKEN
       bao token capabilities sys/health
     '
   ```


   The command must print `read`. This check proves authenticated API access through the Pod-local endpoint. The check does
   not place credentials in the exec command or expose OpenBao outside the cluster. Use
   [Expose OpenBao](https://docs.kubebao.org/0.6.x/docs/configure/expose/) when the evaluation requires a client entry path.

> **WARNING · Development stores sensitive material in Kubernetes Secrets**
>
> The default static auto-unseal key is stored in a Kubernetes Secret. Self-init revokes the bootstrap root token. Protect etcd encryption, RBAC,
> logs, support bundles, and backups even for evaluation. Do not reuse this cluster for production.


## Prepare a Hardened cluster

A complete production manifest must define all of these contracts before the first reconcile:

1. Set `profile: Hardened`, `controllerJWTMode: Target`, and at least three replicas. Enable self-init OIDC.
2. Configure `tls.mode: External` or `ACME` and verify the issuer, Secret, domain, and termination boundary.
3. Configure a non-static unseal provider and its workload identity or Secret references.
4. Enable self-init and provide a non-empty request list.
5. Enable self-init OIDC for controller authentication.
6. Create at least one usable human authentication path in `selfInit.requests` before root-token revocation.
7. Set persistent storage, voter resources, and deletion policy explicitly. Size read replicas separately when used.
8. Configure and test backup identity, object storage, and restore before the first risky change.
9. Define network egress for external unseal, backup, issuer, or discovery dependencies.

Use the [configuration baseline](https://docs.kubebao.org/0.6.x/docs/configure/) for these choices. Do not publish an incomplete `Hardened` YAML
block as if it were executable.

> **WARNING · ProductionReady does not prove human access**
>
> `UserAccessBootstrap` is a best-effort recognition signal. `ProductionReady=True` does not prove that a human auth
> method, role, identity, or network path works. Test a real human login before declaring the service ready.


## Troubleshoot the first reconcile

| Symptom | Check first |
| --- | --- |
| No workload resources appear | Tenant handoff RoleBinding or single-tenant `WATCH_NAMESPACE` |
| Admission rejects the profile | Required `Hardened` TLS, unseal, self-init, requests, or replica fields |
| Pods remain Pending | StorageClass, PVC events, resource availability, and placement rules |
| Pods crash or remain sealed | Generated configuration, unseal Secret or identity, TLS mounts, and events |
| `Available=False` with some Ready Pods | Desired versus ready replica count and per-Pod conditions |
| `ProductionReady=False` | The exact condition reason; do not infer it from Pod readiness alone |

Continue with [production operations](https://docs.kubebao.org/0.6.x/docs/get-started/prepare-day-2/).
