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
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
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

func TestRollingExecutionDefersDesiredPools(t *testing.T) {
	cluster, objects := rollingLifecycleObjects(true)
	sts := objects[0].(*appsv1.StatefulSet)
	cluster.Spec.Replicas = 3
	cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 2}
	sts.Spec.Replicas = ptr.To(cluster.Spec.Replicas)
	setStartPublication(cluster, sts)
	m := &Manager{voterRolloutGuard: renderingRetryGuard{}}
	bindAttempt(cluster, m.newRollingPublicationID(sts, cluster, "attempt"), upgrade.RollingRequest(cluster))
	accepted := upgrade.RollingRequest(cluster)
	require.Same(t, cluster, upgrade.RollingExecution(cluster))
	cluster.Generation++
	cluster.Spec.Version, cluster.Spec.Image = "2.7.3", "openbao/openbao:2.7.3"
	cluster.Spec.Paused = true
	cluster.Spec.ReadReplicas = nil
	cluster.Spec.Replicas = 5
	pending := cluster.DeepCopy()
	active := upgrade.RollingExecution(cluster)
	require.Equal(t, accepted, upgrade.RollingRequest(active))
	require.True(t, active.Spec.Paused)
	require.Equal(t, pending.Generation, active.Generation)
	require.Equal(t, upgradeResume, decideUpgrade(active).action)
	require.True(t, m.executionTemplateObserved(sts, active))
	active.Status.Upgrade.Inputs.Replicas++
	require.False(t, sameRollingStep(active.Status.Upgrade, cluster.Status.Upgrade))
	require.Equal(t, pending, cluster)
	cluster.Status.Upgrade.Inputs = nil
	require.Equal(t, upgradeHoldTarget, decideUpgrade(upgrade.RollingExecution(cluster)).action)
	cluster.Status.Upgrade.Failure = &api.ControllerErrorStatus{Reason: "PodTimeout"}
	cluster.Spec.Upgrade = &api.UpgradeConfig{Requests: &api.UpgradeRequestConfig{Retry: "new-attempt"}}
	require.Equal(t, upgradeWaitForRetry, decideUpgrade(upgrade.RollingExecution(cluster)).action)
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
			s.Annotations[constants.AnnotationVoterRetryHold] = voterRetryHoldValue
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
			c.Status.Upgrade.ExecutionID = "vp1.bad"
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

func TestSingleVoterKeepsAcceptedRequestAfterRelease(t *testing.T) {
	ctx := t.Context()
	cluster, objects := rollingLifecycleObjects(false)
	sts := objects[0].(*appsv1.StatefulSet)
	setStartPublication(cluster, sts)
	cluster.Spec.Image = "openbao/openbao:2.6.2"
	cluster.Status.Initialized = true
	c := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).WithObjects(cluster, sts).
		WithStatusSubresource(&api.OpenBaoCluster{}).Build()
	m := &Manager{client: c, reader: c, adminOpsMutator: testAdminOpsMutator(c)}
	require.NoError(t, m.startUpgradeExecutionIfNeeded(ctx, logr.Discard(), cluster, nil, "rolling", ""))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 1, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(0))
	require.NoError(t, c.Update(ctx, sts))

	accepted := upgrade.RollingRequest(cluster)
	cluster.Spec.Version, cluster.Spec.Image = revisedUpgradeTarget, constants.GetOpenBaoImage(revisedUpgradeTarget)
	cluster.Spec.Replicas = 3
	cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	cluster.Generation++
	require.NoError(t, c.Update(ctx, cluster))

	// A new controller only knows what the API retained.
	live := &api.OpenBaoCluster{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), live))
	active := upgrade.RollingExecution(live)
	require.Equal(t, "2.6.2", active.Spec.Version)
	require.Equal(t, accepted, upgrade.RollingRequest(active))
	require.Equal(t, upgradeResume, decideUpgrade(active).action)
	require.Equal(t, revisedUpgradeTarget, live.Spec.Version)
	require.Equal(t, cluster.Generation, active.Generation)
}

func TestRollingStartBeforeReduction(t *testing.T) {
	testStartBeforeResize(t, 5, 3)
}

