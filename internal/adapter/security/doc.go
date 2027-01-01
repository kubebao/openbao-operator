// Package security resolves image references and verifies signatures
// with Cosign.
//
// [ImageVerifier.Verify] resolves a tag to a digest and verifies that
// digest under the supplied signing policy. Tag resolution and successful
// verification have separate caches.
//
// [NewImageVerifier] uses the embedded trust root unless the installation
// specifies a ConfigMap. A missing or invalid configured root fails
// verification instead of switching trust sources.
package security
