//go:build integration

package integration

import (
	"context"
	"io"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/restore"
)

type restoreHandoff struct {
	controller client.WithWatch
	submitter  client.Client
	request    *api.OpenBaoRestore
}

func newRestoreHandoff(t *testing.T, passes int) *restoreHandoff {
	t.Helper()
	request, controller := newAcceptedRestoreAuthorityRequest(t)
	f := &restoreHandoff{controller, newImpersonatedClient(t, "restore-submitter"), request}
	f.advance(t, passes)
	return f
}

func (f *restoreHandoff) advance(t *testing.T, passes int) {
	t.Helper()
	for range passes {
		f.request = getRestoreModelRequest(t, f.request.Namespace, f.request.Name)
		_, err := restore.NewManager(f.controller, k8sScheme, nil, nil, "").WithReader(k8sClient).
			Reconcile(ctx, logr.Discard(), f.request)
		require.NoError(t, err)
	}
}

func (f *restoreHandoff) target(t *testing.T) *api.OpenBaoCluster {
	t.Helper()
	return getRestoreModelCluster(t, f.request.Namespace, f.request.Spec.Cluster)
}

func (f *restoreHandoff) retire(t *testing.T) {
	t.Helper()
	if f.request.DeletionTimestamp == nil {
		require.NoError(t, f.submitter.Delete(ctx, f.request))
	}
	f.advance(t, 1)
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.request), &api.OpenBaoRestore{})))
	require.Nil(t, f.target(t).Status.OperationLock)
}

func (f *restoreHandoff) replace(t *testing.T) {
	t.Helper()
	f.retire(t)
	f.createSuccessor(t)
}

func (f *restoreHandoff) createSuccessor(t *testing.T) {
	t.Helper()
	f.submitSuccessor(t)
	require.NotNil(t, f.request.Status.Execution)
	require.Equal(t, api.RestoreExecutionStagePrepared, f.request.Status.Execution.Stage)
}

func (f *restoreHandoff) submitSuccessor(t *testing.T) {
	t.Helper()
	old := f.request
	f.request = &api.OpenBaoRestore{
		ObjectMeta: metav1.ObjectMeta{Name: old.Name, Namespace: old.Namespace}, Spec: old.Spec,
	}
	require.NoError(t, f.submitter.Create(ctx, f.request))
	f.advance(t, 2)
	require.NotEqual(t, old.UID, f.request.UID)
}

func (f *restoreHandoff) requireNoJob(t *testing.T) {
	t.Helper()
	jobs := &batchv1.JobList{}
	require.NoError(t, k8sClient.List(ctx, jobs, client.InNamespace(f.request.Namespace)))
	require.Empty(t, jobs.Items)
}

func TestRestoreFinalizerAdditionPreservesReplacement(t *testing.T) {
	installRestoreExecutionPolicy(t)
	f := newRestoreHandoff(t, 0)
	old := f.request.DeepCopy()
	const other = "example.org/retention"
	racing := interceptor.NewClient(f.controller, interceptor.Funcs{
		Patch: func(call context.Context, c client.WithWatch, obj client.Object,
			patch client.Patch, opts ...client.PatchOption,
		) error {
			require.NoError(t, f.submitter.Delete(call, old))
			f.request = &api.OpenBaoRestore{
				ObjectMeta: metav1.ObjectMeta{Name: old.Name, Namespace: old.Namespace, Finalizers: []string{other}},
				Spec:       old.Spec,
			}
			require.NoError(t, f.submitter.Create(call, f.request))
			return c.Patch(call, obj, patch, opts...)
		},
	})
	_, err := restore.NewManager(racing, k8sScheme, nil, nil, "").WithReader(k8sClient).
		Reconcile(ctx, logr.Discard(), old)
	require.True(t, apierrors.IsConflict(err), "stale finalizer addition: %v", err)
	current := getRestoreModelRequest(t, old.Namespace, old.Name)
	require.NotEqual(t, old.UID, current.UID)
	require.Equal(t, []string{other}, current.Finalizers)
	require.Empty(t, current.Status.Phase)
}

