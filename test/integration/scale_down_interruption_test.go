//go:build integration

package integration

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/restore"
)

func TestScaleDownWaitsForRestoreBeforeMembershipChange(t *testing.T) {
	installRestoreExecutionPolicy(t)
	installStatefulSetMutationPolicy(t)
	for _, kind := range []string{"voter", scaleDownReader, "drain"} {
		for _, point := range []string{scaleDownBeforeRead, "before-change", "maintenance"} {
			t.Run(kind+"/"+point, func(t *testing.T) {
				f := newRestoreScaleDown(t, 3, kind != "voter")
				f.requestScaleDown(t)
				if kind == "drain" {
					f.cluster.Spec.ReadReplicas = nil
				}
				if point == "maintenance" {
					f.cluster.Spec.Maintenance = &api.MaintenanceConfig{Enabled: true}
				}
				require.NoError(t, k8sClient.Update(ctx, f.cluster))
				observed := f.cluster.DeepCopy()
				if point == scaleDownBeforeRead {
					f.prepareRestore(t)
				} else {
					f.raft.beforeChange = func() { f.prepareRestore(t) }
				}
				_, err := app.NewInfraReconciler(f.deps).Reconcile(ctx, logr.Discard(), observed)
				require.NoError(t, err)
				require.NotNil(t, f.request)
				require.Empty(t, f.raft.steps)
				f.checkCount(t, *f.target.Spec.Replicas)
				f.restorePass(t)
				require.Equal(t, api.RestorePhaseFailed, f.request.Status.Phase)
				require.Contains(t, f.request.Status.Message, f.target.Name)
				require.Nil(t, f.request.Status.Execution.CommittedAt)
				require.Empty(t, scaleDownJobs(t, f.cluster.Namespace))
				live := getRestoreModelCluster(t, f.cluster.Namespace, f.cluster.Name)
				require.Empty(t, live.Annotations[constants.AnnotationRestoreHold])
				require.Nil(t, live.Status.OperationLock)
				f.raft.beforeChange = nil
				f.reconcile(t)
				require.Len(t, f.raft.steps, 1)
				f.checkCount(t, *f.target.Spec.Replicas-1)
			})
		}
	}
}

func TestScaleDownRetriesRestorePoolRead(t *testing.T) {
	installRestoreExecutionPolicy(t)
	f := newRestoreScaleDown(t, 3, false)
	f.prepareRestore(t)
	fail := interceptor.NewClient(f.operator, interceptor.Funcs{Get: func(
		ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption,
	) error {
		if _, ok := obj.(*appsv1.StatefulSet); ok {
			return apierrors.NewTimeoutError("temporary pool read failure", 0)
		}
		return c.Get(ctx, k, obj, opts...)
	}})
	request := getRestoreModelRequest(t, f.request.Namespace, f.request.Name)
	manager := restore.NewManager(f.operator, k8sScheme, nil, nil, "").WithReader(fail)
	_, err := manager.Reconcile(ctx, logr.Discard(), request)
	require.Error(t, err)
	require.True(t, apierrors.IsTimeout(err))
	stored := getRestoreModelRequest(t, f.request.Namespace, f.request.Name)
	require.Equal(t, api.RestoreExecutionStagePrepared, stored.Status.Execution.Stage)
	live := getRestoreModelCluster(t, f.cluster.Namespace, f.cluster.Name)
	require.Empty(t, live.Annotations[constants.AnnotationRestoreHold])
	require.Equal(t, api.ClusterOperationRestore, live.Status.OperationLock.Operation)
	require.Empty(t, scaleDownJobs(t, f.cluster.Namespace))
	f.restorePass(t)
	require.Equal(t, api.RestoreExecutionStageCreated, f.request.Status.Execution.Stage)
	require.Len(t, scaleDownJobs(t, f.cluster.Namespace), 1)
}

