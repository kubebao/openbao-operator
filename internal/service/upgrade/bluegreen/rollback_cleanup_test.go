package bluegreen

import (
	"context"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

func rollbackDataClaim(cluster *openbaov1alpha1.OpenBaoCluster, name string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: cluster.Namespace, UID: types.UID(name + "-uid"),
		Labels: resourceidentity.Labels(cluster), Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
	}}
}

func TestRollbackCleanupWaitsForTerminatingPodsAndRetiresData(t *testing.T) {
	t.Parallel()
	cluster := newPhaseMachineCluster()
	cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseRollbackCleanup
	cluster.Status.BlueGreen.GreenReplicas = cluster.Spec.Replicas
	cluster.Status.BlueGreen.OperationID = "bg-v2-rollback"
	bg := cluster.Status.BlueGreen
	started := metav1.Now()
	bg.RollbackReason, bg.RollbackStartTime, bg.RollbackAttempt = "retire candidate", &started, 2
	green := rollbackDataClaim(cluster, "data-example-green-0")
	green.Finalizers = []string{"test.example/hold"}
	blue := rollbackDataClaim(cluster, "data-example-blue-0")
	cache := rollbackDataClaim(cluster, "example-acme-cache")
	pod := newRevisionPod(cluster, deploymentNameSuffix, "example-green-0")
	now := metav1.Now()
	pod.DeletionTimestamp, pod.Finalizers = &now, []string{"test.example/hold"}
	scheme := newBlueGreenTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).
		WithObjects(cluster, succeededExecutorJobWithRunID(cluster, ActionRemoveGreenPeers, rollbackRunID(cluster.Status.BlueGreen)), green, blue, cache, pod).Build()
	m := &Manager{client: c, reader: c, scheme: scheme, clusterOps: &clusterOpsStub{ok: true, podName: "example-blue-0"}}

	for range 2 {
		outcome, err := m.handlePhaseRollbackCleanup(t.Context(), logr.Discard(), cluster)
		require.NoError(t, err)
		require.Equal(t, phaseOutcomeRequeueAfter, outcome.kind)
		require.Equal(t, openbaov1alpha1.PhaseRollbackCleanup, cluster.Status.BlueGreen.Phase)
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(green), green))
		require.Nil(t, green.DeletionTimestamp, "Terminating Pod still protects its data")
	}
	pod.Finalizers = nil
	require.NoError(t, c.Update(t.Context(), pod))
	for range 2 {
		outcome, err := m.handlePhaseRollbackCleanup(t.Context(), logr.Discard(), cluster)
		require.NoError(t, err)
		require.Equal(t, phaseOutcomeRequeueAfter, outcome.kind)
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(green), green))
		require.NotNil(t, green.DeletionTimestamp)
		require.Equal(t, deploymentNameSuffix, cluster.Status.BlueGreen.GreenRevision)
		require.Equal(t, &started, bg.RollbackStartTime)
		require.Equal(t, "retire candidate", bg.RollbackReason)
		require.EqualValues(t, 2, bg.RollbackAttempt)
	}
	green.Finalizers = nil
	require.NoError(t, c.Update(t.Context(), green))
	outcome, err := m.handlePhaseRollbackCleanup(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.Equal(t, phaseOutcomeDone, outcome.kind)
	require.Equal(t, openbaov1alpha1.PhaseIdle, cluster.Status.BlueGreen.Phase)
	require.Equal(t, openbaov1alpha1.UpgradeRolledBack, outcome.observation.Outcome)
	require.Nil(t, bg.RollbackStartTime)
	require.Empty(t, bg.RollbackReason)
	require.Zero(t, bg.RollbackAttempt)
	for _, preserved := range []*corev1.PersistentVolumeClaim{blue, cache} {
		got := &corev1.PersistentVolumeClaim{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(preserved), got))
		require.Equal(t, preserved.UID, got.UID)
		require.Nil(t, got.DeletionTimestamp)
	}
}

