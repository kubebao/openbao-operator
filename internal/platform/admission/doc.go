// Package admission checks whether the Kubernetes admission policies
// required by the operator are in force.
//
// [CheckDependencies] compares installed policies and bindings with the
// contracts shipped in the operator. [VerifyProvisionerRBACEnforcement]
// uses a dry-run Role creation that the API server must reject.
//
// [Tracker] shares the last observation between checks. [Tracker.EnsureFresh]
// refreshes stale results. Use [Tracker.Refresh] when the caller needs a
// new observation regardless of age.
package admission
