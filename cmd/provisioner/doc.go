// Package provisioner starts the manager that grants the controller
// access to tenant namespaces.
//
// [Run] registers separate reconcilers for OpenBaoTenant provisioning and
// the named Secrets that OpenBaoCluster resources need. The cluster and
// restore controllers run in the controller process.
package provisioner
