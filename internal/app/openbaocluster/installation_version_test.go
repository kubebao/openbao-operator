package openbaocluster

import (
	"testing"

	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestLifecycleRecognizesLegacyBlueGreenCompletion(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.4.4",
			Image:    "openbao/openbao:2.4.4",
			Replicas: 3,
			Upgrade: &openbaov1alpha1.UpgradeConfig{
				Strategy: openbaov1alpha1.UpdateStrategyBlueGreen,
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Initialized:    true,
			CurrentVersion: "2.4.3",
			BlueGreen: &openbaov1alpha1.BlueGreenStatus{
				Phase:        openbaov1alpha1.PhaseIdle,
				BlueRevision: portworkload.OpenBaoClusterRevision("2.4.4", "openbao/openbao:2.4.4", 3),
			},
		},
	}

	// A RollingUpdate can reuse the pool name. Returning to BlueGreen
	// with that name does not prove that the old request completed.
	returned := cluster.DeepCopy()
	returned.Status.BlueGreen.BlueControllerRevision = "rolling-version"
	returned.Status.BlueGreen.BlueImage = "openbao/openbao:2.4.3"
	returned.Status.CurrentVersion = registrationVersion(returned, nil, "")
	assert.Equal(t, "2.4.3", returned.Status.CurrentVersion)

	cluster.Status.CurrentVersion = registrationVersion(cluster, nil, "2.4.4")
	assert.Equal(t, "2.4.4", cluster.Status.CurrentVersion)
}

func TestLifecyclePublishesOnlyPromotedTarget(t *testing.T) {
	const previous, promoted, requested = "2.4.3", "v2.4.4", "2.4.5"
	for _, tt := range []struct {
		name, observed, want string
	}{
		{"missing label", "", promoted},
		{"matching label", "2.4.4", promoted},
		{"previous label", previous, previous},
		{"later request", requested, previous},
		{"different build", "2.4.4+other", previous},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{}
			cluster.Spec.Version = requested
			cluster.Status.Initialized = true
			cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
			cluster.Status.CurrentVersion = previous
			cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
				Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "promoted", GreenVersion: promoted,
			}
			cluster.Status.CurrentVersion = registrationVersion(cluster, nil, tt.observed)
			assert.Equal(t, tt.want, cluster.Status.CurrentVersion)
			assert.Equal(t, promoted, cluster.Status.BlueGreen.GreenVersion)
			if tt.want == promoted {
				// Lifecycle consumed the acknowledgement. A later Pod label must
				// not undo the version spelling that it acknowledged.
				cluster.Status.BlueGreen.GreenVersion = ""
				cluster.Status.CurrentVersion = registrationVersion(cluster, nil, "2.4.4")
				assert.Equal(t, promoted, cluster.Status.CurrentVersion)
			}
		})
	}
}

func TestBlueGreenVersionRegistration(t *testing.T) {
	const target = "v2.7.3+build.5"
	cluster := &openbaov1alpha1.OpenBaoCluster{}
	cluster.Spec.Version = "2.7.4"
	cluster.Status.Initialized = true
	cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
	cluster.Status.CurrentVersion = "2.7.2"
	cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
		Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "promoted", GreenVersion: target,
	}
	publish := func(label string) string {
		cluster.Status.CurrentVersion = registrationVersion(cluster, nil, label)
		return cluster.Status.CurrentVersion
	}
	assert.Equal(t, "2.7.2", publish("2.7.3-build.6"))
	assert.Equal(t, "2.7.2", publish("2.7.3"))
	assert.Equal(t, target, publish("2.7.3-build.5"))
	cluster.Status.BlueGreen.GreenVersion = ""
	assert.Equal(t, target, publish("2.7.3-build.5"))

	// A later edit to only the prefix can use the requested spelling.
	cluster.Status.CurrentVersion = "v2.7.3"
	cluster.Spec.Version = "2.7.3"
	assert.Equal(t, "2.7.3", publish("2.7.3"))
}

func TestVersionRegistrationAfterStrategyChange(t *testing.T) {
	for _, tt := range []struct{ current, label, want string }{
		{"2.7.3-rc.1+build.5", "2.7.3-rc.1-build.5", "2.7.3-rc.1+build.5"},
		{"2.7.3-rc.1+build.5", "2.7.4", "2.7.3-rc.1+build.5"},
		{"v2.7.3", "2.7.3", "v2.7.3"},
	} {
		t.Run(tt.label, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{}
			cluster.Status.Initialized = true
			cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
			cluster.Status.CurrentVersion = tt.current
			cluster.Spec.Version = tt.current
			cluster.Status.CurrentVersion = registrationVersion(cluster, nil, tt.label)
			assert.Equal(t, tt.want, cluster.Status.CurrentVersion)
		})
	}
}

