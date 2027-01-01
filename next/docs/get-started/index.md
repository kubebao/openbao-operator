# Get started

OpenBao Operator Next · Unreleased · Page revision c53c24c9138a88e708d573ad0495200f94fc8871

Tracks unreleased behavior on main. Do not use it as a stable production contract.

[Canonical page](https://docs.kubebao.org/next/docs/get-started/) · [Manual index](https://docs.kubebao.org/next/docs/llms.txt)

Install a shared or dedicated operator and verify client access to a disposable OpenBao cluster.

Use a disposable Kubernetes environment for the evaluation. The example creates one Development voter, signs in
as a scoped client and reads that client's policies. It leaves storage and unseal material under your control.

For production planning, start with [a separate Hardened deployment](https://docs.kubebao.org/next/docs/get-started/prepare-day-2/). If the operator is already
installed, confirm its version and [namespace model](https://docs.kubebao.org/next/docs/get-started/deployment-model/) before you create a cluster.

## Before you begin

Check [Kubernetes compatibility](https://docs.kubebao.org/next/docs/reference/compatibility/). The installer needs cluster-wide authority to manage
custom resource definitions (CRDs), role-based access control (RBAC) and admission policies. Agree on who manages
the operator namespace, workload namespace and OpenBao access. For restricted networks,
[prepare the images](https://docs.kubebao.org/next/docs/configure/air-gapped/) first.

## Choose the outcome

1. [Choose a deployment model](https://docs.kubebao.org/next/docs/get-started/deployment-model/). Use the multi-tenant example for a shared operator.
   For a dedicated operator, [prepare the target namespace and chart values](https://docs.kubebao.org/next/docs/configure/installation/#run-in-single-tenant-mode).
2. [Install the operator](https://docs.kubebao.org/next/docs/get-started/install/). Record the candidate commit and chart digest.
3. Check how the controller gets access to the namespace.

   - **Multi-tenant** — [Onboard `openbao-demo`](https://docs.kubebao.org/next/docs/get-started/onboard-namespace/) and verify the Provisioner handoff.
   - **Single-tenant** — Verify `WATCH_NAMESPACE` and the RoleBinding in `openbao`. Skip `OpenBaoTenant`.

4. [Create the first cluster](https://docs.kubebao.org/next/docs/get-started/create-cluster/) in that namespace. Verify the voter, the client login and the
   authenticated read. Follow the cleanup instructions before you release the environment.

Use [operator authentication](https://docs.kubebao.org/next/docs/configure/operator-authentication/) and
[operator authorization](https://docs.kubebao.org/next/docs/configure/operator-authorization/) to check which identity each operation uses.
