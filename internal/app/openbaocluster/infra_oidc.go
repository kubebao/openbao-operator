package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
	initmanagerport "github.com/kubebao/openbao-operator/internal/port/initmanager"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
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

func (r *infraReconciler) oidcDiscoveryError(err error) error {
	if err == nil {
		return nil
	}

	// Only the discovery client knows which transport made the request.
	// A status alone cannot identify a Kubernetes permission failure.
	var failure *portauth.DiscoveryError
	if !errors.As(err, &failure) {
		failure = &portauth.DiscoveryError{Err: err}
		if status := r.deps.OIDC.DiscoveryStatusCode; status != nil {
			if code, ok := status(err); ok {
				failure.StatusCode = code
			}
		}
	}
	code := failure.StatusCode
	switch {
	case isDiscoveryAccessStatus(code):
		return r.oidcBootstrapConfigurationError(oidcAccessAdvice(failure))
	case code != 0 && code != http.StatusTooManyRequests && code < 500:
		return r.oidcBootstrapConfigurationError(failure)
	case code == 0 && errors.Is(failure, portauth.ErrDiscoveryServerInvalid):
		return r.oidcBootstrapConfigurationError(failure)
	case code == 0 && !operatorerrors.IsTransientConnection(failure) &&
		errors.Is(failure, portauth.ErrDiscoveryContentInvalid):
		return r.oidcBootstrapConfigurationError(failure)
	}
	if failure.Endpoint.UsesKubernetesAuth() {
		return operatorerrors.WrapTransientKubernetesAPI(failure)
	}
	return operatorerrors.WrapTransientConnection(failure)
}

func isDiscoveryAccessStatus(code int) bool {
	return code == http.StatusUnauthorized || code == http.StatusForbidden
}

func oidcAccessAdvice(failure *portauth.DiscoveryError) error {
	if failure.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("%w. Check authentication at this endpoint", failure)
	}
	if failure.Endpoint.UsesKubernetesAuth() {
		return fmt.Errorf("%w. Check the operator ServiceAccount's RBAC permission to GET this non-resource URL", failure)
	}
	return fmt.Errorf("%w. Check the endpoint's access policy", failure)
}

// Before publication, neither permission changes nor publisher recovery
// trigger a watch. Keep the error visible while waiting for fresh discovery.
type initialDiscoveryRetry struct {
	failure *portauth.DiscoveryError
}

func (e *initialDiscoveryRetry) Error() string {
	return fmt.Sprintf("%s. Retrying discovery in %s", oidcAccessAdvice(e.failure), infraRequeueShort)
}

func (e *initialDiscoveryRetry) Unwrap() error { return e.failure }

func retryInitialDiscovery(err error) (recon.Result, error) {
	var failure *portauth.DiscoveryError
	if !errors.As(err, &failure) || !isDiscoveryAccessStatus(failure.StatusCode) {
		return recon.Result{}, err
	}
	return recon.Result{RequeueAfter: infraRequeueShort}, operatorerrors.WithReason(
		constants.ReasonOIDCBootstrapConfigurationInvalid, &initialDiscoveryRetry{failure: failure})
}

func isInitialDiscoveryRetry(err error) bool {
	var retry *initialDiscoveryRetry
	return errors.As(err, &retry)
}

