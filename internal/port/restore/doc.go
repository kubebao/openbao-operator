// Package restore defines the storage requirements shared by restore
// planning and execution.
//
// [ResolveSnapshotBudget] converts the snapshot size limit into a staging
// limit and a disk request. For an Azure restore test, [StorageProfile]
// enforces Hardened storage requirements when the source used that
// profile or its profile is unknown, even on a Development target.
package restore
