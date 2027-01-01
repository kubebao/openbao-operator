// Package openbaorestore connects the restore controller to the restore
// service and prepares a restored cluster for managed operation.
//
// [NewRestoreReconciler] supplies the restore manager with a callback that
// renders the managed configuration and asks the workload manager to
// prepare the handoff.
//
// [CanContinueWithoutAdmission] distinguishes observation and cleanup
// from actions that require admission checks. Resuming management of an
// uncertain restore changes the workload and requires those checks even
// when the request is being deleted.
package openbaorestore
