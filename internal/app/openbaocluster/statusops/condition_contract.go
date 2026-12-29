package statusops

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

// ConditionResult contains the evaluated state of a status condition.
type ConditionResult struct {
	Status  metav1.ConditionStatus
	Reason  string
	Message string
}

const (
	reasonPaused                            = "Paused"
	reasonTLSSecretMissing                  = "TLSSecretMissing"
	reasonTLSSecretInvalid                  = "TLSSecretInvalid"
	reasonACMECacheReady                    = "ACMECacheReady"
	reasonACMECacheNotConfigured            = "ACMECacheNotConfigured"
	reasonACMECacheMissing                  = "ACMECacheMissing"
	reasonACMECacheInvalidAccessMode        = "ACMECacheInvalidAccessMode"
	reasonAuditFileStorageReady             = "AuditFileStorageReady"
	reasonAuditFileStorageMissing           = "AuditFileStorageMissing"
	reasonAuditFileStoragePending           = "AuditFileStoragePending"
	reasonAuditFileStorageInvalidAccessMode = "AuditFileStorageInvalidAccessMode"
)

// A prerequisite pairs one condition type with the results its evaluator
// can publish. Callers select the condition, never a separate rule set.
type prerequisite openbaov1alpha1.ConditionType

// Conditions evaluated before the Health controller computes production readiness.
const (
	ACMEIntegrationReady     = prerequisite(openbaov1alpha1.ConditionACMEIntegrationReady)
	GatewayIntegrationReady  = prerequisite(openbaov1alpha1.ConditionGatewayIntegrationReady)
	IngressIntegrationReady  = prerequisite(openbaov1alpha1.ConditionIngressIntegrationReady)
	APIServerNetworkReady    = prerequisite(openbaov1alpha1.ConditionAPIServerNetworkReady)
	TLSReady                 = prerequisite(openbaov1alpha1.ConditionTLSReady)
	ACMECacheReady           = prerequisite(openbaov1alpha1.ConditionACMECacheReady)
	AuditFileStorageReady    = prerequisite(openbaov1alpha1.ConditionAuditFileStorageReady)
	BackupConfigurationReady = prerequisite(openbaov1alpha1.ConditionBackupConfigurationReady)
	CloudUnsealIdentityReady = prerequisite(openbaov1alpha1.ConditionCloudUnsealIdentityReady)
)

