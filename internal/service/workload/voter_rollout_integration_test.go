//go:build integration

package workload

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestVoterTemplateRolloutRealAPI(t *testing.T) {
	environment := &envtest.Environment{}
	config, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	live, err := client.NewWithWatch(config, client.Options{Scheme: testScheme})
	require.NoError(t, err)
	ctx, logger := t.Context(), logr.Discard()
	require.NoError(t, live.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "voter-rollout"}}))
	require.NoError(t, live.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "voter-rollout"}}))
	t.Run("adopt-installed-pool", func(t *testing.T) { testAdoptInstalledPool(t, live, "existing") })
	t.Run("adopt-joined-pool", func(t *testing.T) { testAdoptInstalledPool(t, live, "joined") })
	t.Run("adopt-reader", func(t *testing.T) { testAdoptInstalledPool(t, live, "reader") })
	t.Run("separate-growth", func(t *testing.T) { testSeparateGrowth(t, live, 3, false) })
	t.Run("separate-growth-upgrade", func(t *testing.T) { testSeparateGrowth(t, live, 3, true) })
	t.Run("single-growth-upgrade", func(t *testing.T) { testSeparateGrowth(t, live, 1, true) })
	for _, n := range []int32{1, 3} {
		for _, pinned := range []bool{false, true} {
			t.Run(fmt.Sprintf("growth-after-promotion-%d-pinned-%t", n, pinned), func(t *testing.T) { testGrowthAfterPromotion(t, live, n, pinned) })
		}
	}
	testSingleVoterScaleUp(t, live)
	t.Run("scale-down-under-frozen-target", func(t *testing.T) { testFrozenScaleDown(t, live) })
	t.Run("single-voter-handoff", func(t *testing.T) {
		for _, tc := range []singleVoterHandoffCase{
			{name: "configuration"},
			{name: "new-image", changeImage: true},
			{name: "published-image", changeImage: true, published: true},
			{name: "reverted-image", published: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				testSingleVoterHandoff(t, live, tc)
			})
		}
	})
	cluster := newMinimalCluster("bao", "voter-rollout")
	cluster.Spec.TLS.Enabled = false
	cluster.Generation = 1
	cluster.Status.Initialized = true
	cluster.Status.CurrentVersion = cluster.Spec.Version
	spec := StatefulSetSpec{Name: cluster.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 3}
	seedVoterClaims(t, live, cluster, spec.Name, spec.Replicas)
	m := NewManager(live, testScheme, "")
	require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
	sts := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Name}
	require.NoError(t, live.Get(ctx, key, sts))
	sts.Status = appsv1.StatefulSetStatus{Replicas: 3, ObservedGeneration: sts.Generation, CurrentRevision: "old", UpdateRevision: "old", ReadyReplicas: 3, UpdatedReplicas: 3}
	require.NoError(t, live.Status().Update(ctx, sts))
	cluster.Spec.Probes = &openbaov1alpha1.ProbeConfig{Startup: &openbaov1alpha1.StartupProbeConfig{FailureThreshold: 61}}
	cluster.Generation++
	require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
	require.NoError(t, live.Get(ctx, key, sts))
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.EqualValues(t, 61, sts.Spec.Template.Spec.Containers[0].StartupProbe.FailureThreshold)
	fingerprint := sts.Annotations[constants.AnnotationVoterRolloutTemplate]
	require.NotEmpty(t, fingerprint)
	require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, fingerprint, sts.Annotations[constants.AnnotationVoterRolloutTemplate], "API defaults must not create a new rollout on every reconcile")
	sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(2))
	require.NoError(t, live.Update(ctx, sts))
	sts.Status = appsv1.StatefulSetStatus{Replicas: 3, ObservedGeneration: sts.Generation, CurrentRevision: "old", UpdateRevision: rolloutNewRevision, ReadyReplicas: 3, UpdatedReplicas: 1}
	require.NoError(t, live.Status().Update(ctx, sts))
	observer := healthyVoterMembership(sts.Name)
	m.WithRaftMembershipReader(observer)
	for ordinal := 0; ordinal < 3; ordinal++ {
		name, revision := fmt.Sprintf("bao-%d", ordinal), "old"
		if ordinal == 2 {
			revision = rolloutNewRevision
		}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace, Labels: map[string]string{appsv1.StatefulSetRevisionLabel: revision},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: cluster.Spec.Image}}}}
		require.NoError(t, live.Create(ctx, pod))
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}
		require.NoError(t, live.Status().Update(ctx, pod))
	}
	peer := observer.state.Servers["bao-2"]
	peer.LastIndex = 10
	peer.Healthy = false
	observer.state.Servers["bao-2"] = peer
	_, err = m.ReconcileVoterRollout(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, live.Get(ctx, key, sts))
	require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	peer.LastIndex = 2000
	peer.Healthy = true
	observer.state.Servers["bao-2"] = peer
	_, err = m.ReconcileVoterRollout(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, live.Get(ctx, key, sts))
	observation := sts.Annotations[constants.AnnotationVoterRolloutObservation]
	require.NotEmpty(t, observation)
	require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, observation, sts.Annotations[constants.AnnotationVoterRolloutObservation], "SSA must retain the independent health observation")
	require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition, "SSA must retain an in-flight partition")
	peer.LastContact = "4ms"
	observer.state.Servers["bao-2"] = peer
	_, err = m.ReconcileVoterRollout(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, live.Get(ctx, key, sts))
	require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition, "aging alone must retain the partition")
	observation = sts.Annotations[constants.AnnotationVoterRolloutObservation]
	require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, observation, sts.Annotations[constants.AnnotationVoterRolloutObservation], "SSA retains the amended contact observation")
	peer.LastContact = "2ms"
	observer.state.Servers["bao-2"] = peer
	_, err = NewManager(live, testScheme, "").WithRaftMembershipReader(observer).ReconcileVoterRollout(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, live.Get(ctx, key, sts))
	require.EqualValues(t, 1, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)

	// Finish the current rollout before testing another desired template.
	sts.Status.CurrentRevision = sts.Status.UpdateRevision
	sts.Status.ObservedGeneration = sts.Generation
	require.NoError(t, live.Status().Update(ctx, sts))

	// A failed lock must prevent the new template from reaching the API server.
	blocked := interceptor.NewClient(live, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if _, ok := obj.(*appsv1.StatefulSet); ok {
			return apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "statefulsets"}, obj.GetName(), fmt.Errorf("concurrent partition write"))
		}
		return c.Patch(ctx, obj, patch, opts...)
	}})
	cluster.Spec.Probes.Startup.FailureThreshold = 62
	cluster.Generation++
	err = NewManager(blocked, testScheme, "").WithReader(live).EnsureStatefulSet(ctx, logger, cluster, "fixture", spec)
	require.True(t, apierrors.IsConflict(err), "lock conflicts must remain retryable: %v", err)
	require.NoError(t, live.Get(ctx, key, sts))
	require.EqualValues(t, 61, sts.Spec.Template.Spec.Containers[0].StartupProbe.FailureThreshold)

	cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{CurrentPartition: 2, TargetVersion: cluster.Spec.Version,
		Failure: &openbaov1alpha1.ControllerErrorStatus{Reason: "failed-upgrade"}}
	require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, "corrected-config", spec))
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	require.Nil(t, sts.Spec.UpdateStrategy.RollingUpdate)
	require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterRetryHold])
	require.EqualValues(t, 62, sts.Spec.Template.Spec.Containers[0].StartupProbe.FailureThreshold)
	beforeCheckpoint := sts.DeepCopy()
	const checkpoint = `{"version":1,"pods":[]}`
	sts.Annotations[constants.AnnotationVoterRetryReset] = checkpoint
	require.NoError(t, live.Patch(ctx, sts, client.MergeFrom(beforeCheckpoint), client.FieldOwner(constants.FieldOwnerVoterRollout)))
	require.NoError(t, m.EnsureStatefulSet(ctx, logger, cluster, "corrected-config", spec))
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type, "SSA must not release a held retry")
	require.Equal(t, checkpoint, sts.Annotations[constants.AnnotationVoterRetryReset])
	require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterRetryHold])
}

