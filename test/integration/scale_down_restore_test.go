//go:build integration

package integration

import (
	"context"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/restore"
)

type restoreScaleDownFixture struct {
	*voterScaleDownFixture
	target  *appsv1.StatefulSet
	request *api.OpenBaoRestore
}

func (r *voterScaleDownRecorder) PrepareReadReplicaScaleDown(
	ctx context.Context, logger logr.Logger, c *api.OpenBaoCluster,
	name string, from, to int32, check func(context.Context) error,
) error {
	_, err := r.PrepareScaleDown(ctx, logger, c, name, from, to, check)
	return err
}

func newRestoreScaleDown(t *testing.T, voters int32, reader bool) *restoreScaleDownFixture {
	t.Helper()
	f := newVoterScaleDownFixture(t, voters)
	c := f.cluster
	waitForOpenBaoRestoreAdmissionPolicies(t, c.Namespace)
	c.Finalizers = []string{api.OpenBaoClusterFinalizer}
	target := f.original
	if reader {
		c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 2}
		f.deps.ScaleDown.ReadReplicaRuntime = &f.raft.voterScaleDownRecorder
		require.NoError(t, k8sClient.Update(ctx, c))
		f.reportSettledPool(t, f.reconcile(t))
		target = f.reportReadyReadPool(t)
	} else {
		require.NoError(t, k8sClient.Update(ctx, c))
		f.reportSettledPool(t, target)
	}
	return &restoreScaleDownFixture{voterScaleDownFixture: f, target: target}
}

func (f *restoreScaleDownFixture) requestScaleDown(t *testing.T) {
	t.Helper()
	c := f.cluster
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(c), c))
	if c.Spec.ReadReplicas != nil {
		c.Spec.ReadReplicas.Replicas = 1
	} else {
		c.Spec.Replicas = 1
	}
	require.NoError(t, k8sClient.Update(ctx, c))
}

func (f *restoreScaleDownFixture) restorePass(t *testing.T) {
	t.Helper()
	r := getRestoreModelRequest(t, f.request.Namespace, f.request.Name)
	manager := restore.NewManager(f.operator, k8sScheme, nil, nil, "").WithReader(k8sClient)
	reconcileRestoreModel(t, manager, r, "restore during scale down")
	f.request = getRestoreModelRequest(t, r.Namespace, r.Name)
}

func (f *restoreScaleDownFixture) prepareRestore(t *testing.T) {
	t.Helper()
	f.request = createRestoreModelRequest(t, f.cluster.Namespace, f.cluster.Name,
		restoreLifecycleScenario{Path: restoreLifecycleSuccess, NameSuffix: "scale-down"})
	f.restorePass(t)
	f.restorePass(t)
	require.NotNil(t, f.request.Status.Execution)
	require.Equal(t, api.RestoreExecutionStagePrepared, f.request.Status.Execution.Stage)
	live := getRestoreModelCluster(t, f.cluster.Namespace, f.cluster.Name)
	require.NotNil(t, live.Status.OperationLock)
	require.Equal(t, api.ClusterOperationRestore, live.Status.OperationLock.Operation)
	require.Empty(t, live.Annotations[constants.AnnotationRestoreHold])
}

func (f *restoreScaleDownFixture) checkCount(t *testing.T, count int32) {
	t.Helper()
	var stored appsv1.StatefulSet
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(f.target), &stored))
	require.Equal(t, count, *stored.Spec.Replicas)
	require.Equal(t, f.target.Spec.Template, stored.Spec.Template)
}

func (f *restoreScaleDownFixture) workloadApp() *app.Applications {
	return app.NewApplications(app.ApplicationsConfig{
		Client:              f.operator,
		APIReader:           k8sClient,
		WorkloadReconcilers: []app.SubReconciler{app.NewInfraReconciler(f.deps)},
		WorkloadPolicy:      app.DefaultWorkloadResultPolicy(),
	})
}

func (f *restoreScaleDownFixture) expectWait(t *testing.T, observed *api.OpenBaoCluster) {
	t.Helper()
	result, err := f.workloadApp().ReconcileWorkload(ctx, logr.Discard(), observed.DeepCopy(), observed.DeepCopy(), nil)
	require.NoError(t, err)
	if observed.Annotations[constants.AnnotationRestoreHold] == "" {
		require.Positive(t, result.RequeueAfter)
	}
	live := getRestoreModelCluster(t, f.cluster.Namespace, f.cluster.Name)
	if live.Status.Workload != nil {
		require.Nil(t, live.Status.Workload.LastError)
	}
	f.checkCount(t, *f.target.Spec.Replicas)
}

