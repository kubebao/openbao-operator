# Scale-down recovery

Source: `test/e2e/scale_down_recovery_test.go`

Note: recorded checkpoints are best-effort extracts from literal `By(...)` calls visible to `ginkgo outline`.

## Cases

| Case ID | Spec | State | Covers | Labels |
| --- | --- | --- | --- | --- |
| `scale-down-voter-interruption` | finishes a voter decrement with the removed victim held terminating | active | `interrupted-scale-down` | `lifecycle`, `cluster`, `scaling`, `recovery` |

## `scale-down-voter-interruption`

Path: `Scale-down recovery > finishes a voter decrement with the removed victim held terminating`

State: `active`

Generated fallback ID: `scale-down-recovery-finishes-a-voter-decrement-with-the-6e1c3036`

Covers: `interrupted-scale-down`

Labels: `lifecycle`, `cluster`, `scaling`, `recovery`

Recorded checkpoints:
- creating a disposable cluster with a victim-specific Raft maintenance role
- pausing only this cluster and waiting for the controller to acknowledge the pause
- removing the highest ordinal peer through its constrained test JWT role
- confirming native peer removal and retained member health before terminating only the victim
- holding and deleting only the removed victim through the controller principal
- observing real container termination and a stable held victim with retained data
- resuming with one fewer desired replica and preserving the workload template and surviving Pods
- proving the replica-only decrement completes while the exact victim is still held
- releasing only the test finalizer and waiting for retained members to settle
- checking the client Service remains responsive after recovery
