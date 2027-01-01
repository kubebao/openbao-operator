// Package core coordinates upgrade progress with the cluster operation lock.
//
// [AcquireUpgradeLockWithReaderIf] checks the caller's checkpoint on each
// acquisition attempt. [ReleaseUpgradeLockIfHeldWithReaderIf] checks that
// the reservation and upgrade state still match before releasing the lock.
// The opslifecycle package writes the lock.
//
// [SetUpgradeFailed] records a failure on the existing progress so a retry
// can continue from the same checkpoint.
package core
