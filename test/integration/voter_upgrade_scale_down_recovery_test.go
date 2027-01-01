//go:build integration

package integration

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func (f *voterScaleDownFixture) updateVersion(t *testing.T, version string) {
	t.Helper()
	f.cluster.Spec.Version = version
	f.cluster.Spec.Image = "openbao/openbao:" + version
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
}

func TestVoterUpgradeHoldsPublicationForSnapshot(t *testing.T) {
	f := newVoterScaleDownFixture(t, 5)
	key := client.ObjectKeyFromObject(f.cluster)
	configKey := client.ObjectKey{Namespace: key.Namespace, Name: resourceidentity.ConfigMapName(f.cluster)}
	original := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, configKey, original))
	f.cluster.Spec.Replicas = 3
	f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
	f.cluster.Spec.Backup = &api.BackupSchedule{Schedule: "0 0 * * *", JWTAuthRole: "backup",
		Target: api.BackupTarget{Endpoint: "https://minio.example", Bucket: testBackupBucket}}
	f.cluster.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyRollingUpdate, PreUpgradeSnapshot: true}
	f.updateVersion(t, scaleDownTargetVersion)
	requireUnchanged := func() {
		t.Helper()
		current := &appsv1.StatefulSet{}
		require.NoError(t, k8sClient.Get(ctx, key, current))
		require.Equal(t, f.original.Generation, current.Generation)
		require.Equal(t, f.original.Spec, current.Spec)
		require.Equal(t, f.original.Annotations[constants.AnnotationVoterRolloutTemplate], current.Annotations[constants.AnnotationVoterRolloutTemplate])
		cm := &corev1.ConfigMap{}
		require.NoError(t, k8sClient.Get(ctx, configKey, cm))
		require.Equal(t, original.UID, cm.UID)
		require.Equal(t, original.Data, cm.Data)
		require.Empty(t, f.raft.steps)
	}
	// Rebuild on every pass. A candidate is ready for the rolling operation,
	// but no configuration or template can change before approval.
	prepare := func() portworkload.UpgradeCandidate {
		t.Helper()
		var next portworkload.UpgradeCandidate
		require.NoError(t, k8sClient.Get(ctx, key, f.cluster))
		_, err := app.NewInfraReconciler(f.deps).WithCandidate(&next).Reconcile(ctx, logr.Discard(), f.cluster)
		require.NoError(t, err)
		require.NotNil(t, next.PublishVoters)
		requireUnchanged()
		return next
	}
	stale := prepare()
	for _, p := range []*api.RollingPreparation{
		nil,
		{PoolUID: string(stale.Voters.UID), TargetHash: "different-workload"},
		{PoolUID: "different-pool", TargetHash: stale.TransitionHash},
	} {
		current := f.cluster.DeepCopy()
		current.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade, Holder: constants.UpgradeLockHolder}
		if p != nil {
			p.Attempt, p.FromVersion, p.TargetVersion = "fixture", current.Status.CurrentVersion, current.Spec.Version
		}
		current.Status.SetRollingPreparation(p)
		_, err := stale.PublishVoters(ctx, logr.Discard(), current, nil)
		require.ErrorIs(t, err, portworkload.ErrVoterRolloutWaiting)
		requireUnchanged()
	}
	f.cluster.Spec.Replicas = 5
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	result, err := stale.PublishVoters(ctx, logr.Discard(), f.cluster, nil)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter, "edited request invalidates earlier preparation")
	stale = prepare()
	current := stale.Voters.DeepCopy()
	current.Status.ReadyReplicas--
	require.NoError(t, k8sClient.Status().Update(ctx, current))
	result, err = stale.PublishVoters(ctx, logr.Discard(), f.cluster, nil)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter, "changed workload requires reassessment")
	requireUnchanged()
}

// A rolling attempt requires all selected voters before it can call
// PublishVoters. Exercise growth without granting that callback.
func (f *voterScaleDownFixture) beforeUpgrade(t *testing.T) *appsv1.StatefulSet {
	t.Helper()
	var next portworkload.UpgradeCandidate
	key := client.ObjectKeyFromObject(f.cluster)
	require.NoError(t, k8sClient.Get(ctx, key, f.cluster))
	_, err := app.NewInfraReconciler(f.deps).WithCandidate(&next).Reconcile(ctx, logr.Discard(), f.cluster)
	require.NoError(t, err)
	require.Nil(t, next.PublishVoters, "the operation cannot authorize its own growth prerequisite")
	sts := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, sts))
	return sts
}

