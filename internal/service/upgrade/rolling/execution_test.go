package rolling

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func retryExecutionCluster() *api.OpenBaoCluster {
	started := metav1.NewTime(time.Now().Add(-time.Minute))
	return &api.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "execution", Namespace: "default", UID: "cluster-uid"},
		Spec: api.OpenBaoClusterSpec{Version: "2.6.2", Upgrade: &api.UpgradeConfig{
			Requests: &api.UpgradeRequestConfig{Retry: "retry-2"},
		}},
		Status: api.OpenBaoClusterStatus{Upgrade: &api.UpgradeProgress{
			ExecutionID: "attempt-1", FromVersion: "2.5.5", TargetVersion: "2.6.2", StartedAt: &started, CurrentPartition: 3,
			Failure: &api.ControllerErrorStatus{Reason: upgrade.ReasonPodNotReady},
		}},
	}
}

func TestRollingRetryIdentityIsAtomicAndIdempotent(t *testing.T) {
	for _, newerAttempt := range []bool{false, true} {
		t.Run(map[bool]string{false: "duplicate request", true: "changed attempt"}[newerAttempt], func(t *testing.T) {
			cluster := retryExecutionCluster()
			c := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).
				WithObjects(withoutUpgradeStatus(cluster)).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
			seedUpgradeStatus(t, c, cluster)
			stale := cluster.DeepCopy()
			m := &Manager{client: c, reader: c, adminOpsMutator: testAdminOpsMutator(c)}
			if newerAttempt {
				require.NoError(t, m.adminOpsMutator(t.Context(), cluster, func(obj *api.OpenBaoCluster) error {
					obj.Status.Upgrade.ExecutionID = "newer-attempt"
					return nil
				}, adminops.RespectOwnership))
				require.ErrorIs(t, m.patchRetryStatus(t.Context(), stale, "retry-2", stale.Spec.Replicas), operatorerrors.ErrTransientKubernetesAPI)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
				require.Equal(t, "newer-attempt", cluster.Status.Upgrade.ExecutionID)
				require.NotEmpty(t, upgrade.PendingRequests(cluster).Retry)
				return
			}
			require.NoError(t, m.patchRetryStatus(t.Context(), cluster, "retry-2", cluster.Spec.Replicas))
			accepted := cluster.Status.Upgrade.ExecutionID
			require.NotEmpty(t, accepted)
			require.NotEqual(t, "attempt-1", accepted)
			require.Nil(t, cluster.Status.Upgrade.Failure)
			require.NoError(t, m.patchRetryStatus(t.Context(), stale, "retry-2", stale.Spec.Replicas))
			require.Equal(t, accepted, stale.Status.Upgrade.ExecutionID, "a repeated acknowledgement must not rotate identity")
		})
	}
}

func TestRollingRetryRejectsStaleInputs(t *testing.T) {
	t.Parallel()

	cluster := retryExecutionCluster()
	cluster.Generation = 2
	cluster.Status.Upgrade.CurrentPartition = 2
	c := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).
		WithObjects(withoutUpgradeStatus(cluster)).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
	seedUpgradeStatus(t, c, cluster)
	m := &Manager{adminOpsMutator: testAdminOpsMutator(c)}
	for name, change := range map[string]func(*api.OpenBaoCluster){
		"generation": func(old *api.OpenBaoCluster) { old.Generation-- },
		"request":    func(old *api.OpenBaoCluster) { old.Spec.Upgrade.Requests.Retry = "earlier" },
		"failure":    func(old *api.OpenBaoCluster) { old.Status.Upgrade.Failure.Message = "earlier" },
		"partition":  func(old *api.OpenBaoCluster) { old.Status.Upgrade.CurrentPartition++ },
	} {
		t.Run(name, func(t *testing.T) {
			old := cluster.DeepCopy()
			change(old)
			err := m.patchRetryStatus(t.Context(), old, upgrade.Requests(old).Retry, old.Spec.Replicas)
			require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
			stored := &api.OpenBaoCluster{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), stored))
			require.Equal(t, cluster.Status, stored.Status)
		})
	}
}

