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
)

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
		wantErr string
	}{
		{"before all replicas are available", nil, version, false, ""},
		{"without a version label", func(_ *openbaov1alpha1.OpenBaoCluster, _ *appsv1.StatefulSet, p *corev1.Pod) {
			delete(p.Labels, portopenbao.LabelVersion)
		}, "", false, ""},
		{"foreign Pod", func(_ *openbaov1alpha1.OpenBaoCluster, _ *appsv1.StatefulSet, p *corev1.Pod) {
			p.OwnerReferences[0].UID = "previous-set"
		}, "", false, "no owned Pods"},
		{"replacement cluster", func(_ *openbaov1alpha1.OpenBaoCluster, s *appsv1.StatefulSet, _ *corev1.Pod) {
			s.OwnerReferences[0].UID = "previous"
		}, "", false, "cannot adopt unverified"},
		{"uninitialized", func(c *openbaov1alpha1.OpenBaoCluster, _ *appsv1.StatefulSet, _ *corev1.Pod) {
			c.Status.Initialized = false
		}, "", false, ""},
		{"rolling upgrade", func(c *openbaov1alpha1.OpenBaoCluster, _ *appsv1.StatefulSet, _ *corev1.Pod) {
			c.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{TargetVersion: c.Spec.Version}
		}, "", false, ""},
		{"stale observation", nil, "", true, "installation changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: "test", UID: "cluster", Generation: 1}}
			c.Spec.Version = "2.7.4"
			c.Status.Initialized = true
			sts, pod := registrationPool(c, "", version)
			sts.Spec.Replicas = ptr.To(int32(3))
			sts.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
			pod.Labels[portopenbao.LabelVersion] = "2.7.2-build.5"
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
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			after := &openbaov1alpha1.OpenBaoCluster{}
			require.NoError(t, k.Get(t.Context(), client.ObjectKeyFromObject(c), after))
			require.Equal(t, tc.want, after.Status.CurrentVersion)
		})
	}
}
