// Package rolling upgrades the OpenBao version one voter at a time.
//
// # Entry points
//
// [Manager.Reconcile] does one step of an upgrade. [Manager.WithCandidate] gives
// it the template that the workload step prepared in the same pass.
// Reconcile can shorten a superseded Job's active deadline to stop it.
// A separate TTL controls when Kubernetes deletes a finished Job.
//
// # Steps
//
//  1. Reserve the version transition and recovery policy under the operation lock.
//  2. If required, confirm the snapshot Job by name and UID.
//  3. Move the authorization to status.upgrade before publishing either pool.
//  4. Publish any readers and observe convergence. Revalidate the voter proposal.
//  5. Authorize voter publication and each replacement. Workload selects
//     standbys before the leader and verifies fresh Raft observations.
//  6. Confirm the same voter UIDs and record currentVersion and completion.
//
// # State
//
// This package owns status.upgrade, status.lastUpgrade, preparation and
// request receipts. The owned StatefulSet is the accepted template for
// each pool. The recorded UID and target hash allow recovery from a lost
// publication response without rendering a later request.
//
// # Rules
//
//   - Before each voter, read the request, lock, and configuration again. Never
//     use an earlier answer.
//   - Never start without the accepted snapshot when one is required, and never
//     take a snapshot after the first voter changed. Another Job with the same
//     name is not the accepted one.
//   - Record the stop request and Job UID before shortening a reserved Job's
//     deadline. Wait for the worker to stop before replacing the reservation.
//   - Check live Jobs before releasing the lock. A deadline alone does not
//     prove that a worker stopped.
//   - Never overwrite recorded progress that this pass did not read.
//   - A short API error is not a failed upgrade. Retry until the readiness
//     deadline.
//   - Retry a failed upgrade only for a new request token. If voters already
//     changed, finish it at its own target version. Never downgrade.
package rolling
