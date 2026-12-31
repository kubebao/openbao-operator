# API stability inventory

`v1alpha1.yaml` records the approved 0.5.0 stability decision for every user-facing
`spec` and `status` path in the three served CRDs. It is a release-planning contract,
not a declaration that `v1alpha1` is already stable.

Its `baseline: 0.4.2` and `release: 0.5.0` preserve the approved migration's
provenance. The operator-upgrade E2E harness uses these fields to select its
release notes and migration fixtures. They do not select the schema checker's
compatibility baseline, which advances independently after a supported release.

The inventory uses inherited path rules. Every top-level field requires an explicit
rule, while nested fields inherit the closest matching rule unless a more specific
decision overrides it. The checker expands those rules against the generated CRD
schemas, including schema roots, array items, map values, composed branches, and
Kubernetes merge semantics. It rejects unclassified top-level fields and requires
every schema-deprecated field to have an explicit `deprecated` rule.

`v1alpha1-paths.tsv` is the deterministic resolved contract. It ensures nested fields
cannot appear, disappear, or change their schema facts or inherited decision without a
reviewable snapshot diff.

The resolved review table derives field purpose, requiredness, defaults, and structural
validation directly from the generated schema. The policy file adds ownership,
semantic omission behavior where it differs from the schema, mutability, stable status
values, enforcement layers, module interaction, migration posture, and the approved
stability decision. `grow-only` and `transition-guarded` distinguish constrained writes
from freely mutable fields; `request-token` identifies changed values that trigger a
one-shot operator action.

Classifications have the following meanings:

- `beta-stable`: intended to retain its name, type, omission/default semantics,
  meaning, and mutability under the approved 0.5.0 freeze
- `additive-unfrozen`: supported current surface whose beta commitment still needs
  a later decision; compatible additions may continue
- `likely-move`: known candidate for validation or shape work before beta
- `deprecated`: compatibility field with a documented replacement
- `stable-automation`: status intended for machine consumers; message prose and
  expanding reason sets remain outside this guarantee
- `informational`: status intended for observation and debugging rather than a
  durable automation contract

Run the completeness check with:

```sh
make verify-api-stability-inventory
```

After an intentional inventory or CRD change, update and review the resolved snapshot:

```sh
make update-api-stability-inventory
```

Render the fully resolved field table for review with:

```sh
go run ./hack/tools/api_inventory --format markdown
```

## Approve an incompatible change

The gate rejects removed fields and tighter validation. When a release needs one, add the change to
`acceptedChanges` in `v1alpha1.yaml` with the kind, path, classification and detail from the report. Describe the
change in the upgrade guide and make `check-upgrade` report affected clusters.

## OpenBaoCluster status compatibility

Keep both the data available to readers and the data required to resume work when you change status.
These are separate decisions. The served and storage version remains `kubebao.org/v1alpha1`.

| Need | Fields to read | Compatibility decision |
| --- | --- | --- |
| Serving voter availability | `observedGeneration`, `Available` and `voters.readyReplicas` | Check the condition’s generation. A healthy serving pool can differ from `spec.replicas`. The legacy `readyReplicas` alone cannot distinguish zero from an unknown count. |
| Requested voter rollout | `VoterTemplateCurrent`, `voters.readyReplicas` and `voters.updatedReplicas` | Require a current, true condition and both counts equal to `spec.replicas`. Missing counts are unknown. |
| Server observations | `openbao` | A mixed pool can omit the version. Keep `currentVersion` as the installation baseline. |
| Read-pool membership | `ReadReplicasRegistered` | Keep `RaftMembershipReady` for current consumers. Neither condition establishes voter quorum. |
| Upgrade progress and outcome | `Upgrading` and `lastUpgrade` | Match the execution ID within one cluster UID. Never use the last result to resume an operation. |
| Controller recovery | `controllerState`, `operationLock`, `upgrade`, `blueGreen`, `upgradeRequests` and legacy restore data | Retain checkpoints needed by installed controllers, admission rules and recovery. Keep new recovery-only data under `controllerState`. |

For new optional fields, test objects written without the fields and verify that an upgrade with
unchanged inputs preserves the running workload. Preserve the differences between omitted settings,
explicit values and inherited defaults. Moving a field requires a migration path for its readers and
a way to resume any outstanding operation without repeating it.