func TestGrowthOnServingVersion(t *testing.T) {
	f := newVoterScaleDownFixture(t, 3)
	f.cluster.Spec.Replicas = 5
	f.updateVersion(t, scaleDownTargetVersion)
	grown := f.beforeUpgrade(t)
	want := f.original.Spec.DeepCopy()
	*want.Replicas = 5
	require.Equal(t, *want, grown.Spec, "only the count can change before new voters join")
	require.Equal(t, f.original.Annotations[constants.AnnotationVoterRolloutTemplate], grown.Annotations[constants.AnnotationVoterRolloutTemplate])
	require.Equal(t, grown.Spec, f.beforeUpgrade(t).Spec, "unobserved growth cannot publish a version")
	require.Empty(t, f.raft.steps)
}

func TestGrowthRepairsServingConfig(t *testing.T) {
	f := newVoterScaleDownFixture(t, 3)
	key := client.ObjectKey{Namespace: f.cluster.Namespace, Name: resourceidentity.ConfigMapName(f.cluster)}
	original := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, key, original))
	require.NoError(t, f.operator.Delete(ctx, original))
	f.original.Status.ReadyReplicas--
	require.NoError(t, k8sClient.Status().Update(ctx, f.original))
	f.cluster.Spec.Replicas = 5
	f.updateVersion(t, scaleDownTargetVersion)
	require.Equal(t, f.original.Spec, f.beforeUpgrade(t).Spec, "observe the repair before adding voters")
	recovered := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, key, recovered))
	require.NotEqual(t, original.UID, recovered.UID)
	require.Equal(t, original.Data, recovered.Data)
	require.Equal(t, f.original.Spec, f.beforeUpgrade(t).Spec, "wait for the voter that lost the configuration")
	f.original.Status.ReadyReplicas++
	require.NoError(t, k8sClient.Status().Update(ctx, f.original))
	require.EqualValues(t, 5, *f.beforeUpgrade(t).Spec.Replicas)
}

// OrderedReady cannot create the fifth claim while the fourth voter is
// waiting for its mount. Serving repair must precede both waits.
func TestGrowthRepairsServingMountAfterCountWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		requested int32
		joined    int
	}{
		{"version", 5, 4},
		{"additional growth", 7, 4},
		{"cancel before join", 3, 3},
		{"cancel after join", 3, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, 3)
			createVoterPodsFrom(t, f.original, f.original, 0, scaleDownInitialVersion)
			f.cluster.Spec.Replicas = 5
			f.updateVersion(t, scaleDownTargetVersion)
			grown := f.beforeUpgrade(t)
			require.EqualValues(t, 5, *grown.Spec.Replicas)
			require.Equal(t, f.original.Spec.Template.Spec.Containers[0].Image, grown.Spec.Template.Spec.Containers[0].Image)
			f.observeGrowth(t, grown, 3, 4)
			key := client.ObjectKey{Namespace: f.cluster.Namespace, Name: resourceidentity.ConfigMapName(f.cluster)}
			cm := &corev1.ConfigMap{}
			require.NoError(t, k8sClient.Get(ctx, key, cm))
			want := cm.DeepCopy()
			require.Len(t, want.Data, 1)
			cm.Data = nil
			require.NoError(t, f.operator.Update(ctx, cm))
			pod := &corev1.Pod{}
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: grown.Name + "-3"}, pod))
			pod.Status.Conditions[0].Status = corev1.ConditionFalse
			require.NoError(t, k8sClient.Status().Update(ctx, pod))
			grown.Status.ReadyReplicas = 3
			grown.Status.UpdatedReplicas = 4
			require.NoError(t, k8sClient.Status().Update(ctx, grown))
			f.raft.voters = tc.joined
			if tc.requested != 5 {
				f.cluster.Spec.Replicas = tc.requested
				f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "warn"}
				require.NoError(t, k8sClient.Update(ctx, f.cluster))
				require.Equal(t, grown.Spec, f.beforeUpgrade(t).Spec)
				require.NoError(t, k8sClient.Get(ctx, key, cm))
				require.Empty(t, cm.Data, "a different render cannot replace the serving key")
				f.cluster.Spec.Configuration = nil
				require.NoError(t, k8sClient.Update(ctx, f.cluster))
			}
			require.Equal(t, grown.Spec, f.beforeUpgrade(t).Spec)
			got := &corev1.ConfigMap{}
			require.NoError(t, k8sClient.Get(ctx, key, got))
			require.Equal(t, want.Data, got.Data, "restore the mount before waiting for the fifth voter")
			require.Equal(t, grown.Spec, f.beforeUpgrade(t).Spec, "repair alone does not grant publication")
			pod.Status.Conditions[0].Status = corev1.ConditionTrue
			require.NoError(t, k8sClient.Status().Update(ctx, pod))
			grown.Status.UpdatedReplicas = 5
			f.observeGrowth(t, grown, 4, 5)
			if tc.requested <= 5 {
				published := f.reconcile(t)
				require.Equal(t, f.cluster.Spec.Image, published.Annotations[constants.AnnotationResolvedMainImage])
				require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, published.Spec.UpdateStrategy.Type)
				require.EqualValues(t, 5, *published.Spec.Replicas)
			}
			require.Empty(t, f.raft.steps)
		})
	}
}

