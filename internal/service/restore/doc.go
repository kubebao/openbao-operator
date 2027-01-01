// Package restore loads a snapshot into an existing cluster or into a new one
// that it creates for the request.
//
// # Entry points
//
// [Manager.Reconcile] does one step of an OpenBaoRestore. [ClaimRestore] runs in
// the restore Job (cmd/bao-backup), just before it sends the snapshot.
// [ExecutionCommitted] and [PendingRecoveryAction] tell callers how far a request
// is.
//
// # One restore
//
//  1. Pending and Validating: check the request, create a new target if asked,
//     and take the operation lock. A prerequisite can record a wait or fail
//     the request and release the lock. A non-nil stop result ends the pass.
//  2. Running, Prepared: check everything again and put the restore hold on the
//     target. The hold pauses normal reconciliation. It cannot stop a running Job.
//  3. Running, Committed: record the intent before creating the Job. A later
//     pass can observe the Job but must never create a second one.
//  4. The Job sends the snapshot only after the API server acknowledges its
//     submission claim. A lost reply stops the executor.
//  5. Record the terminal Job result. For a failed Job, record Failed only
//     if the target matches the recorded UID and there is no submission claim.
//     Otherwise record Unknown, including for legacy executions without a
//     target UID. A successful Job also leaves the outcome Unknown because
//     it cannot prove that OpenBao applied the snapshot.
//
// From Unknown, an administrator acknowledges Resume or Abandon. Resume restarts
// the Pods one at a time and then removes the hold. On a fresh retained target,
// Resume records the original Pod and StatefulSet UIDs before calling
// [ApplyRetainedTargetHandoff] to write the managed configuration and template.
// Abandon removes the hold and leaves the cluster paused.
//
// For a new target, a change in cluster identity lets the operator confirm
// snapshot application. It deletes a disposable target without an acknowledgement.
//
// # State
//
// This package owns the status of OpenBaoRestore, its finalizer, and the restore
// hold on the cluster. The execution and claim in that status are the record of
// what happened. The Job can disappear, so it is only extra evidence.
//
// # Rules
//
//   - Never create a restore Job twice, and never send a snapshot after an
//     uncertain claim.
//   - Never read a missing Job or Pod as proof that it stopped.
//   - Never remove the hold or the lock from a committed restore without an
//     acknowledgement, unless the record shows that no snapshot was sent.
//   - Never change a target whose UID is not the recorded one.
package restore
