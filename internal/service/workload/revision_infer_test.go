package workload

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

func newRevisionInferenceStatefulSet(cluster *openbaov1alpha1.OpenBaoCluster, rev, image string, replicas int32) *appsv1.StatefulSet {
	name := resourceidentity.VoterStatefulSetName(cluster, rev)
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       cluster.Namespace,
			UID:             types.UID(name + "-uid"),
			Labels:          resourceidentity.Labels(cluster),
			Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(replicas),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: resourceidentity.VoterPodSelectorLabelsWithRevision(cluster, rev)},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: image}}},
			},
		},
	}
}

func newRevisionInferencePod(set *appsv1.StatefulSet, ordinal int32, ready bool) *corev1.Pod {
	condition := corev1.ConditionFalse
	if ready {
		condition = corev1.ConditionTrue
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            fmt.Sprintf("%s-%d", set.Name, ordinal),
			Namespace:       set.Namespace,
			Labels:          set.Spec.Template.ObjectMeta.DeepCopy().Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
		},
		Spec: *set.Spec.Template.Spec.DeepCopy(),
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: condition}},
		},
	}
}

func revisionInferenceTestClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func TestResolveBluePublication(t *testing.T) {
	const defaultImage = "registry.example.test/openbao:stable"
	type population struct {
		revision string
		image    string
		replicas int32
		ready    int32
	}
	tests := []struct {
		name      string
		sets      []population
		upgrade   bool
		want      string
		wantImage string
	}{
		{
			name: "unrevisioned workload supplies no candidate",
			sets: []population{{image: defaultImage, replicas: 1, ready: 1}},
		},
		{
			name: "adopts a single proven set",
			sets: []population{{revision: "blue", image: defaultImage, replicas: 1, ready: 1}},
			want: "blue", wantImage: defaultImage,
		},
		{
			name: "more ready pods cannot authorize a choice",
			sets: []population{
				{revision: "blue", image: defaultImage, replicas: 2, ready: 2},
				{revision: "green", image: defaultImage, replicas: 1},
			},
		},
		{
			name: "total pods cannot authorize a choice",
			sets: []population{
				{revision: "a", image: defaultImage, replicas: 1, ready: 1},
				{revision: "b", image: defaultImage, replicas: 2, ready: 1},
			},
		},
		{
			name: "revision name cannot authorize a choice",
			sets: []population{
				{revision: "a", image: defaultImage, replicas: 2, ready: 1},
				{revision: "b", image: defaultImage, replicas: 2, ready: 1},
			},
		},
		{
			name:    "observed version and stale Blue image cannot authorize a choice",
			upgrade: true,
			sets: []population{
				{revision: "a", image: constants.GetOpenBaoImage("2.4.4"), replicas: 1, ready: 1},
				{revision: "b", image: constants.GetOpenBaoImage("2.4.3"), replicas: 1, ready: 1},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "cluster-uid"},
			}
			if tt.upgrade {
				cluster.Spec.Version = "2.4.4"
				cluster.Status.CurrentVersion = "2.4.3"
				cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{BlueImage: constants.GetOpenBaoImage("2.4.4")}
			}
			objects := []client.Object{cluster}
			for _, revision := range tt.sets {
				set := newRevisionInferenceStatefulSet(cluster, revision.revision, revision.image, revision.replicas)
				objects = append(objects, set)
				for ordinal := int32(0); ordinal < revision.replicas; ordinal++ {
					objects = append(objects, newRevisionInferencePod(set, ordinal, ordinal < revision.ready))
				}
			}

			got, gotImage, err := resolveBluePublication(t.Context(), revisionInferenceTestClient(t, objects...), cluster)
			if len(tt.sets) == 1 && tt.sets[0].revision == "" {
				require.ErrorContains(t, err, "without a verified Blue revision")
			} else if len(tt.sets) > 1 {
				require.ErrorContains(t, err, "multiple voter StatefulSets")
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.want, got)
			require.Equal(t, tt.wantImage, gotImage)
		})
	}
}

func TestInferActiveRevisionRequiresWorkloadProvenance(t *testing.T) {
	const trustedImage = "registry.example.test/openbao:stable"
	for _, tt := range []struct {
		name   string
		change func(*appsv1.StatefulSet, *corev1.Pod)
	}{
		{name: "Pod has no controller", change: func(_ *appsv1.StatefulSet, pod *corev1.Pod) {
			pod.OwnerReferences = nil
		}},
		{name: "Pod has stale StatefulSet UID", change: func(_ *appsv1.StatefulSet, pod *corev1.Pod) {
			pod.OwnerReferences[0].UID = "previous-set-uid"
		}},
		{name: "Pod falls outside the StatefulSet ordinal range", change: func(set *appsv1.StatefulSet, pod *corev1.Pod) {
			pod.Name = set.Name + "-1"
		}},
		{name: "StatefulSet has stale OpenBaoCluster UID", change: func(set *appsv1.StatefulSet, _ *corev1.Pod) {
			set.OwnerReferences[0].UID = "previous-cluster-uid"
		}},
		{name: "StatefulSet has no reserved owner proof", change: func(set *appsv1.StatefulSet, _ *corev1.Pod) {
			delete(set.Annotations, constants.AnnotationOpenBaoOwnerUID)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "cluster-uid"},
			}
			set := newRevisionInferenceStatefulSet(cluster, "blue", trustedImage, 1)
			pod := newRevisionInferencePod(set, 0, true)
			tt.change(set, pod)

			revision, image, err := resolveBluePublication(t.Context(), revisionInferenceTestClient(t, cluster, set, pod), cluster)
			require.Error(t, err)
			require.Empty(t, revision)
			require.Empty(t, image)
		})
	}
}

