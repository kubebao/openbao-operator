// Package openbaocluster decides what happens in one pass over an
// OpenBaoCluster, and in which order. The controllers call it, and it calls the
// services. It has no adapters and no controller-runtime results.
//
// # Entry points
//
// [NewRuntimeApplications] builds the applications for the controllers.
//
// The Lifecycle controller registers the installed version, and then uses one
// [LifecyclePass] to reconcile the workload and the operations. It reads the
// cluster again between the two. The pass hands the upgrade that the workload
// step prepared to the upgrade service.
//
// The Health controller gathers an observation, turns it into conditions, and
// saves them. The statusops package does the first two.
//
// # Order
//
// Workload steps run in a fixed order, from replica limits and certificates to
// the voter rollout. The first error or requeue stops the later steps. Repair of
// the operational policies still runs, and so does the status write. Operations
// run too, because a Job that already started must still be observed.
//
// An upgrade goes before a backup, except when a backup holds the operation lock
// or its retention is still running. If the lock changes, the pass stops.
//
// # State
//
// Health and Lifecycle write status with different field managers and never
// write the same field. Both use patch.go. Upgrade and backup progress goes
// through the adminopsstatus package, and the operation lock through
// internal/service/opslifecycle.
//
// # Rules
//
//   - Never change a cluster while a restore holds it.
//   - Never save an observation to a cluster with another UID, generation, or
//     voter pool than the one observed.
//   - Never clear a confirmed initialization.
//   - Never start an upgrade that the workload step of this pass did not prepare.
package openbaocluster
