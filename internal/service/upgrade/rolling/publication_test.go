package rolling

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
)

func setStartPublication(cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) {
	if cluster.UID == "" {
		cluster.UID = "cluster"
	}
	cluster.Generation = 1
	sts.UID = "voters"
	sts.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster"))}
	sts.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
	sts.Annotations[constants.AnnotationClusterGeneration] = "1"
	sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
	sts.Annotations[constants.AnnotationVoterRolloutTemplate] = strings.Repeat("a", 64)
	sts.Annotations[constants.AnnotationResolvedMainImage] = "target"
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: "target"}}
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
		Type:          appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(0))},
	}
	sts.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: sts.Generation, CurrentRevision: oldRaftRevision, UpdateRevision: updatedRaftRevision,
		CurrentReplicas: *sts.Spec.Replicas, Replicas: *sts.Spec.Replicas, ReadyReplicas: *sts.Spec.Replicas,
	}
}

func TestRollingPublicationV1(t *testing.T) {
	cluster, objects := rollingLifecycleObjects(true)
	sts := objects[0].(*appsv1.StatefulSet)
	cluster.Spec.Replicas = 3
	sts.Spec.Replicas = ptr.To(cluster.Spec.Replicas)
	setStartPublication(cluster, sts)
	cluster.Generation = 2
	sts.Annotations[constants.AnnotationClusterGeneration] = "2"
	m := &Manager{voterRolloutGuard: renderingRetryGuard{}}
	id := m.newRollingPublicationID(sts, cluster, "attempt")
	require.Equal(t, "vp1.2.600.attempt.aad5e60e0ce90e4e8c26f185423346446479bb290950d6841a95dce6354d0e0f", id)
	cluster.Status.Upgrade.ExecutionID = id
	require.True(t, m.executionTemplateObserved(sts, cluster))
	cluster.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 180}}
	require.Equal(t, 10*time.Minute, rollingReadinessDeadline(cluster), "a pending edit cannot extend the accepted deadline")

	for _, tc := range []struct {
		name   string
		change func(*api.OpenBaoCluster, *appsv1.StatefulSet)
	}{
		{"wrong owner", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) { s.OwnerReferences[0].UID = "foreign-cluster" }},
		{"lost proof", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			delete(s.Annotations, constants.AnnotationOpenBaoOwnerUID)
		}},
		{"recreated", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) { s.UID = "new-statefulset" }},
		{"unobserved", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) { s.Generation++ }},
		{"revision", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) { s.Status.UpdateRevision = "changed-revision" }},
		{"stored template", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Spec.Template.Spec.Containers[0].Args = []string{"-log-level=debug"}
		}},
		{"replicas", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) { s.Spec.Replicas = ptr.To(int32(1)) }},
		{"fingerprint", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRolloutTemplate] = strings.Repeat("b", 64)
		}},
		{"retry hold", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRetryHold] = "true"
		}},
		{"repair", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterTemplateRepair] = s.Annotations[constants.AnnotationVoterRolloutTemplate]
			s.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType
		}},
		{"older source", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationClusterGeneration] = "1"
		}},
		{"future source", func(_ *api.OpenBaoCluster, s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationClusterGeneration] = "4"
		}},
		{"malformed ID", func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.Upgrade.ExecutionID = rollingExecutionPrefix + "bad"
		}},
		{"changed attempt", func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.Upgrade.ExecutionID = strings.Replace(id, "attempt", "next", 1)
		}},
		{"changed deadline", func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.Upgrade.ExecutionID = strings.Replace(id, ".600.", ".1200.", 1)
		}},
		{"new version", func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) { c.Spec.Version = "2.7.3" }},
		{"new image", func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) { c.Spec.Image = "mirror.example.org/openbao:2.6.2" }},
		{"new count", func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) { c.Spec.Replicas++ }},
		{"failed", func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.Upgrade.Failure = &api.ControllerErrorStatus{Reason: "PodTimeout"}
		}},
		{"completed", func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.Upgrade.CompletedAt = ptr.To(metav1.Now())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s := cluster.DeepCopy(), sts.DeepCopy()
			tc.change(c, s)
			require.False(t, m.executionTemplateObserved(s, c), "a current generation cannot override drift")
			c.Generation++
			require.False(t, m.executionTemplateObserved(s, c), "a pending edit cannot override drift")
		})
	}
	for _, attempt := range []string{"", "previous-operator", "retry"} {
		c := cluster.DeepCopy()
		c.Status.Upgrade.ExecutionID = attempt
		require.True(t, m.executionTemplateObserved(sts, c))
		c.Generation++
		require.False(t, m.executionTemplateObserved(sts, c))
	}
}