func TestScaleDownWaitsForRestoreRelease(t *testing.T) {
	installRestoreExecutionPolicy(t)
	installStatefulSetMutationPolicy(t)
	for _, pool := range []string{"voter", scaleDownReader} {
		t.Run(pool, func(t *testing.T) {
			f := newRestoreScaleDown(t, 3, pool == scaleDownReader)
			c := f.cluster
			f.prepareRestore(t)
			f.restorePass(t)
			require.Equal(t, api.RestoreExecutionStageCreated, f.request.Status.Execution.Stage)
			// A count edit after commitment cannot cancel a submitted restore.
			f.requestScaleDown(t)
			require.Equal(t, string(f.request.UID), c.Annotations[constants.AnnotationRestoreHold])
			f.expectWait(t, c)
			f.restorePass(t)
			require.Equal(t, api.RestoreExecutionStageCreated, f.request.Status.Execution.Stage)
			require.Empty(t, f.raft.steps)

			// A terminal Job with no submission claim lets Restore release the hold.
			markRestoreModelJobStatus(t, c.Namespace, f.request.Name, 0, 1)
			f.restorePass(t)
			require.Equal(t, api.RestorePhaseFailed, f.request.Status.Phase)
			require.Equal(t, api.RestoreExecutionStageTerminalObserved, f.request.Status.Execution.Stage)
			f.reconcile(t)
			require.Empty(t, c.Annotations[constants.AnnotationRestoreHold])
			require.Nil(t, c.Status.OperationLock)
			n := *f.target.Spec.Replicas
			require.Equal(t, [][2]int32{{n, n - 1}}, f.raft.steps)
			f.checkCount(t, n-1)
		})
	}
}

func TestScaleDownRejectsReplacedCluster(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	for _, pool := range []string{"voter", scaleDownReader} {
		t.Run(pool, func(t *testing.T) {
			f := newRestoreScaleDown(t, 3, pool == scaleDownReader)
			f.requestScaleDown(t)
			observed := f.cluster
			observed.Finalizers = nil
			require.NoError(t, k8sClient.Update(ctx, observed))
			require.NoError(t, k8sClient.Delete(ctx, observed, client.Preconditions{UID: &observed.UID}))
			replacement := newMinimalClusterObj(observed.Namespace, observed.Name)
			replacement.Spec = *observed.Spec.DeepCopy()
			require.NoError(t, k8sClient.Create(ctx, replacement))
			require.NotEqual(t, observed.UID, replacement.UID)
			updateClusterStatus(t, replacement, func(s *api.OpenBaoClusterStatus) {
				s.Initialized = true
				s.CurrentVersion = replacement.Spec.Version
			})
			// Isolate identity from generation and status checks.
			observed.Generation = replacement.Generation
			before := getRestoreModelCluster(t, replacement.Namespace, replacement.Name)
			_, err := f.workloadApp().ReconcileWorkload(ctx, logr.Discard(), observed, observed.DeepCopy(), nil)
			require.ErrorContains(t, err, "cluster UID changed before status apply")
			after := getRestoreModelCluster(t, replacement.Namespace, replacement.Name)
			require.Equal(t, before.ResourceVersion, after.ResourceVersion)
			require.Equal(t, before.Status, after.Status)
			f.checkCount(t, *f.target.Spec.Replicas)
			require.Empty(t, f.raft.steps)
		})
	}
}