func TestRollingStartBeforePromotedGrowth(t *testing.T) {
	testStartBeforeResize(t, 3, 5)
}

func testStartBeforeResize(t *testing.T, serving, desired int32) {
	t.Helper()
	ctx := t.Context()
	cluster, objects := rollingLifecycleObjects(false)
	cluster.Status.Initialized = true
	cluster.Spec.Replicas = desired
	sts := objects[0].(*appsv1.StatefulSet)
	sts.Spec.Replicas = ptr.To(serving)
	if desired > serving {
		cluster.Status.BlueGreen = &api.BlueGreenStatus{BlueRevision: "green", Phase: api.PhaseIdle}
		cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
		sts.Name = portworkload.StableVoterStatefulSetName(cluster)
	}
	setStartPublication(cluster, sts)
	sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(max(serving, desired))
	scheme := newScheme()
	f := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster, sts, testClusterCASecret(cluster))
	for i := range serving {
		pod := readyRollingTestPod(cluster, int(i), i == 0)
		pod.Name = portworkload.StableVoterPodName(cluster, i)
		pod.Labels["statefulset.kubernetes.io/pod-name"] = pod.Name
		f.WithObjects(pod)
	}
	c := f.Build()
	m := newManagerWithClientFactory(c, scheme, nil, rollingTestClientFactory(), nil).
		WithVoterRolloutGuard(renderingRetryGuard{}).WithAdminOpsStatusMutator(testAdminOpsMutator(c))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.NoError(t, m.verifyClusterHealth(ctx, logr.Discard(), cluster))
	require.NoError(t, m.startUpgradeExecutionIfNeeded(ctx, logr.Discard(), cluster, nil, "rolling", ""))
	require.Equal(t, desired, cluster.Spec.Replicas)
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Equal(t, desired, cluster.Spec.Replicas)
	require.Equal(t, serving, cluster.Status.Upgrade.CurrentPartition)
	require.Equal(t, serving, cluster.Status.Upgrade.Inputs.Replicas)
	require.True(t, upgrade.RollingPublicationBound(cluster.Status.Upgrade))
	require.True(t, m.executionTemplateObserved(sts, cluster), "the first pass still sees the desired count")
	for _, requested := range []int32{3, 5, 7} {
		cluster.Spec.Replicas = requested
		cluster.Generation++
		active := upgrade.RollingExecution(cluster)
		require.True(t, m.executionTemplateObserved(sts, active))
		require.NoError(t, m.verifyClusterHealth(ctx, logr.Discard(), active))
		require.Equal(t, requested, cluster.Spec.Replicas)
	}

	// A count change on the StatefulSet invalidates the accepted publication.
	sts.Spec.Replicas = ptr.To(desired)
	require.False(t, m.executionTemplateObserved(sts, upgrade.RollingExecution(cluster)))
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
			require.ErrorIs(t, m.startUpgradeExecutionIfNeeded(t.Context(), logr.Discard(), cluster, nil, "rolling", ""), errPartitionRetry)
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
	require.ErrorIs(t, m.startUpgradeExecutionIfNeeded(t.Context(), logr.Discard(), cluster, nil, "rolling", ""), errPartitionRetry)
	require.Nil(t, cluster.Status.Upgrade)
	live := &api.OpenBaoCluster{}
	require.NoError(t, c.Get(t.Context(), key, live))
	require.Equal(t, live.Status.CurrentVersion, live.Spec.Version)
	require.Nil(t, live.Status.Upgrade)
}

