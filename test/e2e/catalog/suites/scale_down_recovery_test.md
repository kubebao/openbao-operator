# Scale-down recovery

Source: `test/e2e/scale_down_recovery_test.go`

Note: recorded checkpoints are best-effort extracts from literal `By(...)` calls visible to `ginkgo outline`.

## Cases

| Case ID | Spec | State | Covers | Labels |
| --- | --- | --- | --- | --- |
| `scale-down-read-replica-interruption` | finishes a read-replica decrement with the removed victim held terminating | active | `interrupted-scale-down` | `lifecycle`, `cluster`, `scaling`, `recovery` |
| `scale-down-voter-interruption` | finishes a voter decrement with the removed victim held terminating | active | `interrupted-scale-down` | `lifecycle`, `cluster`, `scaling`, `recovery` |

## `scale-down-read-replica-interruption`

Path: `Scale-down recovery > finishes a read-replica decrement with the removed victim held terminating`

State: `active`

Generated fallback ID: `scale-down-recovery-finishes-a-read-replica-decrement-with-b25dddb5`

Covers: `interrupted-scale-down`

Labels: `lifecycle`, `cluster`, `scaling`, `recovery`


## `scale-down-voter-interruption`

Path: `Scale-down recovery > finishes a voter decrement with the removed victim held terminating`

State: `active`

Generated fallback ID: `scale-down-recovery-finishes-a-voter-decrement-with-the-6e1c3036`

Covers: `interrupted-scale-down`

Labels: `lifecycle`, `cluster`, `scaling`, `recovery`
