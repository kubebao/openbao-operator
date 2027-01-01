// Package helpers prepares external services and runs in-cluster
// operations for end-to-end scenarios.
//
// The storage fixtures provide S3, Google Cloud Storage and Azure test
// endpoints. [EnsureInfraBao] prepares a separate OpenBao instance for
// scenarios that need services such as transit unseal.
package helpers
