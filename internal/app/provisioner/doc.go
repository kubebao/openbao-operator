// Package provisioner decides when a tenant namespace can receive or
// release operator access.
//
// [ReconcileOpenBaoTenant] checks where the request originated, observes
// the named namespace and records the provisioning condition. It polls
// that namespace so the provisioner can detect deletion with get access.
// It keeps the controller's permissions while cluster finalizers need them.
//
// [NewProvisioner] supplies the service that manages roles, bindings and
// quotas in the target namespace.
package provisioner