func (f *voterScaleDownFixture) observeGrowth(t *testing.T, grown *appsv1.StatefulSet, first, present int32) {
	t.Helper()
	createPoolClaimRange(t, f.cluster, f.cluster.Name, first, present)
	grown.Status.ObservedGeneration = grown.Generation
	grown.Status.Replicas, grown.Status.ReadyReplicas, grown.Status.CurrentReplicas = present, present, present
	require.NoError(t, k8sClient.Status().Update(ctx, grown))
	pods := grown.DeepCopy()
	pods.Spec.Replicas = &present
	createVoterPodsFrom(t, f.original, pods, first, scaleDownInitialVersion)
	f.raft.voters = int(present)
}

func TestUpgradeWaitsForCapacity(t *testing.T) {
	f := newVoterScaleDownFixture(t, 5)
	// The retained fifth voter has not reported its capacity yet.
	pvc := &corev1.PersistentVolumeClaim{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: f.cluster.Namespace, Name: "data-" + f.cluster.Name + "-4"}, pvc))
	pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Mi")}
	require.NoError(t, k8sClient.Status().Update(ctx, pvc))
	f.cluster.Spec.Replicas = 3
	f.updateVersion(t, scaleDownTargetVersion)
	require.Equal(t, f.original.Spec, f.reconcile(t).Spec)
	pvc.Status.Capacity = pvc.Spec.Resources.Requests.DeepCopy()
	pvc.Status.Conditions = []corev1.PersistentVolumeClaimCondition{{
		Type: corev1.PersistentVolumeClaimFileSystemResizePending, Status: corev1.ConditionTrue,
	}}
	require.NoError(t, k8sClient.Status().Update(ctx, pvc))
	require.Equal(t, f.original.Spec, f.reconcile(t).Spec)
	pvc.Status.Conditions = nil
	require.NoError(t, k8sClient.Status().Update(ctx, pvc))
	published := f.reconcile(t)
	require.EqualValues(t, 5, *published.Spec.Replicas)
	require.Equal(t, f.cluster.Spec.Image, published.Annotations[constants.AnnotationResolvedMainImage])
	require.Empty(t, f.raft.steps)
}

type readScaleDownRecorder struct {
	steps [][2]int32
}

func (r *readScaleDownRecorder) RemoveReadReplicaForScaleDown(
	_ context.Context, _ logr.Logger, _ *api.OpenBaoCluster, _ string, from, to int32, _ func(context.Context) error,
) error {
	r.steps = append(r.steps, [2]int32{from, to})
	return nil
}

func (f *voterScaleDownFixture) reportReadyReadPool(t *testing.T) *appsv1.StatefulSet {
	t.Helper()
	cluster := f.cluster
	reader := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(cluster)}
	require.NoError(t, k8sClient.Get(ctx, key, reader))
	require.Equal(t, cluster.Spec.Image, reader.Annotations[constants.AnnotationResolvedMainImage])
	createPoolClaimRange(t, cluster, reader.Name, 0, *reader.Spec.Replicas)
	f.reportSettledPool(t, reader)
	return reader
}

