// Package backup takes scheduled and manual snapshots, removes old ones, and
// runs restore tests.
//
// # Entry points
//
// [Manager.Reconcile] does one step for a cluster. It observes the Jobs and the
// schedule, decideBackup picks one action, and applyBackupDecision does it.
// [Manager.BuildPreUpgradeJob] only builds the snapshot Job of an upgrade: the
// upgrade service runs that Job and takes its own lock. The Jobs run
// cmd/bao-backup, which uses [LoadExecutorConfig] and [ApplyRetention].
//
// # One backup
//
//  1. Take the operation lock with the Job name. The lock and the reservation are
//     one write.
//  2. Record that the Job is about to be created, then create it. The Job carries
//     a receipt with the schedule and the manual request it answers.
//  3. When the owned Job appears, renew the submitting reservation and clear
//     Submitting. Check the receipt before acknowledging a manual request.
//  4. When the Job has finished, copy its result to status.backup and release the
//     lock. If retention is configured, it runs first, under the same lock.
//
// After a lost response or a restart, the receipt on the Job fills in the status.
// If the Job does not appear within a short wait, the lock is released and the
// next pass decides again. The worst outcome is one extra backup.
//
// # State
//
// This package owns status.backup and the backup reservation in
// status.controllerState. Retention and restore tests have their own reservation
// and result in status.backup, which the backup itself never changes.
//
// A scheduled restore test records its active reservation before creating an
// OpenBaoRestore. It binds the child UID and saves the result before deleting
// the child. If the child is absent and no UID was recorded, an administrator
// must acknowledge the reservation before another test can start.
//
// A status repair takes the size from the live snapshot report and fills in
// a missing duration only for the matching backup. A failed repair stops
// routine backup reconciliation. Retention logs a size repair error and continues.
// Publish a repaired duration only after reading it back from status.
//
// # Rules
//
//   - Read Jobs without the cache, and use a Job only if the cluster owns it.
//   - Never start while an upgrade or restore runs.
//   - Never mark a manual request as accepted without the receipt of its Job.
//   - Never create a retention Job twice. It deletes snapshots, so if the outcome
//     is unknown, it waits for an administrator.
//   - A failed retention never changes a successful backup to failed.
//   - After a write, stop if the status is newer than what this pass observed.
package backup
