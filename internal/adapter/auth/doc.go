// Package auth discovers the Kubernetes OpenID Connect issuer and
// supplies credentials for controller logins to OpenBao.
//
// [DiscoverConfig] reads issuer metadata and signing key information.
// [ControllerTokenSource.Token] reads the projected token on each call in
// shared mode. In target mode it obtains a Pod-bound token for the selected
// cluster. If issuance fails, the error reaches the caller without a retry
// using the shared credential.
package auth