type singleVoterHandoffCase struct {
	name                   string
	changeImage, published bool
}

func testSingleVoterHandoff(t *testing.T, live client.WithWatch, tc singleVoterHandoffCase) {
	t.Helper()
	ctx, logger := t.Context(), logr.Discard()
	cluster := newMinimalCluster("handoff-"+tc.name, "voter-rollout")
	cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{PreUpgradeSnapshot: true}
	cluster.Spec.TLS.Enabled = false
	cluster.Spec.Image = "openbao/openbao@sha256:" + strings.Repeat("a", 64)
	cluster.Spec.Replicas = 1
	cluster.Generation = 1
	cluster.Status.Initialized = true
	cluster.Status.CurrentVersion = cluster.Spec.Version
	cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
	cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseIdle, BlueControllerRevision: "old"}
	cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{ControllerRevision: "old"})
	spec := StatefulSetSpec{Name: portworkload.StableVoterStatefulSetName(cluster), Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 1}
	seedVoterClaims(t, live, cluster, spec.Name, spec.Replicas)
	key := client.ObjectKeyFromObject(cluster)
	key.Name = spec.Name
	sts := &appsv1.StatefulSet{}
	publish := func(revision string) {
		t.Helper()
		require.NoError(t, NewManager(live, testScheme, "").EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
		require.NoError(t, live.Get(ctx, key, sts))
		sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, Replicas: 1, ReadyReplicas: 1,
			CurrentReplicas: 1, CurrentRevision: "old", UpdateRevision: revision}
		if revision == sts.Status.CurrentRevision {
			sts.Status.UpdatedReplicas = 1
		}
		require.NoError(t, live.Status().Update(ctx, sts))
	}
	publish("old")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: sts.Name + "-0", Namespace: cluster.Namespace,
		Labels:          map[string]string{appsv1.StatefulSetRevisionLabel: "old"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: sts.Spec.Template.Spec.Containers[0].Image}}}}
	require.NoError(t, live.Create(ctx, pod))
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}
	require.NoError(t, live.Status().Update(ctx, pod))
	cluster.Spec.Probes = &openbaov1alpha1.ProbeConfig{Startup: &openbaov1alpha1.StartupProbeConfig{FailureThreshold: 62}}
	cluster.Generation++
	publish(rolloutNewRevision)
	// The previous controller has already converted this workload to RollingUpdate.
	// Seed the full partition it leaves on a divergent template.
	held := portworkload.WithPartition(sts, 1)
	require.NoError(t, live.Update(ctx, held))
	held.Status.ObservedGeneration = held.Generation
	require.NoError(t, live.Status().Update(ctx, held))
	for range 2 {
		publish(rolloutNewRevision)
		require.EqualValues(t, 1, portworkload.VoterPartition(sts))
		_, err := NewManager(live, testScheme, "").ReconcileVoterRollout(ctx, logger, cluster)
		require.NoError(t, err)
		require.NoError(t, live.Get(ctx, key, sts))
		require.EqualValues(t, 1, portworkload.VoterPartition(sts), "replaying a verified handoff must retain the only voter")
	}
	next := "openbao/openbao@sha256:" + strings.Repeat("b", 64)
	if tc.published {
		// The image edit can reach the locked template before the expansion.
		spec.Image = next
		cluster.Generation++
		publish(rolloutNewRevision)
		require.Equal(t, next, sts.Spec.Template.Spec.Containers[0].Image)
		require.EqualValues(t, 1, portworkload.VoterPartition(sts))
		spec.Image = ""
	}
	cluster.Spec.Replicas = 3
	spec.Replicas = 3
	cluster.Generation++
	cluster.Spec.PodMetadata = &openbaov1alpha1.PodMetadataConfig{Annotations: map[string]string{"example.org/change": tc.name}}
	if tc.changeImage {
		spec.Image = next
	}
	// Verify the original voter before changing the replica count.
	before := sts.ResourceVersion
	unavailable := interceptor.NewClient(live, interceptor.Funcs{Get: func(
		ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
	) error {
		if _, ok := obj.(*corev1.Pod); ok {
			return apierrors.NewServiceUnavailable("voter lookup interrupted")
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	err := NewManager(live, testScheme, "").WithReader(unavailable).EnsureStatefulSet(ctx, logger, cluster, "fixture", spec)
	require.True(t, apierrors.IsServiceUnavailable(err), "lookup failed: %v", err)
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, before, sts.ResourceVersion)
	// Interrupt the write after the lock. A new manager must recover from the published count of one.
	previous := sts.DeepCopy()
	blocked := blockVoterPublication(live)
	err = NewManager(blocked, testScheme, "").WithReader(live).EnsureStatefulSet(ctx, logger, cluster, "fixture", spec)
	require.True(t, apierrors.IsServiceUnavailable(err), "publication failed: %v", err)
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	require.EqualValues(t, 1, portworkload.VoterPartition(sts))
	require.EqualValues(t, 1, *sts.Spec.Replicas)
	require.Equal(t, previous.Spec.Template, sts.Spec.Template)
	require.Equal(t, previous.Annotations[constants.AnnotationClusterGeneration], sts.Annotations[constants.AnnotationClusterGeneration])
	expectedImage := pod.Spec.Containers[0].Image
	if spec.Image != "" {
		expectedImage = spec.Image
	}
	for range 2 {
		require.NoError(t, NewManager(live, testScheme, "").EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
		require.NoError(t, live.Get(ctx, key, sts))
		require.EqualValues(t, 3, *sts.Spec.Replicas)
		require.EqualValues(t, 1, portworkload.VoterPartition(sts))
		require.Equal(t, fmt.Sprint(cluster.Generation), sts.Annotations[constants.AnnotationClusterGeneration])
		require.Equal(t, tc.name, sts.Spec.Template.Annotations["example.org/change"])
		require.Equal(t, expectedImage, sts.Spec.Template.Spec.Containers[0].Image)
		require.True(t, strings.HasPrefix(sts.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate))
		result, err := NewManager(live, testScheme, "").ReconcileVoterRollout(ctx, logger, cluster)
		require.NoError(t, err)
		require.Zero(t, result.RequeueAfter)
		require.NoError(t, live.Get(ctx, key, sts))
		require.EqualValues(t, 1, portworkload.VoterPartition(sts))
	}
}

// A failed scale must leave a usable publication and an unchanged count.
// If the response is lost after a successful retry, a fresh observation
// must suppress any further increase.
func testSeparateGrowth(t *testing.T, live client.WithWatch, initial int32, upgrade bool) {
	t.Helper()
	ctx := t.Context()
	name := "growth"
	if upgrade {
		name = "upgrade-growth"
	}
	target := initial + 2
	cluster := newMinimalCluster(fmt.Sprintf("%s-%d", name, initial), "voter-rollout")
	cluster.Spec.Replicas = initial
	cluster.Spec.TLS.Enabled = false
	cluster.Generation = 1
	cluster.Status.Initialized, cluster.Status.CurrentVersion = true, cluster.Spec.Version
	spec := StatefulSetSpec{Name: cluster.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: initial}
	seedVotersWithContent(t, live, cluster, spec.Name, spec.Replicas, "", "before")
	key := client.ObjectKeyFromObject(cluster)
	check := func(count int32, source string) *appsv1.StatefulSet {
		t.Helper()
		sts := &appsv1.StatefulSet{}
		require.NoError(t, live.Get(ctx, key, sts))
		require.Equal(t, count, *sts.Spec.Replicas)
		require.Equal(t, computeConfigHash(source), sts.Spec.Template.Annotations[configHashAnnotation])
		cm := &corev1.ConfigMap{}
		volume, found := statefulSetVolume(sts, configVolumeName)
		require.True(t, found)
		require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: volume.ConfigMap.Name}, cm))
		require.Equal(t, source, cm.Data[volume.ConfigMap.Items[0].Key])
		return sts
	}
	err := NewManager(live, testScheme, "").EnsureStatefulSet(ctx, logr.Discard(), cluster, "before", spec)
	require.NoError(t, err)
	before := check(initial, "before")
	before.Status = appsv1.StatefulSetStatus{ObservedGeneration: before.Generation, Replicas: initial, ReadyReplicas: initial,
		CurrentReplicas: initial, UpdatedReplicas: initial, CurrentRevision: "old", UpdateRevision: "old"}
	require.NoError(t, live.Status().Update(ctx, before))
	cluster.Spec.Replicas, spec.Replicas = target, target
	if upgrade {
		cluster.Spec.Version, cluster.Spec.Image = requestedVoterVersion, "openbao/openbao:"+requestedVoterVersion
	}
	cluster.Generation++
	attempts := 0
	writer := interceptor.NewClient(live, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*appsv1.StatefulSet); ok {
				raw, err := patch.Data(obj)
				require.NoError(t, err)
				var body struct{ Spec map[string]any }
				require.NoError(t, json.Unmarshal(raw, &body))
				if _, scale := body.Spec["replicas"]; scale {
					attempts++
					require.JSONEq(t, fmt.Sprintf(`{"metadata":{"uid":%q,"resourceVersion":%q},"spec":{"replicas":%d}}`,
						before.UID, obj.GetResourceVersion(), target), string(raw))
					if attempts == 1 {
						return apierrors.NewConflict(appsv1.Resource("statefulsets"), obj.GetName(), fmt.Errorf("changed"))
					}
					require.NoError(t, c.Patch(ctx, obj, patch, opts...))
					return apierrors.NewServiceUnavailable("reply lost")
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	publish := func() error {
		return NewManager(writer, testScheme, "").WithReader(live).EnsureStatefulSet(ctx, logr.Discard(), cluster, "after", spec)
	}
	// The authority to grow can change after the template commits.
	held := NewManager(writer, testScheme, "").WithReader(live).WithTopologyReader(
		func(context.Context, *openbaov1alpha1.OpenBaoCluster) (*openbaov1alpha1.OpenBaoCluster, error) {
			return nil, apierrors.NewServiceUnavailable("held")
		})
	err = held.EnsureStatefulSet(ctx, logr.Discard(), cluster, "after", spec)
	require.True(t, apierrors.IsServiceUnavailable(err), "%v", err)
	require.Zero(t, attempts)
	check(initial, "after")
	err = publish()
	require.True(t, apierrors.IsConflict(err), "wanted a guarded replica patch: %v", err)
	accepted := check(initial, "after")
	require.GreaterOrEqual(t, portworkload.VoterPartition(accepted), initial)
	if upgrade {
		// The controller can observe the frozen target before the
		// process that lost the replica write resumes.
		require.EqualValues(t, target, portworkload.VoterPartition(accepted))
		accepted.Status.ObservedGeneration = accepted.Generation
		accepted.Status.UpdateRevision = "new"
		accepted.Status.UpdatedReplicas = 0
		require.NoError(t, live.Status().Update(ctx, accepted))

		// Pause and resume after the first replica patch fails. The serving
		// revision can still grow while the new version waits for approval.
		cluster.Generation += 2
		require.Equal(t, VoterChange{Replicas: target, Action: GrowServingVoters}, AssessVoters(cluster, accepted, spec))
		createRetainedVoter(t, live, before, 0)
		publish = func() error {
			return NewManager(writer, testScheme, "").WithReader(live).GrowServingVoters(ctx, logr.Discard(), cluster, accepted, spec, "before")
		}
	}
	err = publish()
	require.True(t, apierrors.IsServiceUnavailable(err), "wanted lost response: %v", err)
	scaled := check(target, "after")
	require.Equal(t, accepted.Spec.Template, scaled.Spec.Template)
	if upgrade {
		require.Equal(t, accepted.Annotations, scaled.Annotations, "growth cannot approve a new generation")
		scaled.Status.ObservedGeneration = scaled.Generation
		scaled.Status.Replicas, scaled.Status.CurrentReplicas, scaled.Status.ReadyReplicas = target, target, target
		require.NoError(t, live.Status().Update(ctx, scaled))
		require.Equal(t, VoterChange{Replicas: target, Action: RefreshVoterUpgrade}, AssessVoters(cluster, scaled, spec))
		require.NoError(t, NewManager(writer, testScheme, "").WithReader(live).EnsureStatefulSet(ctx, logr.Discard(), cluster, "after", spec))
		refreshed := check(target, "after")
		require.Equal(t, "4", refreshed.Annotations[constants.AnnotationClusterGeneration])
		require.NotEmpty(t, refreshed.Annotations[constants.AnnotationVoterRolloutTemplate])
		require.Equal(t, accepted.Annotations[constants.AnnotationVoterRolloutTemplate], refreshed.Annotations[constants.AnnotationVoterRolloutTemplate])
		require.False(t, AssessVoters(cluster, refreshed, spec).RefreshOnly())
	} else {
		require.NoError(t, publish())
	}
	require.Equal(t, scaled.Spec, check(target, "after").Spec)
	require.Equal(t, 2, attempts)
}

func createRetainedVoter(t *testing.T, live client.WithWatch, sts *appsv1.StatefulSet, i int32) {
	t.Helper()
	pod := newRevisionInferencePod(sts, i, true)
	pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.CurrentRevision
	pod.Annotations = sts.Spec.Template.Annotations
	// Keep the admitted initialization inputs. This test API has no service
	// account or claim controller for the pool.
	pod.Spec.ServiceAccountName, pod.Spec.DeprecatedServiceAccount = "default", ""
	for _, claim := range sts.Spec.VolumeClaimTemplates {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: claim.Name, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name + "-" + pod.Name}}})
	}
	require.NoError(t, live.Create(t.Context(), pod))
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}
	require.NoError(t, live.Status().Update(t.Context(), pod))
}

