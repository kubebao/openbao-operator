//go:build integration

package integration

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestVAP_ManagedStatefulSetScaleUsesParent(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	namespace := newTestNamespace(t)
	cluster := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: namespace}}
	controller := newPrivilegedImpersonatedClient(t, controllerUsername)
	const scaler = "statefulset-scaler"
	const deniedMessage = "Direct scaling of OpenBao-managed StatefulSets is prohibited"

	voters := newManagedScalePolicyStatefulSet(namespace, "voters", resourceidentity.VoterPodSelectorLabels(cluster))
	readerSelector := resourceidentity.ReadReplicaPodSelectorLabels(cluster)
	readReplicas := newManagedScalePolicyStatefulSet(namespace, "readers", readerSelector)
	revisionSelector := resourceidentity.VoterPodSelectorLabelsWithRevision(cluster, "blue")
	revision := newManagedScalePolicyStatefulSet(namespace, "revision", revisionSelector)
	for _, set := range []*appsv1.StatefulSet{voters, readReplicas, revision} {
		set.Labels = resourceidentity.Labels(cluster)
		set.Annotations = map[string]string{constants.AnnotationMaintenance: "true"}
		require.NoError(t, controller.Create(t.Context(), set))
	}
	unmanaged := newManagedScalePolicyStatefulSet(namespace, "unrelated", map[string]string{
		constants.LabelAppName:        "openbao-exporter",
		constants.LabelAppManagedBy:   constants.LabelValueAppManagedByOpenBaoOperator,
		constants.LabelOpenBaoCluster: cluster.Name,
	})
	require.NoError(t, k8sClient.Create(t.Context(), unmanaged))
	grantNamespacedResourceVerbs(t, namespace, scaler, "statefulset-scale", "apps", "statefulsets/scale",
		[]string{voters.Name, readReplicas.Name, revision.Name, unmanaged.Name}, "update")
	grantClusterMaintenanceAccess(t, namespace, cluster.Name, scaler)
	waitForResourceAuthorization(t, scaler, namespace, "kubebao.org", "openbaoclusters", cluster.Name, "maintenance")

	scalerClient := newImpersonatedClient(t, scaler)
	updateScale := func(actor client.Client, set *appsv1.StatefulSet) error {
		scale := &autoscalingv1.Scale{
			ObjectMeta: metav1.ObjectMeta{Name: set.Name, Namespace: set.Namespace, ResourceVersion: set.ResourceVersion},
			Spec:       autoscalingv1.ScaleSpec{Replicas: 2},
		}
		return actor.SubResource("scale").Update(t.Context(), set, client.WithSubResourceBody(scale), client.DryRunAll)
	}

	// Dry-run requests exercise admission without changing the fixtures.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.ErrorContains(c, updateScale(scalerClient, voters), deniedMessage)
	}, 5*time.Second, 100*time.Millisecond)
	require.ErrorContains(t, updateScale(scalerClient, readReplicas), deniedMessage)
	require.ErrorContains(t, updateScale(scalerClient, revision), deniedMessage)
	require.NoError(t, updateScale(scalerClient, unmanaged))

	// Simulate the horizontal Pod autoscaler's scale request with normal update permission.
	const hpa = "system:serviceaccount:kube-system:horizontal-pod-autoscaler"
	grantNamespacedResourceVerbs(t, namespace, hpa, "hpa-scale", "apps", "statefulsets/scale",
		[]string{voters.Name, unmanaged.Name}, "update")
	hpaClient := newImpersonatedClient(t, hpa)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.NoError(c, updateScale(hpaClient, unmanaged))
		assert.ErrorContains(c, updateScale(hpaClient, voters), deniedMessage)
	}, 5*time.Second, 100*time.Millisecond)

	before := voters.DeepCopy()
	voters.Spec.Replicas = ptr.To(int32(2))
	require.NoError(t, controller.Patch(t.Context(), voters, client.MergeFrom(before), client.DryRunAll))
}

func newManagedScalePolicyStatefulSet(namespace, name string, selector map[string]string) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: name,
			Replicas:    ptr.To(int32(3)),
			Selector:    &metav1.LabelSelector{MatchLabels: selector},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: selector},
				Spec: corev1.PodSpec{
					// The controller mutation policy compares these fields even on
					// a replica-only patch. Use a template valid under both policies.
					AutomountServiceAccountToken: ptr.To(false),
					SecurityContext:              &corev1.PodSecurityContext{RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(int64(65532))},
					Volumes: []corev1.Volume{{
						Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
					}},
					Containers: []corev1.Container{{
						Name: "server", Image: "busybox:1.36",
						Command: []string{"sleep"}, Args: []string{"3600"},
						SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false)},
						VolumeMounts:    []corev1.VolumeMount{{Name: "data", MountPath: "/data"}},
					}},
				},
			},
		},
	}
}
