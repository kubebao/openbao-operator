package statusops

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

// BlockedPolicyInput contains the state used to project a blocked
// reconciliation decision into cluster status.
type BlockedPolicyInput struct {
	Cluster                       *openbaov1alpha1.OpenBaoCluster
	CloudUnsealIdentityApplicable bool
	Now                           metav1.Time
}

// ApplyPausedPolicy marks observations suspended by spec.paused.
func ApplyPausedPolicy(input BlockedPolicyInput) {
	input.apply(reasonPaused, "while reconciliation is paused")
}

// ApplyProfileNotSetPolicy reports prerequisites blocked by a missing profile.
func ApplyProfileNotSetPolicy(input BlockedPolicyInput) {
	input.apply(ReasonProfileNotSet, "until spec.profile is set")
}

func (input BlockedPolicyInput) apply(reason, when string) {
	cluster := input.Cluster
	status := &cluster.Status
	set := func(kind openbaov1alpha1.ConditionType, value metav1.ConditionStatus, message string) {
		setClusterConditionResult(cluster, kind, ConditionResult{Status: value, Reason: reason, Message: message})
	}
	status.OpenBao = nil
	status.Voters = nil
	set(openbaov1alpha1.ConditionVoterTemplateCurrent, metav1.ConditionUnknown, "Voter Pods are not being evaluated")
	set(openbaov1alpha1.ConditionReadReplicaTemplateCurrent, metav1.ConditionUnknown, "Read-replica Pods are not being evaluated")
	status.ReadReplicas = buildReadReplicaStatus(&cluster.Spec, nil)
	set(openbaov1alpha1.ConditionVoterStorageReady, metav1.ConditionUnknown, "Voter storage is not being evaluated")
	for _, kind := range [...]openbaov1alpha1.ConditionType{
		openbaov1alpha1.ConditionReadReplicasReady,
		openbaov1alpha1.ConditionReadServingAvailable,
		openbaov1alpha1.ConditionReadReplicasRegistered,
		openbaov1alpha1.ConditionRaftMembershipReady,
		openbaov1alpha1.ConditionReadReplicasAutopilotHealthy,
		openbaov1alpha1.ConditionReadReplicaStorageReady,
		openbaov1alpha1.ConditionReadReplicaStorageConfigured,
	} {
		if status.ReadReplicas == nil || status.ReadReplicas.DesiredReplicas <= 0 {
			meta.RemoveStatusCondition(&status.Conditions, string(kind))
			continue
		}
		set(kind, metav1.ConditionUnknown, "Read replicas are not being evaluated "+when)
	}
	applyPolicyReconciliationCondition(cluster, input.Now, reason)
	if status.Phase == "" {
		status.Phase = openbaov1alpha1.ClusterPhaseInitializing
	}

	if reason == reasonPaused {
		set(openbaov1alpha1.ConditionAvailable, metav1.ConditionUnknown,
			"Reconciliation is paused; availability is not being evaluated")
		set(openbaov1alpha1.ConditionDegraded, metav1.ConditionUnknown,
			"The operator does not evaluate degradation while reconciliation is paused")
	} else {
		set(openbaov1alpha1.ConditionAvailable, metav1.ConditionFalse,
			"spec.profile must be explicitly set to Hardened or Development; reconciliation is blocked until set")
		set(openbaov1alpha1.ConditionDegraded, metav1.ConditionTrue,
			"spec.profile is not set; defaults may be inappropriate for production and could lead to insecure deployment")
	}

	// Keep the ACME cache result from the last observation. Its contract
	// has no Paused or ProfileNotSet reason.
	mark := func(p prerequisite, applies bool, message string) {
		if !applies {
			p.Remove(cluster)
			return
		}
		p.Apply(cluster, ConditionResult{Status: metav1.ConditionUnknown, Reason: reason, Message: message + " " + when})
	}
	spec := &cluster.Spec
	mark(TLSReady, true, "TLS readiness is not being evaluated")
	mark(APIServerNetworkReady, true, "Kubernetes API egress readiness is not being evaluated")
	mark(ACMEIntegrationReady, portopenbao.UsesACMEMode(cluster), "ACME integration prerequisites are not being evaluated")
	mark(AuditFileStorageReady, portopenbao.HasAuditFileStorage(cluster), "Audit file storage readiness is not being evaluated")
	mark(GatewayIntegrationReady, spec.Gateway != nil && spec.Gateway.Enabled, "Gateway integration prerequisites are not being evaluated")
	mark(IngressIntegrationReady, spec.Ingress != nil && spec.Ingress.Enabled, "Ingress integration prerequisites are not being evaluated")
	mark(BackupConfigurationReady, spec.Backup != nil, "Backup Job prerequisites are not being evaluated")
	mark(CloudUnsealIdentityReady, input.CloudUnsealIdentityApplicable, "Cloud KMS unseal identity prerequisites are not being evaluated")

	if reason == ReasonProfileNotSet {
		set(openbaov1alpha1.ConditionProductionReady, metav1.ConditionFalse,
			"Cluster cannot be considered production-ready until spec.profile is explicitly set")
	}
	ApplyUserAccessBootstrapCondition(cluster, input.Now)
}