// A failed refresh returns the input observed before discovery. A later
// publication must not inherit the earlier voter's initialization evidence.
func (r *infraReconciler) resolveOIDC(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster,
) (*OIDCConfig, *corev1.ConfigMap, error) {
	effective := &OIDCConfig{
		IssuerURL:          r.deps.OIDC.OIDCIssuer,
		OIDCDiscoveryURL:   r.deps.OIDC.OIDCDiscoveryURL,
		OIDCDiscoveryCAPEM: r.deps.OIDC.OIDCDiscoveryCAPEM,
		JWKSURL:            r.deps.OIDC.OIDCJWKSURL,
		JWKSCAPEM:          r.deps.OIDC.OIDCJWKSCAPEM,
		JWKSKeys:           append([]string(nil), r.deps.OIDC.OIDCJWTKeys...),
	}

	if !shouldBootstrapJWTAuth(cluster) {
		return effective, nil, nil
	}

	// A discovery URL can still render as static keys. Refresh on every
	// pending publication, including while the first voter starts, so a later
	// reconciliation cannot overwrite fresh keys with the startup snapshot.
	manager := r.newBootstrapManager(effective)
	hasDiscoveryURL := strings.TrimSpace(effective.OIDCDiscoveryURL) != ""
	hasJWKSURL := strings.TrimSpace(effective.JWKSURL) != ""
	if strings.TrimSpace(effective.IssuerURL) != "" && (hasDiscoveryURL || hasJWKSURL) {
		hasCA := (hasDiscoveryURL && strings.TrimSpace(effective.OIDCDiscoveryCAPEM) != "") ||
			(hasJWKSURL && strings.TrimSpace(effective.JWKSCAPEM) != "")
		if !hasCA || !manager.UsesStaticJWTKeys(cluster) {
			return effective, nil, nil
		}
	}

	published, completed, err := manager.SelfInitState(ctx, cluster)
	if err != nil {
		return nil, nil, err
	}
	if completed {
		return effective, nil, nil
	}

	if r.deps.OIDC.RestConfig == nil {
		return nil, nil, r.oidcBootstrapConfigurationError(fmt.Errorf("OIDC discovery required but controller rest.Config is not available"))
	}

	discover := r.deps.OIDC.DiscoverOIDCConfig
	if discover == nil {
		return nil, nil, r.oidcBootstrapConfigurationError(fmt.Errorf("OIDC discovery function is not configured"))
	}

	// The discovery adapter bounds the sequence and each request separately.
	discovered, err := discover(ctx, r.deps.OIDC.RestConfig)
	if err != nil {
		return nil, published, r.oidcDiscoveryError(err)
	}
	if discovered == nil || strings.TrimSpace(discovered.IssuerURL) == "" {
		return nil, published, r.oidcBootstrapConfigurationError(fmt.Errorf("OIDC discovery returned empty issuer"))
	}
	if strings.TrimSpace(discovered.OIDCDiscoveryURL) == "" && strings.TrimSpace(discovered.JWKSURL) == "" && len(discovered.JWKSKeys) == 0 {
		return nil, published, r.oidcBootstrapConfigurationError(fmt.Errorf("OIDC discovery returned no JWT validation material"))
	}

	return discovered, nil, nil
}

func (r *infraReconciler) handleOIDCFailure(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster,
	voters *appsv1.StatefulSet, input *corev1.ConfigMap, discoveryErr error,
) (recon.Result, error) {
	if voters == nil {
		// Publication can stop after writing the requests but before creating the voter.
		if input == nil || resourceownership.HasOwnedSelfInitRequests(cluster, input) {
			return retryInitialDiscovery(discoveryErr)
		}
		return recon.Result{}, discoveryErr
	}

	// Published requests need a matching voter before recovery can retire them.
	owner := openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")
	if r.deps.InitManager == nil || input == nil ||
		!input.DeletionTimestamp.IsZero() || !resourceownership.HasManagedControllerOwnerProof(input, cluster, owner) ||
		!voters.DeletionTimestamp.IsZero() || !resourceownership.HasManagedControllerOwnerProof(voters, cluster, owner) ||
		voters.Name != portworkload.StableVoterStatefulSetName(cluster) {
		return recon.Result{}, discoveryErr
	}
	result, err := r.deps.InitManager.RecoverSelfInit(ctx, logger, cluster, initmanagerport.PublishedSelfInit{
		ConfigMapUID: input.UID, ConfigMapVersion: input.ResourceVersion, VoterSetUID: voters.UID,
		CheckCurrent: func(ctx context.Context) (bool, error) {
			return r.selfInitStillCurrent(ctx, cluster, voters.Name)
		},
	})
	if err != nil {
		// Keep both diagnostics in status, but let only the recovery failure determine the retry.
		return recon.Result{}, fmt.Errorf("recover published self-init: %w (discovery failed: %s)", err, discoveryErr.Error())
	}
	if cluster.Status.Initialized {
		return result, nil
	}
	// Workload records the discovery error and preserves the observation
	// delay even when a configuration error would normally end retries.
	return result, discoveryErr
}

func (r *infraReconciler) selfInitStillCurrent(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, voterName string,
) (bool, error) {
	var live openbaov1alpha1.OpenBaoCluster
	if err := r.infraReader().Get(ctx, client.ObjectKeyFromObject(cluster), &live); err != nil {
		return false, infraReadError(fmt.Errorf("read cluster before retiring self-init requests: %w", err))
	}
	return live.UID != "" && live.UID == cluster.UID && live.Generation == cluster.Generation && live.DeletionTimestamp.IsZero() &&
		!live.Spec.Paused && live.Annotations[constants.AnnotationRestoreHold] == "" &&
		live.Annotations[constants.AnnotationRestoreOrigin] == cluster.Annotations[constants.AnnotationRestoreOrigin] &&
		(live.Status.BreakGlass == nil || !live.Status.BreakGlass.Active) &&
		(live.Status.OperationLock == nil || live.Status.OperationLock.Operation != openbaov1alpha1.ClusterOperationRestore) &&
		!live.Status.Initialized && !live.Status.SelfInitialized && shouldBootstrapJWTAuth(&live) &&
		portworkload.StableVoterStatefulSetName(&live) == voterName, nil
}
