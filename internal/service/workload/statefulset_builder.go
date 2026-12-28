package workload

import (
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/security"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const (
	statefulSetPlacementPreferredWeight = 100
	statefulSetTopologyKeyHostname      = "kubernetes.io/hostname"
	statefulSetTopologyKeyZone          = "topology.kubernetes.io/zone"
)

// buildStatefulSetForSpec is shared by publication and audit storage preflight.
func buildStatefulSetForSpec(
	cluster *openbaov1alpha1.OpenBaoCluster, configContent string, initialized bool, spec StatefulSetSpec, platform string,
) (*appsv1.StatefulSet, error) {
	boot, err := resolveBootstrap(cluster, initialized, spec.DisableSelfInit)
	if err != nil {
		return nil, err
	}
	if spec.Pool == "" {
		spec.Pool = constants.LabelValueOpenBaoWorkloadPoolVoter
	}

	labels := resourceidentity.PodSelectorLabelsForPoolWithRevision(cluster, spec.Pool, spec.Revision)

	replicas := desiredStatefulSetReplicas(cluster, initialized, spec)

	pvc, err := buildStatefulSetPVC(cluster, spec)
	if err != nil {
		return nil, err
	}

	inputs, err := resolvePodInputs(cluster, spec, platform, configContent, boot)
	if err != nil {
		return nil, err
	}
	template, err := renderPodTemplate(inputs)
	if err != nil {
		return nil, err
	}

	statefulSetName := statefulSetNameForSpec(cluster, spec)
	// Stamp only StatefulSet metadata, so a source generation change alone does
	// not roll Pods. SSA publishes these markers atomically with the rendered template.
	statefulSetAnnotations := map[string]string{
		constants.AnnotationClusterGeneration: strconv.FormatInt(cluster.Generation, 10),
		constants.AnnotationResolvedMainImage: inputs.runtime.image,
	}
	if spec.Pool == constants.LabelValueOpenBaoWorkloadPoolVoter {
		statefulSetAnnotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
		if portworkload.EffectiveStrategy(cluster) == openbaov1alpha1.UpdateStrategyBlueGreen &&
			portworkload.DesiredStrategy(cluster) == openbaov1alpha1.UpdateStrategyRollingUpdate {
			statefulSetAnnotations[constants.AnnotationVoterHandoffGeneration] = statefulSetAnnotations[constants.AnnotationClusterGeneration]
		}
	}
	if cluster.Spec.Maintenance != nil && cluster.Spec.Maintenance.Enabled {
		statefulSetAnnotations[constants.AnnotationMaintenance] = maintenanceAnnotationEnabledValue
	}

	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        statefulSetName,
			Namespace:   cluster.Namespace,
			Labels:      resourceidentity.Labels(cluster),
			Annotations: statefulSetAnnotations,
		},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: resourceidentity.HeadlessServiceName(cluster),
			Replicas:    int32Ptr(replicas),
			// Scale-down removes the departing Raft peer before shrinking the StatefulSet.
			// Reusing that ordinal's old data directory on a later scale-up resurrects
			// stale Raft membership, so scaled-down PVCs must be deleted.
			PersistentVolumeClaimRetentionPolicy: buildStatefulSetPVCRetentionPolicy(),
			Selector: &metav1.LabelSelector{
				MatchLabels: labels,
			},
			UpdateStrategy: buildStatefulSetUpdateStrategy(cluster, spec),
			Template:       template,
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
				pvc,
			},
		},
	}

	security.AddManagedWorkloadSecurityLabels(statefulSet.Labels, cluster)
	return statefulSet, nil
}

func buildStatefulSetPVCRetentionPolicy() *appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy {
	return &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
		WhenDeleted: appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
		WhenScaled:  appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
	}
}
