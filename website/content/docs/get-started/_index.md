---
title: Get started
description: Install a shared or dedicated operator and verify client access to a disposable OpenBao cluster.
weight: 1
hideChildren: true
verifiedBy:
  - charts/openbao-operator/values.yaml
  - api/v1alpha1/openbaotenant_types.go
  - api/v1alpha1/openbaocluster_types.go
  - config/policy/openbao-validate-openbaocluster.yaml
---

Use a disposable Kubernetes environment for the evaluation. The example creates one Development voter, signs in
as a scoped client and reads that client's policies. It leaves storage and unseal material under your control.

For production planning, start with [a separate Hardened deployment](prepare-day-2/). If the operator is already
installed, confirm its version and [namespace model](deployment-model/) before you create a cluster.

## Before you begin

Check [Kubernetes compatibility](../reference/compatibility/). The installer needs cluster-wide authority to manage
custom resource definitions (CRDs), role-based access control (RBAC) and admission policies. Agree on who manages
the operator namespace, workload namespace and OpenBao access. For restricted networks,
[prepare the images](../configure/air-gapped/) first.

## Choose the outcome

1. [Choose a deployment model](deployment-model/). Use the multi-tenant example for a shared operator.
   For a dedicated operator, [prepare the target namespace and chart values](../configure/installation/#run-in-single-tenant-mode).
2. [Install the operator](install/). Record the candidate commit and chart digest.
3. Check how the controller gets access to the namespace.

   - **Multi-tenant** — [Onboard `openbao-demo`](onboard-namespace/) and verify the Provisioner handoff.
   - **Single-tenant** — Verify `WATCH_NAMESPACE` and the RoleBinding in `openbao`. Skip `OpenBaoTenant`.

4. [Create the first cluster](create-cluster/) in that namespace. Verify the voter, the client login and the
   authenticated read. Follow the cleanup instructions before you release the environment.

Use [operator authentication](../configure/operator-authentication/) and
[operator authorization](../configure/operator-authorization/) to check which identity each operation uses.