func TestRollbackCannotUseRequestedSizeForMissingGreen(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cluster := newPhaseMachineCluster()
	bg := cluster.Status.BlueGreen
	bg.Phase, bg.OperationID = openbaov1alpha1.PhaseRollbackCleanup, legacyOperationID
	bg.BlueReplicas = 3
	cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationUpgrade, Holder: core.UpgradeOperationLockHolder}
	// The old executor used the three requested voters. Its success cannot
	// account for Green ordinals 3 and 4 when the original count is lost.
	removal := succeededExecutorJobWithRunID(cluster, ActionRemoveGreenPeers, rollbackRunID(cluster.Status.BlueGreen))
	objects := make([]client.Object, 0, 7)
	objects = append(objects, cluster, removal)
	for i := range 5 {
		objects = append(objects, rollbackDataClaim(cluster, fmt.Sprintf("data-example-green-%d", i)))
	}
	scheme := newBlueGreenTestScheme(t)
	cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(objects...).Build()
	m := &Manager{client: cli, reader: cli, scheme: scheme, clusterOps: &clusterOpsStub{ok: true, podName: "example-blue-0"}}
	_, err := m.Reconcile(ctx, logr.Discard(), cluster)
	claims := &corev1.PersistentVolumeClaimList{}
	require.NoError(t, cli.List(ctx, claims))
	require.Len(t, claims.Items, 5)
	require.ErrorContains(t, err, "recover Green target")
	require.Zero(t, bg.GreenReplicas)
	require.NotNil(t, cluster.Status.OperationLock)
	require.Equal(t, openbaov1alpha1.PhaseRollbackCleanup, bg.Phase)
}

func TestRollbackPersistsRecoveredCountBeforeCheckingRemoval(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cluster := newPhaseMachineCluster()
	bg := cluster.Status.BlueGreen
	bg.Phase, bg.OperationID = openbaov1alpha1.PhaseRollbackCleanup, legacyOperationID
	bg.BlueReplicas = cluster.Spec.Replicas
	cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationUpgrade, Holder: core.UpgradeOperationLockHolder}
	removal := succeededExecutorJobWithRunID(cluster, ActionRemoveGreenPeers, rollbackRunID(cluster.Status.BlueGreen))
	sts := executionTestStatefulSet(cluster, bg.GreenRevision, 5, cluster.Spec.Image)
	scheme := newBlueGreenTestScheme(t)
	cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster, removal, sts).Build()
	m := &Manager{client: cli, reader: cli, scheme: scheme, clusterOps: &clusterOpsStub{ok: true, podName: "example-blue-0"}}
	_, err := m.Reconcile(ctx, logr.Discard(), cluster)
	require.NoError(t, err)
	require.EqualValues(t, 5, bg.GreenReplicas)
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.NoError(t, cli.Status().Update(ctx, cluster))
	restarted := cluster.DeepCopy()
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(cluster), restarted))
	_, err = m.Reconcile(ctx, logr.Discard(), restarted)
	require.ErrorContains(t, err, "Green membership")
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.NotNil(t, restarted.Status.OperationLock)
}

func TestDiscardBeforeGreenPublication(t *testing.T) {
	t.Parallel()
	cluster := newPhaseMachineCluster()
	cluster.Spec.Image = ""
	cluster.Spec.Upgrade.Requests = &openbaov1alpha1.UpgradeRequestConfig{Rollback: "2026-03-10T12:06:00Z"}
	bg := cluster.Status.BlueGreen
	bg.OperationID = "bg-prepublish"
	bg.GreenRevision = upgrade.RequestedGreenRevision(&cluster.Spec)
	core.CaptureBlueGreenTarget(cluster)
	require.Equal(t, resourceidentity.OpenBaoSpecImage(cluster), bg.GreenImage)
	// An older controller recorded the omitted input verbatim.
	bg.GreenImage = ""
	cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationUpgrade, Holder: core.UpgradeOperationLockHolder}
	peerRemoval := succeededExecutorJobWithRunID(cluster, ActionRemoveGreenPeers, rollbackRunID(cluster.Status.BlueGreen))
	scheme := newBlueGreenTestScheme(t)
	cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster, peerRemoval).Build()
	start := func() *Manager {
		return &Manager{client: cli, reader: cli, scheme: scheme, clusterOps: &clusterOpsStub{ok: true, podName: "example-blue-0"}}
	}
	original := start()
	cluster.Spec.Version = "2.6.1" // An edit before Green exists must not replace the target.
	require.NoError(t, original.ensureExecutionState(t.Context(), cluster))
	var ack upgrade.RequestAcknowledgements
	handled, _, err := original.handleManualRollbackRequest(logr.Discard(), cluster, &ack)
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, cluster.Spec.Upgrade.Requests.Rollback, ack.Rollback)
	require.Equal(t, openbaov1alpha1.PhaseRollbackCleanup, bg.Phase)
	require.NotNil(t, cluster.Status.OperationLock)

	resumed := cluster.DeepCopy()
	resumed.Spec.Version = "2.6.2"
	restart := start()
	require.NoError(t, restart.ensureExecutionState(t.Context(), resumed))
	require.Equal(t, bg.GreenVersion, resumed.Status.BlueGreen.GreenVersion)
	_, err = restart.handlePhaseRollbackCleanup(t.Context(), logr.Discard(), resumed)
	require.NoError(t, err)
	require.Equal(t, openbaov1alpha1.PhaseIdle, resumed.Status.BlueGreen.Phase)
	require.Nil(t, resumed.Status.OperationLock)
}