The current controller supports only RollingUpdate. Retain the former BlueGreen fields and strategy value so
existing data survives a CRD update. An incompatible request blocks the upgrade. A compatible controller must
complete the switch and record its acceptance first. The new controller verifies the serving voter pool before
importing its identity. See [Switch to RollingUpdate](../../website/content/docs/operate/upgrade-operator.md#switch-to-rollingupdate-before-upgrading).

Before serving a second version, verify round trips across both schemas, field ownership under
server-side apply, admission rules and owner references, client discovery, and the behavior of the
CLI, Console and GitOps integrations. Test interrupted upgrades and restores with retained data.
Serving a new version, changing the storage version and declaring general availability each require
a separate release decision.

## CRD compatibility gate

The gate compares the generated CRDs with two committed snapshots offline. Either
comparison can block a change.

- `baselines/0.7.1.json` is the checker's default. It records the
  [0.7.1 release bundle](https://github.com/kubebao/openbao-operator/releases/download/0.7.1/crds.yaml)
  (SHA-256 `a336aae35de9082f6734f52a383a9d56c9c4ad92bbf5a360d1d435c65d07fe12`).
  This comparison covers fields added after 0.6.1, including the startup probe
  failure threshold on clusters and both restore templates.
- `baselines/0.6.1.json` records the
  [0.6.1 release bundle](https://github.com/kubebao/openbao-operator/releases/download/0.6.1/crds.yaml)
  (SHA-256 `286592e23e18f07e51120bdc55a40ae579c1466c69eb31877be0f5bb13df9732`).
  The gate checks this migration source independently to verify the API-group move.

Keep older snapshots for historical comparisons. The operator-upgrade harness
maintains its own runtime pins and separate 0.5.0-to-0.5.1 migration fixtures.

### API-group transitions

0.7.0 moves the CRDs from `openbao.org` to `kubebao.org`. A group change creates new
Kubernetes resources, so the checker would otherwise report every released field as
removed. The `groupTransitions` entry in `v1alpha1.yaml` declares the reviewed move.
For each baseline CRD in the `from` group, the checker:

1. Requires that the current CRDs no longer serve it.
2. Requires a current CRD with the same plural in the `to` group, the same kind, and
   the same served versions.
3. Compares the two schemas field by field with the ordinary rules.
4. Reports the move as one non-blocking `api-group-moved` change.

The checker rejects a declaration that the current CRDs do not satisfy. Removing the
declaration makes the move a breaking `field-removed` change again. Existing resources
move with the 0.7 [`api-migration`] command; the declaration does not replace that procedure.

`main` no longer contains that command. Keep `groupTransitions` while the supported baseline or required historical
comparisons cross this group change. Retiring the declaration and checker logic requires a separate baseline-policy
review. Preserve historical snapshots.

[`api-migration`]: https://github.com/kubebao/openbao-operator/tree/release-0.7/cmd/api-migration

Run the inventory and compatibility gate with:

```sh
make verify-api-contract
```

The gate rejects breaking and review-required schema changes, including field
removal, validation tightening, and changed defaults. Updating the inventory
snapshot does not authorize an incompatible schema change. The approved 0.5.0
field decisions remain in effect; this gate does not graduate `v1alpha1` to beta.

The checker recognizes the exact `OpenBaoCluster/v1alpha1` `rotationPeriod` presence-guard rewrite as compatible.
It preserves which inputs are accepted and replaces a missing-key evaluation error with the existing required-field
message. The match includes the resource, schema path, rule text, and rule metadata. Other CEL changes still require
semantic review. `TestCRD_OpenBaoCluster_TLSRotationPeriod` verifies the API-server behavior.

The checker also recognizes the exact fresh-restore validation rules. These rules
accept all requests that omit the new optional target and cleanup
fields. `TestCRD_FreshRestoreOptions` checks this boundary against the API server.
Changes to these rules still require semantic review.

The Service IP-family rules are also matched exactly, including their resource, paths, rule text, and metadata.
They accept every released main or read-replica Service configuration because those requests omit both new optional
fields. `TestCRD_ServiceIPFamilies` verifies legacy requests and the new combinations against the API server. Other
changes to Service validation remain subject to the compatibility gate.

The `API Contract` job runs for API, CRD, checker, gate-test, dependency, build-rule,
and gate-workflow changes, every push to `main`, and manual CI runs. `CI Required`
includes its result on pull requests and pushes. Manual runs report `CI Supplementary`.
Edge candidate builds and release image builds also depend
on this gate. Release validation verifies generated artifacts before checking
the API contract and labels the report with the release tag. Other runs use `next`.

To report schema differences for both baselines without rejecting them, run:

```sh
make report-crd-compatibility
```

`verify-api-contract` always enforces compatibility. The former
`CRD_COMPAT_MODE=report` override cannot weaken this gate. A direct checker invocation compares one baseline
and defaults to enforcement. To inspect the migration comparison alone, run:

```sh
go run ./hack/tools/crd_compatibility --mode report --baseline api/stability/baselines/0.6.1.json
```

After a supported release, download its published `crds.yaml`. Verify the release tag
and source commit, the release workflow's signature on `checksums.txt`, and the
bundle digest in both `checksums.txt` and `provenance-index.json`. Generate the
next baseline from that asset. Replace `<release>` with the published tag and
`/path/to/released/crds.yaml` with the downloaded asset path:

```sh
go run ./hack/tools/crd_compatibility \
  --write-baseline api/stability/baselines/<release>.json \
  --baseline-bundle /path/to/released/crds.yaml --release <release>
```

Review the recorded digest. Commit the new snapshot and update the checker default
and its tests. Keep the 0.6.1 migration check in place. Preserve the inventory's
approved migration metadata unless a new migration plan, release notes, and upgrade
fixtures are reviewed together. Run `make verify-api-contract verify-operator-upgrade-e2e`
to check both contracts. Never replace a released baseline with schemas generated
from the current checkout. A planned incompatible change requires a reviewed
migration and compatibility-policy change before integration.
