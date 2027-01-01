package openbaocluster

import (
	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/statusops"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
)

// StatusDependencies selects the clients used by Health.
type StatusDependencies = statusops.Dependencies

// StatusPodObserver reads health from one OpenBao Pod.
type StatusPodObserver = statusops.PodObserver

// StatusMembershipRuntime reads authenticated Raft membership.
type StatusMembershipRuntime = statusops.MembershipRuntime

// StatusState is the app-layer observation model used by status reconciliation.
type StatusState = statusops.StatusState

// StatusPolicyInput contains the inputs for normal status reconciliation policy.
type StatusPolicyInput = statusops.PolicyInput

// ApplyStatusPolicy computes status-owned fields and a requeue decision from observed cluster state.
func ApplyStatusPolicy(logger logr.Logger, input StatusPolicyInput) recon.Result {
	return statusops.ApplyPolicy(logger, input)
}

// ApplyPausedStatusPolicy updates status for a cluster whose reconciliation is paused.
func ApplyPausedStatusPolicy(cluster *openbaov1alpha1.OpenBaoCluster, now metav1.Time) {
	_, cloudUnsealIdentityApplicable := DescribeCloudUnsealIdentity(cluster)
	statusops.ApplyPausedPolicy(statusops.BlockedPolicyInput{
		Cluster:                       cluster,
		CloudUnsealIdentityApplicable: cloudUnsealIdentityApplicable,
		Now:                           now,
	})
}

// ApplyProfileNotSetStatusPolicy updates status for a cluster whose profile is not set.
func ApplyProfileNotSetStatusPolicy(cluster *openbaov1alpha1.OpenBaoCluster, now metav1.Time) {
	_, cloudUnsealIdentityApplicable := DescribeCloudUnsealIdentity(cluster)
	statusops.ApplyProfileNotSetPolicy(statusops.BlockedPolicyInput{
		Cluster:                       cluster,
		CloudUnsealIdentityApplicable: cloudUnsealIdentityApplicable,
		Now:                           now,
	})
}

// ShouldWarnSelfInitDisabled returns whether reconciliation should emit the root-token warning.
func ShouldWarnSelfInitDisabled(selfInit *openbaov1alpha1.SelfInitConfig) bool {
	return selfInit == nil || !selfInit.Enabled
}

// IsStaticUnseal reports whether the cluster uses static unseal configuration.
func IsStaticUnseal(unseal *openbaov1alpha1.UnsealConfig) bool {
	return statusops.IsStaticUnseal(unseal)
}
