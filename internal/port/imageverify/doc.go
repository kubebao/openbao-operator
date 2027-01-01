// Package imageverify defines the signature verification contract for
// container images.
//
// [VerifyConfig] describes the signing key or issuer and subject to trust.
// On success, [Verifier] returns the image reference pinned to the digest
// it verified.
package imageverify
