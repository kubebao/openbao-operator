// Package opslifecycle serializes backup, restore and upgrade work on
// one OpenBaoCluster and verifies the ownership of operation Jobs.
//
// # Operation lock
//
// This package owns status.operationLock. [AcquireWithReaderResult] reads
// the cluster before acquiring or renewing the lock. A backup can reserve
// its Job in the same write. [ReleaseWithReaderIf] checks the holder and
// the caller's checkpoint before clearing the lock. Conflict retries
// repeat the checks against a fresh cluster.
//
// # Job ownership
//
// [PrepareManagedJobOwner] records the controller reference and owner UID
// on a Job. Use [ReadManagedJob] before interpreting a Job's status or
// changing it. A matching Job name alone cannot identify its owner.
package opslifecycle