func TestScaleDownFinishesAcknowledgedTwoToOne(t *testing.T) {
	installRestoreExecutionPolicy(t)
	installStatefulSetMutationPolicy(t)
	for _, tc := range []struct {
		name                                         string
		config, conflict, alreadyAbsent, afterBackup bool
	}{
		{name: "ordinary"},
		{name: "pending configuration", config: true},
		{name: "restore after backup", afterBackup: true},
		{name: "restore during patch retry", conflict: true},
		{name: "peer already absent", alreadyAbsent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestoreScaleDown(t, 2, false)
			f.raft.alreadyAbsent = tc.alreadyAbsent
			f.requestScaleDown(t)
			if tc.config {
				f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
				require.NoError(t, k8sClient.Update(ctx, f.cluster))
			}
			if tc.afterBackup {
				f.seedBackupLock(t)
			}
			if tc.conflict {
				f.prepareRestoreDuringPatch(t)
			} else {
				f.raft.afterPrepare = func() {
					if tc.afterBackup {
						f.releaseBackupLock(t)
					}
					f.prepareRestore(t)
					markDepartingPodUnavailable(t, f.target)
				}
			}

			// After a restart a single retained voter cannot prove the old majority.
			// Only the pass that removed the peer can finish this decrement.
			f.reconcile(t)
			require.NotNil(t, f.request)
			require.Equal(t, [][2]int32{{2, 1}}, f.raft.steps)
			if tc.alreadyAbsent {
				f.checkCount(t, 2)
				f.restorePass(t)
				require.Equal(t, api.RestorePhaseFailed, f.request.Status.Phase)
				f.raft.voters = 1
				f.reconcile(t)
				f.checkCount(t, 2)
				require.Len(t, f.raft.steps, 1)
				return
			}
			f.checkCount(t, 1)
			live := getRestoreModelCluster(t, f.cluster.Namespace, f.cluster.Name)
			require.NotNil(t, live.Status.OperationLock)
			require.Equal(t, api.ClusterOperationRestore, live.Status.OperationLock.Operation)
			require.Empty(t, live.Annotations[constants.AnnotationRestoreHold])
			f.restorePass(t)
			require.Equal(t, api.RestoreExecutionStageCreated, f.request.Status.Execution.Stage)
		})
	}
}

func (f *voterScaleDownFixture) seedBackupLock(t *testing.T) {
	t.Helper()
	// Lock timestamps have second precision. Give the first backup a distinct start.
	acquired := metav1.Unix(100, 0)
	updateClusterStatus(t, f.cluster, func(st *api.OpenBaoClusterStatus) {
		st.OperationLock = &api.OperationLockStatus{
			Operation: api.ClusterOperationBackup, Holder: "backup", AcquiredAt: &acquired,
		}
	})
}

func (f *voterScaleDownFixture) releaseBackupLock(t *testing.T) {
	t.Helper()
	lock := opslifecycle.OperationLock{Operation: api.ClusterOperationBackup, Holder: "backup"}
	require.NoError(t, opslifecycle.ReleaseWithReader(ctx, k8sClient, f.operator, f.cluster.DeepCopy(), lock))
}

func TestScaleDownTwoToOneDuringBackup(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	for _, tc := range []struct {
		name                            string
		release, acquire, alreadyAbsent bool
		want                            int32
	}{
		{name: "backup starts", acquire: true, want: 1},
		{name: "backup ends", release: true, want: 1},
		{name: "backup reacquired", release: true, acquire: true, want: 1},
		{name: "peer already absent", acquire: true, alreadyAbsent: true, want: 2},
		{name: "backup reacquired with absent peer", release: true, acquire: true, alreadyAbsent: true, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, 2)
			f.reportSettledPool(t, f.original)
			f.cluster.Spec.Replicas = 1
			f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
			f.cluster.Spec.Maintenance = &api.MaintenanceConfig{Enabled: true}
			require.NoError(t, k8sClient.Update(ctx, f.cluster))

			if tc.release {
				f.seedBackupLock(t)
			}
			// The backup manager has its own observation of the cluster.
			target := f.cluster.DeepCopy()
			lock := opslifecycle.OperationLock{Operation: api.ClusterOperationBackup, Holder: "backup"}
			f.raft.alreadyAbsent = tc.alreadyAbsent
			f.raft.afterPrepare = func() {
				if tc.release {
					f.releaseBackupLock(t)
				}
				if tc.acquire {
					err := opslifecycle.AcquireWithReader(ctx, k8sClient, f.operator, target, lock, opslifecycle.AcquireOptions{})
					require.NoError(t, err)
				}
				markDepartingPodUnavailable(t, f.original)
			}

			stored := f.reconcile(t)
			require.Equal(t, [][2]int32{{2, 1}}, f.raft.steps)
			require.Equal(t, tc.want, *stored.Spec.Replicas)
			require.Equal(t, f.original.Spec.Template, stored.Spec.Template)
			require.NotContains(t, stored.Annotations, constants.AnnotationMaintenance)
			live := getRestoreModelCluster(t, target.Namespace, target.Name)
			if tc.acquire {
				require.True(t, lock.IsHeldBy(live.Status.OperationLock))
				if tc.release {
					require.False(t, f.cluster.Status.OperationLock.AcquiredAt.Equal(live.Status.OperationLock.AcquiredAt))
				}
			} else {
				require.Nil(t, live.Status.OperationLock)
			}
		})
	}
}