func TestRollingRetryIdentityWriteFailures(t *testing.T) {
	for _, readBackFailure := range []bool{false, true} {
		t.Run(map[bool]string{false: "patch", true: "read-back"}[readBackFailure], func(t *testing.T) {
			cluster := retryExecutionCluster()
			base := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).
				WithObjects(withoutUpgradeStatus(cluster)).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
			seedUpgradeStatus(t, base, cluster)
			writeErr := errors.New("injected retry checkpoint failure")
			applied := false
			c := interceptor.NewClient(base, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if !readBackFailure {
						return writeErr
					}
					err := c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
					applied = err == nil
					return err
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if applied {
						return writeErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			m := &Manager{client: c, reader: c, adminOpsMutator: testAdminOpsMutator(c)}
			require.ErrorIs(t, m.patchRetryStatus(t.Context(), cluster, "retry-2", cluster.Spec.Replicas), writeErr)
			require.Equal(t, "attempt-1", cluster.Status.Upgrade.ExecutionID)
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
			if !readBackFailure {
				require.Equal(t, "attempt-1", cluster.Status.Upgrade.ExecutionID)
				require.NotEmpty(t, upgrade.PendingRequests(cluster).Retry)
				require.NotNil(t, cluster.Status.Upgrade.Failure)
				return
			}
			accepted := cluster.Status.Upgrade.ExecutionID
			require.NotEqual(t, "attempt-1", accepted)
			require.Empty(t, upgrade.PendingRequests(cluster).Retry)
			m = &Manager{client: base, reader: base, adminOpsMutator: testAdminOpsMutator(base)}
			require.NoError(t, m.patchRetryStatus(t.Context(), cluster, "retry-2", cluster.Spec.Replicas))
			require.Equal(t, accepted, cluster.Status.Upgrade.ExecutionID)
		})
	}
}

const revisedUpgradeTarget = "2.7.1"

func TestRetargetKeepsStartedAttempts(t *testing.T) {
	cluster := retryExecutionCluster()
	cluster.Spec.Version = revisedUpgradeTarget
	for _, checkpoint := range []api.UpgradeProgress{
		{ExecutionID: "attempt-1"}, {StartedAt: cluster.Status.Upgrade.StartedAt}, {CompletedPods: []int32{2}}, {LastStepDownTime: cluster.Status.Upgrade.StartedAt},
	} {
		checkpoint.TargetVersion = "2.6.2"
		cluster.Status.Upgrade = &checkpoint
		require.Equal(t, upgradeHoldTarget, decideUpgrade(cluster).action)
		checkpoint.Failure = &api.ControllerErrorStatus{Reason: upgrade.ReasonPodNotReady}
		require.Equal(t, upgradeWaitForRetry, decideUpgrade(cluster).action)
	}
}

// A retry can consume its request only after the repaired publication exists.
func retiredAttemptWorkload(t *testing.T, c client.Client, cluster *api.OpenBaoCluster) {
	t.Helper()
	const image = "openbao/openbao:2.6.2"
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: cluster.Namespace, Annotations: map[string]string{
			constants.AnnotationResolvedMainImage: image, constants.AnnotationClusterGeneration: strconv.FormatInt(cluster.Generation, 10),
		}},
		Status: appsv1.StatefulSetStatus{UpdateRevision: "repaired"},
	}
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: image}}
	adoptRetryResetObjects(cluster, sts)
	data, err := json.Marshal(retryResetPlan{Version: 1, Context: retryResetIdentity(cluster, sts), Complete: true})
	require.NoError(t, err)
	sts.Annotations[constants.AnnotationVoterRetryReset] = string(data)
	require.NoError(t, c.Create(t.Context(), sts))
}

