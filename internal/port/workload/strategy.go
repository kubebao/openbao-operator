package workload

import (
	"fmt"
	"strings"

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

// EffectiveStrategy returns the strategy that owns the workload. Once recorded,
// the accepted strategy stays in effect while a requested change is pending.
func EffectiveStrategy(cluster *openbaov1alpha1.OpenBaoCluster) openbaov1alpha1.UpdateStrategyType {
	if cluster != nil && cluster.Status.AcceptedUpgradeStrategy != "" {
		return cluster.Status.AcceptedUpgradeStrategy
	}
	// Existing clusters may briefly lack acceptedUpgradeStrategy while upgrading
	// the operator or restoring status. Keep them on the observable workload
	// shape until the transition manager initializes the durable field instead of
	// allowing a concurrent spec change to select a new manager prematurely.
	if cluster != nil && cluster.Status.Initialized {
		if cluster.Status.BlueGreen != nil {
			return openbaov1alpha1.UpdateStrategyBlueGreen
		}
		return openbaov1alpha1.UpdateStrategyRollingUpdate
	}
	return DesiredStrategy(cluster)
}

// StableVoterRevision returns the recorded Blue revision across strategy changes.
// It returns an empty string for the original StatefulSet or absent BlueGreen status.
func StableVoterRevision(cluster *openbaov1alpha1.OpenBaoCluster) string {
	if cluster == nil || cluster.Status.BlueGreen == nil {
		return ""
	}
	return strings.TrimSpace(cluster.Status.BlueGreen.BlueRevision)
}

// StableVoterStatefulSetName keeps the recorded voter name across strategy changes.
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
