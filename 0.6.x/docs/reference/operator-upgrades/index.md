# Upgrade the operator

OpenBao Operator 0.6.x · Previous stable · 0.6.3 · Page revision 483de2b6a3038bd282009dfec3728b60fd977713

Documentation for the 0.6 minor line through OpenBao Operator 0.6.3.

[Canonical page](https://docs.kubebao.org/0.6.x/docs/reference/operator-upgrades/) · [Manual index](https://docs.kubebao.org/0.6.x/docs/llms.txt)

Supported operator upgrade paths, CRD sequencing, verification, and downgrade stance.

Upgrade the CRDs before the controller whenever the target release changes the CRD bundle. This page covers the
operator installation. Changes to the OpenBao workload version use `spec.version` and the cluster upgrade strategy.

## Supported paths

| Operator path | Project stance | Action |
| --- | --- | --- |
| Stable patch, `0.Y.Z` to the next patch | Supported maintenance path | Review the release notes and upgrade |
| Stable minor, `0.Y.Z` to `0.(Y+1).0` | Supported with release-note review | Move sequentially and validate in staging |
| Skip multiple minor releases | Not recommended | Apply intermediate migrations in order |
| Routine operator downgrade | Unsupported | Prefer a forward fix; treat any rollback as recovery |

> **WARNING · Back up before changing the operator**
>
> Take and verify a current backup for every managed production cluster. An operator rollback is not a data rollback.


## Prepare new-cluster templates

New Development and Hardened clusters require `controllerJWTMode: Target`, self-init OIDC, and a non-empty self-init
request list. Update templates and automation before they create objects. Existing omitted or Shared objects retain
read and ordinary update behavior. An operator upgrade does not migrate their roles or revoke existing bootstrap
Secrets. Their optional [in-place migration](https://docs.kubebao.org/0.6.x/docs/operate/controller-jwt-migration/) requires administrator preparation
and is one-way. Deleting and recreating a CR uses the new CREATE contract.

## Restore changes in this release

- Finish in-flight restores before upgrading. Requests from older releases do not use the submission claim.
- A restore into an existing cluster now ends `Unknown` and waits for an administrator acknowledgement. The operator
  no longer drains read replicas or restarts voters automatically; `Resume` runs a managed restart instead. See
  [Recover an uncertain restore](https://docs.kubebao.org/0.6.x/docs/operate/restore/recover-uncertain/).
- `status.restore` on `OpenBaoCluster` is deprecated and no longer written.
- `openbao_restore_state` adds values 4–7. An unresolved recovery takes precedence; otherwise the newest retained
  request determines the value. Update alerts that assume the previous values.
- Static-unseal clusters can use `spec.unseal.credentialsSecretRef` as their key source, and admission prevents
  changing it later. Earlier releases ignored this field for static clusters. A cluster that already has an
  operator-generated `<cluster>-unseal-key` keeps using that key, so an existing reference stays ignored.

## Upgrade from 0.6.2 to 0.6.3

Finish active lifecycle operations and install the fix on a settled cluster. It
cannot protect a rollout already started by an older operator. Verify a current
backup, a rehearsed restore path, administrator access, and seal recovery material.

Before upgrading a custom controller identity, grant authenticated read access to
`sys/storage/raft/configuration` and `sys/storage/raft/autopilot/state`. The default
self-init OIDC controller policy already provides these reads. The operator holds
voter rollouts if authenticated Raft observations are unavailable.

Apply the 0.6.3 CRDs with server-side apply before upgrading the matching chart,
admission policies, RBAC, operator, and helper defaults during a maintenance window.
The CRDs add snapshot size budgets for restore requests and scheduled restore tests.
The default remains 8 GiB; see [Restore larger snapshots](https://docs.kubebao.org/0.6.x/docs/operate/restore/#restore-larger-snapshots)
before selecting a larger budget. Verify quorum, Pod readiness, and client behavior.
Keep the startup budget configured for databases that need longer to open.
Upgrade the separate OpenBao server image only when you intend to change its version.

See [OpenBao Operator 0.6.3](https://docs.kubebao.org/releases/0.6.3/) for release status and
[Raft catch-up checks](https://docs.kubebao.org/0.6.x/docs/operate/upgrades/#wait-for-raft-catch-up-between-voter-replacements)
for progress events and held-rollout diagnostics. Do not lower the StatefulSet
partition manually to bypass the check.

## Upgrade a Helm installation

1. Replace `X.Y.Z` with the exact target release.
2. Apply the release CRDs.

   Review the release CRD schema and any local changes before transferring field ownership. Helm can retain
   ownership of `spec.versions`. The `--force-conflicts` flag replaces conflicting fields with the reviewed release
   schema.

   ```bash
   kubectl apply --server-side --force-conflicts -f \
     https://github.com/kubebao/openbao-operator/releases/download/X.Y.Z/crds.yaml
   ```

   Confirm that all three CRDs apply successfully before upgrading the chart.

3. Upgrade the chart.

   ```bash
   helm upgrade openbao-operator \
     oci://ghcr.io/kubebao/charts/openbao-operator \
     --version X.Y.Z \
     --namespace openbao-operator-system
   ```

Helm does not upgrade CRDs stored in a chart's `crds/` directory. Applying the release bundle first prevents the new
controller from starting against an older schema.

## Verify the upgrade

1. Verify the operator workloads.

   ```bash
   kubectl -n openbao-operator-system get deployments,pods
   ```

2. Verify that the stored CRD version is `v1alpha1` and that the CRDs report `Established=True`.

   ```bash
   kubectl get crd openbaoclusters.openbao.org \
     -o jsonpath='{.status.storedVersions}{"\n"}{.status.conditions}{"\n"}'
   ```

3. Inspect each managed cluster's phase, conditions, and recent events.

   ```bash
   kubectl get openbaocluster -A
   kubectl -n <namespace> describe openbaocluster <name>
   ```

## Recover from a failed operator upgrade

Prefer a forward fix on a newer stable release. If that is not possible, validate the exact older controller and CRD
combination in staging before changing production. Use backup and restore procedures when the failure affects the
OpenBao data path; do not assume a chart rollback reverses CRD or workload state.
