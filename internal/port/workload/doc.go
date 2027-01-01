// Package workload defines how the operator identifies an installed
// workload and coordinates changes to its voter and read-replica pools.
//
// # Desired and published state
//
// [InstalledPool] checks the pool identity and requires a positive replica
// count. [StoredTemplate] normalizes Kubernetes defaults so [RollingTarget]
// can identify the published template and voter count. [RollingInputsFor]
// uses the active attempt's recorded inputs even after a spec change.
//
// # Upgrade handoff
//
// An [UpgradeCandidate] carries the workload manager's proposal for one
// reconciliation pass. A pending candidate can lack permission to publish.
// [Transition] reads the authorization recorded in cluster status so the
// next pass can resume the same transition.
package workload
