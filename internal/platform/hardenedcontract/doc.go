// Package hardenedcontract defines the rules for the Hardened profile
// and records where each rule is enforced.
//
// [Rules] lists the admission and runtime checks for each rule.
// [EvaluateSpec] returns the first violation in an OpenBaoCluster spec.
// [EvaluateStorageTarget] checks a backup or restore destination separately.
package hardenedcontract