func TestRollingAttemptRetirementWaitsBeforeRetryAndRetarget(t *testing.T) {
	for _, action := range []upgradeAction{upgradeRetry, upgradeRetarget} {
		t.Run(string(action), func(t *testing.T) {
			cluster := retryExecutionCluster()
			if action == upgradeRetarget {
				// A retry can authorize cleanup of a legacy attempt during a target change.
				cluster.Spec.Version = revisedUpgradeTarget
				cluster.Status.Upgrade.ExecutionID, cluster.Status.Upgrade.StartedAt = "", nil
			}
			cluster.Status.OperationLock = heldUpgradeLock()
			if action == upgradeRetry {
				cluster.Status.Upgrade.CurrentPartition = 2
				cluster.Status.Upgrade.CompletedPods = []int32{2}
			}
			job := runningStepDown(cluster, "execution-2")
			job.Finalizers = []string{"test.openbao.org/hold"}
			base := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).
				WithObjects(withoutUpgradeStatus(cluster), job).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
			seedUpgradeStatus(t, base, cluster)
			deletes := 0
			c := interceptor.NewClient(base, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					options := &client.DeleteOptions{}
					options.ApplyOptions(opts)
					require.Equal(t, metav1.DeletePropagationForeground, *options.PropagationPolicy)
					require.Equal(t, job.UID, *options.Preconditions.UID)
					return c.Delete(ctx, obj, opts...)
				},
			})
			m := &Manager{client: c, reader: c, adminOpsMutator: testAdminOpsMutator(c)}
			decision := decideUpgrade(cluster)
			require.Empty(t, decision.acknowledgements.Retry, "AdminOps also applies acknowledgements on error")
			checkpoint := cluster.Status.Upgrade.DeepCopy()
			require.ErrorIs(t, m.applyUpgradeDecision(t.Context(), logr.Discard(), cluster, decision), operatorerrors.ErrTransientKubernetesAPI)
			require.Equal(t, checkpoint, cluster.Status.Upgrade)
			require.NotEmpty(t, upgrade.PendingRequests(cluster).Retry)
			require.Equal(t, 1, deletes)
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(job), job))
			job.Finalizers = nil
			require.NoError(t, base.Update(t.Context(), job))
			if action == upgradeRetry {
				require.True(t, apierrors.IsNotFound(m.applyUpgradeDecision(t.Context(), logr.Discard(), cluster, decision)))
				require.Equal(t, checkpoint, cluster.Status.Upgrade)
				require.NotEmpty(t, upgrade.PendingRequests(cluster).Retry)
				retiredAttemptWorkload(t, base, cluster)
			}
			require.NoError(t, m.applyUpgradeDecision(t.Context(), logr.Discard(), cluster, decision))
			if action == upgradeRetarget {
				require.Nil(t, cluster.Status.Upgrade)
				require.Empty(t, upgrade.PendingRequests(cluster).Retry)
			} else {
				require.NotEqual(t, "attempt-1", cluster.Status.Upgrade.ExecutionID)
				require.Nil(t, cluster.Status.Upgrade.Failure)
			}
			require.Equal(t, 1, deletes)
		})
	}
}

