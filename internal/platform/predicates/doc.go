// Package controller filters Kubernetes events for the cluster and
// tenant controllers.
//
// [OpenBaoClusterPredicateWithOptions] lets Lifecycle and Health select
// the status changes that require another pass. For example, Lifecycle
// can react to an external operation lock without waking on its own lock
// updates. [OpenBaoTenantPredicate] filters tenant changes.
package controller
