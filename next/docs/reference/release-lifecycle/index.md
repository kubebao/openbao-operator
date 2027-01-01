# Release and support lifecycle

OpenBao Operator Next · Unreleased · Page revision c53c24c9138a88e708d573ad0495200f94fc8871

Tracks unreleased behavior on main. Do not use it as a stable production contract.

[Canonical page](https://docs.kubebao.org/next/docs/reference/release-lifecycle/) · [Manual index](https://docs.kubebao.org/next/docs/llms.txt)

Release channels, support window, stable gates, and the pre-GA API lifecycle.

The project provides best-effort maintenance for the latest stable release. Prerelease, edge, and nightly builds are
validation channels, not additional supported release lines.

## Release channels

| Channel | Use | Support posture |
| --- | --- | --- |
| Stable (`X.Y.Z`) | Real deployments | Latest stable line receives best-effort maintenance |
| Prerelease (`-rc`, `-beta`, `-alpha`) | Evaluate the next stable release | Staging and evaluation only |
| Edge | Validate each green merge to `main` | No production support commitment |
| Nightly | Scheduled lifecycle and drift validation | No production support commitment |

Pin an exact stable operator and chart version in production. Stay close to the latest stable line, and rehearse the
upgrade on the same Kubernetes distribution and integrations before changing production.

## Documentation lines

Documentation is versioned by minor release, not by patch:

| Route | Contract |
| --- | --- |
| Unprefixed | Current stable minor line |
| `/latest/` | Compatibility redirect to the current stable home |
| `/0.6.x/` | Published 0.6.x line through 0.6.3 |
| `/next/` | Unreleased behavior on `main`; evaluation only |

Retired lines redirect to their final release note: `/0.5.x/` to 0.5.3 and `/0.4.x/` to 0.4.2.
A patch release updates the existing minor line and its release note. Before a new `0.X.0` release, the reviewed
`next` contract becomes that minor line and its generated API reference is pinned to the final tag.

## Stable release cadence

The next planned release is **0.8.0** from `main`. Maintainers aim for three weeks of development and one week of
stabilization. During stabilization, they review documentation and generated artifacts, test upgrades, backups and
restores, and investigate regressions. If qualification fails or a blocker remains, they delay the release.
The four-week target does not guarantee a publication date.

Maintainers publish a release candidate (RC) for each minor release and for changes with meaningful runtime,
security or lifecycle impact. They review feedback from the public RC and run full qualification for every stable
release, including patches and promotions with no code changes since the RC.

### Maintenance branches

The project maintains one regular release line. Until 0.8.0 ships, maintainers consider patches on `release-0.7`
only for urgent security or data integrity issues, regressions, or broken backup, restore or upgrade paths.
No 0.7.2 release is scheduled. Routine dependency updates and features go to `main`.

After publishing a stable `X.Y.0`, maintainers create `release-X.Y` from the published commit. When 0.8.0 ships,
`release-0.8` takes over regular maintenance.

### Temporary migration support for 0.7.x

Support for the 0.7.x API migrator ends on **30 April 2027**. Between the release of 0.8.0 and that date,
`release-0.7` accepts only security and correctness fixes for the migrator. The published 0.7.x files stay available.

To migrate from 0.6.3, use the migration binary that matches the latest supported 0.7.x destination.
Finish `commit` on 0.7.x before upgrading to 0.8.0. Direct migration from 0.6.3 to 0.8.0 is unsupported.

## Stable release gates

A stable release requires:

- clean pull-request CI on the release branch or release pull request;
- a passed release-profile qualification of the release pull request, including the end-to-end release gate;
- reviewed documentation, compatibility data, and generated artifacts;
- reviewed nightly and performance signals;
- no known upgrade, backup, or restore regression; and
- no open release blocker.

A tracked flaky nightly does not automatically block a release when the release-specific evidence is clean. A
confirmed product regression does.

## Compatibility and support

[Compatibility](https://docs.kubebao.org/next/docs/reference/compatibility/) records the versions and platforms exercised by CI. That evidence does not create
a longer support window or guarantee every cloud, distribution, topology, and integration.

The `Hardened` profile describes the production security posture. It does not change the pre-GA API stability or
best-effort support contract.

## Pre-GA API lifecycle

The operator serves and stores one API version, `kubebao.org/v1alpha1`. Existing clients can keep
reading the phase, replica count, installed version and conditions. When you adopt the
[structured observations](https://docs.kubebao.org/next/docs/reference/status-and-events/#openbaocluster-status), handle missing fields on
existing objects. Compare generations before you act on a condition. Avoid parsing message text
or using internal controller checkpoints as health signals.

| Change | Current contract |
| --- | --- |
| Minor release (`0.Y.0`) | Can include breaking API or behavior changes with an explicit migration path |
| Patch release (`0.Y.Z`) | Avoids intentional breaks except when safety or data integrity requires urgent action |
| Security or integrity fix | Can shorten the normal deprecation period; release notes must identify the exception |

The lifecycle policy covers CRD versions and fields, user-visible defaults, installation, and upgrade behavior. When
the project deprecates a field or behavior, the same release must identify the replacement in API comments,
documentation, and release notes. Keep a deprecated field for at least one minor release when feasible.

When the project adds another CRD version, it will use Kubernetes-native `served`, `storage`, `deprecated`, and
`deprecationWarning` controls. The current CRDs do not need a conversion webhook because each exposes only
`v1alpha1`.

## Security fixes

Except for the migration fixes described above, security fixes target the latest stable release.
Report vulnerabilities through the repository's private GitHub Security Advisory form.
Keep sensitive details out of public issues.