func TestRollingAttemptRetirementConflictPreservesRetryAndRetargetCheckpoint(t *testing.T) {
	for _, action := range []upgradeAction{upgradeRetry, upgradeRetarget} {
		t.Run(string(action), func(t *testing.T) {
			cluster := retryExecutionCluster()
			cluster.Status.UpgradeRequests = &api.UpgradeRequestStatus{LastHandledRetry: "retry-1"}
			if action == upgradeRetarget {
				cluster.Spec.Version = revisedUpgradeTarget
				cluster.Status.Upgrade.ExecutionID, cluster.Status.Upgrade.StartedAt = "", nil
			}
			cluster.Status.OperationLock = heldUpgradeLock()
			job := runningStepDown(cluster, "execution-2")
			base := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).
				WithObjects(withoutUpgradeStatus(cluster), job).
				WithStatusSubresource(&api.OpenBaoCluster{}, &batchv1.Job{}).Build()
			seedUpgradeStatus(t, base, cluster)
			before := cluster.DeepCopy()
			conflictErr := apierrors.NewConflict(batchv1.Resource("jobs"), job.Name, errors.New("status changed"))
			deletes := 0
			c := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, isJob := obj.(*batchv1.Job); isJob {
						t.Fatal("executor retirement must use the live reader")
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					current := &batchv1.Job{}
					require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(job), current))
					options := &client.DeleteOptions{}
					options.ApplyOptions(opts)
					require.Equal(t, metav1.DeletePropagationForeground, *options.PropagationPolicy)
					require.Equal(t, current.UID, *options.Preconditions.UID)
					require.Equal(t, current.ResourceVersion, *options.Preconditions.ResourceVersion)
					if deletes == 1 {
						current.Status.Active++
						require.NoError(t, base.Status().Update(ctx, current))
						require.NotEqual(t, obj.GetResourceVersion(), current.ResourceVersion)
						return conflictErr
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
			m := &Manager{client: c, reader: base, adminOpsMutator: testAdminOpsMutator(c)}
			decision := decideUpgrade(cluster)
			err := m.applyUpgradeDecision(t.Context(), logr.Discard(), cluster, decision)
			require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
			require.True(t, apierrors.IsConflict(err))
			require.Equal(t, before.Status, cluster.Status)
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
			require.Equal(t, before.Status, cluster.Status, "conflict must preserve the persisted checkpoint")
			require.NotEmpty(t, upgrade.PendingRequests(cluster).Retry)
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(job), job))
			require.Nil(t, job.DeletionTimestamp)
			require.Equal(t, 1, deletes)

			if action == upgradeRetry {
				retiredAttemptWorkload(t, base, cluster)
			}
			// The next reconcile reads the changed Job and retries both preconditions.
			require.NoError(t, m.applyUpgradeDecision(t.Context(), logr.Discard(), cluster, decision))
			require.Equal(t, 2, deletes)
			if action == upgradeRetarget {
				require.Nil(t, cluster.Status.Upgrade)
			} else {
				require.NotEqual(t, before.Status.Upgrade.ExecutionID, cluster.Status.Upgrade.ExecutionID)
				require.Nil(t, cluster.Status.Upgrade.Failure)
				require.Empty(t, upgrade.PendingRequests(cluster).Retry)
			}
		})
	}
}

func TestRollingExecutionIdentityPersistsAcrossRestartAndChangesForNewUpgrade(t *testing.T) {
	cluster, objects := rollingLifecycleObjects(false)
	c := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).
		WithObjects(append(objects, cluster)...).WithStatusSubresource(&api.OpenBaoCluster{}).Build()
	newManager := func() *Manager { return &Manager{client: c, reader: c, adminOpsMutator: testAdminOpsMutator(c)} }
	require.NoError(t, newManager().startUpgradeExecutionIfNeeded(t.Context(), logr.Discard(), cluster, nil, "rolling", ""))
	first := cluster.Status.Upgrade.ExecutionID
	require.NotEmpty(t, first)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	require.NoError(t, newManager().startUpgradeExecutionIfNeeded(t.Context(), logr.Discard(), cluster, nil, "rolling", ""))
	require.Equal(t, first, cluster.Status.Upgrade.ExecutionID)
	require.NoError(t, newManager().recordUpgradeCompletion(t.Context(), cluster, cluster.Status.Upgrade))
	original := cluster.DeepCopy()
	cluster.Status.CurrentVersion = cluster.Status.Upgrade.TargetVersion
	require.NoError(t, c.Status().Patch(t.Context(), cluster, client.MergeFrom(original)))
	require.NoError(t, newManager().clearRetiredUpgrade(t.Context(), cluster, ""))
	cluster.Spec.Version = "2.6.3"
	require.NoError(t, c.Update(t.Context(), cluster))
	require.NoError(t, newManager().startUpgradeExecutionIfNeeded(t.Context(), logr.Discard(), cluster, nil, "rolling", ""))
	require.NotEqual(t, first, cluster.Status.Upgrade.ExecutionID)
}
