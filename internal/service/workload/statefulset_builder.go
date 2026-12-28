package workload

import (
	"cmp"
	"fmt"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/security"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// buildStatefulSetForSpec is shared by publication and audit storage preflight.
func buildStatefulSetForSpec(
	cluster *openbaov1alpha1.OpenBaoCluster, configContent string, initialized bool, spec StatefulSetSpec, platform string,
) (*appsv1.StatefulSet, error) {
	spec.Pool = cmp.Or(spec.Pool, constants.LabelValueOpenBaoWorkloadPoolVoter)
	// Preserve the diagnostic order for invalid bootstrap requests, storage,
	// helper images and audit mounts.
	boot, err := resolveBootstrap(cluster, initialized, spec.DisableSelfInit)
	if err != nil {
		return nil, err
	}
	claim, err := resolveDataClaim(cluster, spec.Pool)
	if err != nil {
		return nil, err
	}
	inputs, err := resolvePodInputs(cluster, spec, platform, configContent, boot)
	if err != nil {
		return nil, err
	}
	topology := resolveTopology(cluster, spec, initialized, inputs.runtime.image)
	template, err := renderPodTemplate(inputs)
	if err != nil {
		return nil, err
	}
	return renderStatefulSet(topology, template, claim), nil
}

type statefulSetTopology struct {
	metadata metav1.ObjectMeta
	selector map[string]string
	service  string
	replicas int32
	strategy appsv1.StatefulSetUpdateStrategyType
}

func resolveTopology(
	cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec, initialized bool, image string,
) statefulSetTopology {
	// Keep generation and handoff markers off the Pod template. Metadata-only
	// changes must not create a new Pod revision.
	generation := strconv.FormatInt(cluster.Generation, 10)
	annotations := map[string]string{
		constants.AnnotationClusterGeneration: generation,
		constants.AnnotationResolvedMainImage: image,
	}
	if cluster.Spec.Maintenance != nil && cluster.Spec.Maintenance.Enabled {
		annotations[constants.AnnotationMaintenance] = maintenanceAnnotationEnabledValue
	}
	// Readers always use RollingUpdate. The upgrade manager owns voter partitions.
	strategy := appsv1.RollingUpdateStatefulSetStrategyType
	if spec.Pool != constants.LabelValueOpenBaoWorkloadPoolReadReplica &&
		portworkload.EffectiveStrategy(cluster) == openbaov1alpha1.UpdateStrategyBlueGreen {
		strategy = appsv1.OnDeleteStatefulSetStrategyType
	}
	if spec.Pool == constants.LabelValueOpenBaoWorkloadPoolVoter {
		annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
		if strategy == appsv1.OnDeleteStatefulSetStrategyType &&
			portworkload.DesiredStrategy(cluster) == openbaov1alpha1.UpdateStrategyRollingUpdate {
			annotations[constants.AnnotationVoterHandoffGeneration] = generation
		}
	}
	labels := resourceidentity.Labels(cluster)
	security.AddManagedWorkloadSecurityLabels(labels, cluster)
	return statefulSetTopology{
		metadata: metav1.ObjectMeta{
			Name:        statefulSetNameForSpec(cluster, spec),
			Namespace:   cluster.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		selector: resourceidentity.PodSelectorLabelsForPoolWithRevision(cluster, spec.Pool, spec.Revision),
		service:  resourceidentity.HeadlessServiceName(cluster),
		replicas: desiredStatefulSetReplicas(cluster.Spec.Replicas, initialized, spec),
		strategy: strategy,
	}
}

func desiredStatefulSetReplicas(voters int32, initialized bool, spec StatefulSetSpec) int32 {
	reader := spec.Pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica
	switch {
	case !initialized && reader:
		return 0
	case !initialized:
		return 1
	case reader || spec.Replicas > 0:
		return spec.Replicas
	default:
		return voters
	}
}

func resolveDataClaim(cluster *openbaov1alpha1.OpenBaoCluster, pool string) (corev1.PersistentVolumeClaim, error) {
	var override openbaov1alpha1.ReadReplicaStorageConfig
	if readers := cluster.Spec.ReadReplicas; pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica &&
		readers != nil && readers.Storage != nil {
		override = *readers.Storage
	}
	base := cluster.Spec.Storage
	var size resource.Quantity
	if override.Size != nil {
		size = override.Size.DeepCopy()
	} else {
		parsed, err := resource.ParseQuantity(base.Size)
		if err != nil {
			return corev1.PersistentVolumeClaim{}, fmt.Errorf("invalid storage size %q: %w", base.Size, err)
		}
		size = parsed
	}
	claim := corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: dataVolumeName, Labels: resourceidentity.Labels(cluster)},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: size},
			},
		},
	}
	class := cmp.Or(ptr.Deref(override.StorageClassName, ""), ptr.Deref(base.StorageClassName, ""))
	if class != "" {
		claim.Spec.StorageClassName = &class
	}
	if err := resourceownership.SetOwnerUIDAnnotation(&claim, cluster); err != nil {
		return corev1.PersistentVolumeClaim{}, err
	}
	return claim, nil
}

func renderStatefulSet(
	topology statefulSetTopology, template corev1.PodTemplateSpec, claim corev1.PersistentVolumeClaim,
) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: topology.metadata,
		Spec: appsv1.StatefulSetSpec{
			ServiceName:          topology.service,
			Replicas:             ptr.To(topology.replicas),
			Selector:             &metav1.LabelSelector{MatchLabels: topology.selector},
			UpdateStrategy:       appsv1.StatefulSetUpdateStrategy{Type: topology.strategy},
			Template:             template,
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{claim},
			// Scale-down removes the Raft peer first. A later scale-up must
			// never reuse that ordinal's data with stale Raft membership.
			PersistentVolumeClaimRetentionPolicy: &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
				WhenDeleted: appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
				WhenScaled:  appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
			},
		},
	}
}