// A promoted voter can still mount a configuration that joins the
// retired Blue pool as a non-voter. Never create an ordinal from it.
func testGrowthAfterPromotion(t *testing.T, live client.WithWatch, n int32, pinned bool) {
	t.Helper()
	ctx := t.Context()
	c := newMinimalCluster(fmt.Sprintf("promoted-%d-%t", n, pinned), "voter-rollout")
	c.Spec.Replicas, c.Generation, c.Spec.TLS.Enabled = n, 1, false
	c.Spec.Version, c.Spec.Image = previousVoterVersion, "openbao/openbao:"+previousVoterVersion
	spec := StatefulSetSpec{Name: c.Name + "-green", Revision: "green", Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: n}
	sts := seedPromotedVoterHandoff(t, live, c, spec)
	key := client.ObjectKeyFromObject(sts)
	if pinned {
		c.Status.BlueGreen.BlueControllerRevision = sts.Status.CurrentRevision
		c.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: spec.Revision, ControllerRevision: sts.Status.CurrentRevision})
	}
	publish := func(content, revision string) {
		t.Helper()
		require.NoError(t, NewManager(live, testScheme, "").EnsureStatefulSet(ctx, logr.Discard(), c, content, spec))
		require.NoError(t, live.Get(ctx, key, sts))
		require.Equal(t, n, *sts.Spec.Replicas)
		sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, Replicas: n, CurrentReplicas: n, ReadyReplicas: n, CurrentRevision: "joining", UpdateRevision: revision}

		require.NoError(t, live.Status().Update(ctx, sts))
	}
	c.Spec.Version, c.Spec.Image = requestedVoterVersion, "openbao/openbao:"+requestedVoterVersion
	c.Spec.Replicas = n + 2
	c.Generation++
	assess := func() {
		t.Helper()
		spec.Replicas = c.Spec.Replicas
		next := AssessVoters(c, sts, spec)
		require.True(t, next.Upgrade(), "start the upgrade on the retained voters before growth, got %+v", next)
		require.Equal(t, n, next.Replicas)
		spec.Replicas = next.Replicas
	}
	for range 2 {
		assess()
		publish("target voter discovery", "target")
		require.GreaterOrEqual(t, portworkload.VoterPartition(sts), n)
		require.Equal(t, c.Spec.Image, portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec))
		require.Empty(t, sts.Annotations[constants.AnnotationVoterTemplateRepair])
		require.Equal(t, computeConfigHash("target voter discovery"), sts.Spec.Template.Annotations[configHashAnnotation])
	}
	if n > 1 {
		m := NewManager(live, testScheme, "")
		_, ok := m.ObserveVoterUpgrade(c, sts)
		require.True(t, ok)
		// Older publications can lack the marker. Only the exact promoted
		// target at the selected count can restore it while growth waits.
		frozen := sts.DeepCopy()
		delete(sts.Annotations, constants.AnnotationVoterRolloutTemplate)
		require.NoError(t, live.Update(ctx, sts))
		for _, content := range []string{"later edit", "target voter discovery"} {
			assess()
			require.ErrorIs(t, m.EnsureStatefulSet(ctx, logr.Discard(), c, content, spec), portworkload.ErrVoterTemplateRolloutPending)
			require.NoError(t, live.Get(ctx, key, sts))
			require.Equal(t, frozen.Spec, sts.Spec)
			if content == "later edit" {
				require.Empty(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate])
			}
		}
		require.Equal(t, frozen.Annotations[constants.AnnotationVoterRolloutTemplate], sts.Annotations[constants.AnnotationVoterRolloutTemplate])
		_, ok = m.ObserveVoterUpgrade(c, sts)
		require.True(t, ok, "recover the exact frozen publication while the promoted voters cannot grow")
	}
	if pinned {
		// A later upgrade uses the same StatefulSet but no longer
		// depends on the retired pool for discovery.
		sts.Status.CurrentRevision = "ordinary-serving"
		spec.Replicas = c.Spec.Replicas
		require.Equal(t, VoterChange{Replicas: n + 2, Action: GrowServingVoters}, AssessVoters(c, sts, spec))
	}
}