func TestManualDiscardWaitsForPeerRemovalAndStorage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cluster := newPhaseMachineCluster()
	bg := cluster.Status.BlueGreen
	bg.Phase, bg.OperationID = openbaov1alpha1.PhaseSyncing, "bg-v2-discard"
	core.CaptureBlueGreenTarget(cluster)
	cluster.Spec.Upgrade.Requests = &openbaov1alpha1.UpgradeRequestConfig{Rollback: "2026-03-10T12:05:00Z"}
	cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationUpgrade, Holder: core.UpgradeOperationLockHolder}
	sts := newManagedCleanupStatefulSet(cluster, bg.GreenRevision)
	sts.Spec.Replicas = &bg.GreenReplicas
	claim := rollbackDataClaim(cluster, "data-example-green-0")
	peerRemoval := succeededExecutorJobWithRunID(cluster, ActionRemoveGreenPeers, rollbackRunID(cluster.Status.BlueGreen))
	completed := peerRemoval.Status.DeepCopy()
	peerRemoval.Status.Conditions = nil
	peerRemoval.Status.Succeeded = 0
	peerRemoval.Status.Active = 1
	scheme := newBlueGreenTestScheme(t)
	cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(cluster, sts, claim, peerRemoval).Build()
	restart := func() *Manager {
		return &Manager{client: cli, reader: cli, scheme: scheme, clusterOps: &clusterOpsStub{ok: true, podName: "example-blue-0"}}
	}
	var ack upgrade.RequestAcknowledgements
	handled, result, err := restart().handleManualRollbackRequest(logr.Discard(), cluster, &ack)
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, cluster.Spec.Upgrade.Requests.Rollback, ack.Rollback)
	require.Positive(t, result.RequeueAfter)
	require.Equal(t, openbaov1alpha1.PhaseRollbackCleanup, bg.Phase)
	require.NotNil(t, cluster.Status.OperationLock)
	resume := func() {
		t.Helper()
		cluster = cluster.DeepCopy()
		mgr := restart()
		require.NoError(t, mgr.ensureExecutionState(ctx, cluster))
		_, err := mgr.handlePhaseRollbackCleanup(ctx, logr.Discard(), cluster)
		require.NoError(t, err)
	}
	resume()
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(claim), claim))
	peerRemoval.Status = *completed
	require.NoError(t, cli.Status().Update(ctx, peerRemoval))
	resume()
	require.True(t, apierrors.IsNotFound(cli.Get(ctx, client.ObjectKeyFromObject(sts), sts)))
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(claim), claim))
	require.Equal(t, openbaov1alpha1.PhaseRollbackCleanup, cluster.Status.BlueGreen.Phase)
	resume()
	require.True(t, apierrors.IsNotFound(cli.Get(ctx, client.ObjectKeyFromObject(claim), claim)))
	require.NotNil(t, cluster.Status.OperationLock)
	resume()
	require.Equal(t, openbaov1alpha1.PhaseIdle, cluster.Status.BlueGreen.Phase)
	require.Nil(t, cluster.Status.OperationLock)
	restart().recordBlueGreenUpgradeStart(logr.Discard(), cluster)
	require.NotEqual(t, bg.OperationID, cluster.Status.BlueGreen.OperationID)
}
func TestDiscardCannotRaceJoin(t *testing.T) {
	t.Parallel()
	cluster := newPhaseMachineCluster()
	cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseRollbackCleanup
	cluster.Status.BlueGreen.GreenReplicas = cluster.Spec.Replicas
	join := succeededExecutorJob(cluster, ActionJoinGreenNonVoters)
	join.Labels = map[string]string{constants.LabelOpenBaoCluster: cluster.Name, constants.LabelOpenBaoComponent: upgrade.ComponentUpgrade}
	join.Annotations["openbao.org/upgrade-action"] = string(ActionJoinGreenNonVoters)
	join.Status.Active = 1
	cli := fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).WithObjects(join).Build()
	mgr := &Manager{reader: cli}
	outcome, err := mgr.handlePhaseRollbackCleanup(t.Context(), logr.Discard(), cluster)
	require.NoError(t, err)
	require.Equal(t, phaseOutcomeRequeueAfter, outcome.kind)
	join.Status.Active = 0
	require.NoError(t, cli.Status().Update(t.Context(), join))
	running, err := mgr.forwardJobRunning(t.Context(), cluster)
	require.NoError(t, err)
	require.False(t, running)
}

