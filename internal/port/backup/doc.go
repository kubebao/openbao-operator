// Package backup defines what a rolling upgrade needs from the backup
// service to take a pre-upgrade snapshot.
//
// [PreUpgradeSnapshotRuntime] prepares access and builds a Job for the
// snapshot identified by [JobBuildOptions]. The upgrade manager holds the
// operation lock, creates the Job and records its result.
package backup
