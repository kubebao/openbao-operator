package openbaocluster

import (
	"context"
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/statusops"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	networkingmanager "github.com/kubebao/openbao-operator/internal/service/networking"
)

// EvaluateGatewayIntegration validates the operator-managed Gateway API
// prerequisites, controller support, and Route attachment for the selected mode.
func EvaluateGatewayIntegration(
	ctx context.Context,
	deps StatusIntegrationDependencies,
	cluster *openbaov1alpha1.OpenBaoCluster,
) statusops.ConditionResult {
	manager := networkingmanager.NewManagerWithReader(
		deps.Client,
		deps.APIReader,
		deps.Scheme,
		deps.OperatorNamespace,
		deps.Platform,
	)
	err := manager.ValidateGatewayIntegration(ctx, cluster)

	switch {
	case err == nil:
		return statusops.ConditionResult{
			Status:  metav1.ConditionTrue,
			Reason:  constants.ReasonGatewayIntegrationReady,
			Message: "Gateway integration prerequisites and Route attachment are ready",
		}
	case errors.Is(err, networkingmanager.ErrGatewayAPIMissing):
		return statusops.ConditionResult{
			Status:  metav1.ConditionFalse,
			Reason:  constants.ReasonGatewayAPIMissing,
			Message: "Gateway API CRDs required for spec.gateway are not installed",
		}
	case errors.Is(err, networkingmanager.ErrGatewayReferenceMissing):
		return statusops.ConditionResult{
			Status:  metav1.ConditionFalse,
			Reason:  constants.ReasonGatewayReferenceMissing,
			Message: err.Error(),
		}
	case errors.Is(err, networkingmanager.ErrGatewayClassMissing):
		return statusops.ConditionResult{
			Status:  metav1.ConditionFalse,
			Reason:  constants.ReasonGatewayClassMissing,
			Message: err.Error(),
		}
	case errors.Is(err, networkingmanager.ErrGatewayListenerIncompatible):
		return statusops.ConditionResult{
			Status:  metav1.ConditionFalse,
			Reason:  constants.ReasonGatewayListenerIncompatible,
			Message: err.Error(),
		}
	case errors.Is(err, networkingmanager.ErrGatewayClassNotAccepted):
		return statusops.ConditionResult{
			Status:  metav1.ConditionFalse,
			Reason:  constants.ReasonGatewayClassNotAccepted,
			Message: err.Error(),
		}
	case errors.Is(err, networkingmanager.ErrGatewayVersionUnsupported):
		return statusops.ConditionResult{
			Status:  metav1.ConditionFalse,
			Reason:  constants.ReasonGatewayVersionUnsupported,
			Message: err.Error(),
		}
	case errors.Is(err, networkingmanager.ErrGatewayFeatureUnsupported):
		return statusops.ConditionResult{
			Status:  metav1.ConditionFalse,
			Reason:  constants.ReasonGatewayFeatureUnsupported,
			Message: err.Error(),
		}
	case errors.Is(err, networkingmanager.ErrGatewayNotProgrammed):
		return statusops.ConditionResult{
			Status:  metav1.ConditionFalse,
			Reason:  constants.ReasonGatewayNotProgrammed,
			Message: err.Error(),
		}
	case errors.Is(err, networkingmanager.ErrGatewayRouteNotAccepted):
		return statusops.ConditionResult{
			Status:  metav1.ConditionFalse,
			Reason:  constants.ReasonGatewayRouteNotAccepted,
			Message: err.Error(),
		}
	case errors.Is(err, networkingmanager.ErrGatewayRouteReferencesUnresolved):
		return statusops.ConditionResult{
			Status:  metav1.ConditionFalse,
			Reason:  constants.ReasonGatewayRouteReferencesUnresolved,
			Message: err.Error(),
		}
	case errors.Is(err, networkingmanager.ErrGatewayClassPending):
		return statusops.ConditionResult{
			Status:  metav1.ConditionUnknown,
			Reason:  constants.ReasonGatewayClassPending,
			Message: err.Error(),
		}
	case errors.Is(err, networkingmanager.ErrGatewayCapabilitiesUnknown):
		return statusops.ConditionResult{
			Status:  metav1.ConditionUnknown,
			Reason:  constants.ReasonGatewayCapabilitiesUnknown,
			Message: err.Error(),
		}
	case errors.Is(err, networkingmanager.ErrGatewayProgrammingPending):
		return statusops.ConditionResult{
			Status:  metav1.ConditionUnknown,
			Reason:  constants.ReasonGatewayProgrammingPending,
			Message: err.Error(),
		}
	case errors.Is(err, networkingmanager.ErrGatewayRoutePending):
		return statusops.ConditionResult{
			Status:  metav1.ConditionUnknown,
			Reason:  constants.ReasonGatewayRoutePending,
			Message: err.Error(),
		}
	default:
		return statusops.ConditionResult{
			Status:  metav1.ConditionUnknown,
			Reason:  constants.ReasonUnknown,
			Message: fmt.Sprintf("Failed to evaluate Gateway integration prerequisites: %v", err),
		}
	}
}
