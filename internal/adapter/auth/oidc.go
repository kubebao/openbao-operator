package auth

const (
	defaultKubernetesOIDCDiscoveryBaseURL = "https://kubernetes.default.svc"
	oidcWellKnownConfigurationPath        = "/.well-known/openid-configuration"
	kubernetesOIDCJWKSPath                = "/openid/v1/jwks"
	legacyOIDCJWKSPath                    = "/.well-known/jwks.json"
	publicKeyPEMBlockType                 = "PUBLIC KEY"
	serviceAccountCAPath                  = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)
