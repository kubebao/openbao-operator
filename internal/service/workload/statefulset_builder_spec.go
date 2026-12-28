package workload

import (
	"cmp"
	"fmt"
	"maps"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func desiredStatefulSetReplicas(cluster *openbaov1alpha1.OpenBaoCluster, initialized bool, spec StatefulSetSpec) int32 {
	if spec.Replicas > 0 || spec.Pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica {
		if !initialized {
			if spec.Pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica {
				return 0
			}
			return 1
		}
		return spec.Replicas
	}

	replicas := cluster.Spec.Replicas
	if !initialized {
		replicas = 1
	}
	return replicas
}

func buildStatefulSetUpdateStrategy(cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec) appsv1.StatefulSetUpdateStrategy {
	if spec.Pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica {
		return appsv1.StatefulSetUpdateStrategy{
			Type: appsv1.RollingUpdateStatefulSetStrategyType,
		}
	}
	// For blue/green deployments, use OnDelete update strategy to preventing
	// automatic rolling updates. The BlueGreenManager controls when pods are created/updated.
	// For standard rolling upgrades, use RollingUpdate (the Kubernetes default behavior).
	//
	// Important: The rolling upgrade manager controls the RollingUpdate.Partition field to
	// orchestrate upgrades. The workload manager strips updateStrategy from StatefulSet
	// SSA patches for non-BlueGreen clusters to avoid clearing/overriding that partition value.
	if portworkload.EffectiveStrategy(cluster) == openbaov1alpha1.UpdateStrategyBlueGreen {
		return appsv1.StatefulSetUpdateStrategy{
			Type: appsv1.OnDeleteStatefulSetStrategyType,
		}
	}
	return appsv1.StatefulSetUpdateStrategy{
		Type: appsv1.RollingUpdateStatefulSetStrategyType,
	}
}

func buildStatefulSetPVC(cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec) (corev1.PersistentVolumeClaim, error) {
	var size resource.Quantity
	switch {
	case spec.Pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica &&
		cluster.Spec.ReadReplicas != nil &&
		cluster.Spec.ReadReplicas.Storage != nil &&
		cluster.Spec.ReadReplicas.Storage.Size != nil:
		size = cluster.Spec.ReadReplicas.Storage.Size.DeepCopy()
	default:
		parsedSize, err := resource.ParseQuantity(cluster.Spec.Storage.Size)
		if err != nil {
			return corev1.PersistentVolumeClaim{}, fmt.Errorf("invalid storage size %q: %w", cluster.Spec.Storage.Size, err)
		}
		size = parsedSize
	}

	pvc := corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:   dataVolumeName,
			Labels: resourceidentity.Labels(cluster),
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{
				corev1.ReadWriteOnce,
			},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: size,
				},
			},
		},
	}

	var storageClassName *string
	switch {
	case spec.Pool == constants.LabelValueOpenBaoWorkloadPoolReadReplica &&
		cluster.Spec.ReadReplicas != nil &&
		cluster.Spec.ReadReplicas.Storage != nil &&
		cluster.Spec.ReadReplicas.Storage.StorageClassName != nil &&
		*cluster.Spec.ReadReplicas.Storage.StorageClassName != "":
		className := *cluster.Spec.ReadReplicas.Storage.StorageClassName
		storageClassName = &className
	case cluster.Spec.Storage.StorageClassName != nil && *cluster.Spec.Storage.StorageClassName != "":
		className := *cluster.Spec.Storage.StorageClassName
		storageClassName = &className
	}

	if storageClassName != nil {
		className := *storageClassName
		pvc.Spec.StorageClassName = &className
	}
	if err := resourceownership.SetOwnerUIDAnnotation(&pvc, cluster); err != nil {
		return corev1.PersistentVolumeClaim{}, err
	}

	return pvc, nil
}

// podSettings contains the effective Pod customization for one pool.
type podSettings struct {
	labels          map[string]string
	annotations     map[string]string
	resources       corev1.ResourceRequirements
	securityContext *corev1.PodSecurityContext
	nodeSelector    map[string]string
	affinity        *corev1.Affinity
	tolerations     []corev1.Toleration
	spread          []corev1.TopologySpreadConstraint
}

func resolvePodSettings(
	cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec, platform string,
) podSettings {
	c := &cluster.Spec
	var reader openbaov1alpha1.ReadReplicaTemplateConfig
	var resources *corev1.ResourceRequirements
	switch spec.Pool {
	case constants.LabelValueOpenBaoWorkloadPoolVoter:
		resources = c.Resources
	case constants.LabelValueOpenBaoWorkloadPoolReadReplica:
		// Readers only get the resources specified on their own template.
		if c.ReadReplicas != nil && c.ReadReplicas.Template != nil {
			reader = *c.ReadReplicas.Template
			resources = reader.Resources
		}
	}

	labels := resourceidentity.PodSelectorLabelsForPoolWithRevision(cluster, spec.Pool, spec.Revision)
	labels[constants.LabelOpenBaoComponent] = constants.ComponentOpenBaoCluster
	appArmor := c.WorkloadHardening != nil && c.WorkloadHardening.AppArmorEnabled
	settings := podSettings{
		labels:          labels,
		annotations:     make(map[string]string),
		securityContext: resolvePodSecurity(c.SecurityContext, platform, appArmor),
	}
	if resources != nil {
		resources.DeepCopyInto(&settings.resources)
	}
	settings.mergeMetadata(c.PodMetadata)
	settings.mergeMetadata(reader.Metadata)
	delete(settings.annotations, constants.AnnotationBootstrapCreationID)

	// A restore revision owned by an earlier release must survive the next apply.
	if restore := cluster.Status.Restore; restore != nil && strings.TrimSpace(restore.UID) != "" {
		settings.annotations[constants.AnnotationRestoreRevision] = strings.TrimSpace(restore.UID)
	}
	if restart := effectiveRestartAt(cluster, spec); restart != "" {
		settings.annotations[constants.AnnotationRestartAt] = restart
	}

	// Spread all revisions of the same pool together. User labels never narrow placement.
	placement := resourceidentity.PodSelectorLabelsForPool(cluster, spec.Pool)
	placement[constants.LabelOpenBaoComponent] = constants.ComponentOpenBaoCluster
	settings.resolvePlacement(placement, reader.Scheduling)
	return settings
}