func TestRollingVersionUsesSettledVoterSpelling(t *testing.T) {
	const label, declared = "2.7.2", "v2.7.2"
	cluster := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "test", UID: "cluster"}}
	cluster.Status.Initialized = true
	cluster.Spec.Version = label // A prefix removal can arrive before registration.
	image := constants.GetOpenBaoImage(declared)
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: cluster.Name, Namespace: cluster.Namespace, UID: "voters", Generation: 2,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
			Annotations:     map[string]string{constants.AnnotationVoterTemplateVersion: declared, constants.AnnotationResolvedMainImage: image},
		},
		Spec:   appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1))},
		Status: appsv1.StatefulSetStatus{ObservedGeneration: 2, Replicas: 1, ReadyReplicas: 1, CurrentRevision: "old", UpdateRevision: "old"},
	}
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: image}}
	for _, tc := range []struct {
		name, current, observed, want string
		mutate                        func(*appsv1.StatefulSet)
	}{
		{"initial", "", label, declared, nil},
		{"before registration", "", "", declared, nil},
		{"previous registration", label, label, declared, nil},
		{"temporary loss of registration", label, "", declared, nil},
		{"still partitioned", declared, label, declared, func(sts *appsv1.StatefulSet) {
			sts.Annotations[constants.AnnotationVoterTemplateVersion] = label
			sts.Status.UpdateRevision = "pending-rollout"
		}},
		{"settled after a configuration edit", declared, label, label, func(sts *appsv1.StatefulSet) {
			sts.Annotations[constants.AnnotationVoterTemplateVersion] = label
		}},
		{"correction", declared, label, declared, nil},
		{"a report alone cannot advance the baseline", label, "2.7.3", declared, nil},
		{"legacy default image", label, label, declared, func(sts *appsv1.StatefulSet) {
			delete(sts.Annotations, constants.AnnotationVoterTemplateVersion)
		}},
		{"legacy without registration", "", "", declared, func(sts *appsv1.StatefulSet) {
			delete(sts.Annotations, constants.AnnotationVoterTemplateVersion)
		}},
		{"legacy bare image", declared, declared, label, func(sts *appsv1.StatefulSet) {
			delete(sts.Annotations, constants.AnnotationVoterTemplateVersion)
			sts.Annotations[constants.AnnotationResolvedMainImage] = constants.GetOpenBaoImage(label)
			sts.Spec.Template.Spec.Containers[0].Image = sts.Annotations[constants.AnnotationResolvedMainImage]
		}},
		{"legacy stale image", label, label, label, func(sts *appsv1.StatefulSet) {
			delete(sts.Annotations, constants.AnnotationVoterTemplateVersion)
			sts.Annotations[constants.AnnotationResolvedMainImage] = constants.GetOpenBaoImage(label)
		}},
		{"legacy custom repository", label, label, label, func(sts *appsv1.StatefulSet) {
			delete(sts.Annotations, constants.AnnotationVoterTemplateVersion)
			sts.Annotations[constants.AnnotationResolvedMainImage] = "example.invalid/custom:" + declared
			sts.Spec.Template.Spec.Containers[0].Image = sts.Annotations[constants.AnnotationResolvedMainImage]
		}},
		{"legacy digest", label, label, label, func(sts *appsv1.StatefulSet) {
			delete(sts.Annotations, constants.AnnotationVoterTemplateVersion)
			sts.Annotations[constants.AnnotationResolvedMainImage] = image + "@sha256:0123456789"
			sts.Spec.Template.Spec.Containers[0].Image = sts.Annotations[constants.AnnotationResolvedMainImage]
		}},
		{"wrong UID", "", label, label, func(sts *appsv1.StatefulSet) { sts.OwnerReferences[0].UID = "unrelated-voter" }},
		{"stale status", "", label, label, func(sts *appsv1.StatefulSet) { sts.Status.ObservedGeneration-- }},
		{"divergent revisions", "", label, label, func(sts *appsv1.StatefulSet) { sts.Status.UpdateRevision = "pending-rollout" }},
		{"image mismatch", "", label, label, func(sts *appsv1.StatefulSet) { sts.Spec.Template.Spec.Containers[0].Image = "openbao/openbao:2.7.6" }},
		{"unavailable", "", label, label, func(sts *appsv1.StatefulSet) { sts.Status.ReadyReplicas = 0 }},
		{"other version", "", label, "", func(sts *appsv1.StatefulSet) { sts.Annotations[constants.AnnotationVoterTemplateVersion] = "v2.7.3" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observed := sts.DeepCopy()
			if tc.mutate != nil {
				tc.mutate(observed)
			}
			c := cluster.DeepCopy()
			c.Status.CurrentVersion = tc.current
			c.Status.CurrentVersion = registrationVersion(c, observed, tc.observed)
			assert.Equal(t, tc.want, c.Status.CurrentVersion)
		})
	}
}

