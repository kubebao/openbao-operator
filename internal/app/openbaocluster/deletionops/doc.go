// Package deletionops applies the deletion policy while the operator
// still holds the OpenBaoCluster finalizer.
//
// [Handle] cancels retention and restore tests, then checks the live
// cluster UID, deletion timestamp, finalizer and restore hold. Under the
// Retain policy it removes the cluster's ownership of recovery Secrets
// before waiting for the workload to terminate.
//
// Workload termination can take several passes. Cleanup of the remaining
// resources runs only after the workload manager reports completion.
package deletionops
