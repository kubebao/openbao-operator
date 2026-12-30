package workload

import (
	"fmt"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// DesiredStrategy returns the strategy requested by the cluster spec.
func DesiredStrategy(cluster *openbaov1alpha1.OpenBaoCluster) openbaov1alpha1.UpdateStrategyType {
	if cluster == nil || cluster.Spec.Upgrade == nil || cluster.Spec.Upgrade.Strategy == "" {
		return openbaov1alpha1.UpdateStrategyRollingUpdate
	}
	return cluster.Spec.Upgrade.Strategy
}

// StableVoterRevision identifies the installed voter pool.
// The original StatefulSet has no revision suffix.
func StableVoterRevision(cluster *openbaov1alpha1.OpenBaoCluster) string {
	if cluster == nil {
		return ""
	}
	return ServingVoterPool(&cluster.Status).Revision
}

// StableVoterStatefulSetName returns the name of the recorded voter pool.
func StableVoterStatefulSetName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	if cluster == nil {
		return ""
	}
	return resourceidentity.VoterStatefulSetName(cluster, StableVoterRevision(cluster))
}

// StableVoterPodName returns a Pod name in the stable voter StatefulSet.
func StableVoterPodName(cluster *openbaov1alpha1.OpenBaoCluster, ordinal int32) string {
	return fmt.Sprintf("%s-%d", StableVoterStatefulSetName(cluster), ordinal)
}