func TestRestoreDeletionPreservesReplacement(t *testing.T) {
	installRestoreExecutionPolicy(t)
	for _, point := range []string{"before reconcile", "during lock release", "during finalizer removal"} {
		t.Run(point, func(t *testing.T) {
			f := newRestoreHandoff(t, 2)
			require.NoError(t, f.submitter.Delete(ctx, f.request))
			old := getRestoreModelRequest(t, f.request.Namespace, f.request.Name)
			oldUID := old.UID
			require.NotNil(t, old.DeletionTimestamp)
			f.request = old.DeepCopy()
			if point == "before reconcile" {
				f.replace(t)
			}
			racing := interceptor.NewClient(f.controller, interceptor.Funcs{
				SubResourcePatch: func(call context.Context, c client.Client, sub string, obj client.Object,
					patch client.Patch, opts ...client.SubResourcePatchOption,
				) error {
					if _, ok := obj.(*api.OpenBaoCluster); ok && point == "during lock release" && f.request.UID == old.UID {
						f.replace(t)
					}
					return c.SubResource(sub).Patch(call, obj, patch, opts...)
				},
				Patch: func(call context.Context, c client.WithWatch, obj client.Object,
					patch client.Patch, opts ...client.PatchOption,
				) error {
					if _, ok := obj.(*api.OpenBaoRestore); ok && point == "during finalizer removal" && f.request.UID == old.UID {
						f.replace(t)
					}
					return c.Patch(call, obj, patch, opts...)
				},
			})
			_, err := restore.NewManager(racing, k8sScheme, nil, nil, "").WithReader(k8sClient).
				Reconcile(ctx, logr.Discard(), old)
			if point == "during finalizer removal" {
				require.True(t, apierrors.IsConflict(err), "stale finalizer patch: %v", err)
			} else {
				require.NoError(t, err)
			}
			current := getRestoreModelRequest(t, old.Namespace, old.Name)
			require.NotEqual(t, oldUID, current.UID)
			require.Equal(t, oldUID, old.UID)
			require.Equal(t, f.request.UID, current.UID)
			require.Equal(t, api.RestoreExecutionStagePrepared, current.Status.Execution.Stage)
			require.Contains(t, current.Finalizers, api.OpenBaoRestoreFinalizer)
			lock := f.target(t).Status.OperationLock
			require.NotNil(t, lock)
			require.Equal(t, constants.ControllerNameOpenBaoRestore+"/"+current.Name, lock.Holder)
			f.requireNoJob(t)
		})
	}
}

