package workload

import (
	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
)

func pendingVersionUpgrade(cluster *openbaov1alpha1.OpenBaoCluster) bool {
	return cluster.Status.Initialized && cluster.Status.Upgrade == nil &&
		cluster.Status.CurrentVersion != "" && !semver.SameVersion(cluster.Status.CurrentVersion, cluster.Spec.Version)
}
