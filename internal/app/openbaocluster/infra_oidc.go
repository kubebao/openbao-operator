package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
)

// OIDCConfig contains discovered issuer and key material for JWT bootstrap.
type OIDCConfig struct {
	IssuerURL          string
	OIDCDiscoveryURL   string
	OIDCDiscoveryCAPEM string
	JWKSURL            string
	JWKSCAPEM          string
	JWKSKeys           []string
}

func (r *infraReconciler) oidcBootstrapConfigurationError(err error) error {
	if err == nil {
		return nil
	}
	if !errors.Is(err, operatorerrors.ErrPermanentConfig) {
		err = operatorerrors.WrapPermanentConfig(err)
	}
	return operatorerrors.WithReason(constants.ReasonOIDCBootstrapConfigurationInvalid, err)
}

func shouldBootstrapJWTAuth(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return portauth.OperatorJWTBootstrapEnabled(cluster)
}

func (r *infraReconciler) oidcDiscoveryStatusCode(err error) (int, bool) {
	if r == nil || r.deps.OIDC.DiscoveryStatusCode == nil {
		return 0, false
	}
	return r.deps.OIDC.DiscoveryStatusCode(err)
}

func (r *infraReconciler) oidcDiscoveryError(err error) error {
	if err == nil {
		return nil
	}

	if statusCode, ok := r.oidcDiscoveryStatusCode(err); ok {
		switch statusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return r.oidcBootstrapConfigurationError(fmt.Errorf(
				"OIDC discovery blocked by Kubernetes API RBAC (%d). Ensure the operator ServiceAccount can GET %q and %q on the Kubernetes API server (nonResourceURLs RBAC): %w",
				statusCode,
				"/.well-known/openid-configuration",
				"/openid/v1/jwks",
				err,
			))
		case http.StatusNotFound:
			return r.oidcBootstrapConfigurationError(fmt.Errorf(
				"OIDC discovery endpoint not found (404). Ensure the Kubernetes API server exposes OIDC discovery and JWKS endpoints: %w",
				err,
			))
		default:
			if statusCode == http.StatusTooManyRequests || statusCode >= 500 {
				return operatorerrors.WrapTransientKubernetesAPI(err)
			}
			return r.oidcBootstrapConfigurationError(err)
		}
	}

	if operatorerrors.IsTransientConnection(err) {
		return operatorerrors.WrapTransientKubernetesAPI(operatorerrors.WrapTransientConnection(err))
	}

	if errors.Is(err, portauth.ErrDiscoveryContentInvalid) {
		return r.oidcBootstrapConfigurationError(err)
	}

	return operatorerrors.WrapTransientKubernetesAPI(operatorerrors.WrapTransientConnection(err))
}

func (r *infraReconciler) resolveOIDC(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*OIDCConfig, error) {
	effective := &OIDCConfig{
		IssuerURL:          r.deps.OIDC.OIDCIssuer,
		OIDCDiscoveryURL:   r.deps.OIDC.OIDCDiscoveryURL,
		OIDCDiscoveryCAPEM: r.deps.OIDC.OIDCDiscoveryCAPEM,
		JWKSURL:            r.deps.OIDC.OIDCJWKSURL,
		JWKSCAPEM:          r.deps.OIDC.OIDCJWKSCAPEM,
		JWKSKeys:           append([]string(nil), r.deps.OIDC.OIDCJWTKeys...),
	}

	// A static key set from controller startup may be stale when a new cluster bootstraps.
	hasDiscoveryURL := strings.TrimSpace(effective.OIDCDiscoveryURL) != ""
	hasJWKSURL := strings.TrimSpace(effective.JWKSURL) != ""
	if !shouldBootstrapJWTAuth(cluster) || (strings.TrimSpace(effective.IssuerURL) != "" && (hasDiscoveryURL || hasJWKSURL)) {
		return effective, nil
	}

	completed, err := r.newBootstrapManager(nil).SelfInitCompleted(ctx, cluster)
	if err != nil {
		return nil, err
	}
	if completed {
		return effective, nil
	}

	discovered, err := r.refreshOIDC(ctx)
	if err != nil {
		return nil, oidcRefreshError{err: err}
	}
	return discovered, nil
}

type oidcRefreshError struct {
	err          error
	requeueAfter time.Duration
}

func (e oidcRefreshError) Error() string { return e.err.Error() }
func (e oidcRefreshError) Unwrap() error { return e.err }

func (r *infraReconciler) refreshOIDC(ctx context.Context) (*OIDCConfig, error) {
	if r.deps.OIDC.RestConfig == nil {
		return nil, r.oidcBootstrapConfigurationError(fmt.Errorf("OIDC discovery required but controller rest.Config is not available"))
	}

	discover := r.deps.OIDC.DiscoverOIDCConfig
	if discover == nil {
		return nil, r.oidcBootstrapConfigurationError(fmt.Errorf("OIDC discovery function is not configured"))
	}

	// The discovery adapter bounds the sequence and each request separately.
	discovered, err := discover(ctx, r.deps.OIDC.RestConfig)
	if err != nil {
		return nil, r.oidcDiscoveryError(err)
	}
	if discovered == nil || strings.TrimSpace(discovered.IssuerURL) == "" {
		return nil, r.oidcBootstrapConfigurationError(fmt.Errorf("OIDC discovery returned empty issuer"))
	}
	if strings.TrimSpace(discovered.OIDCDiscoveryURL) == "" && strings.TrimSpace(discovered.JWKSURL) == "" && len(discovered.JWKSKeys) == 0 {
		return nil, r.oidcBootstrapConfigurationError(fmt.Errorf("OIDC discovery returned no JWT validation material"))
	}

	return discovered, nil
}

// Observe an existing self-init workload without rendering or applying new bootstrap inputs.
func (r *infraReconciler) observeSelfInitOnOIDCError(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	sts *appsv1.StatefulSet,
	discoveryErr error,
) (recon.Result, error) {
	var refreshErr oidcRefreshError
	if !errors.As(discoveryErr, &refreshErr) || r.deps.InitManager == nil || cluster.Status.Initialized || !shouldBootstrapJWTAuth(cluster) ||
		sts == nil || !sts.DeletionTimestamp.IsZero() ||
		!resourceownership.HasManagedControllerOwnerProof(sts, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
		return recon.Result{}, discoveryErr
	}

	result, err := r.deps.InitManager.Reconcile(ctx, logger, cluster)
	if err != nil {
		logger.V(1).Info("OIDC refresh failed before self-init observation", "error", discoveryErr.Error())
		return recon.Result{}, fmt.Errorf("observe self-init after OIDC discovery failed: %w", err)
	}
	if cluster.Status.SelfInitialized {
		return recon.Result{RequeueAfter: infraRequeueShort}, nil
	}
	if result.RequeueAfter > 0 {
		// Keep observing an existing workload even when discovery reports a
		// permanent error. Only a new workload is blocked on fresh inputs.
		return recon.Result{}, oidcRefreshError{err: discoveryErr, requeueAfter: result.RequeueAfter}
	}
	return recon.Result{}, discoveryErr
}