// Shared labels win collisions. Reader annotations override shared annotations.
func (s *podSettings) mergeMetadata(metadata *openbaov1alpha1.PodMetadataConfig) {
	if metadata == nil {
		return
	}
	for key, value := range metadata.Labels {
		if _, exists := s.labels[key]; !exists && !isReservedOpenBaoPodLabel(key) {
			s.labels[key] = value
		}
	}
	maps.Copy(s.annotations, metadata.Annotations)
}

func (s *podSettings) resolvePlacement(
	labels map[string]string, override *openbaov1alpha1.ReadReplicaSchedulingConfig,
) {
	if override != nil {
		scheduling := override.DeepCopy()
		s.affinity = scheduling.Affinity
		if len(scheduling.NodeSelector) > 0 {
			s.nodeSelector = scheduling.NodeSelector
		}
		if len(scheduling.Tolerations) > 0 {
			s.tolerations = scheduling.Tolerations
		}
		if len(scheduling.TopologySpreadConstraints) > 0 {
			s.spread = scheduling.TopologySpreadConstraints
		}
	}
	// Prefer distinct hosts and zones without requiring them in small clusters.
	if s.affinity == nil {
		s.affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
				Weight: statefulSetPlacementPreferredWeight,
				PodAffinityTerm: corev1.PodAffinityTerm{
					LabelSelector: &metav1.LabelSelector{MatchLabels: labels},
					TopologyKey:   statefulSetTopologyKeyHostname,
				},
			}},
		}}
	}
	// An empty list disables spreading. An omitted list uses the defaults.
	if override == nil || override.TopologySpreadConstraints == nil {
		for _, key := range []string{statefulSetTopologyKeyHostname, statefulSetTopologyKeyZone} {
			s.spread = append(s.spread, corev1.TopologySpreadConstraint{
				MaxSkew: 1, TopologyKey: key, WhenUnsatisfiable: corev1.ScheduleAnyway,
				LabelSelector: &metav1.LabelSelector{MatchLabels: maps.Clone(labels)},
			})
		}
	}
}

func resolvePodSecurity(
	override *corev1.PodSecurityContext, platform string, appArmor bool,
) *corev1.PodSecurityContext {
	// Copy only the supported fields. Workload hardening controls AppArmor.
	sc := &corev1.PodSecurityContext{
		RunAsNonRoot:   ptr.To(true),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	// OpenShift assigns these IDs through Security Context Constraints.
	if platform != constants.PlatformOpenShift {
		sc.RunAsUser = ptr.To(openBaoUserID)
		sc.RunAsGroup = ptr.To(openBaoGroupID)
		sc.FSGroup = ptr.To(openBaoGroupID)
	}
	if override != nil {
		o := override.DeepCopy()
		sc.RunAsUser = cmp.Or(o.RunAsUser, sc.RunAsUser)
		sc.RunAsGroup = cmp.Or(o.RunAsGroup, sc.RunAsGroup)
		sc.FSGroup = cmp.Or(o.FSGroup, sc.FSGroup)
		sc.RunAsNonRoot = cmp.Or(o.RunAsNonRoot, sc.RunAsNonRoot)
		sc.SeccompProfile = cmp.Or(o.SeccompProfile, sc.SeccompProfile)
		sc.FSGroupChangePolicy = o.FSGroupChangePolicy
		sc.SupplementalGroups = o.SupplementalGroups
		sc.Sysctls = o.Sysctls
		sc.WindowsOptions = o.WindowsOptions
	}
	if appArmor {
		sc.AppArmorProfile = &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeRuntimeDefault}
	}
	return sc
}

func isReservedOpenBaoPodLabel(key string) bool {
	switch key {
	case portopenbao.LabelActive,
		portopenbao.LabelInitialized,
		portopenbao.LabelSealed,
		portopenbao.LabelVersion,
		"openbao-perf-standby":
		return true
	default:
		return false
	}
}

func effectiveRestartAt(cluster *openbaov1alpha1.OpenBaoCluster, spec StatefulSetSpec) string {
	if spec.RestartAt != nil {
		return strings.TrimSpace(*spec.RestartAt)
	}

	if cluster.Spec.Runtime == nil {
		return ""
	}
	return strings.TrimSpace(cluster.Spec.Runtime.RestartAt)
}