func TestScaleDownReleasesRestoreAfterRejectedPoolRead(t *testing.T) {
	installRestoreExecutionPolicy(t)
	f := newRestoreScaleDown(t, 3, false)
	f.prepareRestore(t)
	denied := interceptor.NewClient(f.operator, interceptor.Funcs{Get: func(
		call context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption,
	) error {
		if _, ok := obj.(*appsv1.StatefulSet); ok && k.Name != f.target.Name {
			return apierrors.NewForbidden(appsv1.Resource("statefulsets"), k.Name, errors.New("private rejection details"))
		}
		return c.Get(call, k, obj, opts...)
	}})
	manager := restore.NewManager(f.operator, k8sScheme, nil, nil, "").WithReader(denied)
	_, err := manager.Reconcile(ctx, logr.Discard(), f.request)
	require.NoError(t, err)
	stored := getRestoreModelRequest(t, f.request.Namespace, f.request.Name)
	require.Equal(t, api.RestorePhaseFailed, stored.Status.Phase)
	require.Contains(t, stored.Status.Message, "StatefulSet")
	require.NotContains(t, stored.Status.Message, "private rejection details")
	require.Equal(t, api.RestoreExecutionStagePrepared, stored.Status.Execution.Stage)
	require.Nil(t, stored.Status.Execution.CommittedAt)
	live := getRestoreModelCluster(t, f.cluster.Namespace, f.cluster.Name)
	require.Empty(t, live.Annotations[constants.AnnotationRestoreHold])
	require.Nil(t, live.Status.OperationLock)
	require.Empty(t, scaleDownJobs(t, f.cluster.Namespace))

	f.requestScaleDown(t)
	f.reconcile(t)
	f.checkCount(t, 2)
}

func TestScaleDownRetriesRestoreUnlock(t *testing.T) {
	const statusSubresource = "status"
	installRestoreExecutionPolicy(t)
	f := newRestoreScaleDown(t, 3, false)
	f.requestScaleDown(t)
	f.prepareRestore(t)
	failed := false
	blocked := interceptor.NewClient(f.operator, interceptor.Funcs{SubResourcePatch: func(
		call context.Context, c client.Client, sub string, obj client.Object,
		patch client.Patch, opts ...client.SubResourcePatchOption,
	) error {
		if live, ok := obj.(*api.OpenBaoCluster); ok && sub == statusSubresource && live.Status.OperationLock == nil {
			failed = true
			return apierrors.NewTimeoutError("temporary lock release failure", 0)
		}
		return c.SubResource(sub).Patch(call, obj, patch, opts...)
	}})
	request := getRestoreModelRequest(t, f.request.Namespace, f.request.Name)
	manager := restore.NewManager(blocked, k8sScheme, nil, nil, "").WithReader(k8sClient)
	_, err := manager.Reconcile(ctx, logr.Discard(), request)
	require.NoError(t, err)
	require.True(t, failed)
	require.Equal(t, api.RestorePhaseFailed, getRestoreModelRequest(t, f.request.Namespace, f.request.Name).Status.Phase)
	live := getRestoreModelCluster(t, f.cluster.Namespace, f.cluster.Name)
	require.NotNil(t, live.Status.OperationLock)
	require.Equal(t, api.ClusterOperationRestore, live.Status.OperationLock.Operation)
	require.Empty(t, live.Annotations[constants.AnnotationRestoreHold])
	f.reconcile(t)
	require.Empty(t, f.raft.steps)
	f.restorePass(t)
	require.Nil(t, getRestoreModelCluster(t, f.cluster.Namespace, f.cluster.Name).Status.OperationLock)
	require.Empty(t, scaleDownJobs(t, f.cluster.Namespace))
	f.reconcile(t)
	f.checkCount(t, 2)
	require.Equal(t, [][2]int32{{3, 2}}, f.raft.steps)
}

// Fail the final reads only after the simulated Raft call. Both tests then
// construct a new reconciler with an uninterrupted view of the workload.
func (r *voterScaleDownRecorder) interruptReadsAfterRemoval(operator client.WithWatch) client.WithWatch {
	return interceptor.NewClient(operator, interceptor.Funcs{Get: func(
		call context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption,
	) error {
		if len(r.steps) > 0 {
			return apierrors.NewTimeoutError("count update interrupted", 0)
		}
		return c.Get(call, k, obj, opts...)
	}})
}

