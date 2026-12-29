package statusops

import (
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

type clusterState = StatusState

func observedVoters(published, ready int32) workload.ServingVoters {
	return workload.ServingVoters{StatefulSet: &appsv1.StatefulSet{}, PublishedReplicas: published, ReadyReplicas: &ready}
}

func newOpenBaoClusterStatusTestObject() *openbaov1alpha1.OpenBaoCluster {
	return &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "example",
			Namespace:       "default",
			Generation:      2,
			ResourceVersion: "1",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 1,
			Profile:  openbaov1alpha1.ProfileHardened,
			TLS: openbaov1alpha1.TLSConfig{
				Enabled: true,
			},
			SelfInit: &openbaov1alpha1.SelfInitConfig{
				Enabled: true,
			},
		},
	}
}