func testFrozenScaleDown(t *testing.T, live client.WithWatch) {
	t.Helper()
	ctx, logger := t.Context(), logr.Discard()
	cluster := newMinimalCluster("frozen-scale-down", "voter-rollout")
	cluster.Spec.TLS.Enabled = false
	cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{PreUpgradeSnapshot: true}
	cluster.Spec.Replicas, cluster.Generation = 5, 1
	cluster.Spec.Version, cluster.Spec.Image = requestedVoterVersion, "openbao/openbao:"+requestedVoterVersion
	cluster.Status.CurrentVersion, cluster.Status.Initialized = cluster.Spec.Version, true
	cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
	cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseIdle, BlueControllerRevision: "old"}
	cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{ControllerRevision: "old"})
	spec := StatefulSetSpec{Name: cluster.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 5}
	seedVoterClaims(t, live, cluster, spec.Name, spec.Replicas)
	key := client.ObjectKeyFromObject(cluster)
	sts := &appsv1.StatefulSet{}
	publish := func(revision string) {
		t.Helper()
		require.NoError(t, NewManager(live, testScheme, "").EnsureStatefulSet(ctx, logger, cluster, "fixture", spec))
		require.NoError(t, live.Get(ctx, key, sts))
		require.Equal(t, spec.Replicas, *sts.Spec.Replicas)
		require.Equal(t, cluster.Spec.Image, sts.Spec.Template.Spec.Containers[0].Image)
		require.Equal(t, fmt.Sprint(cluster.Generation), sts.Annotations[constants.AnnotationClusterGeneration])
		sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, Replicas: spec.Replicas,
			ReadyReplicas: spec.Replicas, CurrentReplicas: spec.Replicas, CurrentRevision: "old", UpdateRevision: revision}
		require.NoError(t, live.Status().Update(ctx, sts))
	}
	publish("old")
	for i := range spec.Replicas {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", sts.Name, i), Namespace: sts.Namespace,
			Labels:          map[string]string{appsv1.StatefulSetRevisionLabel: "old"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: cluster.Spec.Image}}}}
		require.NoError(t, live.Create(ctx, pod))
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}
		require.NoError(t, live.Status().Update(ctx, pod))
	}
	cluster.Generation++
	cluster.Spec.Version, cluster.Spec.Image = "2.7.3", "openbao/openbao:2.7.3"
	publish("target")
	require.EqualValues(t, 5, portworkload.VoterPartition(sts))
	require.True(t, portworkload.ValidVoterFingerprint(sts.Annotations[constants.AnnotationVoterRolloutTemplate]))

	// A count edit invalidates the source generation before infrastructure
	// can prepare peer removal. Revalidate at the live count first.
	cluster.Generation++
	cluster.Spec.Replicas = 3
	plan := AssessVoters(cluster, sts, StatefulSetSpec{Replicas: cluster.Spec.Replicas})
	count := plan.Replicas
	require.True(t, plan.RefreshOnly())
	require.EqualValues(t, 5, count)
	publish("target")
	scale := spec
	scale.Replicas = cluster.Spec.Replicas
	require.Equal(t, waitForVoterPublication, readVoterTemplate(sts).planVoterScaleDown(cluster, scale))
	require.True(t, FrozenVoterUpgrade(cluster, sts))

	// Model recovery of an interrupted count patch from an older operator.
	// The count patch alone cannot change the frozen partition.
	cluster.Generation++
	plan = AssessVoters(cluster, sts, StatefulSetSpec{Replicas: cluster.Spec.Replicas})
	count = plan.Replicas
	require.True(t, plan.RefreshOnly())
	require.EqualValues(t, 5, count)
	spec.Replicas = count
	publish("target")
	require.Equal(t, count, portworkload.VoterPartition(sts))
	for _, next := range []int32{4, 3} {
		before := sts.DeepCopy()
		fail := interceptor.NewClient(live, interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return apierrors.NewServiceUnavailable("decrement interrupted")
			},
		})
		require.True(t, apierrors.IsServiceUnavailable(PatchReplicas(ctx, fail, sts, next)))
		require.NoError(t, live.Get(ctx, key, sts))
		require.Equal(t, before.Spec, sts.Spec)
		require.NoError(t, PatchReplicas(ctx, live, sts, next))
		require.NoError(t, live.Get(ctx, key, sts))
		require.Equal(t, next, *sts.Spec.Replicas)
		require.Equal(t, before.Spec.Template, sts.Spec.Template)
		require.EqualValues(t, 5, portworkload.VoterPartition(sts))
		spec.Replicas = next
		sts.Status.ObservedGeneration = sts.Generation
		sts.Status.ReadyReplicas, sts.Status.CurrentReplicas, sts.Status.Replicas = next, next, next
		require.NoError(t, live.Status().Update(ctx, sts))
	}
	publish("target")
	require.EqualValues(t, 3, portworkload.VoterPartition(sts))

	// Withdrawing the target must not turn a rolling configuration change
	// into a retained handoff merely because the cluster once used BlueGreen.
	cluster.Generation++
	cluster.Spec.Version, cluster.Spec.Image = requestedVoterVersion, "openbao/openbao:"+requestedVoterVersion
	cluster.Spec.PodMetadata = &openbaov1alpha1.PodMetadataConfig{Annotations: map[string]string{"example.org/change": "restored"}}
	publish("restored")
	require.NotContains(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate], deferredVoterTemplate)
	require.EqualValues(t, 3, portworkload.VoterPartition(sts))
}

