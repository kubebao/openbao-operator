// Package statusops turns what the cluster looks like into the status fields of
// the Health controller. It only reads. The parent package saves the result.
//
// # Entry points
//
// [Dependencies.GatherState] reads Jobs, read replicas, volume claims, Pods, and
// Raft. It reads the serving voters last and without the cache, so that the
// counts belong to the pool that serves now.
//
// [ApplyPolicy] turns that state into conditions, counts, leader, phase, and the
// time of the next pass. [ApplyPausedPolicy] and [ApplyProfileNotSetPolicy] do
// the same for clusters that the operator does not manage at that moment.
//
// Conditions about prerequisites, such as a missing Secret, go through the
// prerequisite type. Its table lists which reasons and statuses are allowed.
//
// # State
//
// This package computes the conditions, replica counts, active leader, voter and
// read-replica observations, and phase. It does not own currentVersion,
// initialization, or operation progress. Those belong to the Lifecycle controller.
//
// # Rules
//
//   - Never write to the API, and never repair what an observation finds.
//   - Report what could not be read as Unknown or leave it out. Never report it
//     as zero or healthy.
//   - Health does not watch Pods. Request another pass while the cluster is still
//     changing, or the status stays old.
package statusops
