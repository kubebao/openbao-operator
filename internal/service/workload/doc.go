// Package workload runs the voter and read-replica pools of an OpenBaoCluster.
//
// # Entry points
//
// [Manager.Reconcile] publishes one pool: its ConfigMap, StatefulSet, and
// PodDisruptionBudget. [AssessVoters] decides which voter change may come next,
// and [Manager.ReconcileVoterRollout] replaces voter Pods after an ordinary
// change. [ObserveServingVoters] is the read-only view that status uses. The
// upgrade service uses this package only through VoterRolloutGuard in
// internal/port/workload.
//
// # State
//
// This package owns the pool objects and the voter annotations on the
// StatefulSet. The StatefulSet partition has one writer at a time: this package
// during an ordinary rollout, and internal/service/upgrade/rolling once a new
// OpenBao version is published, even if the spec changes again later.
//
// Publication and activation are separate steps. Publishing a template holds
// the partition, so no Pod changes. Activation then releases one voter at a
// time, each after a Raft check that needs two Autopilot observations and all
// remaining voters caught up with the leader. A single voter skips that check,
// because its restart is an outage anyway. A repair of a broken voter uses
// OnDelete instead, until every voter passes the last Raft check.
//
// # Rules
//
//   - Read the live object before a write, and apply with its UID and resource
//     version. Never write to an object without proof that the cluster owns it.
//   - Never publish another template while an upgrade or rollout is unfinished.
//   - Never release a voter because its Pod is Ready. Only the Raft check counts.
//   - Never recreate a StatefulSet over retained data without matching recovery
//     proof, and never initialize again because volume claims are missing.
//   - Never scale to zero to delete a cluster: the retention policy can then
//     delete its volumes. Delete the StatefulSet instead.
//   - Never step down a leader here. The callers that may do so, such as an
//     upgrade, ask for [Manager.CheckVoterRestart] first.
package workload