func TestScaleDownTwoToOneDuringMaintenanceEdit(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	f := newVoterScaleDownFixture(t, 2)
	f.reportSettledPool(t, f.original)
	c := f.cluster
	c.Spec.Replicas = 1
	c.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
	require.NoError(t, k8sClient.Update(ctx, c))
	f.raft.afterPrepare = func() {
		live := getRestoreModelCluster(t, c.Namespace, c.Name)
		live.Spec.Maintenance = &api.MaintenanceConfig{Enabled: true}
		require.NoError(t, k8sClient.Update(ctx, live))
		require.Greater(t, live.Generation, c.Generation)
		f.raft.voters = 1
		markDepartingPodUnavailable(t, f.original)
	}

	stored := f.reconcile(t)
	require.Equal(t, [][2]int32{{2, 1}}, f.raft.steps)
	require.EqualValues(t, 1, *stored.Spec.Replicas)
	require.Equal(t, f.original.Spec.Template, stored.Spec.Template)
	require.Empty(t, stored.Annotations[constants.AnnotationMaintenance])
}

func TestScaleDownTwoToOneRetriesFinalRead(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	timeout := apierrors.NewTimeoutError("read after voter removal", 0)
	reset := fmt.Errorf("read response body: %w", http2.StreamError{StreamID: 1, Code: http2.ErrCodeInternal})
	for _, tc := range []struct {
		name    string
		readErr error
		pause   bool
		want    int32
	}{
		{"same reduction", timeout, false, 1},
		{"pause during timeout", timeout, true, 2},
		{"HTTP/2 stream reset", reset, false, 1},
		{"pause during stream reset", reset, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, 2)
			f.reportSettledPool(t, f.original)
			f.cluster.Spec.Replicas = 1
			f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
			require.NoError(t, k8sClient.Update(ctx, f.cluster))
			var workloads, clusters int
			f.deps.Kubernetes.APIReader = interceptor.NewClient(f.operator, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
					obj client.Object, opts ...client.GetOption,
				) error {
					if len(f.raft.steps) == 0 {
						return c.Get(ctx, key, obj, opts...)
					}
					switch obj.(type) {
					case *appsv1.StatefulSet:
						workloads++
					case *api.OpenBaoCluster:
						clusters++
						if clusters == 1 {
							f.raft.voters = 1
							markDepartingPodUnavailable(t, f.original)
							if tc.pause {
								live := getRestoreModelCluster(t, key.Namespace, key.Name)
								live.Spec.Paused = true
								require.NoError(t, k8sClient.Update(ctx, live))
							}
							return tc.readErr
						}
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})

			stored := f.reconcile(t)
			require.Equal(t, [][2]int32{{2, 1}}, f.raft.steps)
			require.Equal(t, 2, workloads)
			require.Equal(t, 2, clusters)
			require.Equal(t, tc.want, *stored.Spec.Replicas)
			require.Equal(t, f.original.Spec.Template, stored.Spec.Template)
		})
	}
}

func TestScaleDownTwoToOneWithLegacyOwner(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	f := newVoterScaleDownFixture(t, 2)
	f.reportSettledPool(t, f.original)
	before := f.original.DeepCopy()
	delete(f.original.Annotations, constants.AnnotationOpenBaoOwnerUID)
	require.NoError(t, f.operator.Patch(ctx, f.original, client.MergeFrom(before)))
	f.cluster.Spec.Replicas = 1
	f.cluster.Spec.Maintenance = &api.MaintenanceConfig{Enabled: true}
	require.NoError(t, k8sClient.Update(ctx, f.cluster))

	stamped := f.reconcile(t)
	require.Empty(t, f.raft.steps)
	require.Equal(t, string(f.cluster.UID), stamped.Annotations[constants.AnnotationOpenBaoOwnerUID])
	require.NotContains(t, stamped.Annotations, constants.AnnotationMaintenance)
	require.Equal(t, before.Spec, stamped.Spec)

	stored := f.reconcile(t)
	require.Equal(t, [][2]int32{{2, 1}}, f.raft.steps)
	require.EqualValues(t, 1, *stored.Spec.Replicas)
	require.Equal(t, "true", stored.Annotations[constants.AnnotationMaintenance])
	require.Equal(t, before.Spec.Template, stored.Spec.Template)
}

