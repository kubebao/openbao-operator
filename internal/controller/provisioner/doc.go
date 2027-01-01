// Package provisioner watches tenant declarations and changes to the
// Secrets that clusters need.
//
// [NamespaceProvisionerReconciler] reconciles the namespace named by an
// OpenBaoTenant. [TenantSecretsRBACReconciler] watches OpenBaoCluster
// resources and updates Secret access only after the namespace has been
// provisioned. The two controllers can run in either order.
package provisioner
