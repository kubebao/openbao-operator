# Configure a cluster

OpenBao Operator 0.7.x · Stable · 0.7.1 · Source 53872f1cc402ca9e7753554ee75dcf81cd28b520

[Canonical page](https://docs.kubebao.org/docs/configure/) · [Manual index](https://docs.kubebao.org/docs/llms.txt)

Set the cluster baseline, then define its network, trust, exposure, and monitoring boundary.

Configure the cluster baseline before you expose OpenBao or depend on it. Start with the security profile because it
constrains every later choice.

## Configure the baseline

| Task | Outcome |
| --- | --- |
| [Choose a security profile](https://docs.kubebao.org/docs/configure/security-profile/) | Select the enforced `Development` or `Hardened` contract. |
| [Initialize the cluster](https://docs.kubebao.org/docs/configure/initialize/) | Define bootstrap requests, human access, operator access, and recovery-key custody. |
| [Operator authentication](https://docs.kubebao.org/docs/configure/operator-authentication/) | Align controller and Job identities, JWT audiences, and OpenBao roles. |
| [Operator authorization](https://docs.kubebao.org/docs/configure/operator-authorization/) | Keep controller, backup, restore, and upgrade policies separate. |
| [Configure unseal](https://docs.kubebao.org/docs/configure/unseal/) | Place the unseal root of trust and credentials outside the failure boundary you want to protect. |
| [Configure storage](https://docs.kubebao.org/docs/configure/storage/) | Choose voter and audit storage, understand expansion, and account for the current resource-control gap. |
| [Configure the server runtime](https://docs.kubebao.org/docs/configure/server/) | Set listener, lease, audit, plugin, and Raft Autopilot behavior. |

Complete those tasks in order for a new production cluster.

## Define the service boundary

| Task | Outcome |
| --- | --- |
| [Expose OpenBao](https://docs.kubebao.org/docs/configure/expose/) | Choose Gateway API, Ingress, or a direct Service and assign TLS and DNS ownership. |
| [Use Gateway API](https://docs.kubebao.org/docs/configure/gateway/) | Attach a compatible listener with passthrough or verified backend TLS. |
| [Configure network policy](https://docs.kubebao.org/docs/configure/network/) | Allow DNS, Kubernetes API, edge, monitoring, and external dependency traffic. |
| [Monitor OpenBao](https://docs.kubebao.org/docs/configure/monitor/) | Scrape operator and workload signals with explicit credentials, trust, and reachability. |
| [Add Argo CD health checks](https://docs.kubebao.org/docs/configure/argocd-health/) | Let sync waves and `argocd app wait --health` wait for a ready cluster and surface failed restores. |

Treat these as one boundary: a route without NetworkPolicy reachability is unusable, and a monitoring resource without
certificate trust or credentials is not an operational signal.

## Extend the deployment

| Task | Outcome |
| --- | --- |
| [Add Argo CD health checks](https://docs.kubebao.org/docs/configure/argocd-health/) | Wait for cluster availability and report failed or uncertain restores. |
| [Configure read replicas](https://docs.kubebao.org/docs/configure/read-replicas/) | Add a non-voter pool, choose its endpoint, and understand storage and upgrade behavior. |
| [Use private registries](https://docs.kubebao.org/docs/configure/air-gapped/) | Mirror every runtime image and separate kubelet pull credentials from controller verification credentials. |

## Keep ownership boundaries explicit

The operator owns the generated StatefulSets, Services, ConfigMaps, Secrets, and NetworkPolicies. You own the external
systems and policies those resources depend on, including:

- KMS, HSM, transit, and credential lifecycle;
- certificate issuers, DNS, and edge routing;
- StorageClasses, encryption, capacity, and failure domains;
- human identity, policy, and recovery-key custody;
- audit collection, backup storage, restore testing, and monitoring.

Do not edit generated workload resources directly. Change the `OpenBaoCluster` or use a documented maintenance or
recovery workflow.

> **WARNING · A valid manifest is not a production-ready service**
>
> Admission checks required fields and known unsafe combinations. It cannot prove that a human can sign in, a KMS key is
> recoverable, a StorageClass meets its durability claim, or a backup can restore. Test those outcomes before go-live.
