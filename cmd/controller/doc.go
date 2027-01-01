// Package controller assembles the manager for OpenBaoCluster and
// OpenBaoRestore resources.
//
// [Run] connects the application services to Kubernetes and OpenBao clients
// and registers the Lifecycle, Health and restore controllers.
// [CheckUpgrade] runs the read-only installation check independently of
// the manager.
package controller
