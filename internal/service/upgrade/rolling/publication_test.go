package rolling

import (
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func setStartPublication(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) {
	if cluster.UID == "" {
		cluster.UID = "cluster"
	}
	cluster.Generation = 1
	sts.UID = "voters"
	sts.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster"))}
	sts.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
	sts.Annotations[constants.AnnotationClusterGeneration] = "1"
	sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
	sts.Annotations[constants.AnnotationVoterRolloutTemplate] = strings.Repeat("a", 64)
	sts.Annotations[constants.AnnotationResolvedMainImage] = "target"
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: "target"}}
	sts.Spec.ServiceName = cluster.Name
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	sts.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: sts.Generation, CurrentRevision: oldRaftRevision, UpdateRevision: updatedRaftRevision,
		CurrentReplicas: *sts.Spec.Replicas, Replicas: *sts.Spec.Replicas, ReadyReplicas: *sts.Spec.Replicas,
	}
}