func TestRollingStartRequiresVoterPublication(t *testing.T) {
	for name, change := range map[string]func(*appsv1.StatefulSet){
		"missing": func(s *appsv1.StatefulSet) { delete(s.Annotations, constants.AnnotationVoterRolloutTemplate) },
		"malformed": func(s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationVoterRolloutTemplate] = strings.Repeat("z", 64)
		},
		"wrong target": func(s *appsv1.StatefulSet) { s.Annotations[constants.AnnotationVoterTemplateVersion] = "2.6.1" },
		"wrong image":  func(s *appsv1.StatefulSet) { s.Annotations[constants.AnnotationResolvedMainImage] = "unpublished" },
		"unobserved":   func(s *appsv1.StatefulSet) { s.Generation++ },
		"unowned":      func(s *appsv1.StatefulSet) { s.OwnerReferences = nil },
	} {
		t.Run(name, func(t *testing.T) {
			cluster, objects := rollingLifecycleObjects(false)
			sts := objects[0].(*appsv1.StatefulSet)
			cluster.Spec.Replicas = 3
			sts.Spec.Replicas = ptr.To(cluster.Spec.Replicas)
			setStartPublication(cluster, sts)
			change(sts)
			c := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).WithObjects(cluster, sts).
				WithStatusSubresource(&api.OpenBaoCluster{}).Build()
			m := &Manager{client: c, reader: c, adminOpsMutator: testAdminOpsMutator(c), voterRolloutGuard: renderingRetryGuard{}}
			require.ErrorIs(t, m.startUpgradeExecutionIfNeeded(t.Context(), logr.Discard(), cluster, nil, "rolling"), errPartitionRetry)
			require.Nil(t, cluster.Status.Upgrade)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
			require.Zero(t, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		})
	}
}

func TestRollingStartWithdrawnAfterPartitionLock(t *testing.T) {
	cluster, objects := rollingLifecycleObjects(false)
	c := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).WithObjects(append(objects, cluster)...).
		WithStatusSubresource(&api.OpenBaoCluster{}).Build()
	key := client.ObjectKeyFromObject(cluster)
	m := &Manager{client: c, reader: c}
	m.adminOpsMutator = func(ctx context.Context, obj *api.OpenBaoCluster, fn func(*api.OpenBaoCluster) error, policy adminops.OwnershipPolicy) error {
		latest := &api.OpenBaoCluster{}
		require.NoError(t, c.Get(ctx, key, latest))
		latest.Spec.Version = latest.Status.CurrentVersion
		latest.Generation++
		require.NoError(t, c.Update(ctx, latest))
		return testAdminOpsMutator(c)(ctx, obj, fn, policy)
	}
	require.ErrorIs(t, m.startUpgradeExecutionIfNeeded(t.Context(), logr.Discard(), cluster, nil, "rolling"), errPartitionRetry)
	require.Nil(t, cluster.Status.Upgrade)
	live := &api.OpenBaoCluster{}
	require.NoError(t, c.Get(t.Context(), key, live))
	require.Equal(t, live.Status.CurrentVersion, live.Spec.Version)
	require.Nil(t, live.Status.Upgrade)
}
