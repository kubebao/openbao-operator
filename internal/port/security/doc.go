// Package security selects the image verification policy for a cluster.
//
// [VerifyImageForCluster] checks the OpenBao image.
// [VerifyOperatorImageForCluster] applies the separate policy for init,
// backup and restore images. Both use the verifier supplied by the caller
// and return an empty reference when verification is disabled.
package security
