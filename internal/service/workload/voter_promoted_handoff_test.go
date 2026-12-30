package workload

import (
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestPromotedVoterStrategyHandoffWithRenderedTemplateDrift(t *testing.T) {
	for _, scenario := range []string{"idle", "no promotion", "wrong promotion", "active phase", "unobserved", "mixed revisions", "unready", "scaling", "scale", "version"} {
		t.Run(scenario, func(t *testing.T) {
			_, cluster, sts, _ := voterTemplateFixture(t)
			cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
			cluster.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueRevision: "promoted"}
			sts.Name = cluster.Name + "-promoted"
			sts.Annotations = map[string]string{constants.AnnotationClusterGeneration: "1"}
			sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
			sts.Spec.Template.Annotations = map[string]string{constants.AnnotationConfigHash: "before-handoff"}
			sts.Status.Replicas, sts.Status.CurrentReplicas, sts.Status.ReadyReplicas = 3, 3, 3
			objects := []client.Object{cluster, sts}
			for ordinal := 0; ordinal < 3; ordinal++ {
				name := fmt.Sprintf("%s-%d", sts.Name, ordinal)
				objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace, UID: types.UID(name),
					Labels:          map[string]string{appsv1.StatefulSetRevisionLabel: sts.Status.CurrentRevision},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
					Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}})
			}
			switch scenario {
			case "no promotion":
				cluster.Status.BlueGreen = nil
			case "wrong promotion":
				cluster.Status.BlueGreen.BlueRevision = "another"
			case "active phase":
				cluster.Status.BlueGreen.Phase = api.PhaseSyncing
			case "unobserved":
				sts.Status.ObservedGeneration = 0
			case "mixed revisions":
				sts.Status.CurrentReplicas, sts.Status.UpdatedReplicas = 2, 1
			case "unready":
				sts.Status.ReadyReplicas = 2
			case "scaling":
				sts.Status.Replicas = 2
			case "scale":
				cluster.Spec.Replicas = 1
			case "version":
				cluster.Spec.Version = "2.7.4"
			}
			c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(objects...).Build()
			m := NewManager(c, testScheme, "")
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			desired := sts.DeepCopy()
			desired.Spec.Template.Annotations[constants.AnnotationConfigHash] = "after-handoff"
			err := m.prepareVoterTemplateRollout(t.Context(), cluster, StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter}, sts, desired)
			if scenario != "idle" {
				require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
				require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
				return
			}
			require.NoError(t, err)
			require.Contains(t, desired.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
			require.NoError(t, m.reconcileStatefulSetUpdateStrategy(t.Context(), logr.Discard(), cluster, constants.LabelValueOpenBaoWorkloadPoolVoter, sts))
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
			require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
			sts.Spec.Template = desired.Spec.Template
			sts.Annotations = desired.Annotations
			require.NoError(t, c.Update(t.Context(), sts))
			result, err := m.ReconcileVoterRollout(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Zero(t, result.RequeueAfter, "the strategy change does not begin a voter replacement")
			for _, object := range objects[2:] {
				pod := &corev1.Pod{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(object), pod))
				require.Equal(t, object.GetUID(), pod.UID)
			}
		})
	}
}

