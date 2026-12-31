# Upgrade Strategies

Source: `test/e2e/upgrade_strategies_test.go`

Note: recorded checkpoints are best-effort extracts from literal `By(...)` calls visible to `ginkgo outline`.

## Cases

| Case ID | Spec | State | Covers | Labels |
| --- | --- | --- | --- | --- |
| `upgrade-strategies-recovers-a-failed-rolling-upgrade-after-5a3c4b87` | recovers a failed rolling upgrade after a retry request clears stale state | active | `lifecycle-job-owner-proof`, `rolling-retry-rendered-target` | `upgrade`, `upgrades`, `cluster`, `slow`, `rolling`, `recovery`, `e2e-anchor` |
| `upgrade-strategies-retries-a-failed-rolling-pre-upgrade-fade7ad8` | retries a failed rolling pre-upgrade snapshot before starting rollout | active | _none_ | `upgrade`, `upgrades`, `cluster`, `slow`, `rolling`, `snapshot`, `recovery` |
| `upgrade-rolling-happy-path` | performs rolling upgrade | active | `lifecycle-job-owner-proof` | `upgrade`, `upgrades`, `cluster`, `slow`, `rolling`, `e2e-anchor`, `read-replicas`, `read-replicas-rolling` |

## `upgrade-strategies-recovers-a-failed-rolling-upgrade-after-5a3c4b87`

Path: `Upgrade Strategies > Rolling Failure Recovery > recovers a failed rolling upgrade after a retry request clears stale state`

State: `active`

Generated fallback ID: `upgrade-strategies-recovers-a-failed-rolling-upgrade-after-437ba4c7`

Covers: `lifecycle-job-owner-proof`, `rolling-retry-rendered-target`

Labels: `upgrade`, `upgrades`, `cluster`, `slow`, `rolling`, `recovery`, `e2e-anchor`

Recorded checkpoints:
- Triggering a rolling upgrade with a bad non-semver image tag
- Waiting for the rolling upgrade to initialize
- Waiting for the first target to run the broken image before expiring its readiness deadline
- Forcing the real timeout/retry path without waiting ten minutes
- Injecting a stale deterministic step-down job for the retry cleanup path
- Restoring the target image and requesting a rolling retry
- Verifying retry preparation clears failed status, records the handled request, and removes the stale step-down job
- Verifying the rolling upgrade resumes and completes successfully


## `upgrade-strategies-retries-a-failed-rolling-pre-upgrade-fade7ad8`

Path: `Upgrade Strategies > Rolling Snapshot Recovery > retries a failed rolling pre-upgrade snapshot before starting rollout`

State: `active`

Generated fallback ID: `upgrade-strategies-retries-a-failed-rolling-pre-upgrade-4ea0ed18`

Covers: _none_

Labels: `upgrade`, `upgrades`, `cluster`, `slow`, `rolling`, `snapshot`, `recovery`

Recorded checkpoints:
- Checking that the snapshot Job retries its Pods before the rollout starts
- Waiting for a terminal failure without replacing any voter or the Job
- Repairing the backup policy in OpenBao without changing the cluster generation
- Withdrawing the request and waiting for cleanup of the failed snapshot
- Resubmitting the upgrade and checking the snapshot for the new generation
- Verifying the rolling upgrade proceeds only after the snapshot succeeds


## `upgrade-rolling-happy-path`

Path: `Upgrade Strategies > Rolling Upgrade > performs rolling upgrade`

State: `active`

Generated fallback ID: `upgrade-strategies-performs-rolling-upgrade-a830f37d`

Covers: `lifecycle-job-owner-proof`

Labels: `upgrade`, `upgrades`, `cluster`, `slow`, `rolling`, `e2e-anchor`, `read-replicas`, `read-replicas-rolling`

Recorded checkpoints:
- Writing a secret before upgrade
- Holding the highest ordinal voter until the probe edit is observed
- Triggering upgrade
- Verifying the steady read pool and editing the probe while the first voter replacement is pending
- Verifying the voter rollout starts on the target version
- Monitoring rolling invariants during upgrade
- Verifying rolling step-down jobs are deterministic and successful
- Verifying secret persists after upgrade
- Verifying upgrade metrics reflect idle state
