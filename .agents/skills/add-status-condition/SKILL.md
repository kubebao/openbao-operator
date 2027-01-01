---
name: add-status-condition
description: Add or change an OpenBaoCluster status.conditions entry, its observation, reasons, transitions, and tests.
---

# Change an OpenBaoCluster condition

## Identify the writer

Check the [status field owners](../../../website/content/contribute/architecture/invariants-and-boundaries.md#treat-status-as-owned-planes).
Health owns top-level `status.conditions`. Lifecycle owns workload and operation progress, including
nested results such as `status.backup.restoreTest.conditions`. Keep each result with its existing writer.

For a new top-level condition, declare its `ConditionType` in `api/v1alpha1/openbaocluster_types.go`.
Check the `status.conditions` entry in `api/stability/v1alpha1.yaml`. Adding a type to `stableValues`
proposes a compatibility commitment for automation. Call out that decision and review the
[resolved inventory](../../../api/stability/README.md) alongside the [generated files](../../rules/repository.md#generated-files).

## Define the observation

1. State the fact the condition reports and what evidence supports each status. Use stable PascalCase
   reasons and a message that explains the observation and what the user can do.
   If a read fails, report `Unknown` or omit the condition according to its contract. Missing evidence
   cannot establish a healthy state or a count of zero.
2. In `internal/app/openbaocluster/statusops`, reuse the state from `Dependencies.GatherState`. Gather
   any additional evidence there. Keep observation and condition building free of API writes and repairs.
3. Follow `ApplyPolicy` to `applyAllConditions`. Its setter supplies the observed generation and uses
   `meta.SetStatusCondition` to preserve the transition time when the status stays the same. For a
   prerequisite, register the allowed reason and status pairs in `condition_contract.go`.
4. Decide what happens when the feature is disabled, reconciliation is paused or the profile is unset.
   Check `blocked_policy.go` and whether Health needs another pass in `requeue.go`. Health does not watch Pods.
5. Leave persistence to `PatchStatusOwnedFields` and `applyObservedStatus` in the parent package's
   `patch.go`. Check whether phase or readiness depends on the new condition before changing either.

## Verify transitions

Test the condition where it is computed. Cover the change in status, a repeated observation and the
applicable missing or disabled case. Check reason, observed generation and transition time through policy
when they matter. For changes to persistence or conflict handling, start with
`TestClusterStatusProjectionConflict` in `test/integration` and use the [integration test instructions](../../../website/content/contribute/testing.md#run-focused-tests).

Update the [status reference](../../../website/content/docs/reference/status-and-events.md). If users
need to act, update the [troubleshooting guidance](../../../website/content/docs/operate/troubleshoot.md).
