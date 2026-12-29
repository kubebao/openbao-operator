# Upgrade Strategies: Blue/Green Drift

Source: `test/e2e/Upgrade_Target_Drift_test.go`

Note: recorded checkpoints are best-effort extracts from literal `By(...)` calls visible to `ginkgo outline`.

## Cases

| Case ID | Spec | State | Covers | Labels |
| --- | --- | --- | --- | --- |
| `bluegreen-target-drift-restart` | discards an outdated Green revision and preserves the Blue voters | active | `bluegreen-drift`, `target-revision-drift`, `stale-green-cleanup` | `upgrade`, `bluegreen`, `slow`, `e2e-anchor` |

## `bluegreen-target-drift-restart`

Path: `Upgrade Strategies: Blue/Green Drift > discards an outdated Green revision and preserves the Blue voters`

State: `active`

Generated fallback ID: `upgrade-target-drift-discards-an-outdated-green-revision-and-c43c8e38`

Covers: `bluegreen-drift`, `target-revision-drift`, `stale-green-cleanup`

Labels: `upgrade`, `bluegreen`, `slow`, `e2e-anchor`

Recorded checkpoints:
- recording Blue ownership and data before the aborted upgrade
- starting a blue/green upgrade
- waiting for the first green revision to enter an early phase
- holding one Green Pod so that its data remains in use during cleanup
- changing the desired target image while the first Green revision is still in flight
- verifying the stale green workload is cleaned up
- checking both sets of claims while the discarded Pod is terminating
- checking the separate results for the discarded and replacement attempts
- checking that only the discarded Green data was retired
- verifying no stale workload remains in the namespace
