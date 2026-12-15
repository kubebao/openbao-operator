package networking

import (
	appsv1 "k8s.io/api/apps/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func applyActiveServiceSelector(cluster *openbaov1alpha1.OpenBaoCluster, selector map[string]string) {
	voters := portworkload.ResolveVoterTopology(cluster)
	if !voters.BlueGreen {
		return
	}
	if voters.ActiveRevision != "" {
		selector[constants.LabelOpenBaoRevision] = voters.ActiveRevision
	} else if voters.ControllerRevision != "" {
		selector[appsv1.ControllerRevisionHashLabelKey] = voters.ControllerRevision
	}
}