var prerequisiteResults = map[prerequisite]map[string]metav1.ConditionStatus{
	ACMEIntegrationReady: {
		constants.ReasonACMEIntegrationReady:                   metav1.ConditionTrue,
		constants.ReasonGatewayAPIMissing:                      metav1.ConditionFalse,
		constants.ReasonACMEGatewayNotConfiguredForPassthrough: metav1.ConditionFalse,
		constants.ReasonACMEDomainNotResolvable:                metav1.ConditionFalse,
		constants.ReasonPrerequisitesMissing:                   metav1.ConditionFalse,
		reasonPaused:                                           metav1.ConditionUnknown,
		ReasonProfileNotSet:                                    metav1.ConditionUnknown,
		reasonUnknown:                                          metav1.ConditionUnknown,
	},
	GatewayIntegrationReady: {
		constants.ReasonGatewayIntegrationReady:          metav1.ConditionTrue,
		constants.ReasonGatewayAPIMissing:                metav1.ConditionFalse,
		constants.ReasonGatewayReferenceMissing:          metav1.ConditionFalse,
		constants.ReasonGatewayClassMissing:              metav1.ConditionFalse,
		constants.ReasonGatewayListenerIncompatible:      metav1.ConditionFalse,
		constants.ReasonGatewayClassNotAccepted:          metav1.ConditionFalse,
		constants.ReasonGatewayVersionUnsupported:        metav1.ConditionFalse,
		constants.ReasonGatewayFeatureUnsupported:        metav1.ConditionFalse,
		constants.ReasonGatewayNotProgrammed:             metav1.ConditionFalse,
		constants.ReasonGatewayRouteNotAccepted:          metav1.ConditionFalse,
		constants.ReasonGatewayRouteReferencesUnresolved: metav1.ConditionFalse,
		constants.ReasonGatewayClassPending:              metav1.ConditionUnknown,
		constants.ReasonGatewayCapabilitiesUnknown:       metav1.ConditionUnknown,
		constants.ReasonGatewayProgrammingPending:        metav1.ConditionUnknown,
		constants.ReasonGatewayRoutePending:              metav1.ConditionUnknown,
		reasonPaused:                                     metav1.ConditionUnknown,
		ReasonProfileNotSet:                              metav1.ConditionUnknown,
		reasonUnknown:                                    metav1.ConditionUnknown,
	},
	IngressIntegrationReady: {
		constants.ReasonIngressIntegrationReady:    metav1.ConditionTrue,
		constants.ReasonIngressClassMissing:        metav1.ConditionFalse,
		constants.ReasonIngressCapabilitiesUnknown: metav1.ConditionUnknown,
		constants.ReasonIngressObjectPending:       metav1.ConditionUnknown,
		constants.ReasonIngressLoadBalancerPending: metav1.ConditionUnknown,
		reasonPaused:        metav1.ConditionUnknown,
		ReasonProfileNotSet: metav1.ConditionUnknown,
		reasonUnknown:       metav1.ConditionUnknown,
	},
	APIServerNetworkReady: {
		constants.ReasonAPIServerEgressPolicyPending:         metav1.ConditionUnknown,
		constants.ReasonAPIServerNetworkManagedExternally:    metav1.ConditionUnknown,
		constants.ReasonAPIServerNetworkReady:                metav1.ConditionTrue,
		constants.ReasonAPIServerEndpointIPsRecommended:      metav1.ConditionUnknown,
		constants.ReasonAPIServerNetworkConfigurationInvalid: metav1.ConditionFalse,
		reasonPaused:        metav1.ConditionUnknown,
		ReasonProfileNotSet: metav1.ConditionUnknown,
		reasonUnknown:       metav1.ConditionUnknown,
	},
	TLSReady: {
		ReasonDisabled:         metav1.ConditionTrue,
		reasonReady:            metav1.ConditionTrue,
		reasonTLSSecretMissing: metav1.ConditionFalse,
		reasonTLSSecretInvalid: metav1.ConditionFalse,
		reasonPaused:           metav1.ConditionUnknown,
		ReasonProfileNotSet:    metav1.ConditionUnknown,
		reasonUnknown:          metav1.ConditionUnknown,
	},
	ACMECacheReady: {
		reasonACMECacheReady:             metav1.ConditionTrue,
		reasonACMECacheNotConfigured:     metav1.ConditionFalse,
		reasonACMECacheMissing:           metav1.ConditionFalse,
		reasonACMECachePending:           metav1.ConditionFalse,
		reasonACMECacheInvalidAccessMode: metav1.ConditionFalse,
		reasonUnknown:                    metav1.ConditionUnknown,
	},
	AuditFileStorageReady: {
		reasonAuditFileStorageReady:                                 metav1.ConditionTrue,
		reasonAuditFileStorageMissing:                               metav1.ConditionFalse,
		reasonAuditFileStoragePending:                               metav1.ConditionFalse,
		reasonAuditFileStorageInvalidAccessMode:                     metav1.ConditionFalse,
		constants.ReasonAuditFileStorageStatefulSetRecreateRequired: metav1.ConditionFalse,
		reasonPaused:        metav1.ConditionUnknown,
		ReasonProfileNotSet: metav1.ConditionUnknown,
		reasonUnknown:       metav1.ConditionUnknown,
	},
	BackupConfigurationReady: {
		reasonReady:                                metav1.ConditionTrue,
		constants.ReasonAmbientIdentityAssumed:     metav1.ConditionTrue,
		constants.ReasonWorkloadIdentityConfigured: metav1.ConditionTrue,
		constants.ReasonAuthenticationRequired:     metav1.ConditionFalse,
		constants.ReasonTokenSecretMissing:         metav1.ConditionFalse,
		constants.ReasonCredentialsSecretMissing:   metav1.ConditionFalse,
		constants.ReasonCredentialsSecretInvalid:   metav1.ConditionFalse,
		constants.ReasonNetworkEgressRulesRequired: metav1.ConditionFalse,
		constants.ReasonSecurityViolation:          metav1.ConditionFalse,
		reasonPaused:                               metav1.ConditionUnknown,
		ReasonProfileNotSet:                        metav1.ConditionUnknown,
		reasonUnknown:                              metav1.ConditionUnknown,
	},
	CloudUnsealIdentityReady: {
		reasonReady:                                                      metav1.ConditionTrue,
		constants.ReasonAmbientIdentityAssumed:                           metav1.ConditionTrue,
		constants.ReasonWorkloadIdentityConfigured:                       metav1.ConditionTrue,
		constants.ReasonCredentialsSecretMissing:                         metav1.ConditionFalse,
		constants.ReasonPrerequisitesMissing:                             metav1.ConditionFalse,
		constants.ReasonAzureWorkloadIdentityStatefulSetRecreateRequired: metav1.ConditionFalse,
		reasonPaused:        metav1.ConditionUnknown,
		ReasonProfileNotSet: metav1.ConditionUnknown,
		reasonUnknown:       metav1.ConditionUnknown,
	},
}

// Apply records a validated result for the current generation.
func (p prerequisite) Apply(cluster *openbaov1alpha1.OpenBaoCluster, result ConditionResult) {
	setClusterConditionResult(cluster, openbaov1alpha1.ConditionType(p), p.validate(result))
}

// Remove clears a condition that no longer applies to this installation.
func (p prerequisite) Remove(cluster *openbaov1alpha1.OpenBaoCluster) {
	meta.RemoveStatusCondition(&cluster.Status.Conditions, string(p))
}

func setClusterConditionResult(
	cluster *openbaov1alpha1.OpenBaoCluster,
	conditionType openbaov1alpha1.ConditionType,
	result ConditionResult,
) {
	meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
		Type:               string(conditionType),
		Status:             result.Status,
		ObservedGeneration: cluster.Generation,
		LastTransitionTime: metav1.Now(),
		Reason:             result.Reason,
		Message:            result.Message,
	})
}

func (p prerequisite) validate(result ConditionResult) ConditionResult {
	result.Reason = strings.TrimSpace(result.Reason)
	result.Message = strings.TrimSpace(result.Message)
	if want, ok := prerequisiteResults[p][result.Reason]; ok && want == result.Status {
		return result
	}

	message := fmt.Sprintf(
		"Controller rejected unexpected %s result: status=%s reason=%q",
		p,
		result.Status,
		result.Reason,
	)
	if result.Message != "" {
		message += ": " + result.Message
	}

	return ConditionResult{
		Status:  metav1.ConditionUnknown,
		Reason:  reasonUnknown,
		Message: message,
	}
}
