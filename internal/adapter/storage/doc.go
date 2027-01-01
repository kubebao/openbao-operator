// Package storage opens snapshot stores backed by S3 or compatible
// endpoints, Google Cloud Storage, and Azure Blob Storage.
//
// [OpenBlobStore] selects a provider from [Config] and returns the shared
// object storage interface. Callers close each download stream and the
// store when they finish using it.
package storage
