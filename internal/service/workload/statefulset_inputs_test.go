package workload

import (
	"testing"

	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func TestReaderPodOverrides(t *testing.T) {
	cluster := newMinimalCluster("bao", "tenant")
	cluster.Spec.PodMetadata = &openbaov1alpha1.PodMetadataConfig{
		Labels:      map[string]string{"owner": "shared"},
		Annotations: map[string]string{"owner": "shared"},
	}
	cluster.Spec.Runtime = &openbaov1alpha1.RuntimeConfig{RestartAt: testRuntimeRestartAt}
	cluster.Spec.Storage.StorageClassName = ptr.To("default-storage")
	cluster.Status.Restore = &openbaov1alpha1.ClusterRestoreStatus{UID: " restore-id "}
	cluster.Spec.ReadReplicas = &openbaov1alpha1.ReadReplicaConfig{
		Template: &openbaov1alpha1.ReadReplicaTemplateConfig{
			Metadata: &openbaov1alpha1.PodMetadataConfig{
				Labels: map[string]string{
					"owner":                        "reader",
					"openbao-active":               "true",
					constants.LabelOpenBaoRevision: "other",
				},
				Annotations: map[string]string{
					"owner":                                 "reader",
					constants.AnnotationBootstrapCreationID: "other",
					constants.AnnotationRestoreRevision:     "other",
				},
			},
			Scheduling: &openbaov1alpha1.ReadReplicaSchedulingConfig{
				Affinity:                  &corev1.Affinity{},
				TopologySpreadConstraints: []corev1.TopologySpreadConstraint{},
			},
		},
		Storage: &openbaov1alpha1.ReadReplicaStorageConfig{StorageClassName: ptr.To("")},
	}
	spec := StatefulSetSpec{
		Pool:     constants.LabelValueOpenBaoWorkloadPoolReadReplica,
		Revision: "green", Replicas: 2, RestartAt: ptr.To(" "),
	}
	before := cluster.DeepCopy()
	reader, err := buildStatefulSetForSpec(cluster, "config", true, spec, constants.PlatformKubernetes)
	require.NoError(t, err)
	pod := reader.Spec.Template
	// Shared labels take precedence. Annotations allow a per-reader override.
	require.Equal(t, "shared", pod.Labels["owner"])
	require.Equal(t, "reader", pod.Annotations["owner"])
	require.NotContains(t, pod.Labels, "openbao-active")
	require.Equal(t, "green", pod.Labels[constants.LabelOpenBaoRevision])
	require.NotContains(t, reader.Spec.Selector.MatchLabels, "owner")
	require.NotContains(t, pod.Annotations, constants.AnnotationBootstrapCreationID)
	require.NotContains(t, pod.Annotations, constants.AnnotationRestartAt)
	require.Equal(t, "restore-id", pod.Annotations[constants.AnnotationRestoreRevision])
	// Empty scheduling overrides switch off the soft placement defaults.
	require.Equal(t, &corev1.Affinity{}, pod.Spec.Affinity)
	require.Nil(t, pod.Spec.TopologySpreadConstraints)
	pvc := reader.Spec.VolumeClaimTemplates[0].Spec
	require.Equal(t, "10Gi", pvc.Resources.Requests.Storage().String())
	require.Equal(t, cluster.Spec.Storage.StorageClassName, pvc.StorageClassName)

	voter, err := buildStatefulSetForSpec(cluster, "config", true, StatefulSetSpec{}, constants.PlatformKubernetes)
	require.NoError(t, err)
	require.Equal(t, "shared", voter.Spec.Template.Annotations["owner"])
	require.Equal(t, testRuntimeRestartAt, voter.Spec.Template.Annotations[constants.AnnotationRestartAt])
	require.NotNil(t, voter.Spec.Template.Spec.Affinity.PodAntiAffinity)
	require.Len(t, voter.Spec.Template.Spec.TopologySpreadConstraints, 2)
	require.Equal(t, before, cluster)
}

func TestWorkloadInputValidationOrder(t *testing.T) {
	t.Setenv(constants.EnvOperatorVersion, "")
	t.Setenv(constants.EnvOperatorInitImage, "")
	cluster := newMinimalCluster("bao", "tenant")
	cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{Enabled: true, Requests: []openbaov1alpha1.SelfInitRequest{{
		Name: "invalid", Path: "sys/auth/example",
		DataFrom: map[string]openbaov1alpha1.SelfInitDataSource{"key": {}},
	}}}
	cluster.Spec.Storage.Size = "invalid"
	cluster.Spec.InitContainer = nil
	spec := StatefulSetSpec{InitContainerImage: "example.org/init@sha256:verified"}
	_, err := buildStatefulSetForSpec(cluster, "config", false, spec, "")
	require.ErrorContains(t, err, "dataFrom is only supported for raw request paths")

	// Completed bootstrap skips input validation, even before the caller observes initialization.
	cluster.Status.SelfInitialized = true
	_, err = buildStatefulSetForSpec(cluster, "config", false, spec, "")
	require.ErrorContains(t, err, "invalid storage size")

	// A resolved digest does not bypass validation of the configured helper image.
	cluster.Spec.Storage.Size = "10Gi"
	_, err = buildStatefulSetForSpec(cluster, "config", false, spec, "")
	require.ErrorContains(t, err, "failed to get init container image")
	reason, ok := operatorerrors.Reason(err)
	require.True(t, ok)
	require.Equal(t, constants.ReasonHelperImageConfigurationInvalid, reason)

	t.Setenv(constants.EnvOperatorVersion, "test")
	sts, err := buildStatefulSetForSpec(cluster, "config", false, spec, "")
	require.NoError(t, err)
	pod := sts.Spec.Template.Spec
	require.Equal(t, spec.InitContainerImage, pod.InitContainers[0].Image)
	require.Contains(t, pod.InitContainers[0].Args, "--self-init")
	require.True(t, hasVolume(pod.Volumes, configInitVolumeName))
	require.False(t, hasVolume(pod.Volumes, selfInitInputsVolumeName))
}

func TestRenderPodTemplateUsesResolvedInputs(t *testing.T) {
	t.Setenv(constants.EnvOpenBaoImageRepo, "mirror.example.org/bao")
	t.Setenv(constants.EnvOperatorInitImage, "mirror.example.org/init:v1")
	cluster := newMinimalCluster("bao", "tenant")
	cluster.Spec.Image = ""
	cluster.Spec.InitContainer = nil
	cluster.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "pull"}}
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, staticUnsealSecret: "saved-key"}
	in, err := resolvePodInputs(cluster, spec, constants.PlatformKubernetes, "config", bootstrapInputs{})
	require.NoError(t, err)

	// A later edit to the source object or operator defaults cannot change a resolved Pod.
	cluster.Spec.ImagePullSecrets[0].Name = "edited"
	t.Setenv(constants.EnvOpenBaoImageRepo, "changed.example.org/bao")
	t.Setenv(constants.EnvOperatorInitImage, "changed.example.org/init:v2")
	pod, err := renderPodTemplate(in)
	require.NoError(t, err)
	require.Equal(t, "mirror.example.org/bao:"+cluster.Spec.Version, pod.Spec.Containers[0].Image)
	require.Equal(t, "mirror.example.org/init:v1", pod.Spec.InitContainers[0].Image)
	require.Equal(t, "pull", pod.Spec.ImagePullSecrets[0].Name)
	require.Equal(t, computeConfigHash("config"), pod.Annotations[configHashAnnotation])
	unseal, found := portworkload.FindVolume(pod.Spec.Volumes, unsealVolumeName)
	require.True(t, found)
	require.Equal(t, "saved-key", unseal.Secret.SecretName)

	// Publishing one candidate must leave every subsequent render independent.
	want := pod.DeepCopy()
	pod.Annotations[constants.AnnotationBootstrapCreationID] = "created"
	pod.Spec.ImagePullSecrets[0].Name = "retained-pull"
	*pod.Spec.SecurityContext.RunAsNonRoot = false
	unseal.Secret.SecretName = "retained-unseal"
	next, err := renderPodTemplate(in)
	require.NoError(t, err)
	require.Equal(t, *want, next)
}

