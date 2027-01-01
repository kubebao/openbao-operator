// Package openbaorestore watches OpenBaoRestore requests and schedules
// the next observation of each restore.
//
// [OpenBaoRestoreReconciler.Reconcile] checks admission readiness before
// calling the restore application. The restore manager reads the named Job
// in the tenant namespace, so the controller can follow progress without
// a cluster-wide Job watch.
package openbaorestore
