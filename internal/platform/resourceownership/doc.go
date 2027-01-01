// Package resourceownership checks whether Kubernetes resources
// belong to a specific cluster, request or StatefulSet.
//
// [HasOwnerProof] accepts a retained resource's owner UID annotation.
// [HasManagedControllerOwnerProof] requires both the exact controller
// reference and the annotation. Use the proof required by the operation.
//
// [DiscoverVoters] checks for a single voter StatefulSet when recovering
// the serving identity. [RetainedData] checks for surviving storage before
// creating or growing a pool.
package resourceownership
