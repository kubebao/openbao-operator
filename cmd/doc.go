// Command manager starts the OpenBao controller or provisioner.
// The controller manages clusters and restores. The provisioner grants
// the controller access to tenant namespaces.
//
// The check-upgrade subcommand checks installed clusters for RollingUpdate
// compatibility without starting either manager.
package main
