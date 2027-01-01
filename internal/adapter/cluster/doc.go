// Package cluster derives the names needed for cluster access and TLS
// certificates from an OpenBaoCluster.
//
// [GetRequiredSecretPermissions] separates Secrets the operator manages
// from inputs it only reads. [ComputeRequiredDNSSANs] includes names for
// read replicas and any retained voter pool that still serves traffic.
package cluster
