// Package certs reconciles the TLS certificates used by OpenBao Pods.
//
// In operator-managed mode, [Manager.Reconcile] loads or creates the
// cluster CA and uses it to issue and rotate the server certificate.
// In external mode it waits for the supplied Secrets. In ACME mode
// OpenBao obtains its certificates.
//
// For versions that require an explicit reload, [ReloadSignaler] tells
// the running Pods when the server certificate changes.
package certs
