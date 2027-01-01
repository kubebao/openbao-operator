package imageverify

import (
	"context"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// VerifyConfig holds image verification settings.
type VerifyConfig struct {
	PublicKey        string
	Issuer           string
	Subject          string
	IssuerRegExp     string
	SubjectRegExp    string
	IgnoreTlog       bool
	ImagePullSecrets []corev1.LocalObjectReference
	Namespace        string
}

// HasExactIdentity reports whether the issuer and subject are both set.
func (c VerifyConfig) HasExactIdentity() bool {
	return strings.TrimSpace(c.Issuer) != "" && strings.TrimSpace(c.Subject) != ""
}

// HasKeylessIdentity requires a complete pair of exact values or regular expressions.
func (c VerifyConfig) HasKeylessIdentity() bool {
	return c.HasExactIdentity() || (strings.TrimSpace(c.IssuerRegExp) != "" && strings.TrimSpace(c.SubjectRegExp) != "")
}

// Verifier validates container image signatures and returns a pinned digest reference.
type Verifier interface {
	Verify(ctx context.Context, imageRef string, config VerifyConfig) (string, error)
}
