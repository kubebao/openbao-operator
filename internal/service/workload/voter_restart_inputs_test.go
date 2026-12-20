package workload

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestReadVoterRestartConfig(t *testing.T) {
	const content = "disable_mlock = true"
	cluster := newMinimalCluster("bao", "ns")
	for _, tt := range []struct {
		name   string
		change func(*corev1.ConfigMap)
		valid  bool
	}{
		{"legacy ownership", func(_ *corev1.ConfigMap) {}, true},
		{"current ownership", func(cm *corev1.ConfigMap) {
			cm.Annotations = map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)}
		}, true},
		{"conflicting UID", func(cm *corev1.ConfigMap) {
			cm.Annotations = map[string]string{constants.AnnotationOpenBaoOwnerUID: otherVoterOwner}
		}, false},
		{"not controlled", func(cm *corev1.ConfigMap) { cm.OwnerReferences = nil }, false},
		{"missing file", func(cm *corev1.ConfigMap) { cm.Data = nil }, false},
		{"different bytes", func(cm *corev1.ConfigMap) { cm.Data[configFileName] = "unpublished" }, false},
		{"terminating", func(cm *corev1.ConfigMap) {
			cm.Finalizers = []string{"test.openbao.org/hold"}
			cm.DeletionTimestamp = ptr.To(metav1.Now())
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sts, err := buildStatefulSetWithRevision(cluster, content, true, "", "", "promoted", "")
			require.NoError(t, err)
			sts.Status.CurrentRevision, sts.Status.UpdateRevision = rolloutNewRevision, rolloutNewRevision
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Namespace: cluster.Namespace, Name: resourceidentity.ConfigMapNameWithRevision(cluster, "promoted"),
				Labels:          resourceidentity.Labels(cluster),
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster"))},
			}, Data: map[string]string{configFileName: content}}
			tt.change(cm)
			reader := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(cm).Build()
			m := NewManager(newTestClient(t), testScheme, "").WithReader(reader)
			spec, got, err := m.ReadVoterRestartConfig(t.Context(), cluster, sts)
			if tt.valid {
				require.NoError(t, err)
				require.Equal(t, content, got)
				require.Equal(t, &sts.Spec.Template.Spec, spec)
				return
			}
			require.Error(t, err)
			require.NotContains(t, err.Error(), "unpublished")
			require.Empty(t, got)
			require.Nil(t, spec)
		})
	}
}

func TestVoterRestartUsesReplacementRevision(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*appsv1.StatefulSet, *corev1.Pod)
		want   string
	}{
		{"partition", func(_ *appsv1.StatefulSet, _ *corev1.Pod) {}, "original"},
		{"OnDelete", func(s *appsv1.StatefulSet, _ *corev1.Pod) {
			s.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
		}, "pending"},
		{"wrong owner", func(_ *appsv1.StatefulSet, p *corev1.Pod) { p.OwnerReferences[0].UID = otherVoterOwner }, ""},
		{"wrong revision", func(_ *appsv1.StatefulSet, p *corev1.Pod) {
			p.Labels[appsv1.StatefulSetRevisionLabel] = "foreign-revision"
		}, ""},
		{"unready", func(_ *appsv1.StatefulSet, p *corev1.Pod) { p.Status.Conditions = nil }, ""},
		{"rollout starting", func(s *appsv1.StatefulSet, _ *corev1.Pod) {
			s.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(2))
		}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, cluster, sts, _ := voterTemplateFixture(t)
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(3))
			sts.Status.Replicas, sts.Status.CurrentReplicas, sts.Status.ReadyReplicas = 3, 3, 3
			sts.Spec.Template.Annotations = map[string]string{configHashAnnotation: "pending"}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Namespace: sts.Namespace, Name: sts.Name + "-0", UID: "retained",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
				Labels:          map[string]string{appsv1.StatefulSetRevisionLabel: sts.Status.CurrentRevision},
				Annotations:     map[string]string{configHashAnnotation: "original"},
			}, Spec: corev1.PodSpec{ServiceAccountName: "original"}, Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
			sts.Spec.Template.Spec.ServiceAccountName = "pending"
			tt.change(sts, pod)
			reader := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(pod).Build()
			m := NewManager(newTestClient(t), testScheme, "").WithReader(reader)
			spec, hash, err := m.voterRestartTemplate(t.Context(), cluster, sts)
			if tt.want == "" {
				require.Error(t, err)
				require.Nil(t, spec)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, hash)
			require.Equal(t, tt.want, spec.ServiceAccountName)
		})
	}
}