func TestRevisionPodHonorsStatefulSetStartingOrdinal(t *testing.T) {
	cluster := newMinimalCluster("bao", "ns")
	set := newRevisionInferenceStatefulSet(cluster, "blue", "openbao:test", 2)
	set.Spec.Ordinals = &appsv1.StatefulSetOrdinals{Start: 5}
	for _, ordinal := range []int32{4, 5, 6, 7} {
		pod := newRevisionInferencePod(set, ordinal, true)
		require.Equal(t, ordinal == 5 || ordinal == 6, resourceownership.IsStatefulSetPod(pod, set), pod.Name)
	}
}

func TestBlueImageOnReturnWithRetainedVoters(t *testing.T) {
	const revision = "promoted"
	const currentChanged = "new current revision"
	const allUpdated = "all voters replaced under OnDelete"
	const mixedRevisions = "one voter replaced under OnDelete"
	for _, tc := range []string{"retained", "wrong revision", "different image", "stale voter owner", "incomplete retained pool", "no evidence", currentChanged, allUpdated, mixedRevisions} {
		t.Run(tc, func(t *testing.T) {
			cluster := newMinimalCluster("bao", "tenant")
			cluster.UID = "cluster"
			original := cluster.Spec.Image
			cluster.Status.CurrentVersion = cluster.Spec.Version
			cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
			cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
				Phase: openbaov1alpha1.PhaseIdle, BlueRevision: revision, BlueControllerRevision: "running", BlueImage: original,
			}
			cluster.Spec.Version = "v" + cluster.Spec.Version
			cluster.Spec.Image = "openbao/openbao@sha256:" + computeConfigHash("resolved")
			set := newRevisionInferenceStatefulSet(cluster, revision, cluster.Spec.Image, 3)
			set.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType
			set.Status.CurrentRevision, set.Status.UpdateRevision = "running", "held-digest-template"
			set.Annotations[constants.AnnotationVoterPreviousImage] = original
			switch tc {
			case "no evidence":
				delete(set.Annotations, constants.AnnotationVoterPreviousImage)
			case currentChanged:
				set.Status.CurrentRevision = set.Status.UpdateRevision
			}
			objects := make([]client.Object, 0, 1+*set.Spec.Replicas)
			objects = append(objects, set)
			for i := range *set.Spec.Replicas {
				pod := newRevisionInferencePod(set, i, true)
				pod.UID = types.UID(pod.Name)
				pod.Labels[appsv1.StatefulSetRevisionLabel] = set.Status.CurrentRevision
				if tc == allUpdated || (tc == mixedRevisions && i == 2) {
					// OnDelete can leave CurrentRevision on the old voters.
					pod.Labels[appsv1.StatefulSetRevisionLabel] = set.Status.UpdateRevision
				} else if tc != currentChanged {
					pod.Spec.Containers[0].Image = original
				}
				if i == 2 {
					switch tc {
					case "wrong revision":
						pod.Labels[appsv1.StatefulSetRevisionLabel] = "other-revision"
					case "different image":
						pod.Spec.Containers[0].Image = cluster.Spec.Image
					case "stale voter owner":
						pod.OwnerReferences[0].UID = "stale-set"
					case "incomplete retained pool":
						continue
					}
				}
				objects = append(objects, pod)
			}
			c := revisionInferenceTestClient(t, objects...)
			require.NoError(t, EnsureBlueGreenStatus(t.Context(), c, cluster))
			require.Equal(t, revision, cluster.Status.BlueGreen.BlueRevision)
			_, inferred, err := resolveBluePublication(t.Context(), c, cluster)
			require.NoError(t, err)
			switch tc {
			case "no evidence", currentChanged, allUpdated:
				require.Equal(t, cluster.Spec.Image, inferred)
				require.Equal(t, inferred, cluster.Status.BlueGreen.BlueImage)
			case "retained":
				require.Equal(t, original, inferred)
				require.Equal(t, original, cluster.Status.BlueGreen.BlueImage)
			default:
				require.Empty(t, inferred)
				require.Equal(t, original, cluster.Status.BlueGreen.BlueImage)
			}
		})
	}
}