func TestRetireRollbackGreenDataOwnershipAndReferences(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		alter      func(*openbaov1alpha1.OpenBaoCluster, *corev1.PersistentVolumeClaim) []client.Object
		wantErr    bool
		wantDelete bool
	}{
		{name: "owned discarded data", wantDelete: true},
		{name: "claim outside removal bounds", alter: func(c *openbaov1alpha1.OpenBaoCluster, _ *corev1.PersistentVolumeClaim) []client.Object {
			return []client.Object{rollbackDataClaim(c, "data-example-green-4")}
		}, wantErr: true},
		{name: "another cluster UID", alter: func(_ *openbaov1alpha1.OpenBaoCluster, p *corev1.PersistentVolumeClaim) []client.Object {
			p.Annotations[constants.AnnotationOpenBaoOwnerUID] = "other"
			return nil
		}, wantErr: true},
		{name: "unmanaged claim", alter: func(_ *openbaov1alpha1.OpenBaoCluster, p *corev1.PersistentVolumeClaim) []client.Object {
			delete(p.Labels, constants.LabelAppManagedBy)
			return nil
		}, wantErr: true},
		{name: "Blue equals Green", alter: func(c *openbaov1alpha1.OpenBaoCluster, _ *corev1.PersistentVolumeClaim) []client.Object {
			c.Status.BlueGreen.BlueRevision = deploymentNameSuffix
			return nil
		}, wantErr: true},
		{name: "not rollback cleanup", alter: func(c *openbaov1alpha1.OpenBaoCluster, _ *corev1.PersistentVolumeClaim) []client.Object {
			c.Status.BlueGreen.Phase = openbaov1alpha1.PhaseSyncing
			return nil
		}, wantErr: true},
		{name: "read pool cannot be Green", alter: func(c *openbaov1alpha1.OpenBaoCluster, _ *corev1.PersistentVolumeClaim) []client.Object {
			c.Status.BlueGreen.GreenRevision = "read"
			return nil
		}, wantErr: true},
		{name: "foreign terminating mount", alter: func(c *openbaov1alpha1.OpenBaoCluster, p *corev1.PersistentVolumeClaim) []client.Object {
			now := metav1.Now()
			return []client.Object{&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "foreign", Namespace: c.Namespace, DeletionTimestamp: &now, Finalizers: []string{"test.example/hold"}}, Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: p.Name}}}}}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newPhaseMachineCluster()
			cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseRollbackCleanup
			cluster.Status.BlueGreen.GreenReplicas = cluster.Spec.Replicas
			claim := rollbackDataClaim(cluster, "data-example-green-0")
			objects := []client.Object{claim}
			if tc.alter != nil {
				objects = append(objects, tc.alter(cluster, claim)...)
			}
			for _, name := range []string{"data-example-blue-0", "data-example-green-01", "data-example-greenish-0", "data-example-green-0-copy", "example-acme-cache", "example-audit"} {
				objects = append(objects, rollbackDataClaim(cluster, name))
			}
			c := fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).WithObjects(objects...).Build()
			m := &Manager{client: c, reader: c}
			done, err := m.retireRollbackGreenData(t.Context(), cluster)
			require.Equal(t, tc.wantErr, err != nil, "error=%v", err)
			require.False(t, done)
			err = c.Get(t.Context(), client.ObjectKeyFromObject(claim), &corev1.PersistentVolumeClaim{})
			require.Equal(t, tc.wantDelete, apierrors.IsNotFound(err))
			for _, object := range objects[1:] {
				if _, ok := object.(*corev1.PersistentVolumeClaim); ok {
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(object), &corev1.PersistentVolumeClaim{}))
				}
			}
		})
	}
}

