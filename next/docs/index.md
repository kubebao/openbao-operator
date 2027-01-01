# Documentation

OpenBao Operator Next · Unreleased · Page revision c53c24c9138a88e708d573ad0495200f94fc8871

Tracks unreleased behavior on main. Do not use it as a stable production contract.

[Canonical page](https://docs.kubebao.org/next/docs/) · [Manual index](https://docs.kubebao.org/next/docs/llms.txt)

Install OpenBao Operator, verify a deployment, respond to incidents and plan changes.

This manual describes the unreleased operator. For a running installation, check the controller image or Helm
release and select the matching manual. The OpenBao server version alone cannot identify the operator release.

## Start with the cluster you have

| Situation | First step |
| --- | --- |
| Clients cannot connect | [Collect cluster evidence](https://docs.kubebao.org/next/docs/operate/troubleshoot/) before you change the workload. |
| A voter stays sealed | [Check the unseal provider, credentials and key](https://docs.kubebao.org/next/docs/operate/recover-sealed/). |
| Raft has no leader | [Identify the surviving voters](https://docs.kubebao.org/next/docs/operate/recover-no-leader/). Preserve their volumes. |
| A restore ends in `Unknown` | [Establish what ran](https://docs.kubebao.org/next/docs/operate/restore/recover-uncertain/) before you submit anything else. |
| A rollout stops | [Examine the held upgrade](https://docs.kubebao.org/next/docs/operate/upgrades/#recover-a-held-rolling-failure). |

## Install or change a cluster

| Goal | Procedure |
| --- | --- |
| Try the operator | [Choose the namespace model](https://docs.kubebao.org/next/docs/get-started/), install it and verify an authenticated read. |
| Plan production | [Design a separate Hardened deployment](https://docs.kubebao.org/next/docs/get-started/prepare-day-2/) and [check readiness](https://docs.kubebao.org/next/docs/operate/production-readiness/). |
| Configure access | [Set identity, storage, network and trust](https://docs.kubebao.org/next/docs/configure/). Review [who can change them](https://docs.kubebao.org/next/docs/security/). |
| Protect data | [Verify a backup in storage](https://docs.kubebao.org/next/docs/operate/backups/) and [rehearse a restore](https://docs.kubebao.org/next/docs/operate/restore/). |
| Maintain the service | [Drain, resize or restart](https://docs.kubebao.org/next/docs/operate/maintenance/). Check [other operations](https://docs.kubebao.org/next/docs/operate/). |
| Upgrade an existing installation | Choose [the operator](https://docs.kubebao.org/next/docs/operate/upgrade-operator/) or [the OpenBao server](https://docs.kubebao.org/next/docs/operate/upgrades/). |

Use the [reference](https://docs.kubebao.org/next/docs/reference/) to check version support, API fields, conditions and known limitations.
