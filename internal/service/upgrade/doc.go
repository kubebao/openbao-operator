// Package upgrade checks requested OpenBao versions and records
// upgrade requests and outcomes. The rolling subpackage runs the upgrade.
//
// [ValidateUpgradeTargetVersion] checks the transition from the installed
// version. [ValidateImageRefMatchesVersion] checks the image reference
// against the requested version.
//
// [PendingRetry] identifies an unhandled request. When a retry starts work,
// [RecordRetry] updates the receipt as part of the new checkpoint.
// [CommitIgnoredRetry] handles a request that starts no work.
// [RecordOutcome] preserves the result of the last attempt while a later
// attempt runs.
package upgrade