func blockVoterPublication(live client.WithWatch) client.WithWatch {
	return interceptor.NewClient(live, interceptor.Funcs{Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
		if object, ok := obj.(client.Object); ok && object.GetObjectKind().GroupVersionKind().Kind == "StatefulSet" {
			return apierrors.NewServiceUnavailable("interrupted voter publication")
		}
		return c.Apply(ctx, obj, opts...)
	}})
}

func testSingleVoterScaleUp(t *testing.T, live client.WithWatch) {
	t.Helper()
	ctx, logger := t.Context(), logr.Discard()
	for _, active := range []bool{true, false} {
		name := map[bool]string{true: "active-upgrade", false: "withdrawn-scale"}[active]
		t.Run(name, func(t *testing.T) {
			cluster := newMinimalCluster(name, "voter-rollout")
			cluster.Spec.TLS.Enabled = false
			cluster.Spec.Replicas = 1
			cluster.Generation = 1
			cluster.Status.Initialized = true
			cluster.Status.CurrentVersion = cluster.Spec.Version
			seedVoterClaims(t, live, cluster, name, cluster.Spec.Replicas)
			key := client.ObjectKeyFromObject(cluster)
			sts := &appsv1.StatefulSet{}
			publish := func(c client.WithWatch) error {
				spec := StatefulSetSpec{Name: name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: cluster.Spec.Replicas}
				return NewManager(c, testScheme, "").WithReader(live).EnsureStatefulSet(ctx, logger, cluster, "fixture", spec)
			}
			require.NoError(t, publish(live))
			require.NoError(t, live.Get(ctx, key, sts))
			require.Empty(t, sts.Annotations[constants.AnnotationVoterRolloutTemplate])
			if active {
				cluster.Spec.Version = "2.5.0"
				cluster.Spec.Image = "openbao/openbao:2.5.0"
				cluster.Generation++
				require.NoError(t, publish(live))
				require.NoError(t, live.Get(ctx, key, sts))
				require.EqualValues(t, 1, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
				cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{CurrentPartition: 1, TargetVersion: cluster.Spec.Version}
				cluster.Spec.Replicas = 3
				cluster.Generation++
				require.NoError(t, publish(live))
				require.NoError(t, live.Get(ctx, key, sts))
				require.EqualValues(t, 3, *sts.Spec.Replicas)
				require.Equal(t, "3", sts.Annotations[constants.AnnotationClusterGeneration])
				require.EqualValues(t, 1, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
				return
			}

			// Interrupt publication of a larger pool, then withdraw the scale edit.
			cluster.Spec.Probes = &openbaov1alpha1.ProbeConfig{Startup: &openbaov1alpha1.StartupProbeConfig{FailureThreshold: 62}}
			cluster.Spec.Replicas = 3
			cluster.Generation++
			require.True(t, apierrors.IsServiceUnavailable(publish(blockVoterPublication(live))))
			cluster.Spec.Replicas = 1
			cluster.Generation++
			require.NoError(t, publish(live))
			require.NoError(t, live.Get(ctx, key, sts))
			require.EqualValues(t, 1, *sts.Spec.Replicas)
			require.EqualValues(t, 62, sts.Spec.Template.Spec.Containers[0].StartupProbe.FailureThreshold)
			require.EqualValues(t, 0, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		})
	}
}