func (f *voterScaleDownFixture) reportSettledPool(t *testing.T, sts *appsv1.StatefulSet) {
	t.Helper()
	reportVoterRollout(t, sts, sts, 0, f.cluster.Spec.Version)
	sts.Status.CurrentRevision, sts.Status.CurrentReplicas = sts.Status.UpdateRevision, *sts.Spec.Replicas
	require.NoError(t, k8sClient.Status().Update(ctx, sts))
}

// Apply a reader-only change. Old Pods can stay Ready and registered until
// the StatefulSet controller replaces them.
func TestReadReplicaTemplateAdoption(t *testing.T) {
	f := newVoterScaleDownFixtureWithSetup(t, 3, func(c *api.OpenBaoCluster) { c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1} })
	c := f.cluster
	f.reportSettledPool(t, f.original)
	pool := f.reportReadyReadPool(t)
	f.raft.readers = 1
	check := func(want metav1.ConditionStatus) {
		t.Helper()
		report := c.DeepCopy()
		sources := app.StatusDependencies{Reader: f.operator, PoolReader: f.operator}
		state, err := sources.GatherState(ctx, logr.Discard(), report)
		require.NoError(t, err)
		app.ApplyStatusPolicy(logr.Discard(), app.StatusPolicyInput{Cluster: report, Original: c, State: state, Now: metav1.Now()})
		for k, status := range map[api.ConditionType]metav1.ConditionStatus{
			api.ConditionReadReplicasReady: metav1.ConditionTrue, api.ConditionReadReplicaTemplateCurrent: want} {
			got := meta.FindStatusCondition(report.Status.Conditions, string(k))
			require.NotNil(t, got)
			require.Equal(t, c.Generation, got.ObservedGeneration)
			require.Equal(t, status, got.Status, "%s: %s", k, got.Message)
		}
	}
	check(metav1.ConditionTrue)
	c.Spec.ReadReplicas.Template = &api.ReadReplicaTemplateConfig{Metadata: &api.PodMetadataConfig{Labels: map[string]string{"pool-edit": "changed"}}}
	require.NoError(t, k8sClient.Update(ctx, c))
	check(metav1.ConditionFalse)
	f.reconcile(t)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(pool), pool))
	require.Equal(t, "changed", pool.Spec.Template.Labels["pool-edit"])
	pool.Status.ObservedGeneration = pool.Generation
	pool.Status.UpdatedReplicas = 0
	pool.Status.UpdateRevision = "edited"
	require.NoError(t, k8sClient.Status().Update(ctx, pool))
	check(metav1.ConditionFalse)

	pod := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: pool.Namespace, Name: pool.Name + "-0"}, pod))
	stsClient := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:statefulset-controller")
	require.NoError(t, stsClient.Delete(ctx, pod, client.GracePeriodSeconds(0)))
	reportVoterRolloutRevision(t, pool, pool, 0, c.Spec.Version, "edited")
	pool.Status.CurrentRevision, pool.Status.CurrentReplicas = pool.Status.UpdateRevision, 1
	require.NoError(t, k8sClient.Status().Update(ctx, pool))
	check(metav1.ConditionTrue)
}

func TestReaderRegistrationDuringVoterReduction(t *testing.T) {
	f := newVoterScaleDownFixtureWithSetup(t, 5, func(c *api.OpenBaoCluster) {
		c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 2}
	})
	f.reportSettledPool(t, f.original)
	reader := f.reportReadyReadPool(t)
	f.raft.readers = 2
	reads := &readScaleDownRecorder{}
	f.deps.ScaleDown.ReadReplicaRuntime = reads
	c := f.cluster
	// The public report describes requested readers only.
	c.Spec.ReadReplicas.Replicas = 1
	c.Spec.Replicas = 3
	require.NoError(t, k8sClient.Update(ctx, c))
	updateClusterStatus(t, c, func(s *api.OpenBaoClusterStatus) {
		one := int32(1)
		s.ReadReplicas = &api.ReadReplicaStatus{DesiredReplicas: one, ReadyReplicas: &one, RegisteredReplicas: &one}
	})
	// Report the first voter decrement. Leave the second one pending.
	voters := f.reconcile(t)
	require.EqualValues(t, 4, *voters.Spec.Replicas)
	f.raft.voters = 4
	voters.Status.ObservedGeneration = voters.Generation
	voters.Status.Replicas, voters.Status.ReadyReplicas, voters.Status.UpdatedReplicas, voters.Status.CurrentReplicas = 4, 4, 4, 4
	require.NoError(t, k8sClient.Status().Update(ctx, voters))
	voters = f.reconcile(t)
	require.EqualValues(t, 3, *voters.Spec.Replicas)
	f.raft.voters = 3
	require.EqualValues(t, 4, voters.Status.Replicas)
	f.reconcile(t)
	require.Empty(t, reads.steps)
	key := client.ObjectKey{Namespace: c.Namespace, Name: resourceidentity.ServiceAccountName(c) + "-role"}
	role := &rbacv1.Role{}
	require.NoError(t, k8sClient.Get(ctx, key, role))
	for _, rule := range role.Rules {
		if slices.Contains(rule.Resources, "pods") && slices.Contains(rule.Verbs, "patch") {
			require.Contains(t, rule.Verbs, "update")
			require.Contains(t, rule.ResourceNames, voters.Name+"-3")
			require.Contains(t, rule.ResourceNames, reader.Name+"-1")
			require.NotContains(t, rule.ResourceNames, reader.Name+"-2")
			return
		}
	}
	t.Fatal("missing pod registration rule")
}

