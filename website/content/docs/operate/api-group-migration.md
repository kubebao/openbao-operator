---
title: Migrate to the kubebao.org API group
description: Move a 0.6 installation to 0.7 before you upgrade to this release.
weight: 20
aliases:
  - /docs/operate/api-group-migration/helm/
  - /docs/operate/api-group-migration/kubectl/
  - /docs/operate/api-group-migration/flux-helmrelease/
  - /docs/operate/api-group-migration/flux-kustomization/
  - /docs/operate/api-group-migration/argocd/
verifiedBy:
  - hack/ci/operator-upgrade-e2e.sh
  - charts/openbao-operator/values.schema.json
  - config/policy/openbao-validate-openbaocluster.yaml
---

Since 0.7.0, the operator serves `OpenBaoCluster`, `OpenBaoTenant` and `OpenBaoRestore` as `kubebao.org/v1alpha1`.
Releases up to 0.6.3 served them as `openbao.org/v1alpha1`. Only the 0.7 releases include the `api-migration`
command that moves an installation between these API groups.

{{< callout type="warning" title="Do not upgrade a 0.6 installation in place" >}}
This operator does not reconcile `openbao.org` resources. If you install it over a 0.6 installation, the workloads
keep running without an operator.
{{< /callout >}}

## Upgrade from 0.6

1. Upgrade the operator to 0.6.3.
2. Open the guide for the 0.7 command. Select **0.7.x** in the version selector of this page. You can also read its
   [source on the 0.7 branch](https://github.com/kubebao/openbao-operator/blob/release-0.7/website/content/docs/operate/api-group-migration/_index.md).
   Use the command, chart and images of the latest 0.7 release, and finish `commit`.
3. [Upgrade the operator](../upgrade-operator/) from 0.7 to this release.

The maintainers fix security and correctness problems in the 0.7 command until **30 April 2027**. After that date,
the published 0.7 files and the guide stay available, but they get no more fixes.

## Clean up after the migration

- **Helm values:** The migration leaves `controller.apiMigrationHold: false` in the values of the release. Remove it.
  This chart ignores `false` and rejects `true`.
- **Kustomize:** Remove any reference to the `api-migration-hold` and `api-migration-stopped` components. This release
  does not include them.
- **Migrated Clusters:** Keep the `migration.kubebao.org/source-uid` annotation. The operator uses it to
  authenticate to OpenBao, and the admission policy prevents changes to it.
