// Package initmanager defines the initialization and Raft operations
// that the workload manager can request.
//
// [Manager] handles first-voter initialization. [PublishedSelfInit]
// identifies the existing requests that recovery may retire.
//
// During scale-down, [ScaleDownRuntime] and [ReadReplicaScaleDownRuntime]
// recheck the workload after reading membership and before changing it.
// An absent peer alone cannot prove that a removal request succeeded.
package initmanager