func TestRenderPodTemplateIsolatesReaderOverrides(t *testing.T) {
	cluster := newMinimalCluster("bao", "tenant")
	cluster.Spec.Unseal = &openbaov1alpha1.UnsealConfig{
		Type:                 portopenbao.SealTypeAWSKMS,
		CredentialsSecretRef: &corev1.LocalObjectReference{Name: "kms"},
	}
	cluster.Spec.ReadReplicas = &openbaov1alpha1.ReadReplicaConfig{
		Template: &openbaov1alpha1.ReadReplicaTemplateConfig{
			Resources: &corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}},
			Scheduling: &openbaov1alpha1.ReadReplicaSchedulingConfig{
				NodeSelector: map[string]string{"pool": "readers"},
			},
		},
	}
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolReadReplica}
	in, err := resolvePodInputs(cluster, spec, constants.PlatformKubernetes, "config", bootstrapInputs{})
	require.NoError(t, err)
	pod, err := renderPodTemplate(in)
	require.NoError(t, err)
	want := pod.DeepCopy()
	pod.Spec.NodeSelector["pool"] = "other-nodes"
	bao := &pod.Spec.Containers[0]
	require.Contains(t, bao.Resources.Limits, corev1.ResourceCPU)
	delete(bao.Resources.Limits, corev1.ResourceCPU)
	key := findEnvVar(bao.Env, envAWSAccessKeyID)
	require.NotNil(t, key)
	key.ValueFrom.SecretKeyRef.Name = "rotated-kms"

	next, err := renderPodTemplate(in)
	require.NoError(t, err)
	require.Equal(t, *want, next)
}

