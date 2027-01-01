// Package workload runs the voter and read-replica pools of an OpenBaoCluster.
//
// # Entry points
//
// [Manager.Reconcile] publishes one pool: its ConfigMap, StatefulSet, and
// PodDisruptionBudget. [AssessVoters] decides which voter change may come next,
// and [Manager.ReconcileVoterRollout] replaces voter Pods after an ordinary
// change. [ObserveServingVoters] is the read-only view that status uses. The
// upgrade service requests voter replacement through RolloutManager in
// internal/port/workload.
//
// # State
//
// This package owns the StatefulSets, their accepted templates and the
// configuration each Pod mounts. Readers use native RollingUpdate. Voters
// use OnDelete, so a replacement can use the template as soon as the
// StatefulSet write commits. The upgrade service verifies reader convergence
// and permission before voter publication.
//
// [Manager.RollVoters] selects one stale standby or requests a handoff for
// the last stale leader. It checks Pod identities, membership and fresh
// Autopilot progress before each disruption. A single voter has no successor
// and its restart requires an outage.
//
// # Rules
//
//   - Read the live object before a write, and apply with its UID and resource
//     version. Never write to an object without proof that the cluster owns it.
//   - Keep each published template fixed until convergence or an authorized correction.
//   - In a multi-voter pool, verify readiness and Raft progress before disruption.
//   - Never recreate a StatefulSet over retained data without matching recovery
//     proof, and never initialize again because volume claims are missing.
//   - Never scale to zero to delete a cluster: the retention policy can then
//     delete its volumes. Delete the StatefulSet instead.
//   - After requesting a leader handoff, return and observe the election.
//     Delete the selected Pod only after confirming it is a standby.
package workload