func TestInterruptedReadScaleDownBeforeVoterRemoval(t *testing.T) {
	f := newVoterScaleDownFixture(t, 5)
	cluster := f.cluster
	cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 2}
	reads := &readScaleDownRecorder{}
	f.deps.ScaleDown.ReadReplicaRuntime = reads
	require.NoError(t, k8sClient.Update(ctx, cluster))
	f.reportSettledPool(t, f.reconcile(t))
	reader := f.reportReadyReadPool(t)
	key := client.ObjectKeyFromObject(reader)

	cluster.Spec.ReadReplicas.Replicas = 1
	require.NoError(t, k8sClient.Update(ctx, cluster))
	f.failReplicaPatch(t, reader.Name)
	require.Equal(t, [][2]int32{{2, 1}}, reads.steps)
	f.raft.readers = 1
	require.NoError(t, k8sClient.Get(ctx, key, reader))
	markDepartingPodUnavailable(t, f.operator, reader, true)

	// A new voter reduction must not get ahead of the interrupted reader write.
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	cluster.Spec.Replicas = 3
	require.NoError(t, k8sClient.Update(ctx, cluster))
	before := f.raft.configReads
	voters := f.reconcile(t)
	require.Empty(t, f.raft.steps)
	require.EqualValues(t, 5, *voters.Spec.Replicas)
	require.Equal(t, 2, f.raft.configReads-before)
	require.Equal(t, [][2]int32{{2, 1}}, reads.steps)
	recovered := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, recovered))
	want := reader.Spec.DeepCopy()
	*want.Replicas = 1
	require.Equal(t, *want, recovered.Spec)
}

// Stop exactly at the prepared count change. An apply failure would exercise
// template publication, which now runs separately from Raft removal.
func (f *voterScaleDownFixture) failReplicaPatch(t *testing.T, name string) {
	t.Helper()
	failure := apierrors.NewServiceUnavailable("injected StatefulSet replica patch failure")
	blocked := f.deps
	blocked.Kubernetes.Client = interceptor.NewClient(f.operator, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			sts, ok := obj.(*appsv1.StatefulSet)
			if !ok || sts.Name != name {
				return c.Patch(ctx, obj, patch, opts...)
			}
			payload, err := patch.Data(sts)
			require.NoError(t, err)
			require.JSONEq(t, fmt.Sprintf(`{"metadata":{"uid":%q,"resourceVersion":%q},"spec":{"replicas":%d}}`,
				sts.UID, sts.ResourceVersion, *sts.Spec.Replicas-1), string(payload))
			return failure
		},
	})
	err := reconcilePreparedPools(blocked, f.cluster)
	require.ErrorIs(t, err, failure)
}

func (f *voterScaleDownFixture) failStatefulSetApply(t *testing.T, name string) {
	t.Helper()
	f.injectStatefulSetError(t, name, apierrors.NewServiceUnavailable("injected StatefulSet apply failure"), false)
}

