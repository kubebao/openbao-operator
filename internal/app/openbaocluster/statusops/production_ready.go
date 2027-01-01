package statusops

import (
	"net/url"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/admission"
	"github.com/kubebao/openbao-operator/internal/platform/hardenedcontract"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// The first blocking requirement supplies the public reason and message.
// SecurityRisk and ProductionReady share the same Hardened profile assessment.
func (s *StatusState) evaluateProductionReady(
	cluster *openbaov1alpha1.OpenBaoCluster,
	policies *admission.Status,
	violation *hardenedcontract.Violation,
) metav1.Condition {
	spec := &cluster.Spec
	switch {
	case spec.Profile == "":
		return notProductionReady(ReasonProfileNotSet, "spec.profile must be explicitly set to Hardened or Development")
	case spec.Profile == openbaov1alpha1.ProfileDevelopment:
		return notProductionReady(ReasonDevelopmentProfile, "Development profile is not suitable for production")
	case policies != nil && policies.UnsafeMode:
		return notProductionReady(ReasonUnsafeAdmissionDisabled, "Hardened profile requires enforced admission policies; unsafe admission mode is not considered production-ready")
	case policies != nil && !policies.OverallReady:
		return notProductionReady(ReasonAdmissionPoliciesNotReady, "Required admission policies are not ready: "+policies.SummaryMessage())
	}

	// API egress can rule out readiness. An unobserved result alone does not.
	network := meta.FindStatusCondition(cluster.Status.Conditions, string(APIServerNetworkReady))
	if network != nil && network.Status == metav1.ConditionFalse {
		return unmetPrerequisite(network, "Kubernetes API egress prerequisites are not ready")
	}
	if violation != nil {
		return notProductionReady(violation.Reason, violation.Message)
	}
	if blocked := productionSettings(spec); blocked != nil {
		return *blocked
	}
	return s.productionPrerequisites(cluster)
}

func notProductionReady(reason, message string) metav1.Condition {
	return metav1.Condition{
		Type:    string(openbaov1alpha1.ConditionProductionReady),
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	}
}

func productionSettings(spec *openbaov1alpha1.OpenBaoClusterSpec) *metav1.Condition {
	var transit *openbaov1alpha1.TransitSealConfig
	if spec.Unseal != nil {
		transit = spec.Unseal.Transit
	}
	var failure metav1.Condition
	switch {
	case spec.TLS.Mode == "" || spec.TLS.Mode == openbaov1alpha1.TLSModeOperatorManaged:
		failure = notProductionReady(ReasonOperatorManagedTLS, "Hardened profile requires TLS mode External or ACME; OperatorManaged TLS is not considered production-ready")
	case IsStaticUnseal(spec.Unseal):
		failure = notProductionReady(ReasonStaticUnsealInUse, "Hardened profile requires a non-static unseal configuration (external KMS/Transit); static unseal is not considered production-ready")
	case transit != nil && transit.TLSSkipVerify != nil && *transit.TLSSkipVerify:
		failure = notProductionReady(ReasonUnsealTLSSkipVerify, "Hardened profile requires TLS verification for external unseal backends; tlsSkipVerify is not considered production-ready")
	case transit != nil && strings.TrimSpace(transit.Token) != "":
		failure = notProductionReady(ReasonTransitInlineToken, "Hardened profile does not allow spec.unseal.transit.token; use spec.unseal.credentialsSecretRef instead")
	case transit != nil && transitAddressRequiresHTTPS(transit.Address):
		failure = notProductionReady(ReasonTransitAddressNotHTTPS, "Hardened profile requires spec.unseal.transit.address to use a valid HTTPS URL")
	case hardenedSecurityContextWeakensPodSecurity(spec.SecurityContext):
		failure = notProductionReady(ReasonSecurityContextWeakening, "Hardened profile does not allow spec.securityContext overrides that weaken non-root, seccomp, sysctl, or OS constraints")
	default:
		return nil
	}
	return &failure
}

func (s *StatusState) productionPrerequisites(cluster *openbaov1alpha1.OpenBaoCluster) metav1.Condition {
	spec := &cluster.Spec
	conditions := cluster.Status.Conditions
	// These integrations require an observed True result.
	for _, check := range [...]struct {
		kind    prerequisite
		applies bool
		message string
	}{
		{CloudUnsealIdentityReady, usesCloudKMSUnseal(spec.Unseal), "Cloud KMS unseal identity prerequisites are not ready"},
		{ACMEIntegrationReady, portopenbao.UsesACMEMode(cluster), "ACME integration prerequisites are not ready"},
		{ACMECacheReady, s.sharedACMECacheRequirement(cluster) != metav1.ConditionFalse, "ACME shared cache is not ready for this topology"},
		{AuditFileStorageReady, portopenbao.HasAuditFileStorage(cluster), "Audit file storage is not ready for file audit devices"},
	} {
		if !check.applies {
			continue
		}
		cond := meta.FindStatusCondition(conditions, string(check.kind))
		if cond == nil || cond.Status != metav1.ConditionTrue {
			return unmetPrerequisite(cond, check.message)
		}
	}

	// Gateway and Ingress accept Unknown once evaluated. Absence and False block.
	for _, check := range [...]struct {
		kind    prerequisite
		enabled bool
		name    string
	}{
		{GatewayIntegrationReady, spec.Gateway != nil && spec.Gateway.Enabled, "Gateway"},
		{IngressIntegrationReady, spec.Ingress != nil && spec.Ingress.Enabled, "Ingress"},
	} {
		if !check.enabled {
			continue
		}
		cond := meta.FindStatusCondition(conditions, string(check.kind))
		if cond == nil {
			return notProductionReady(ReasonProductionNotReady, check.name+" integration readiness has not been evaluated")
		}
		if cond.Status == metav1.ConditionFalse {
			return unmetPrerequisite(cond, check.name+" integration prerequisites are not ready")
		}
	}
	if spec.SelfInit == nil || !spec.SelfInit.Enabled {
		return notProductionReady(ReasonRootTokenStored, "Hardened profile requires self-init; manual bootstrap stores a root token Secret and is not considered production-ready")
	}
	if portopenbao.HasAuditFileStorage(cluster) {
		// A bound PVC says nothing about write access in each Pod's subdirectory.
		// The wrapper checks it before starting OpenBao on each voter.
		if !s.Available() || s.PublishedReplicas != spec.Replicas {
			return notProductionReady(ReasonProductionNotReady, "Waiting for all requested voters to start with audit storage. Check the OpenBao container logs for audit storage errors.")
		}
		if !meta.IsStatusConditionFalse(conditions, string(openbaov1alpha1.ConditionDegraded)) {
			return notProductionReady(ReasonProductionNotReady, "Check the Degraded condition and verify audit writes before using the cluster.")
		}
	}
	return metav1.Condition{
		Type:    string(openbaov1alpha1.ConditionProductionReady),
		Status:  metav1.ConditionTrue,
		Reason:  ReasonProductionReady,
		Message: "Cluster meets Hardened profile production-ready requirements",
	}
}

func unmetPrerequisite(cond *metav1.Condition, message string) metav1.Condition {
	if cond != nil && cond.Reason != "" {
		return notProductionReady(cond.Reason, cond.Message)
	}
	return notProductionReady(ReasonProductionNotReady, message)
}

// IsStaticUnseal includes the default when no unseal type is set.
func IsStaticUnseal(unseal *openbaov1alpha1.UnsealConfig) bool {
	return unseal == nil || unseal.Type == "" || unseal.Type == unsealTypeStatic
}

func transitAddressRequiresHTTPS(address string) bool {
	u, err := url.Parse(strings.TrimSpace(address))
	return err != nil || !strings.EqualFold(u.Scheme, "https") || strings.TrimSpace(u.Host) == ""
}

func hardenedSecurityContextWeakensPodSecurity(pod *corev1.PodSecurityContext) bool {
	if pod == nil {
		return false
	}
	if pod.RunAsNonRoot != nil && !*pod.RunAsNonRoot {
		return true
	}
	for _, id := range []*int64{pod.RunAsUser, pod.RunAsGroup, pod.FSGroup} {
		if id != nil && *id == 0 {
			return true
		}
	}
	return slices.Contains(pod.SupplementalGroups, 0) ||
		(pod.SeccompProfile != nil && pod.SeccompProfile.Type == corev1.SeccompProfileTypeUnconfined) ||
		len(pod.Sysctls) > 0 || pod.WindowsOptions != nil
}

func usesCloudKMSUnseal(unseal *openbaov1alpha1.UnsealConfig) bool {
	if unseal == nil {
		return false
	}
	switch unseal.Type {
	case "awskms", "gcpckms", "azurekeyvault", "ocikms":
		return true
	default:
		return false
	}
}
