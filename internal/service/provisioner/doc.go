// Package provisioner manages the controller's permissions and resource
// limits in a tenant namespace.
//
// [Manager.ReconcileTenantResources] applies the controller's permissions,
// optional Pod Security labels, quotas and limits.
// [Manager.EnsureTenantSecretRBAC] builds separate roles for reading
// Secrets named by users and writing Secrets owned by the operator.
// Both roles bind to the controller's ServiceAccount.
//
// [Manager.FinalizeNamespace] checks the identity of the terminating
// namespace and waits for OpenBao resources to finish finalization before
// removing access.
package provisioner