func TestScaleDownRechecksAfterRemoval(t *testing.T) {
	const restartCase = "restart"
	installStatefulSetMutationPolicy(t)
	for _, kind := range []string{
		scaleDownPaused, "increase", "replaced", restartCase,
		"unrelated-edit", scaleDownAnnotation, scaleDownMaintenanceRestore,
	} {
		t.Run(kind, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, 2)
			f.reportSettledPool(t, f.original)
			f.cluster.Spec.Replicas = 1
			f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
			if kind == scaleDownMaintenanceRestore {
				f.cluster.Spec.Maintenance = &api.MaintenanceConfig{Enabled: true}
			}
			require.NoError(t, k8sClient.Update(ctx, f.cluster))
			var replacement *appsv1.StatefulSet
			var reservation *api.OpenBaoRestore
			f.raft.afterPrepare = func() {
				f.raft.voters = 1
				live := getRestoreModelCluster(t, f.cluster.Namespace, f.cluster.Name)
				switch kind {
				case scaleDownPaused:
					live.Spec.Paused = true
					require.NoError(t, k8sClient.Update(ctx, live))
				case "increase":
					live.Spec.Replicas = 3
					require.NoError(t, k8sClient.Update(ctx, live))
				case "unrelated-edit":
					live.Spec.Configuration.LogLevel = "warn"
					require.NoError(t, k8sClient.Update(ctx, live))
				case scaleDownAnnotation:
					obj := &appsv1.StatefulSet{}
					require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(f.original), obj))
					original := obj.DeepCopy()
					obj.Annotations["example.org/review"] = "preserve"
					require.NoError(t, f.operator.Patch(ctx, obj, client.MergeFrom(original)))
				case scaleDownMaintenanceRestore:
					reservation = createRestoreModelRequest(t, live.Namespace, live.Name, restoreLifecycleScenario{
						Path: restoreLifecycleSuccess, NameSuffix: "during-removal",
					})
					reservation = reconcileScaleDownRestore(t, f.operator, reservation, 2)
					require.Equal(t, api.RestoreExecutionStagePrepared, reservation.Status.Execution.Stage)
				case "replaced":
					require.NoError(t, f.operator.Delete(ctx, f.original, client.Preconditions{UID: &f.original.UID}))
					obj := f.original.DeepCopy()
					obj.ResourceVersion = ""
					obj.UID = ""
					obj.Generation = 0
					obj.ManagedFields = nil
					obj.CreationTimestamp = metav1.Time{}
					obj.Status = appsv1.StatefulSetStatus{}
					require.NoError(t, f.operator.Create(ctx, obj))
					require.NotEqual(t, f.original.UID, obj.UID)
					replacement = obj
				case restartCase:
					markDepartingPodUnavailable(t, f.original)
				}
			}
			if kind == restartCase {
				f.deps.Kubernetes.APIReader = f.raft.interruptReadsAfterRemoval(f.operator)
			}
			stored := f.reconcile(t)
			require.Equal(t, [][2]int32{{2, 1}}, f.raft.steps)
			require.Equal(t, f.original.Spec.Template, stored.Spec.Template)
			require.Empty(t, stored.Annotations[constants.AnnotationMaintenance])
			switch kind {
			case scaleDownAnnotation, "unrelated-edit", scaleDownMaintenanceRestore:
				require.EqualValues(t, 1, *stored.Spec.Replicas)
				if kind == scaleDownAnnotation {
					require.Equal(t, "preserve", stored.Annotations["example.org/review"])
				}
				if kind == scaleDownMaintenanceRestore {
					live := getRestoreModelCluster(t, f.cluster.Namespace, f.cluster.Name)
					require.Equal(t, api.ClusterOperationRestore, live.Status.OperationLock.Operation)
				}
			case "replaced":
				require.Equal(t, replacement.UID, stored.UID)
				require.Equal(t, replacement.ResourceVersion, stored.ResourceVersion)
				require.EqualValues(t, 2, *stored.Spec.Replicas)
			case restartCase:
				require.EqualValues(t, 2, *stored.Spec.Replicas)
				f.deps.Kubernetes.APIReader = f.operator
				f.raft.afterPrepare = nil
				for range 2 {
					next := f.reconcile(t)
					require.EqualValues(t, 2, *next.Spec.Replicas)
					require.Equal(t, f.original.Spec.Template, next.Spec.Template)
					require.Len(t, f.raft.steps, 1)
				}

			default:
				require.EqualValues(t, 2, *stored.Spec.Replicas)
			}
		})
	}
}

