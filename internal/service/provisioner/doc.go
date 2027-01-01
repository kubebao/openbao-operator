// Package provisioner manages the controller's permissions and resource
// limits in a tenant namespace.
//
// [Manager.EnsureTenantRBAC] grants the controller its base permissions.
// [Manager.EnsureTenantSecretRBAC] builds separate roles for reading
// Secrets named by users and writing Secrets owned by the operator.
// Both roles bind to the controller's ServiceAccount.
//
// [Manager.FinalizeNamespace] checks the identity of the terminating
// namespace and waits for OpenBao resources to finish finalization before
// removing access.
package provisioner