func TestScaleDownMigratesLegacyPools(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	for _, pool := range []string{"voter", scaleDownReader, "disabled readers"} {
		t.Run(pool, func(t *testing.T) {
			f := newRestoreScaleDown(t, 3, pool != "voter")
			before := f.target.DeepCopy()
			delete(f.target.Annotations, constants.AnnotationOpenBaoOwnerUID)
			require.NoError(t, f.operator.Patch(ctx, f.target, client.MergeFrom(before)))
			if pool == "disabled readers" {
				f.cluster.Spec.ReadReplicas = nil
				require.NoError(t, k8sClient.Update(ctx, f.cluster))
			} else {
				f.requestScaleDown(t)
			}

			f.reconcile(t)
			var stamped appsv1.StatefulSet
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(f.target), &stamped))
			require.Equal(t, string(f.cluster.UID), stamped.Annotations[constants.AnnotationOpenBaoOwnerUID])
			require.Equal(t, before.Spec, stamped.Spec)
			require.Empty(t, f.raft.steps)

			f.reconcile(t)
			count := *before.Spec.Replicas
			f.checkCount(t, count-1)
			require.Equal(t, [][2]int32{{count, count - 1}}, f.raft.steps)
		})
	}
}

func TestScaleDownRechecksLegacyPoolBeforeStamping(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	f := newRestoreScaleDown(t, 3, false)
	before := f.target.DeepCopy()
	delete(f.target.Annotations, constants.AnnotationOpenBaoOwnerUID)
	require.NoError(t, f.operator.Patch(ctx, f.target, client.MergeFrom(before)))
	f.requestScaleDown(t)
	// A Pod becomes unready between the initial observation and the live check.
	changed := false
	f.deps.Kubernetes.APIReader = interceptor.NewClient(f.operator, interceptor.Funcs{Get: func(
		call context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption,
	) error {
		if err := c.Get(call, k, obj, opts...); err != nil {
			return err
		}
		if set, ok := obj.(*appsv1.StatefulSet); ok && !changed && set.UID == f.target.UID {
			live := set.DeepCopy()
			live.Status.ReadyReplicas--
			changed = true
			return k8sClient.Status().Update(call, live)
		}
		return nil
	}})
	stored := f.reconcile(t)
	require.True(t, changed)
	require.NotContains(t, stored.Annotations, constants.AnnotationOpenBaoOwnerUID)
	require.Equal(t, before.Spec, stored.Spec)
	require.Empty(t, f.raft.steps)
}

func TestScaleDownInterruptedByRestore(t *testing.T) {
	installRestoreExecutionPolicy(t)
	installStatefulSetMutationPolicy(t)
	for _, tc := range []struct {
		name                                 string
		reader, drain, conflict, duringApply bool
	}{
		{name: "voter"},
		{name: scaleDownReader, reader: true},
		{name: "disabled readers", reader: true, drain: true},
		{name: "disabled reader patch conflict", reader: true, drain: true, conflict: true},
		{name: "voter ownership read", duringApply: true},
		{name: "reader ownership read", reader: true, duringApply: true},
		{name: "voter replica patch conflict", conflict: true},
		{name: "reader replica patch conflict", reader: true, conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestoreScaleDown(t, 3, tc.reader)
			f.requestScaleDown(t)
			if tc.drain {
				f.cluster.Spec.ReadReplicas = nil
				require.NoError(t, k8sClient.Update(ctx, f.cluster))
			}
			switch {
			case tc.conflict:
				f.prepareRestoreDuringPatch(t)
			case tc.duringApply:
				f.prepareRestoreDuringApply(t)
			default:
				f.raft.afterPrepare = func() { f.prepareRestore(t) }
			}
			f.expectWait(t, f.cluster)
			n := *f.target.Spec.Replicas
			require.Equal(t, [][2]int32{{n, n - 1}}, f.raft.steps)
			require.NotNil(t, f.request)

			// Both a stale pre-lock observation and a fresh Prepared lock must
			// leave the count intact. Restore must then give the workload a turn.
			if !tc.conflict && !tc.duringApply {
				f.expectWait(t, f.cluster)
				f.expectWait(t, getRestoreModelCluster(t, f.cluster.Namespace, f.cluster.Name))
			}
			f.restorePass(t)
			require.Equal(t, api.RestorePhaseFailed, f.request.Status.Phase)
			require.Contains(t, f.request.Status.Message, f.target.Name)
			require.Equal(t, api.RestoreExecutionStagePrepared, f.request.Status.Execution.Stage)
			require.Nil(t, f.request.Status.Execution.CommittedAt)
			key := client.ObjectKey{Namespace: f.request.Namespace, Name: f.request.Status.Execution.JobName}
			require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, &batchv1.Job{})))
			live := getRestoreModelCluster(t, f.cluster.Namespace, f.cluster.Name)
			require.Empty(t, live.Annotations[constants.AnnotationRestoreHold])
			require.Nil(t, live.Status.OperationLock)
			f.raft.afterPrepare = nil
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(f.target), f.target))
			if !tc.conflict {
				markDepartingPodUnavailable(t, f.target)
			}
			if tc.reader {
				f.raft.readers = 1
			} else {
				f.raft.voters = 2
			}
			before := f.raft.configReads
			f.reconcile(t)
			require.Nil(t, f.cluster.Status.OperationLock)
			require.Equal(t, before+2, f.raft.configReads)
			require.Equal(t, [][2]int32{{n, n - 1}}, f.raft.steps)
			f.checkCount(t, n-1)
		})
	}
}