func TestScaleDownAfterRestoreResume(t *testing.T) {
	installRestoreExecutionPolicy(t)
	installStatefulSetMutationPolicy(t)
	for _, kind := range []string{"voter", scaleDownReader} {
		t.Run(kind, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, 3)
			if kind == scaleDownReader {
				f.cluster.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 2}
				f.deps.ScaleDown.ReadReplicaRuntime = &f.raft.voterScaleDownRecorder
				require.NoError(t, k8sClient.Update(ctx, f.cluster))
				f.reportSettledPool(t, f.reconcile(t))
				f.reportReadyReadPool(t)
				f.cluster.Spec.ReadReplicas.Replicas = 1
			} else {
				f.cluster.Spec.Replicas = 1
			}
			require.NoError(t, k8sClient.Update(ctx, f.cluster))
			// A previous manager has recorded the completed restart. Use the actual
			// acknowledgement code to release the hold, as in the backup regression.
			request := createRestoreModelRequest(t, f.cluster.Namespace, f.cluster.Name, restoreLifecycleScenario{
				Path: restoreLifecycleSuccess, NameSuffix: "before-resume",
			})
			now := metav1.Now()
			request.Status = api.OpenBaoRestoreStatus{
				Phase: api.RestorePhaseUnknown,
				Execution: &api.RestoreExecutionStatus{
					OperationID: string(request.UID), TargetUID: f.cluster.UID,
					Stage: api.RestoreExecutionStageUnknown, JobName: "restore", JobUID: "job", PreparedAt: &now,
				},
				Restart: &api.RestoreRestartStatus{
					Pods: []api.RestoreRestartPod{{
						Name: "voters-0", UID: "previous-pod", StatefulSetUID: f.original.UID,
					}},
					CompletedAt: &now,
				},
			}
			require.NoError(t, f.operator.Status().Update(ctx, request))
			request.Annotations = map[string]string{
				constants.AnnotationRestoreAcknowledge: string(request.UID) + "/" + string(api.RestoreAdministratorResume),
			}
			require.NoError(t, k8sClient.Update(ctx, request))
			held := getRestoreModelCluster(t, f.cluster.Namespace, f.cluster.Name)
			if held.Annotations == nil {
				held.Annotations = map[string]string{}
			}
			held.Annotations[constants.AnnotationRestoreHold] = string(request.UID)
			require.NoError(t, f.operator.Update(ctx, held))
			_, err := app.NewInfraReconciler(f.deps).Reconcile(ctx, logr.Discard(), f.cluster.DeepCopy())
			require.NoError(t, err)
			require.Empty(t, f.raft.steps)
			reconcileScaleDownRestore(t, f.operator, request, 1)
			released := getRestoreModelRequest(t, request.Namespace, request.Name)
			require.Equal(t, api.RestoreAdministratorResume, released.Status.AdministratorDisposition)
			require.Equal(t, api.RestorePhaseUnknown, released.Status.Phase)
			live := getRestoreModelCluster(t, f.cluster.Namespace, f.cluster.Name)
			require.Empty(t, live.Annotations[constants.AnnotationRestoreHold])
			f.reconcile(t)
			want := [2]int32{3, 2}
			if kind == scaleDownReader {
				want = [2]int32{2, 1}
			}
			require.Equal(t, [][2]int32{want}, f.raft.steps)
		})
	}
}

