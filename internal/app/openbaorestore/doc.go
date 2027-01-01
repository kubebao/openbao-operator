// Package openbaorestore connects the restore controller to the restore
// service and prepares a restored cluster for managed operation.
//
// [NewRestoreReconciler] supplies the restore manager with a callback that
// renders the managed configuration. The workload manager switches the
// retained StatefulSet to OnDelete, writes the ConfigMap and updates the
// Pod template. The restore manager controls Pod deletion.
//
// [CanContinueWithoutAdmission] distinguishes observation and cleanup
// from actions that require admission checks. Resuming management of an
// uncertain restore changes the workload and requires those checks even
// when the request is being deleted.
package openbaorestore