func TestRestoreCancelledDuringAcquisition(t *testing.T) {
	installRestoreExecutionPolicy(t)
	const label = "test.kubebao.org/interleaving"
	for _, point := range []string{
		"cluster label changed", "successor prepared", "successor during release", "successor waiting",
		"lost lock response", "interrupted confirmation", "interrupted release",
	} {
		t.Run(point, func(t *testing.T) {
			f := newRestoreHandoff(t, 1)
			old := f.request.DeepCopy()
			acquired, interrupted := false, false
			racing := interceptor.NewClient(f.controller, interceptor.Funcs{
				Get: func(call context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
					opts ...client.GetOption,
				) error {
					if _, ok := obj.(*api.OpenBaoRestore); ok && acquired && !interrupted && point == "interrupted confirmation" {
						interrupted = true
						return apierrors.NewTimeoutError("restore observation interrupted", 1)
					}
					return c.Get(call, key, obj, opts...)
				},
				SubResourcePatch: func(call context.Context, c client.Client, sub string, obj client.Object,
					patch client.Patch, opts ...client.SubResourcePatchOption,
				) error {
					cluster, ok := obj.(*api.OpenBaoCluster)
					if !ok {
						return c.SubResource(sub).Patch(call, obj, patch, opts...)
					}
					if clusterStatusDelta(t, patch, cluster).OperationLock == nil {
						if point == "interrupted release" && !interrupted {
							interrupted = true
							return io.ErrUnexpectedEOF
						}
						if point == "successor during release" && f.request.UID == old.UID {
							// Another observer has already released the old reservation.
							updateClusterStatus(t, f.target(t), func(s *api.OpenBaoClusterStatus) { s.OperationLock = nil })
							f.createSuccessor(t)
						}
						return c.SubResource(sub).Patch(call, obj, patch, opts...)
					}
					require.False(t, acquired)
					// Model a previous controller finalizing an unlocked
					// request without invalidating the outstanding patch.
					require.NoError(t, f.submitter.Delete(call, old))
					retired := getRestoreModelRequest(t, old.Namespace, old.Name)
					before := retired.DeepCopy()
					controllerutil.RemoveFinalizer(retired, api.OpenBaoRestoreFinalizer)
					remove := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
					require.NoError(t, f.controller.Patch(call, retired, remove))
					require.NoError(t, c.SubResource(sub).Patch(call, obj, patch, opts...))
					acquired = true
					switch point {
					case "cluster label changed":
						target := f.target(t)
						before := target.DeepCopy()
						if target.Labels == nil {
							target.Labels = map[string]string{}
						}
						target.Labels[label] = "after-acquisition"
						require.NoError(t, k8sClient.Patch(call, target, client.MergeFrom(before)))
					case "successor prepared":
						updateClusterStatus(t, f.target(t), func(s *api.OpenBaoClusterStatus) { s.OperationLock = nil })
						f.createSuccessor(t)
					case "successor waiting":
						f.submitSuccessor(t)
						require.Nil(t, f.request.Status.Execution)
						require.Equal(t, old.UID, f.target(t).Status.OperationLock.RequestUID)
					case "lost lock response":
						return io.ErrUnexpectedEOF
					}
					return nil
				},
			})
			_, err := restore.NewManager(racing, k8sScheme, nil, nil, "").WithReader(racing).
				Reconcile(ctx, logr.Discard(), old)
			require.True(t, acquired)
			target := f.target(t)
			switch point {
			case "cluster label changed":
				require.Equal(t, "after-acquisition", target.Labels[label])
				require.Nil(t, target.Status.OperationLock)
			case "successor waiting":
				require.Nil(t, target.Status.OperationLock)
				f.advance(t, 1)
				require.NotNil(t, f.request.Status.Execution)
				require.Equal(t, api.RestoreExecutionStagePrepared, f.request.Status.Execution.Stage)
				require.Equal(t, f.request.UID, f.target(t).Status.OperationLock.RequestUID)
			case "successor prepared", "successor during release":
				require.Equal(t, f.request.UID, target.Status.OperationLock.RequestUID)
				require.NotEqual(t, old.UID, f.request.UID)
				require.NotNil(t, target.Status.OperationLock)
				require.Equal(t, constants.ControllerNameOpenBaoRestore+"/"+f.request.Name, target.Status.OperationLock.Holder)
			default:
				require.Equal(t, point != "lost lock response", interrupted)
				require.Nil(t, target.Status.OperationLock)
			}
			require.NoError(t, err)
			require.Empty(t, target.Annotations[constants.AnnotationRestoreHold])
			f.requireNoJob(t)
		})
	}
}

func TestRetiredRestoreCannotReserveTarget(t *testing.T) {
	installRestoreExecutionPolicy(t)
	for _, tc := range []struct {
		name   string
		passes int
		during bool
	}{
		{"stale validation", 1, false},
		{"stale renewal", 2, false},
		{"deleted before first lock write", 1, true},
		{"deleted during lock renewal", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestoreHandoff(t, tc.passes)
			old := f.request.DeepCopy()
			if !tc.during {
				f.retire(t)
			} else if held := f.target(t); held.Status.OperationLock != nil {
				// metav1.Time serializes whole seconds. A renewal in the same
				// second would only send the resourceVersion precondition.
				updateClusterStatus(t, held, func(s *api.OpenBaoClusterStatus) {
					s.OperationLock.RenewedAt = nil
				})
			}
			attempts := 0
			racing := interceptor.NewClient(f.controller, interceptor.Funcs{
				SubResourcePatch: func(call context.Context, c client.Client, sub string, obj client.Object,
					patch client.Patch, opts ...client.SubResourcePatchOption,
				) error {
					if cluster, ok := obj.(*api.OpenBaoCluster); ok && clusterStatusDelta(t, patch, cluster).OperationLock != nil {
						attempts++
						if tc.during && attempts == 1 {
							f.retire(t)
						}
					}
					return c.SubResource(sub).Patch(call, obj, patch, opts...)
				},
			})
			_, err := restore.NewManager(racing, k8sScheme, nil, nil, "").WithReader(k8sClient).
				Reconcile(ctx, logr.Discard(), old)
			target := f.target(t)
			require.Nil(t, target.Status.OperationLock)
			require.Empty(t, target.Annotations[constants.AnnotationRestoreHold])
			f.requireNoJob(t)
			require.NoError(t, err)
			if tc.during {
				require.Equal(t, 1, attempts)
			} else {
				require.Zero(t, attempts)
			}
		})
	}
}