// Observe a set appearing between the first lookup and the ordinary workload
// reconcile. The synthetic miss represents the earlier read. All later reads
// and writes go through the envtest API and the normal controller identity.
func TestScaleDownHandlesPoolAppearingDuringApply(t *testing.T) {
	installRestoreExecutionPolicy(t)
	installStatefulSetMutationPolicy(t)
	for _, kind := range []string{"voter", scaleDownReader} {
		t.Run(kind, func(t *testing.T) {
			f := newRestoreScaleDown(t, 3, kind == scaleDownReader)
			f.requestScaleDown(t)
			original := f.target.DeepCopy()
			missed := false
			f.deps.Kubernetes.APIReader = interceptor.NewClient(f.operator, interceptor.Funcs{Get: func(
				call context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption,
			) error {
				if _, ok := obj.(*appsv1.StatefulSet); ok && k.Name == original.Name && !missed {
					missed = true
					f.prepareRestore(t)
					return apierrors.NewNotFound(appsv1.Resource("statefulsets"), original.Name)
				}
				return c.Get(call, k, obj, opts...)
			}})
			_, err := app.NewInfraReconciler(f.deps).Reconcile(ctx, logr.Discard(), f.cluster.DeepCopy())
			if err != nil {
				t.Logf("ordinary apply requeued: %v", err)
			}
			require.True(t, missed)
			require.Empty(t, f.raft.steps)
			live := &appsv1.StatefulSet{}
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(original), live))
			require.Equal(t, original.UID, live.UID)
			require.Equal(t, *original.Spec.Replicas, *live.Spec.Replicas)
			require.Equal(t, original.Spec.Template, live.Spec.Template)
		})
	}
}

func scaleDownJobs(t *testing.T, namespace string) []batchv1.Job {
	t.Helper()
	var jobs batchv1.JobList
	require.NoError(t, k8sClient.List(ctx, &jobs, client.InNamespace(namespace)))
	return jobs.Items
}

func reconcileScaleDownRestore(
	t *testing.T, controller client.Client, request *api.OpenBaoRestore, passes int,
) *api.OpenBaoRestore {
	t.Helper()
	for range passes {
		current := getRestoreModelRequest(t, request.Namespace, request.Name)
		manager := restore.NewManager(controller, k8sScheme, nil, nil, "").WithReader(k8sClient)
		reconcileRestoreModel(t, manager, current, "restore during voter reduction")
	}
	return getRestoreModelRequest(t, request.Namespace, request.Name)
}

func TestScaleDownAfterTwoToOneInterruption(t *testing.T) {
	installStatefulSetMutationPolicy(t)
	for _, kind := range []string{"lost response", "interrupted count update", "request never arrived"} {
		t.Run(kind, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, 2)
			f.reportSettledPool(t, f.original)
			f.cluster.Spec.Replicas = 1
			require.NoError(t, k8sClient.Update(ctx, f.cluster))
			first := &interruptedRemoval{
				voterScaleDownRecorder: &f.raft.voterScaleDownRecorder,
				timeout:                kind != "interrupted count update",
			}
			f.deps.ScaleDown.Runtime = first
			f.deps.Kubernetes.APIReader = first.interruptReadsAfterRemoval(f.operator)
			stored := f.reconcile(t)
			require.EqualValues(t, 2, *stored.Spec.Replicas)
			require.Equal(t, [][2]int32{{2, 1}}, first.steps)
			// Each subsequent pass constructs a new reconciler. The departing Pod
			// remains Ready even if its Raft peer is absent.
			f.deps.Kubernetes.APIReader = f.operator
			f.deps.ScaleDown.Runtime = f.raft
			f.raft.alreadyAbsent = kind != "request never arrived"
			if f.raft.alreadyAbsent {
				f.raft.voters = 1
			}
			for range 2 {
				next := f.reconcile(t)
				require.Equal(t, f.original.Spec.Template, next.Spec.Template)
				if !f.raft.alreadyAbsent {
					require.EqualValues(t, 1, *next.Spec.Replicas)
					return
				}
				require.EqualValues(t, 2, *next.Spec.Replicas)
			}
		})
	}
}

type interruptedRemoval struct {
	*voterScaleDownRecorder
	timeout bool
}

func (r *interruptedRemoval) PrepareScaleDown(
	call context.Context, logger logr.Logger, c *api.OpenBaoCluster,
	name string, from, to int32, check func(context.Context) error,
) (bool, error) {
	removed, err := r.voterScaleDownRecorder.PrepareScaleDown(call, logger, c, name, from, to, check)
	if err == nil && r.timeout {
		return false, context.DeadlineExceeded
	}
	return removed, err
}