func TestReaderWaitHonorsPublishedDeadline(t *testing.T) {
	ctx := t.Context()
	cluster := readReplicaRollingTestCluster(1)
	cluster.Spec.Version = "2.6.2"
	cluster.Status.Initialized = true
	cluster.Status.CurrentVersion = "2.6.1"
	published := publishedVoters(cluster)
	setStartPublication(cluster, published)
	published.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(3))
	guard := renderingRetryGuard{}
	pub, ok := guard.ObserveVoterUpgrade(cluster, published)
	require.True(t, ok)
	cluster.Status.Upgrade = &api.UpgradeProgress{
		FromVersion: cluster.Status.CurrentVersion, TargetVersion: cluster.Spec.Version, CurrentPartition: 3,
		ExecutionID: upgrade.NewRollingPublicationID(cluster, published, pub, "attempt", 10*time.Minute),
		StartedAt:   ptr.To(metav1.NewTime(time.Now().Add(-11 * time.Minute))),
	}
	require.True(t, upgrade.MatchesRollingPublication(cluster, published, pub))
	// A replacement with the same template cannot satisfy the original
	// receipt, even with healthy readers on that exact image.
	published.UID = "replaced"
	readers := convergedReadReplicaStatefulSet(cluster)
	pod := readyReadReplicaTestPod(cluster, 0)
	readers.Spec.Template.Spec.Containers[0].Image = published.Spec.Template.Spec.Containers[0].Image
	pod.Spec.Containers[0].Image = published.Spec.Template.Spec.Containers[0].Image
	cluster.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 180}}
	scheme := newScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster, published,
		readyRollingTestPod(cluster, 0, true), readyRollingTestPod(cluster, 1, false), readyRollingTestPod(cluster, 2, false),
		readers, pod, testClusterCASecret(cluster)).Build()
	m := newManagerWithClientFactory(c, scheme, nil, rollingTestClientFactory(), nil).
		WithVoterRolloutGuard(guard).WithAdminOpsStatusMutator(testAdminOpsMutator(c))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.False(t, m.executionTemplateObserved(published, cluster))
	_, err := m.Reconcile(ctx, logr.Discard(), cluster)
	require.ErrorContains(t, err, "10m0s")
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.NotNil(t, cluster.Status.Upgrade.Failure)
	require.Equal(t, upgrade.ReasonPodNotReady, cluster.Status.Upgrade.Failure.Reason)
	require.EqualValues(t, 3, cluster.Status.Upgrade.CurrentPartition)
}

func TestRollingRetryKeepsPublicationBinding(t *testing.T) {
	for _, observed := range []bool{false, true} {
		t.Run(map[bool]string{false: "controller catching up", true: "observed"}[observed], func(t *testing.T) {
			cluster, objects := rollingLifecycleObjects(true)
			sts := objects[0].(*appsv1.StatefulSet)
			cluster.Spec.Replicas = 3
			sts.Spec.Replicas = ptr.To(cluster.Spec.Replicas)
			setStartPublication(cluster, sts)
			cluster.Spec.Upgrade = &api.UpgradeConfig{Requests: &api.UpgradeRequestConfig{Retry: "new-attempt"}}
			m := &Manager{voterRolloutGuard: renderingRetryGuard{}}
			original := m.newRollingPublicationID(sts, cluster, "attempt")
			require.NotEmpty(t, original)
			progress := cluster.Status.Upgrade
			progress.ExecutionID = original
			progress.Failure = &api.ControllerErrorStatus{Reason: "PodTimeout"}
			if !observed {
				sts.Generation++
			}
			c := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).WithObjects(cluster, sts).
				WithStatusSubresource(&api.OpenBaoCluster{}).Build()
			m.client, m.reader, m.adminOpsMutator = c, c, testAdminOpsMutator(c)
			current := &api.OpenBaoCluster{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), current))
			err := m.patchRetryStatus(t.Context(), current, "new-attempt", current.Spec.Replicas)
			var got api.OpenBaoCluster
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), &got))
			if !observed {
				require.ErrorIs(t, err, errPartitionRetry)
				require.NotEmpty(t, upgrade.PendingRequests(&got).Retry)
				require.NotNil(t, got.Status.Upgrade.Failure)
				require.Equal(t, original, got.Status.Upgrade.ExecutionID)
				return
			}
			require.NoError(t, err)
			require.Empty(t, upgrade.PendingRequests(&got).Retry)
			require.NotEqual(t, original, got.Status.Upgrade.ExecutionID)
			require.True(t, upgrade.RollingPublicationBound(got.Status.Upgrade))
			require.True(t, m.executionTemplateObserved(sts, &got))
			sts.Status.UpdateRevision = "drift"
			require.False(t, m.executionTemplateObserved(sts, &got))
		})
	}
}
