package security

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
)

const (
	defaultGitHubOIDCIssuer       = "https://token.actions.githubusercontent.com"
	defaultGitHubOIDCIssuerRegExp = "^https://token\\.actions\\.githubusercontent\\.com$"

	openBaoReleaseSubjectRegExp = "^https://github\\.com/openbao/openbao/\\.github/workflows/release(-images)?\\.yml@refs/tags/v?[0-9A-Za-z][0-9A-Za-z._+-]*$"
	operatorSubjectRegExp       = "^https://github\\.com/kubebao/openbao-operator/\\.github/workflows/(release\\.yml@refs/tags/.+|publish-edge\\.yml@refs/heads/main|publish-nightly\\.yml@refs/heads/main|reusable-build\\.yml@(refs/heads/main|refs/tags/.+))$"
	legacyOperatorSubjectRegExp = "^https://github\\.com/dc-tec/openbao-operator/\\.github/workflows/(release\\.yml@refs/tags/.+|publish-edge\\.yml@refs/heads/main|publish-nightly\\.yml@refs/heads/main|reusable-build\\.yml@(refs/heads/main|refs/tags/.+))$"

	operatorInitOfficialRepository    = "ghcr.io/kubebao/openbao-init"
	operatorBackupOfficialRepository  = "ghcr.io/kubebao/openbao-backup"
	operatorUpgradeOfficialRepository = "ghcr.io/kubebao/openbao-upgrade"
)

var openBaoOfficialRepositories = map[string]struct{}{
	"openbao/openbao":         {},
	"ghcr.io/openbao/openbao": {},
	"quay.io/openbao/openbao": {},
}

// FailurePolicy applies the CRD default to main and helper images.
// Only an explicit Warn policy permits an unverified reference.
func FailurePolicy(cfg *openbaov1alpha1.ImageVerificationConfig) string {
	if cfg != nil && cfg.FailurePolicy == "Warn" {
		return cfg.FailurePolicy
	}
	return constants.ImageVerificationFailurePolicyBlock
}

// IsMainImageVerificationEnabled reports whether to verify the OpenBao image.
func IsMainImageVerificationEnabled(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster != nil && verificationEnabled(cluster.Spec.Profile, cluster.Spec.ImageVerification)
}

// IsOperatorImageVerificationEnabled reports whether to verify helper images.
// Helper images use their own settings even when main image verification is enabled.
func IsOperatorImageVerificationEnabled(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster != nil && verificationEnabled(cluster.Spec.Profile, cluster.Spec.OperatorImageVerification)
}

func verificationEnabled(profile openbaov1alpha1.Profile, cfg *openbaov1alpha1.ImageVerificationConfig) bool {
	if cfg != nil {
		return cfg.Enabled
	}
	return profile == openbaov1alpha1.ProfileHardened
}

// VerifyImageForCluster returns the verified OpenBao digest or an empty string when disabled.
func VerifyImageForCluster(ctx context.Context, verifier imageverify.Verifier, cluster *openbaov1alpha1.OpenBaoCluster, imageRef string) (string, error) {
	if cluster == nil {
		return "", fmt.Errorf("cluster is required")
	}
	if !IsMainImageVerificationEnabled(cluster) {
		return "", nil
	}
	if imageRef == "" {
		return "", fmt.Errorf("image reference is required")
	}
	return verifyConfiguredImage(ctx, verifier, cluster.Namespace, imageRef, cluster.Spec.ImageVerification, false)
}

// VerifyOperatorImageForCluster verifies the init, backup, restore or upgrade helper.
func VerifyOperatorImageForCluster(ctx context.Context, verifier imageverify.Verifier, cluster *openbaov1alpha1.OpenBaoCluster, imageRef string) (string, error) {
	if cluster == nil {
		return "", fmt.Errorf("cluster is required")
	}
	if imageRef == "" {
		return "", fmt.Errorf("image reference is required")
	}
	if !IsOperatorImageVerificationEnabled(cluster) {
		return "", nil
	}
	return verifyConfiguredImage(ctx, verifier, cluster.Namespace, imageRef, cluster.Spec.OperatorImageVerification, true)
}

func verifyConfiguredImage(ctx context.Context, verifier imageverify.Verifier, namespace, imageRef string, cfg *openbaov1alpha1.ImageVerificationConfig, isOperatorImage bool) (string, error) {
	if verifier == nil {
		return "", fmt.Errorf("image verifier is required")
	}
	if cfg == nil {
		// Hardened enables verification when the cluster omits the settings.
		cfg = &openbaov1alpha1.ImageVerificationConfig{}
	}
	config := imageverify.VerifyConfig{
		PublicKey:        strings.TrimSpace(cfg.PublicKey),
		Issuer:           strings.TrimSpace(cfg.Issuer),
		Subject:          strings.TrimSpace(cfg.Subject),
		IssuerRegExp:     strings.TrimSpace(cfg.IssuerRegExp),
		SubjectRegExp:    strings.TrimSpace(cfg.SubjectRegExp),
		IgnoreTlog:       cfg.IgnoreTlog,
		ImagePullSecrets: cfg.ImagePullSecrets,
		Namespace:        namespace,
	}
	applyOfficialKeylessDefaults(&config, imageRef, isOperatorImage)
	if !config.HasKeylessIdentity() && config.PublicKey == "" {
		kind := "image"
		if isOperatorImage {
			kind = "operator image"
		}
		return "", fmt.Errorf("%s verification is enabled but neither public key nor keyless configuration (issuer/subject or issuerRegExp/subjectRegExp) is provided", kind)
	}
	digest, err := verifier.Verify(ctx, imageRef, config)
	if err != nil {
		return "", err
	}
	return digest, nil
}

func applyOfficialKeylessDefaults(config *imageverify.VerifyConfig, imageRef string, isOperatorImage bool) {
	if config == nil {
		return
	}
	if strings.TrimSpace(config.PublicKey) != "" {
		return
	}
	if config.HasKeylessIdentity() {
		return
	}

	repository, ok := imageRepository(imageRef)
	if !ok {
		return
	}

	subjectRegExp := defaultSubjectRegExpForImage(repository, isOperatorImage)
	if subjectRegExp == "" {
		return
	}

	config.IssuerRegExp = defaultGitHubOIDCIssuerRegExp
	config.SubjectRegExp = subjectRegExp
}

func imageRepository(imageRef string) (string, bool) {
	ref, err := name.ParseReference(imageRef)
	if err != nil {
		return "", false
	}

	repository := normalizeRepository(ref.Context().Name())
	if repository == "" {
		return "", false
	}

	return repository, true
}

func normalizeRepository(repository string) string {
	repository = strings.TrimSpace(repository)
	repository = strings.TrimPrefix(repository, "index.docker.io/")
	repository = strings.TrimPrefix(repository, "docker.io/")
	return repository
}

func defaultSubjectRegExpForImage(repository string, isOperatorImage bool) string {
	if !isOperatorImage {
		if _, ok := openBaoOfficialRepositories[repository]; !ok {
			return ""
		}
		return openBaoReleaseSubjectRegExp
	}

	switch repository {
	case operatorInitOfficialRepository, operatorBackupOfficialRepository, operatorUpgradeOfficialRepository:
		return operatorSubjectRegExp
	case "ghcr.io/dc-tec/openbao-init", "ghcr.io/dc-tec/openbao-backup", "ghcr.io/dc-tec/openbao-upgrade":
		// Historical artifacts retain their original repository and signing identity.
		return legacyOperatorSubjectRegExp
	default:
		return ""
	}
}