func TestRetireRollbackGreenStatefulSetGuards(t *testing.T) {
	t.Parallel()
	for _, owned := range []bool{false, true} {
		t.Run(map[bool]string{false: "foreign", true: "owned"}[owned], func(t *testing.T) {
			cluster := newPhaseMachineCluster()
			cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseRollbackCleanup
			cluster.Status.BlueGreen.GreenReplicas = cluster.Spec.Replicas
			sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "example-green", Namespace: cluster.Namespace, UID: "green-sts", Finalizers: []string{"test.example/hold"}}}
			sts.Spec.Replicas = &cluster.Spec.Replicas
			if owned {
				proof := succeededExecutorJob(cluster, ActionJoinGreenNonVoters)
				sts.OwnerReferences, sts.Annotations = proof.OwnerReferences, proof.Annotations
				sts.Spec.Template.Labels = map[string]string{constants.LabelOpenBaoRevision: deploymentNameSuffix}
			}
			claim := rollbackDataClaim(cluster, "data-example-green-0")
			c := fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).WithObjects(sts, claim).Build()
			m := &Manager{client: c, reader: c}
			for range 2 {
				done, err := m.retireRollbackGreenData(t.Context(), cluster)
				require.False(t, done)
				require.Equal(t, !owned, err != nil, "error=%v", err)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(claim), claim))
				require.Nil(t, claim.DeletionTimestamp)
			}
		})
	}
}

func TestRetireRollbackDataUsesDeletePreconditions(t *testing.T) {
	t.Parallel()
	cluster := newPhaseMachineCluster()
	cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseRollbackCleanup
	cluster.Status.BlueGreen.GreenReplicas = cluster.Spec.Replicas
	claim := rollbackDataClaim(cluster, "data-example-green-0")
	c := fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).WithObjects(claim).Build()
	writer := interceptor.NewClient(c, interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		o := (&client.DeleteOptions{}).ApplyOptions(opts)
		require.NotNil(t, o.Preconditions)
		require.Equal(t, obj.GetUID(), *o.Preconditions.UID)
		require.Equal(t, obj.GetResourceVersion(), *o.Preconditions.ResourceVersion)
		return apierrors.NewConflict(corev1.Resource("persistentvolumeclaims"), obj.GetName(), nil)
	}})
	m := &Manager{client: writer, reader: c}
	done, err := m.retireRollbackGreenData(t.Context(), cluster)
	require.False(t, done)
	require.True(t, apierrors.IsConflict(err))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(claim), claim))
}

func TestRollbackCleanupRequiresRemovedPeersAndBlueLeader(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		removed, leader bool
	}{
		{name: "removal still running", leader: true},
		{name: "Blue leader unavailable", removed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newPhaseMachineCluster()
			cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseRollbackCleanup
			cluster.Status.BlueGreen.GreenReplicas = cluster.Spec.Replicas
			job := succeededExecutorJobWithRunID(cluster, ActionRemoveGreenPeers, rollbackRunID(cluster.Status.BlueGreen))
			if !tc.removed {
				job.Status.Conditions = nil
				job.Status.Succeeded = 0
			}
			claim := rollbackDataClaim(cluster, "data-example-green-0")
			scheme := newBlueGreenTestScheme(t)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(job, claim).Build()
			m := &Manager{client: c, reader: c, scheme: scheme, clusterOps: &clusterOpsStub{ok: tc.leader, podName: "example-blue-0"}}
			outcome, err := m.handlePhaseRollbackCleanup(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Equal(t, phaseOutcomeRequeueAfter, outcome.kind)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(claim), claim))
			require.Nil(t, claim.DeletionTimestamp)
		})
	}
}