func (f *restoreScaleDownFixture) prepareRestoreDuringApply(t *testing.T) {
	t.Helper()
	// The API reader observes the pool. The writer checks ownership once more
	// when it prepares the StatefulSet apply.
	f.deps.Kubernetes.APIReader = interceptor.NewClient(f.operator, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
			obj client.Object, opts ...client.GetOption,
		) error {
			err := c.Get(ctx, key, obj, opts...)
			if _, ok := obj.(*appsv1.StatefulSet); ok && key.Name == f.target.Name && len(f.raft.steps) > 0 && f.request == nil {
				f.prepareRestore(t)
			}
			return err
		},
	})
}

func (f *restoreScaleDownFixture) prepareRestoreDuringPatch(t *testing.T) {
	t.Helper()
	// An HCL change selects the replica-only write on the accepted template.
	if f.target == f.original || f.cluster.Spec.ReadReplicas != nil {
		f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
		require.NoError(t, k8sClient.Update(ctx, f.cluster))
	}
	f.deps.Kubernetes.Client = interceptor.NewClient(f.operator, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object,
			patch client.Patch, opts ...client.PatchOption,
		) error {
			sts, ok := obj.(*appsv1.StatefulSet)
			if ok && sts.Name == f.target.Name && len(f.raft.steps) > 0 && f.request == nil {
				f.prepareRestore(t)
				live := &appsv1.StatefulSet{}
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), live))
				markDepartingPodUnavailable(t, live)
				err := c.Patch(ctx, obj, patch, opts...)
				require.True(t, apierrors.IsConflict(err), "expected conflict, got %v", err)
				return err
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
}

func TestScaleDownDisabledReadersRetriesStatusConflict(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	f := newVoterScaleDownFixture(t, 3)
	c := f.cluster
	c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 2}
	reads := &f.raft.voterScaleDownRecorder
	f.deps.ScaleDown.ReadReplicaRuntime = reads
	require.NoError(t, k8sClient.Update(ctx, c))
	settledVoters := f.reconcile(t)
	f.reportSettledPool(t, settledVoters)
	reader := f.reportReadyReadPool(t)
	c.Spec.ReadReplicas = nil
	require.NoError(t, k8sClient.Update(ctx, c))
	require.Empty(t, reads.steps)

	attempts := 0
	f.deps.Kubernetes.Client = interceptor.NewClient(f.operator, interceptor.Funcs{
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object,
			patch client.Patch, opts ...client.PatchOption,
		) error {
			if _, ok := obj.(*appsv1.StatefulSet); ok && obj.GetName() == reader.Name {
				attempts++
				if attempts == 1 {
					require.Equal(t, [][2]int32{{2, 1}}, reads.steps)
					before := reader.DeepCopy()
					reader.Annotations["example.com/note"] = "preserve"
					require.NoError(t, f.operator.Patch(ctx, reader, client.MergeFrom(before)))
					markDepartingPodUnavailable(t, reader)
					err := cl.Patch(ctx, obj, patch, opts...)
					require.True(t, apierrors.IsConflict(err), "expected resource version conflict, got %v", err)
					return err
				}
			}
			return cl.Patch(ctx, obj, patch, opts...)
		},
	})
	voters := f.reconcile(t)
	require.Equal(t, settledVoters.Spec, voters.Spec)
	require.Equal(t, 2, attempts)
	require.Equal(t, [][2]int32{{2, 1}}, reads.steps)
	stored := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(reader), stored))
	require.EqualValues(t, 1, *stored.Spec.Replicas)
	require.Equal(t, "preserve", stored.Annotations["example.com/note"])
	require.Equal(t, reader.Spec.Template, stored.Spec.Template)
}
