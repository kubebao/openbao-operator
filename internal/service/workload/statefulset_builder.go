package workload

import (
	"path"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/security"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/port/initmanager"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const (
	statefulSetPlacementPreferredWeight = 100
	statefulSetTopologyKeyHostname      = "kubernetes.io/hostname"
	statefulSetTopologyKeyZone          = "topology.kubernetes.io/zone"
)

// buildStatefulSetForSpec constructs a StatefulSet for the given OpenBaoCluster.
// verifiedImageDigest is the verified image digest to use (if provided, overrides cluster.Spec.Image).
// verifiedInitContainerDigest is the resolved init container image to use.
// When operator image verification is enabled, this should be a digest.
// spec identifies the target workload pool and rollout shape.
func buildStatefulSetForSpec(cluster *openbaov1alpha1.OpenBaoCluster, configContent string, initialized bool, spec StatefulSetSpec, platform string) (*appsv1.StatefulSet, error) {
	var secretInputs []initmanager.SecretInput
	if !initialized && !cluster.Status.Initialized && !cluster.Status.SelfInitialized &&
		!spec.DisableSelfInit && cluster.Spec.SelfInit != nil && cluster.Spec.SelfInit.Enabled {
		var err error
		secretInputs, err = initmanager.SecretInputs(cluster.Spec.SelfInit.Requests)
		if err != nil {
			return nil, err
		}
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

	settings := resolvePodSettings(cluster, spec, platform)
	settings.annotations[configHashAnnotation] = computeConfigHash(configContent)

	probes := buildStatefulSetProbeExecActions(cluster)
	renderedConfigDir := path.Dir(openBaoRenderedConfig)
	seal := resolveSealWiring(cluster, spec.staticUnsealSecret)
	volumes := buildStatefulSetVolumes(cluster, spec, seal)

	initContainers, err := buildInitContainers(cluster, spec.InitContainerImage, spec.DisableSelfInit)
	if err != nil {
		return nil, err
	}

	var enableServiceLinks *bool
	if cluster.Annotations[constants.AnnotationRestoreOrigin] != "" {
		enableServiceLinks = ptr.To(false)
	}

	statefulSetName := statefulSetNameForSpec(cluster, spec)
	// Stamp only StatefulSet metadata, so a source generation change alone does
	// not roll Pods. SSA publishes these markers atomically with the rendered template.
	statefulSetAnnotations := map[string]string{
		constants.AnnotationClusterGeneration: strconv.FormatInt(cluster.Generation, 10),
		constants.AnnotationResolvedMainImage: getContainerImage(cluster, spec.Image),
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
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      settings.labels,
					Annotations: settings.annotations,
				},
				Spec: corev1.PodSpec{
					EnableServiceLinks: enableServiceLinks,
					// RESTORE ISOLATION: Always false (safe default)
					// The wrapper binary runs as PID 1 in the OpenBao container and manages
					// the OpenBao process directly, eliminating the need for ShareProcessNamespace
					// and the tls-reloader sidecar. This restores container isolation.
					ShareProcessNamespace: ptr.To(false),
					// Use soft spread defaults so production clusters distribute Raft members
					// across nodes/zones without making small dev clusters unschedulable.
					Affinity: settings.affinity,
					// SECURITY: Explicitly disable automount for all containers, then mount
					// ServiceAccount token only where needed (OpenBao container for Kubernetes Auth)
					AutomountServiceAccountToken: ptr.To(false),
					ServiceAccountName:           resourceidentity.ServiceAccountName(cluster),
					NodeSelector:                 settings.nodeSelector,
					SecurityContext:              settings.securityContext,
					InitContainers:               initContainers,
					Tolerations:                  settings.tolerations,
					Containers:                   buildContainers(cluster, spec, renderedConfigDir, probes, settings.resources, seal),
					ImagePullSecrets:             cluster.Spec.ImagePullSecrets,
					TopologySpreadConstraints:    settings.spread,
					Volumes:                      volumes,
				},
			},
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
				pvc,
			},
		},
	}

	addSelfInitSecretInputs(&statefulSet.Spec.Template.Spec, secretInputs)
	security.AddManagedWorkloadSecurityLabels(statefulSet.Labels, cluster)

	if err := validateAuditFileStoragePodMounts(&statefulSet.Spec.Template.Spec); err != nil {
		return nil, err
	}
	return statefulSet, nil
}

func buildStatefulSetPVCRetentionPolicy() *appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy {
	return &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
		WhenDeleted: appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
		WhenScaled:  appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
	}
}
