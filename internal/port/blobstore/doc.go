// Package blobstore defines the object storage operations used to save,
// list, restore and delete snapshots.
//
// [ResolveDestination] interprets the storage target before a provider
// opens a [BlobStore]. For a DNS name, [CheckEndpointHost] can require a
// lookup. Check every returned address with [CheckEndpointAddresses]
// before connecting.
package blobstore