func TestBlueGreenSpellingRequiresCurrentImageRequest(t *testing.T) {
	const target = "v2.7.4"
	const previous = "2.7.4"
	const original = "openbao/openbao:2.7.4"
	for _, tt := range []struct{ name, image, want string }{
		{"unchanged", original, target},
		{"retarget", "openbao/openbao:v2.7.4", previous},
		{"removed override", "", previous},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{}
			cluster.Spec.Version, cluster.Spec.Image = target, tt.image
			cluster.Status.Initialized = true
			cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
			cluster.Status.CurrentVersion = previous
			cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
				Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "promoted", BlueControllerRevision: "running",
				GreenVersion: target, GreenImage: original,
			}
			cluster.Status.CurrentVersion = registrationVersion(cluster, nil, previous)
			assert.Equal(t, tt.want, cluster.Status.CurrentVersion)
		})
	}
}

func TestLifecycleRegisterVersion(t *testing.T) {
	const version = "2.7.2+build.5"
	scheme := runtime.NewScheme()
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	for _, tc := range []struct {
		name    string
		prepare func(*openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet, *corev1.Pod)
		want    string
		stale   bool
	}{
		{"before all replicas are available", nil, version, false},
		{"without voter labels", func(_ *openbaov1alpha1.OpenBaoCluster, _ *appsv1.StatefulSet, p *corev1.Pod) { p.Labels = nil }, "", false},
		{"foreign Pod", func(_ *openbaov1alpha1.OpenBaoCluster, _ *appsv1.StatefulSet, p *corev1.Pod) {
			p.OwnerReferences[0].UID = "previous-set"
		}, "", false},
		{"replacement cluster", func(_ *openbaov1alpha1.OpenBaoCluster, s *appsv1.StatefulSet, _ *corev1.Pod) {
			s.OwnerReferences[0].UID = "previous"
		}, "", false},
		{"uninitialized", func(c *openbaov1alpha1.OpenBaoCluster, _ *appsv1.StatefulSet, _ *corev1.Pod) {
			c.Status.Initialized = false
		}, "", false},
		{"rolling upgrade", func(c *openbaov1alpha1.OpenBaoCluster, _ *appsv1.StatefulSet, _ *corev1.Pod) {
			c.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{TargetVersion: c.Spec.Version}
		}, "", false},
		{"stale observation", nil, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "test", UID: "cluster", Generation: 1}}
			c.Spec.Version = "2.7.4"
			c.Status.Initialized = true
			image := constants.GetOpenBaoImage(version)
			sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: c.Name, Namespace: c.Namespace, UID: "set", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(c, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))}, Annotations: map[string]string{constants.AnnotationVoterTemplateVersion: version, constants.AnnotationResolvedMainImage: image}}}
			sts.Spec.Replicas = ptr.To(int32(3))
			sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: image}}
			sts.Status = appsv1.StatefulSetStatus{CurrentRevision: "r1", UpdateRevision: "r1", Replicas: 1, ReadyReplicas: 1}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bao-0", Namespace: c.Namespace, UID: "pod", Labels: map[string]string{portopenbao.LabelVersion: "2.7.2-build.5"}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}}}
			if tc.prepare != nil {
				tc.prepare(c, sts, pod)
			}
			live := c.DeepCopy()
			if tc.stale {
				live.Generation++
			}
			k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live, sts, pod).WithStatusSubresource(c).Build()
			apps := NewApplications(ApplicationsConfig{Client: k, APIReader: k})
			_, err := apps.RegisterVersion(t.Context(), c)
			if tc.stale {
				require.ErrorContains(t, err, "installation changed")
			} else {
				require.NoError(t, err)
			}
			after := &openbaov1alpha1.OpenBaoCluster{}
			require.NoError(t, k.Get(t.Context(), client.ObjectKeyFromObject(c), after))
			require.Equal(t, tc.want, after.Status.CurrentVersion)
		})
	}
}
