# Rolling execution identity

Source: `test/e2e/upgrade_rolling_execution_test.go`

Note: recorded checkpoints are best-effort extracts from literal `By(...)` calls visible to `ginkgo outline`.

## Cases

| Case ID | Spec | State | Covers | Labels |
| --- | --- | --- | --- | --- |
| `rolling-consecutive-execution-identity` | starts a new execution for each consecutive upgrade | active | `rolling-execution-identity` | `upgrade`, `upgrades`, `rolling`, `cluster`, `slow` |

## `rolling-consecutive-execution-identity`

Path: `Rolling execution identity > starts a new execution for each consecutive upgrade`

State: `active`

Generated fallback ID: `upgrade-rolling-execution-starts-a-new-execution-for-each-08d95fa2`

Covers: `rolling-execution-identity`

Labels: `upgrade`, `upgrades`, `rolling`, `cluster`, `slow`