func TestScaleDownAfterDeferredPromotion(t *testing.T) {
	const published = "published"
	const revision = "blue"
	const resolvedImage = "resolved image"
	for _, scenario := range []string{
		"same mount", "next step", "different config", "wrong key", "unrelated map",
		"different map", "projected key", "optional mount", "absent retained Pod", "different owner kind",
		resolvedImage, "mixed image references", "stale image", "foreign voter", "pending version", "pending image", "wrong published version", "mixed revisions", "unready voter",
		"no marker",
	} {
		t.Run(scenario, func(t *testing.T) {
			cluster := newMinimalCluster("bao", "ns")
			cluster.Generation = 2
			cluster.Status.Initialized = true
			cluster.Status.CurrentVersion = cluster.Spec.Version
			cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
			cluster.Status.BlueGreen = &api.BlueGreenStatus{BlueRevision: revision, Phase: api.PhaseIdle}
			sts, err := buildStatefulSetWithRevision(cluster, published, true, "", "", revision, "")
			require.NoError(t, err)
			require.NoError(t, resourceapply.PrepareOwned(sts, cluster, testScheme))
			sts.UID = "promoted"
			sts.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + strings.Repeat("a", 64)
			sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType, RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(3))}}
			sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, Replicas: 3, ReadyReplicas: 3, CurrentReplicas: 3, CurrentRevision: "current", UpdateRevision: "next"}
			if scenario == resolvedImage || scenario == "mixed image references" {
				sts.Annotations[constants.AnnotationVoterPreviousImage] = "openbao/openbao:retained"
			}
			cluster.Spec.Replicas = 2
			cluster.Generation++
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Namespace: cluster.Namespace, Name: resourceidentity.ConfigMapNameWithRevision(cluster, revision),
				Labels: resourceidentity.Labels(cluster),
			}, Data: map[string]string{configFileName: published}}
			require.NoError(t, resourceapply.PrepareOwned(cm, cluster, testScheme))
			switch scenario {
			case "pending image":
				cluster.Spec.Image = "openbao/openbao:next"
			case "wrong published version":
				sts.Annotations[constants.AnnotationVoterTemplateVersion] = "2.8.0"
			case "pending version":
				cluster.Spec.Version = "2.8.0"
			case "different config":
				cm.Data[configFileName] = "unexpected-bytes"
			case "no marker":
				delete(sts.Annotations, constants.AnnotationVoterRolloutTemplate)
			case "next step":
				cluster.Spec.Replicas = 1
				*sts.Spec.Replicas = 2
				sts.Status.Replicas, sts.Status.CurrentReplicas, sts.Status.ReadyReplicas = 2, 2, 2
			case "unrelated map":
				cm.Name += "-different"
				volume, found := findVolume(sts.Spec.Template.Spec.Volumes, configVolumeName)
				require.True(t, found)
				volume.ConfigMap.Name = cm.Name
			case "wrong key":
				for _, v := range sts.Spec.Template.Spec.Volumes {
					if v.Name == configVolumeName {
						v.ConfigMap.Items = []corev1.KeyToPath{{Key: "different", Path: configFileName}}
					}
				}
			}
			objects := make([]client.Object, 0, 1+*sts.Spec.Replicas)
			objects = append(objects, cm)
			for i := range *sts.Spec.Replicas {
				pod := newRevisionInferencePod(sts, i, true)
				pod.UID = types.UID(pod.Name)
				pod.Annotations = map[string]string{configHashAnnotation: computeConfigHash("before")}
				pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.CurrentRevision
				pod.Spec.ServiceAccountName = "retained"
				if previous := sts.Annotations[constants.AnnotationVoterPreviousImage]; previous != "" {
					pod.Spec.Containers[0].Image = previous
				}
				if i == 1 {
					switch scenario {
					case "different map", "projected key", "optional mount":
						volume, found := findVolume(pod.Spec.Volumes, configVolumeName)
						require.True(t, found)
						switch scenario {
						case "different map":
							volume.ConfigMap.Name += "-old"
						case "projected key":
							volume.ConfigMap.Items = []corev1.KeyToPath{{Key: "previous", Path: configFileName}}
						case "optional mount":
							volume.ConfigMap.Optional = ptr.To(true)
						}
					case "absent retained Pod":
						continue
					case "different owner kind":
						pod.OwnerReferences[0].Kind = "ReplicaSet"
					case "mixed image references":
						pod.Spec.Containers[0].Image = sts.Annotations[constants.AnnotationResolvedMainImage]
					case "stale image":
						pod.Spec.Containers[0].Image = "prior-server-image"
					case "foreign voter":
						pod.OwnerReferences[0].UID = otherVoterOwner
					case "mixed revisions":
						pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
					case "unready voter":
						pod.Status.Conditions[0].Status = corev1.ConditionFalse
					}
				}
				objects = append(objects, pod)
			}
			m := NewManager(revisionInferenceTestClient(t, objects...), testScheme, "")
			pod, content, err := m.ReadVoterRestartConfig(t.Context(), cluster, sts)
			if !slices.Contains([]string{"same mount", resolvedImage, "next step", "pending version", "pending image"}, scenario) {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "retained", pod.ServiceAccountName)
			require.Equal(t, published, content)
		})
	}
}
