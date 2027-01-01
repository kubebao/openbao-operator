// Package openbaocluster runs the Lifecycle and Health controllers for
// OpenBaoCluster resources.
//
// [OpenBaoClusterReconciler.SetupWithManager] gives each controller its own
// queue. Lifecycle reconciles the installation and its operations. Health
// can report new observations while Lifecycle waits for an operation.
// The application in internal/app/openbaocluster orders the work and
// persists each controller's part of status.
//
// Only single-tenant installations watch child resources. Both modes use
// timed requeues to observe Pod changes.
package openbaocluster
