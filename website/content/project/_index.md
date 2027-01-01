---
title: Project
description: Direction, public design work, governance, and ways to participate in OpenBao Operator.
weight: 7
hideChildren: true
---

OpenBao Operator is maintained by [KubeBao](https://kubebao.org), an independent open-source project. It is not an official OpenBao project.

The repository and new releases use the `kubebao` organization. Releases published before the move, including
0.5.1 and earlier, retain their `dc-tec` image and chart locations and original signing identities.

OpenBao Operator 0.7 changed the Kubernetes API group from `openbao.org` to `kubebao.org`. If you run 0.6,
do not upgrade in place. [Follow the migration guide](../docs/operate/api-group-migration/).
You can [share migration feedback in issue #785](https://github.com/kubebao/openbao-operator/issues/785).

The operator handbook documents the current release contract. This section records future direction and design work
that is not part of it.

<div class="link-grid">
  <a href="roadmap/"><strong>Roadmap</strong><p>Current lifecycle foundation, future modules, principles, and explicit non-goals.</p></a>
  <a href="claims-and-service-offerings/"><strong>Claims and Service Offerings</strong><p>Future self-service design above the concrete OpenBaoCluster API.</p></a>
  <a href="../contribute/"><strong>Contribute</strong><p>Set up the repository, follow its standards, and validate a change.</p></a>
  <a href="https://github.com/kubebao/openbao-operator"><strong>Repository</strong><p>Issues, discussions, source, releases, and project history.</p></a>
</div>
