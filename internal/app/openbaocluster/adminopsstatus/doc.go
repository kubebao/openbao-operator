// Package adminopsstatus writes backup and upgrade status on an
// OpenBaoCluster and refreshes the caller's copy after a successful write.
//
// [NewMutator] binds a reader and writer for the operation services.
// [MutateWithReader] selects the write policy, including the conditional
// patch that commits an upgrade checkpoint. A conflict can run the
// mutation again against a fresh copy of the cluster.
//
// If the API server accepts the write but the subsequent read fails, the
// caller still has the old state. Read the cluster again before deciding
// whether to repeat the operation.
package adminopsstatus
