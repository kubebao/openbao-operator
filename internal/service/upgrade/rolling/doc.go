// Package rolling upgrades the OpenBao version one voter at a time.
//
// # Entry points
//
// [Manager.Reconcile] does one step of an upgrade. [Manager.WithCandidate] gives
// it the template that the workload step prepared in the same pass.
// [Manager.ScheduleSnapshotCleanup] removes old pre-upgrade snapshot Jobs.
//
// # Steps
//
//  1. Take the operation lock and record the accepted preparation: attempt, pool
//     UID, target hash, and snapshot Job.
//  2. Take the pre-upgrade snapshot, if the spec asks for one.
//  3. Publish the new template with the partition closed, so no Pod changes.
//  4. Move the preparation to status.upgrade in one write. The upgrade has now
//     started.
//  5. Replace the voters from the highest ordinal down. A leader first steps
//     down. Each voter needs the Raft check of internal/service/workload.
//  6. Record the new currentVersion and the completion in one write.
//
// Each pass reads the recorded state and continues from there, so a restart of
// the operator does not repeat a step.
//
// # State
//
// This package owns status.upgrade, status.lastUpgrade, the recorded
// preparation, the upgrade request receipts, and the StatefulSet partition
// during an upgrade. After the installed version is registered, only a completed
// upgrade changes currentVersion. The workload service owns the template and the
// OpenBao configuration.
//
// # Rules
//
//   - Before each voter, read the request, lock, and configuration again. Never
//     use an earlier answer.
//   - Never start without the accepted snapshot when one is required, and never
//     take a snapshot after the first voter changed. Another Job with the same
//     name is not the accepted one.
//   - Never release the lock while a snapshot Job can still run.
//   - Never overwrite recorded progress that this pass did not read.
//   - A short API error is not a failed upgrade. Retry until the readiness
//     deadline.
//   - Retry a failed upgrade only for a new request token. If voters already
//     changed, finish it at its own target version. Never downgrade.
package rolling
