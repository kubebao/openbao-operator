// Package openbaotls loads trust bundles and validates the certificate
// material used for OpenBao connections.
//
// [ReadClientTrustBundle] selects the trust source for a controller client
// from the cluster's TLS mode. An ACME installation can use a different
// source from the operator-managed CA Secret. [ValidateExternalServerSecret]
// checks certificates supplied by an external issuer.
package openbaotls
