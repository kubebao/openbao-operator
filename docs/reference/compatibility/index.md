# Compatibility

OpenBao Operator 0.7.x · Stable · 0.7.1 · Source a272afd9fc337c6c9ddbcc0cfe95749f67e2bced

[Canonical page](https://docs.kubebao.org/docs/reference/compatibility/) · [Manual index](https://docs.kubebao.org/docs/llms.txt)

Configured validation targets, focused qualification, and the production upgrade stance.

The operator and Helm chart require Kubernetes 1.34 or newer. The tables describe configured validation targets
and focused checks. Inspect the matching release's `provenance-index.json` for its source tag, artifact digests,
and publisher identities. The release PR checks record candidate qualification. The
[release lifecycle](https://docs.kubebao.org/docs/reference/release-lifecycle/#stable-release-gates) defines the gates required before publication.

Release qualification and focused checks retain their stated scope. They do not qualify every cloud authentication
method, distribution, seal, storage driver, or topology.

## Kubernetes versions

| Version | Validation | Support posture |
| --- | --- | --- |
| 1.37.x | Pull requests, nightly tests, release checks, and operator upgrades on 1.37.0 | Primary target with OpenBao 2.7.4 |
| 1.36.x | Daily smoke tests, alternating weekly tests, and release checks on 1.36.4 | Compatibility target |
| 1.35.x | Daily smoke tests, alternating weekly tests, and release checks on 1.35.8 | Compatibility target |
| 1.34.x | Operator upgrade from the previous stable release to the release candidate on 1.34.11 only | Helm minimum. [Upstream support ended on October 27, 2026](https://kubernetes.io/releases/1.34/). |
| OpenShift | Manifest, Helm, admission, and focused platform coverage | Validate on the target cluster |

If you run Kubernetes 1.34, plan to upgrade to a supported minor version. The focused check keeps
Kubernetes at 1.34.11 throughout the operator upgrade. Performance tests use a separate baseline.

## OpenBao versions

| Version | Validation | Production note |
| --- | --- | --- |
| [2.7.4](https://github.com/openbao/openbao/releases/tag/v2.7.4) | Default CI, nightly, and release target. Configuration, policy, controller JWT, and TLS checks | Prepare external plugins before [upgrading from 2.6](https://docs.kubebao.org/docs/operate/openbao-270/) |
| 2.7.3 | Focused standalone policy, hybrid TLS, snapshot restore, and follower-restart checks | Kubernetes rollout and migration qualification remains separate |
| 2.7.2 | Source for single-step upgrades to 2.7.4. Earlier lifecycle, rolling upgrade, and fresh-target restore checks | Validate the exact production combination in staging |
| 2.7.1 | Config parser, CI container checks, and focused local lifecycle, rolling-upgrade, and restore qualification | Prepare external plugins before upgrading; see [OpenBao 2.7 migration](https://docs.kubebao.org/docs/operate/openbao-270/) |
| 2.7.0 | Config parser and focused local lifecycle, upgrade, restore, and PKCS#11 qualification; rolling-upgrade source for local 2.7.1 qualification | Use the latest qualified security patch |
| 2.6.6 | Focused standalone policy-reconciliation checks | Kubernetes rollout and migration qualification remains separate |
| 2.6.5 | Migration and configuration checks. Earlier lifecycle, rolling upgrade, backup, and recovery checks | Validate the exact production combination in staging |
| 2.6.4 | Previous default target; local lifecycle, rolling-upgrade, backup, restore, and SoftHSM PKCS#11 and KMIP seal qualification | Use the latest qualified security patch |
| 2.6.3 | OpenBao Operator 0.5.1 validation target; rolling-upgrade source for local 2.6.4 qualification | Use the latest qualified security patch |
| 2.6.2 | OpenBao Operator 0.5.0 release target | Use the latest qualified security patch |
| Other 2.6.x | Not individually release-gated | Validate the exact patch in staging |
| 2.5.x | Historical source coverage; outside the default config gate | Do not cross to 2.6 or newer until a compatible upgrade path is qualified |
| 2.4.x | Outside the default config gate | Do not cross to 2.6 or newer until a compatible upgrade path is qualified |
| 2.3.x | Not validated | Out of support scope |

The configuration compatibility gate checks OpenBao 2.6.5 for migration and 2.7.4 for current deployments.
These labels describe operator validation. The [upstream support policy](https://openbao.org/community/policies/support/)
provides best-effort support centered on the latest release and does not promise a two-minor maintenance window.

> **WARNING · OpenBao 2.6 mixed-version limitation**
>
> OpenBao 2.6 changed its internal request-forwarding gRPC service name. Reproduction with 2.5.5 and 2.6.5 shows that
> older voters cannot forward requests to an upgraded leader. The newer client's fallback does not provide the legacy
> server endpoint that older clients need. Neither RollingUpdate nor BlueGreen provides a qualified crossing from
> pre-2.6 servers to 2.6 or newer. Keep the current server version until a compatible upgrade path is qualified.
> See the [upgrade limitation](https://docs.kubebao.org/docs/operate/upgrades/#choose-the-strategy). This does not establish datastore downgrade
> compatibility or qualify a cross-version snapshot restore.


## Restore version support

Fresh-target restore templates and scheduled restore-test templates accept stable OpenBao releases from 2.7.0
onward, including later minor and major releases. Admission does not require each release to appear in a version allowlist. Prereleases and
versions below 2.7.0 are rejected. Each target must run the exact source version recorded with its snapshot.
Versions with build metadata require an explicit matching image because `+` is not valid in an image tag.

The validation table records tested combinations; accepting a version does not establish that every provider,
plugin, or future release works with the current operator. The daily Restore Compatibility workflow is configured
to test 2.7.0 and the latest stable upstream release with scheduled restores, retained recovery, authentication,
fixture data reads, and target restart. Its results apply to the versions and operator commit recorded in each run.
Known incompatibilities require a documented exclusion and a regression test before adding a version-specific block.

Runtime checks verify bootstrap, unseal, cluster identity, version, and healthy leadership. The snapshot digest is
compared with a known value only when `source.expectedDigest` is supplied; scheduled tests supply it from backup
metadata. Scheduled restore tests do not authenticate as application users or read their secrets. The additional
authentication and data checks belong to the CI fixture. A successful restore test establishes only its
[documented checks](https://docs.kubebao.org/docs/operate/restore/tests/).

## OpenBao 2.6.5 and 2.7.2 upgrade considerations

[OpenBao 2.6.5](https://github.com/openbao/openbao/releases/tag/v2.6.5) and
[OpenBao 2.7.2](https://github.com/openbao/openbao/releases/tag/v2.7.2) include upstream security fixes.
Review SSH roles that use identity templates before upgrading. Template substitutions reject wildcard characters
(`*`) by default. Enable `allow_wildcards_in_identity_templates` only when all substituted identity data is trusted.

OpenBao 2.7.2 also fixes health responses during leader promotion, cluster-wide external plugin reloads, and
OpenBao namespace deletion after a pre-2.7 upgrade.

## Earlier focused qualification

The following results retain their original scope. Cilium native routing remains unqualified; VXLAN coverage does
not qualify native routing. Cloud identity, storage-driver, and network-topology changes require separate staging
evidence.

### OpenBao 2.6.6 and 2.7.3

Focused checks at operator source [3338a9061](https://github.com/kubebao/openbao-operator/commit/3338a9061c46fd4a00f6b6becaf43327602bb372)
pass policy authorization and repair against both versions. The 2.7.3 three-voter container fixture also passes
hybrid TLS, Raft membership, snapshot save and restore, and follower restart. These checks use digest-pinned server
images and do not qualify Kubernetes rolling upgrades, API-group migration, or external provider combinations on
those patches.

### OpenBao 2.6.5 and 2.7.2

Kind qualification uses Kubernetes 1.36.1 on Linux ARM64 in a single-node cluster with the CSI hostpath storage
fixture. Both versions pass fresh initialization.
Rolling upgrades pass from 2.6.4 to 2.6.5 and from 2.7.1 to 2.7.2 with three voters, one read replica, and retained data.
Separate container and Envtest checks pass policy reconciliation and controller JWT isolation on both versions.
The 2.7.2 hybrid PQ TLS container check also covers Raft membership, snapshot restore, and follower restart.

On 2.6.5, S3 backup and existing-target recovery pass with RustFS. Recovery checks administrator acknowledgement,
managed voter and read-replica replacement, and KV access. The existing-target restore keeps an unconfirmed
application outcome after recovery.

On 2.7.2, fresh-target restore tests pass with static and Transit seals. They cover scheduled disposable restores,
reader account reuse, cleanup, and retained-target handoff. Each fresh target has one voter.

The SoftHSM fixture builds on 2.6.5. PKCS#11 and KMIP lifecycle qualification remains listed under 2.6.4.
These local checks cover the stated Kubernetes version, architecture, storage fixture, and upgrade pairs.

### OpenBao 2.6.3

Local qualification uses Kubernetes 1.34.3 on Linux ARM64 with static unseal and operator-managed TLS. It covers
fresh self-initialization, file audit output, a 2.6.2 to 2.6.3 rolling upgrade with three voters and one read replica,
and S3 backup and restore with RustFS. The restore checks voter replacement, read-replica recovery, and retained data.
These checks do not qualify external unseal providers, cloud storage credentials, or a pre-2.6 `BlueGreen` transition.

### OpenBao 2.7.0

Focused qualification uses Kubernetes 1.34.3 on Linux ARM64. It covers fresh self-initialization and file audit
storage, 2.6.3 to 2.7.0 rolling and BlueGreen upgrades with retained data, and S3 backup and restore with RustFS.
The rolling case includes three voters and a read replica. The BlueGreen case includes a pre-upgrade snapshot,
non-voter synchronization, membership changes, and service availability assertions.

The external PKCS#11 0.1.0 plugin passes SoftHSM initialization, restart, and scale tests on both 2.6.3 and 2.7.0.
A one-voter PKCS#11 cluster also completes a 2.6.3 to 2.7.0 upgrade with the same cluster identity and PVCs.
A separate server configuration check covers a digest-pinned OCI plugin with inferred metadata. These results do
not qualify cloud KMS credentials, vendor HSMs, PKCS#11 0.2.0, or removed application plugins.

### OpenBao 2.6.4 and 2.7.1

Both releases are upstream security patches. Local qualification uses Kubernetes 1.36.1 on Linux AMD64 with Kind.
The core lifecycle and manager selection passes on each version. Rolling upgrades pass from 2.6.3 to 2.6.4, from
2.7.0 to 2.7.1, and from 2.5.5 to 2.6.4, including operation-lock, recovery, and idle strategy-switch coverage. S3
backup and `OpenBaoRestore` recovery pass on 2.6.4 with RustFS. Fresh-target restores and scheduled restore tests pass
on 2.7.1, which restore cluster templates now accept alongside 2.7.0. Policy reconciliation and controller JWT checks
pass on both versions, and hybrid PQ TLS passes on 2.7.1.

The SoftHSM fixture builds on 2.6.4 with the pinned PKCS#11 0.1.0 plugin. On 2.6.4, a SoftHSM-backed PKCS#11 cluster
and a PyKMIP-backed KMIP cluster each initialize, auto-unseal after a Pod restart, and scale up and back down with the
seeded key material. These checks do not qualify cloud KMS providers, vendor HSMs, PKCS#11 or KMIP seals on 2.7.1,
cloud storage credentials, or other Kubernetes versions and architectures.

## Production upgrade rule

Validate the exact Kubernetes distribution, OpenBao version, unseal mechanism, storage, networking, and upgrade strategy in staging before changing production—even when both versions appear in the validated matrix.