func TestStatefulSetChangesStayOutsidePodTemplate(t *testing.T) {
	cluster := newMinimalCluster("bao", "tenant")
	cluster.Generation = 1
	spec := StatefulSetSpec{Image: "mirror.example.org/bao:verified"}
	initial, err := buildStatefulSetForSpec(cluster, "config", true, spec, constants.PlatformKubernetes)
	require.NoError(t, err)
	require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, initial.Spec.UpdateStrategy.Type)
	require.Equal(t, spec.Image, initial.Spec.Template.Spec.Containers[0].Image)
	require.Equal(t, spec.Image, initial.Annotations[constants.AnnotationResolvedMainImage])

	// Workload generation, scale, claim size and maintenance belong to the StatefulSet.
	cluster.Generation++
	cluster.Spec.Replicas = 5
	cluster.Spec.Storage.Size = "20Gi"
	cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: true}
	cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
	updated, err := buildStatefulSetForSpec(cluster, "config", true, spec, constants.PlatformKubernetes)
	require.NoError(t, err)
	require.Equal(t, initial.Spec.Template, updated.Spec.Template)
	require.Equal(t, "2", updated.Annotations[constants.AnnotationClusterGeneration])
	require.NotContains(t, updated.Annotations, constants.AnnotationVoterHandoffGeneration)
	require.Equal(t, maintenanceAnnotationEnabledValue, updated.Annotations[constants.AnnotationMaintenance])
	require.Equal(t, cluster.Spec.Replicas, *updated.Spec.Replicas)
	require.Equal(t, "20Gi", updated.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests.Storage().String())
	require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, updated.Spec.UpdateStrategy.Type)

	spec.Pool = constants.LabelValueOpenBaoWorkloadPoolReadReplica
	reader, err := buildStatefulSetForSpec(cluster, "config", true, spec, constants.PlatformKubernetes)
	require.NoError(t, err)
	require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, reader.Spec.UpdateStrategy.Type)
	require.NotContains(t, reader.Annotations, constants.AnnotationVoterHandoffGeneration)
	require.NotContains(t, reader.Annotations, constants.AnnotationVoterTemplateVersion)
}
