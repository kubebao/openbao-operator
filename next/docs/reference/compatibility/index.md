# Compatibility

OpenBao Operator Next · Unreleased · Page revision c53c24c9138a88e708d573ad0495200f94fc8871

Tracks unreleased behavior on main. Do not use it as a stable production contract.

[Canonical page](https://docs.kubebao.org/next/docs/reference/compatibility/) · [Manual index](https://docs.kubebao.org/next/docs/llms.txt)

Validated Kubernetes and OpenBao versions, focused qualification, and the production upgrade stance.

The operator and Helm chart require Kubernetes 1.34 or newer. The tables describe configured validation targets
and focused checks. Inspect the matching release's `provenance-index.json` for its source tag, artifact digests,
and publisher identities. The release PR checks record candidate qualification. The
[release lifecycle](https://docs.kubebao.org/next/docs/reference/release-lifecycle/#stable-release-gates) defines the gates required before publication.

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
| [2.7.4](https://github.com/openbao/openbao/releases/tag/v2.7.4) | Default CI, nightly, and release target. Configuration, policy, controller JWT, and TLS checks | Prepare external plugins before [upgrading from 2.6](https://docs.kubebao.org/next/docs/operate/openbao-270/) |
| 2.7.3 | Focused standalone policy, hybrid TLS, snapshot restore, and follower-restart checks | Kubernetes rollout and migration qualification remains separate |
| 2.7.2 | Source for single-step upgrades to 2.7.4. Earlier lifecycle, rolling upgrade, and fresh-target restore checks | Validate the exact production combination in staging |
| Earlier 2.7.x | Qualified for earlier operator releases | Use the latest qualified security patch |
| 2.6.6 | Focused standalone policy-reconciliation checks | Kubernetes rollout and migration qualification remains separate |
| 2.6.5 | Migration and configuration checks. Earlier lifecycle, rolling upgrade, backup, and recovery checks | Validate the exact production combination in staging |
| Earlier 2.6.x | Qualified for earlier operator releases or not individually release-gated | Use the latest qualified security patch |
| 2.5.x | Historical source coverage; outside the default config gate | Do not cross to 2.6 or newer until a compatible upgrade path is qualified |
| 2.4.x | Outside the default config gate | Do not cross to 2.6 or newer until a compatible upgrade path is qualified |
| 2.3.x | Not validated | Out of support scope |

The configuration compatibility gate checks OpenBao 2.6.5 for migration and 2.7.4 for current deployments.
Before you upgrade a cluster from 2.6 to 2.7, prepare external plugins with the
[OpenBao 2.7 migration](https://docs.kubebao.org/next/docs/operate/openbao-270/). From 2.6.5 and 2.7.2, SSH identity-template substitutions reject
wildcard characters by default; review the upstream release notes for
[2.6.5](https://github.com/openbao/openbao/releases/tag/v2.6.5) and
[2.7.2](https://github.com/openbao/openbao/releases/tag/v2.7.2) before upgrading.

These labels describe operator validation. The [upstream support policy](https://openbao.org/community/policies/support/)
provides best-effort support centered on the latest release and does not promise a two-minor maintenance window.

> **WARNING · OpenBao 2.6 mixed-version limitation**
>
> OpenBao 2.6 changed its internal request-forwarding gRPC service name. Reproduction with 2.5.5 and 2.6.5 shows that
> older voters cannot forward requests to an upgraded leader. The newer client's fallback does not provide the legacy
> server endpoint that older clients need. The operator blocks rolling upgrades from pre-2.6 servers to 2.6 or newer.
> Keep the current server version until a compatible upgrade path is qualified.
> See [Check version compatibility](https://docs.kubebao.org/next/docs/operate/upgrades/#check-version-compatibility). These results do not
> establish datastore downgrade compatibility or qualify a cross-version snapshot restore.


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
compared with `source.expectedDigest`, unless the request sets `source.allowUnverifiedSnapshot`. Scheduled tests supply
the digest from backup metadata. Scheduled restore tests do not authenticate as application users or read their secrets. The additional
authentication and data checks belong to the CI fixture. A successful restore test establishes only its
[documented checks](https://docs.kubebao.org/next/docs/operate/restore/tests/).

## Focused qualification

These results retain their original scope. Cilium native routing remains unqualified; VXLAN coverage does not
qualify native routing. Cloud identity, storage-driver, and network-topology changes require separate staging
evidence. Qualification for earlier OpenBao patches is recorded in the
[0.6.x compatibility reference](https://github.com/kubebao/openbao-operator/blob/483de2b6a3038bd282009dfec3728b60fd977713/website/snapshots/0.6.x/docs/reference/compatibility.md#earlier-focused-qualification).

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

## Production upgrade rule

Test the rolling upgrade in staging with the production Kubernetes distribution, OpenBao versions, unseal
mechanism, storage, and networking, even when both versions appear in the validated matrix.