// Healthy Pods in another pool are not evidence of a completed cutover.
func TestBlueRecoveryHonorsServingVoters(t *testing.T) {
	for _, revision := range []string{"promoted", ""} {
		t.Run("revision="+revision, func(t *testing.T) {
			c := newMinimalCluster("bao", "tenant")
			c.UID = "serving-installation"
			c.Status.CurrentVersion = c.Spec.Version
			c.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
			c.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: revision, ControllerRevision: "serving-template"})
			other := newRevisionInferenceStatefulSet(c, "leftover", "example.test/openbao:other", 1)
			reader := revisionInferenceTestClient(t, other, newRevisionInferencePod(other, 0, true))
			require.NoError(t, EnsureBlueGreenStatus(t.Context(), reader, c))
			require.NotNil(t, c.Status.BlueGreen)
			require.Equal(t, revision, c.Status.BlueGreen.BlueRevision)
			require.Equal(t, "serving-template", c.Status.BlueGreen.BlueControllerRevision)
			require.NotEqual(t, "example.test/openbao:other", c.Status.BlueGreen.BlueImage)
			c.Spec.Version = "v" + c.Spec.Version
			require.NoError(t, EnsureBlueGreenStatus(t.Context(), reader, c))
			require.Equal(t, revision, c.Status.BlueGreen.BlueRevision)
			require.NotEqual(t, "example.test/openbao:other", c.Status.BlueGreen.BlueImage)
		})
	}
}

func TestRecoverPublicationUsesRecordedPool(t *testing.T) {
	c := servingCluster()
	c.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
	c.Status.Initialized = true
	c.Status.CurrentVersion = "2.7.2"
	c.Spec.Version = "2.8.1"
	oldSet := newRevisionInferenceStatefulSet(c, "incumbent", "old-image", 1)
	other := newRevisionInferenceStatefulSet(c, "leftover", "queued-image", 1)
	reader := revisionInferenceTestClient(t, oldSet, other, newRevisionInferencePod(other, 0, true))
	before := c.DeepCopy()
	require.ErrorIs(t, EnsureBlueGreenStatus(t.Context(), reader, c), resourceownership.ErrMultipleVoterSets)
	require.Equal(t, before, c)
	// Pre-registration status already identifies Blue despite a second, Ready set.
	c.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "incumbent"}
	require.NoError(t, EnsureBlueGreenStatus(t.Context(), reader, c))
	require.Equal(t, "incumbent", c.Status.BlueGreen.BlueRevision)
	require.Equal(t, "old-image", c.Status.BlueGreen.BlueImage)
	c.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "leftover"})
	require.NoError(t, EnsureBlueGreenStatus(t.Context(), reader, c))
	require.Equal(t, "leftover", c.Status.BlueGreen.BlueRevision)
	require.Equal(t, "queued-image", c.Status.BlueGreen.BlueImage)
}

func TestLegacyBluePreservesOriginalName(t *testing.T) {
	c := servingCluster()
	c.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
	c.Status.Initialized = true
	c.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseIdle}
	original := newRevisionInferenceStatefulSet(c, "", "original-image", 1)
	pod := newRevisionInferencePod(original, 0, true)
	for _, changed := range []string{"none", "wrong-owner", "no-pod", "ambiguous"} {
		t.Run(changed, func(t *testing.T) {
			set := original.DeepCopy()
			objects := []client.Object{set, pod}
			switch changed {
			case "wrong-owner":
				set.OwnerReferences[0].UID = "other-cluster"
			case "no-pod":
				objects = objects[:1]
			case "ambiguous":
				objects = append(objects, newRevisionInferenceStatefulSet(c, "other", "different-image", 1))
			}
			got := c.DeepCopy()
			err := EnsureBlueGreenStatus(t.Context(), revisionInferenceTestClient(t, objects...), got)
			if changed != "none" {
				require.Error(t, err)
				require.Equal(t, c, got)
				return
			}
			require.NoError(t, err)
			require.Empty(t, got.Status.BlueGreen.BlueRevision)
			require.Equal(t, "original-image", got.Status.BlueGreen.BlueImage)
		})
	}
}

func TestUnpromotedVotersCannotReplaceMissingBlue(t *testing.T) {
	c := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "cluster-uid"}}
	c.Status.Initialized = true
	c.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseIdle, GreenRevision: "candidate"}
	set := newRevisionInferenceStatefulSet(c, "candidate", constants.GetOpenBaoImage("2.7.3"), 1)
	pod := newRevisionInferencePod(set, 0, true)
	revision, image, err := resolveBluePublication(t.Context(), revisionInferenceTestClient(t, c, set, pod), c)
	require.ErrorContains(t, err, "candidate")
	require.Empty(t, revision)
	require.Empty(t, image)
}
