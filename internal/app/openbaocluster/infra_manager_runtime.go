package openbaocluster

import (
	"errors"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	bootstrapmanager "github.com/kubebao/openbao-operator/internal/service/bootstrap"
	identitymanager "github.com/kubebao/openbao-operator/internal/service/identity"
	networkingmanager "github.com/kubebao/openbao-operator/internal/service/networking"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func oidcConfigForInfraManager(oidc *OIDCConfig) *portauth.OIDCConfig {
	if oidc == nil {
		return nil
	}

	return &portauth.OIDCConfig{
		IssuerURL:          oidc.IssuerURL,
		OIDCDiscoveryURL:   oidc.OIDCDiscoveryURL,
		OIDCDiscoveryCAPEM: oidc.OIDCDiscoveryCAPEM,
		JWKSURL:            oidc.JWKSURL,
		JWKSCAPEM:          oidc.JWKSCAPEM,
		JWKSKeys:           oidc.JWKSKeys,
	}
}

func (r *infraReconciler) newBootstrapManager(effectiveOIDC *OIDCConfig) *bootstrapmanager.Manager {
	return bootstrapmanager.NewManagerWithReaderAndOIDCConfig(
		r.deps.Kubernetes.Client,
		r.deps.Kubernetes.APIReader,
		r.deps.Kubernetes.Scheme,
		r.deps.Kubernetes.OperatorNamespace,
		oidcConfigForInfraManager(effectiveOIDC),
	)
}

func (r *infraReconciler) infraReader() client.Reader {
	if reader := r.deps.Kubernetes.APIReader; reader != nil {
		return reader
	}
	return r.deps.Kubernetes.Client
}

func (r *infraReconciler) newWorkloadManager() *workloadsvc.Manager {
	return workloadsvc.NewManager(
		r.deps.Kubernetes.Client,
		r.deps.Kubernetes.Scheme,
		r.deps.Kubernetes.Platform,
	).WithReader(r.infraReader()).
		WithScaleDownCheck(r.checkScaleDown).
		WithRaftMembershipReader(r.deps.ScaleDown.Membership).
		WithPodVersionReader(upgrade.ReadClusterPodVersion)
}

func (r *infraReconciler) newNetworkingManager() *networkingmanager.Manager {
	return networkingmanager.NewManagerWithReader(
		r.deps.Kubernetes.Client,
		r.deps.Kubernetes.APIReader,
		r.deps.Kubernetes.Scheme,
		r.deps.Kubernetes.OperatorNamespace,
		r.deps.Kubernetes.Platform,
	)
}

func (r *infraReconciler) newIdentityManager() *identitymanager.Manager {
	return identitymanager.NewManager(
		r.deps.Kubernetes.Client,
		r.deps.Kubernetes.Scheme,
	)
}

func (r *infraReconciler) mapManagerReconcileError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, bootstrapmanager.ErrOIDCBootstrapAudienceMismatch):
		return operatorerrors.WithReason(constants.ReasonOIDCBootstrapConfigurationInvalid, err)
	case errors.Is(err, networkingmanager.ErrGatewayAPIMissing):
		return operatorerrors.WithReason(constants.ReasonGatewayAPIMissing, err)
	case errors.Is(err, networkingmanager.ErrAPIServerNetworkConfigurationInvalid):
		return operatorerrors.WithReason(constants.ReasonAPIServerNetworkConfigurationInvalid, err)
	case errors.Is(err, networkingmanager.ErrServiceIPFamilyChangeNotSupported):
		return operatorerrors.WithReason(constants.ReasonServiceIPFamilyChangeNotSupported, err)
	case errors.Is(err, workloadsvc.ErrStatefulSetPrerequisitesMissing),
		errors.Is(err, portopenbao.ErrStaticUnsealSourceUnverified):
		return operatorerrors.WithReason(constants.ReasonPrerequisitesMissing, err)
	case errors.Is(err, workloadsvc.ErrAuditFileStorageStatefulSetRequiresRecreate):
		return operatorerrors.WithReason(constants.ReasonAuditFileStorageStatefulSetRecreateRequired, err)
	case errors.Is(err, workloadsvc.ErrAzureWorkloadIdentityStatefulSetRequiresRecreate):
		return operatorerrors.WithReason(constants.ReasonAzureWorkloadIdentityStatefulSetRecreateRequired, err)
	case errors.Is(err, networkingmanager.ErrACMEDomainNotResolvable):
		return operatorerrors.WithReason(constants.ReasonACMEDomainNotResolvable, err)
	case errors.Is(err, networkingmanager.ErrACMEGatewayNotConfiguredForPassthrough):
		return operatorerrors.WithReason(constants.ReasonACMEGatewayNotConfiguredForPassthrough, err)
	default:
		return err
	}
}
