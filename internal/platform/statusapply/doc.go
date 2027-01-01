// Package statusapply persists OpenBaoCluster status updates that need
// field ownership or a resource version check.
//
// [ApplyOpenBaoClusterAdminOpsStatus] applies the complete set of fields
// owned by the administrative operations field manager.
// [MutateAndPatchUpgradeCheckpointWithReader] commits related upgrade
// fields together. The opslifecycle service patches the lock separately.
//
// A conflict can run a mutation again after a fresh read. [WriteOutcome]
// distinguishes an unconfirmed write from an accepted write whose follow-up
// read failed. A read failure alone does not justify repeating an action.
package statusapply
