---
title: Documentation
description: Install OpenBao Operator, verify a deployment, respond to incidents and plan changes.
weight: 1
hideChildren: true
verifiedBy:
  - website/data/version_lines.yaml
  - website/data/navigation.yaml
---

This manual describes the unreleased operator. For a running installation, check the controller image or Helm
release and select the matching manual. The OpenBao server version alone cannot identify the operator release.

## Start with the cluster you have

| Situation | First step |
| --- | --- |
| Clients cannot connect | [Collect cluster evidence](operate/troubleshoot/) before you change the workload. |
| A voter stays sealed | [Check the unseal provider, credentials and key](operate/recover-sealed/). |
| Raft has no leader | [Identify the surviving voters](operate/recover-no-leader/). Preserve their volumes. |
| A restore ends in `Unknown` | [Establish what ran](operate/restore/recover-uncertain/) before you submit anything else. |
| A rollout stops | [Examine the held upgrade](operate/upgrades/#recover-a-held-rolling-failure). |

## Install or change a cluster

| Goal | Procedure |
| --- | --- |
| Try the operator | [Choose the namespace model](get-started/), install it and verify an authenticated read. |
| Plan production | [Design a separate Hardened deployment](get-started/prepare-day-2/) and [check readiness](operate/production-readiness/). |
| Configure access | [Set identity, storage, network and trust](configure/). Review [who can change them](security/). |
| Protect data | [Verify a backup in storage](operate/backups/) and [rehearse a restore](operate/restore/). |
| Maintain the service | [Drain, resize or restart](operate/maintenance/). Check [other operations](operate/). |
| Upgrade an existing installation | Choose [the operator](operate/upgrade-operator/) or [the OpenBao server](operate/upgrades/). |

Use the [reference](reference/) to check version support, API fields, conditions and known limitations.