func TestIdlePromotionWithMatchingRevisions(t *testing.T) {
	type setup struct {
		t            *testing.T
		cluster      *api.OpenBaoCluster
		sts, desired *appsv1.StatefulSet
	}
	for _, tc := range []struct {
		name     string
		eligible bool
		edit     func(setup)
	}{
		{"configuration drift", true, nil},
		{"unchanged", false, func(f setup) { f.desired.Spec.Template = f.sts.Spec.Template }},
		{"missing revisions", false, func(f setup) { f.sts.Status.CurrentRevision, f.sts.Status.UpdateRevision = "", "" }},
		{"unobserved", false, func(f setup) { f.sts.Status.ObservedGeneration = 0 }},
		{"unready", false, func(f setup) { f.sts.Status.ReadyReplicas = 2 }},
		{"not promoted", false, func(f setup) { f.cluster.Status.BlueGreen = nil }},
		{"later configuration edit", false, func(f setup) { f.cluster.Generation++ }},
		{"pre-acceptance apply", false, func(f setup) {
			// Repair can publish the request generation on OnDelete
			// before Lifecycle accepts the strategy change.
			f.cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
			f.cluster.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyRollingUpdate}
			before, err := buildStatefulSetWithRevision(f.cluster, "before", true, "", "", "promoted", "")
			require.NoError(f.t, err)
			f.sts.Annotations = before.Annotations
			f.cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
			f.cluster.Generation++
		}},
		{"resource request", false, func(f setup) {
			f.desired.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")}
		}},
		{"removed request", false, func(f setup) {
			f.sts.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("125m")}
		}},
		{"removed volume", false, func(f setup) {
			f.sts.Spec.Template.Spec.Volumes = append(f.sts.Spec.Template.Spec.Volumes, corev1.Volume{Name: "removed-config"})
		}},
		{"removed environment variable", false, func(f setup) {
			server := &f.sts.Spec.Template.Spec.Containers[0]
			server.Env = append(server.Env, corev1.EnvVar{Name: "EXTRA_INPUT", Value: "removed"})
		}},
		{"removed annotation", false, func(f setup) { f.sts.Spec.Template.Annotations["example.org/owner"] = "storage-team" }},
		{"removed label", false, func(f setup) { f.sts.Spec.Template.Labels = map[string]string{"example.org/role": "archived"} }},
		{"new image", false, func(f setup) { f.desired.Spec.Template.Spec.Containers[0].Image = "another-image" }},
		{"concurrent restart request", false, func(f setup) {
			f.desired.Spec.Template.Annotations[constants.AnnotationRestartAt] = "2026-01-02T03:04:05Z"
		}},
		{"scale", false, func(f setup) { f.cluster.Spec.Replicas = 5 }},
		{"new version", false, func(f setup) { f.cluster.Spec.Version = "2.7.4" }},
		{"already rolling", false, func(f setup) { f.sts.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType }},
		{"repair in progress", false, func(f setup) { f.sts.Annotations[constants.AnnotationVoterTemplateRepair] = "unfinished-template" }},
		{"retry in progress", false, func(f setup) { f.sts.Annotations[constants.AnnotationVoterRetryHold] = voterRetryHoldValue }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, cluster, sts, _ := voterTemplateFixture(t)
			cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
			cluster.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueRevision: "promoted"}
			sts.Name = cluster.Name + "-promoted"
			sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
			sts.Spec.Template.Annotations = map[string]string{constants.AnnotationConfigHash: "before"}
			sts.Status.Replicas, sts.Status.CurrentReplicas, sts.Status.ReadyReplicas, sts.Status.UpdatedReplicas = 3, 3, 3, 3
			sts.Status.UpdateRevision = sts.Status.CurrentRevision
			sts.Annotations[constants.AnnotationClusterGeneration] = "1"
			cluster.Generation = 2
			desired := sts.DeepCopy()
			desired.Spec.Template.Annotations[constants.AnnotationConfigHash] = "after"
			if tc.edit != nil {
				tc.edit(setup{t, cluster, sts, desired})
			}
			candidate := readVoterTemplate(sts).promotionCandidate(cluster, desired)
			require.Equal(t, tc.eligible, candidate && onlyPromotionConfigChanged(sts, &desired.Spec.Template))
		})
	}
}

func TestResolvedVoterHandoff(t *testing.T) {
	_, cluster, sts, _ := voterTemplateFixture(t)
	cluster.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueRevision: "promoted"}
	sts.Name = cluster.Name + "-promoted"
	*sts.Spec.UpdateStrategy.RollingUpdate.Partition = *sts.Spec.Replicas
	sts.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
	sts.Annotations[constants.AnnotationClusterGeneration] = "1"
	sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
	sts.Annotations[constants.AnnotationResolvedMainImage] = sts.Spec.Template.Spec.Containers[0].Image
	fingerprint, err := portworkload.TemplateFingerprint(&sts.Spec.Template)
	require.NoError(t, err)
	sts.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + fingerprint

	desired := sts.DeepCopy()
	desired.Spec.Template.Spec.Containers[0].Image = "openbao/openbao@sha256:" + computeConfigHash("resolved")
	desired.Annotations[constants.AnnotationResolvedMainImage] = desired.Spec.Template.Spec.Containers[0].Image
	require.True(t, samePromotionWithResolvedImage(cluster, sts, desired))
	edited := desired.DeepCopy()
	edited.Spec.Template.Annotations = map[string]string{"example.org/change": "restart"}
	require.False(t, samePromotionWithResolvedImage(cluster, sts, edited))
	edited = desired.DeepCopy()
	edited.Annotations[constants.AnnotationVoterDigestSource] = cluster.Spec.Image
	require.False(t, samePromotionWithResolvedImage(cluster, sts, edited))
	edited = desired.DeepCopy()
	*edited.Spec.Replicas--
	require.False(t, samePromotionWithResolvedImage(cluster, sts, edited))
	edited.Spec.Replicas = nil
	require.False(t, samePromotionWithResolvedImage(cluster, sts, edited))
	prefixed := cluster.DeepCopy()
	prefixed.Spec.Version = "v" + cluster.Status.CurrentVersion
	require.False(t, samePromotionWithResolvedImage(prefixed, sts, desired), "a prefix change needs image evidence")
	cluster.Generation++
	require.False(t, samePromotionWithResolvedImage(cluster, sts, desired))
}