func (f *voterScaleDownFixture) injectStatefulSetError(t *testing.T, name string, failure error, commit bool) {
	t.Helper()
	blocked := f.deps
	blocked.Kubernetes.Client = interceptor.NewClient(f.operator, interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration,
			opts ...client.ApplyOption,
		) error {
			if o, ok := obj.(client.Object); ok && o.GetName() == name &&
				o.GetObjectKind().GroupVersionKind().Kind == "StatefulSet" {
				if commit {
					if err := c.Apply(ctx, obj, opts...); err != nil {
						return err
					}
				}
				return failure
			}
			return c.Apply(ctx, obj, opts...)
		},
	})
	err := reconcilePreparedPools(blocked, f.cluster)
	require.ErrorIs(t, err, failure)
}

func TestInterruptedDecrementPrecedesMountRepair(t *testing.T) {
	f := newVoterScaleDownFixture(t, 5)
	f.reportSettledPool(t, f.original)
	f.cluster.Spec.Replicas = 3
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	f.failReplicaPatch(t, f.original.Name)
	f.raft.voters = 4
	f.updateVersion(t, scaleDownTargetVersion)
	markDepartingPodUnavailable(t, f.operator, f.original, false)
	key := client.ObjectKey{Namespace: f.cluster.Namespace, Name: resourceidentity.ConfigMapName(f.cluster)}
	cm := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(ctx, key, cm))
	require.NoError(t, f.operator.Delete(ctx, cm))
	expected := f.original.Spec.DeepCopy()
	*expected.Replicas = 4
	require.Equal(t, *expected, f.beforeUpgrade(t).Spec)
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, cm)), "an interrupted decrement changes only the replica count")
	require.Equal(t, [][2]int32{{5, 4}}, f.raft.steps)
}

func TestVoterUpgradeRecoversPreviousReduction(t *testing.T) {
	f := newVoterScaleDownFixture(t, 5)
	f.reportSettledPool(t, f.original)
	// Interrupt the count write on A. The StatefulSet still reports five
	// ready Pods when the request to upgrade arrives.
	f.cluster.Spec.Replicas = 3
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	f.failReplicaPatch(t, f.original.Name)
	require.Equal(t, [][2]int32{{5, 4}}, f.raft.steps)
	f.updateVersion(t, scaleDownTargetVersion)
	f.raft.voters = 3
	require.Equal(t, f.original.Spec, f.reconcile(t).Spec, "two missing peers cannot establish the decrement")
	f.raft.voters = 4
	got := f.reconcile(t)
	expected := f.original.Spec.DeepCopy()
	*expected.Replicas = 4
	require.Equal(t, *expected, got.Spec)
	require.Equal(t, f.original.Annotations, got.Annotations)
	require.Equal(t, *expected, f.reconcile(t).Spec)

	got.Status.ObservedGeneration = got.Generation
	got.Status.Replicas, got.Status.ReadyReplicas, got.Status.CurrentReplicas, got.Status.UpdatedReplicas = 4, 4, 4, 4
	require.NoError(t, k8sClient.Status().Update(ctx, got))
	upgrade := f.reconcile(t)
	require.EqualValues(t, 4, *upgrade.Spec.Replicas)
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, upgrade.Spec.UpdateStrategy.Type)
	require.Equal(t, scaleDownTargetVersion, upgrade.Annotations[constants.AnnotationVoterTemplateVersion])
	require.Equal(t, [][2]int32{{5, 4}}, f.raft.steps)
}

func markDepartingPodUnavailable(t *testing.T, operator client.Client, sts *appsv1.StatefulSet, terminating bool) {
	t.Helper()
	key := client.ObjectKey{Namespace: sts.Namespace, Name: fmt.Sprintf("%s-%d", sts.Name, *sts.Spec.Replicas-1)}
	victim := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, key, victim))
	victim.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, k8sClient.Status().Update(ctx, victim))
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.ReadyReplicas--
	if terminating {
		before := victim.DeepCopy()
		victim.Finalizers = append(victim.Finalizers, "test.openbao.org/hold")
		require.NoError(t, operator.Patch(ctx, victim, client.MergeFrom(before)))
		t.Cleanup(func() {
			base := victim.DeepCopy()
			victim.Finalizers = before.Finalizers
			require.NoError(t, operator.Patch(ctx, victim, client.MergeFrom(base)))
		})
		require.NoError(t, operator.Delete(ctx, victim, client.Preconditions{UID: &victim.UID}))
		require.NoError(t, k8sClient.Get(ctx, key, victim))
		require.NotNil(t, victim.DeletionTimestamp)
		sts.Status.CurrentReplicas--
	}
	require.NoError(t, k8sClient.Status().Update(ctx, sts))
}
