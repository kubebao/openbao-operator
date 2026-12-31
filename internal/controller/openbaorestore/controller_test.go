package openbaorestore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	controllermetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	appopenbaorestore "github.com/kubebao/openbao-operator/internal/app/openbaorestore"
	"github.com/kubebao/openbao-operator/internal/platform/admission"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/observability"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
)

type recordingRestoreReconciler struct {
	calls           int
	result          recon.Result
	err             error
	removeFinalizer bool
	observed        *openbaov1alpha1.OpenBaoRestore
}

func (r *recordingRestoreReconciler) Reconcile(
	_ context.Context,
	_ logr.Logger,
	restoreResource *openbaov1alpha1.OpenBaoRestore,
) (recon.Result, error) {
	r.calls++
	r.observed = restoreResource
	if r.removeFinalizer {
		controllerutil.RemoveFinalizer(restoreResource, openbaov1alpha1.OpenBaoRestoreFinalizer)
	}
	return r.result, r.err
}

func restoreTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	return scheme
}

func unavailableAdmission(t *testing.T, reader client.Reader) *admission.Tracker {
	t.Helper()
	t.Setenv("OPENBAO_UNSAFE_ADMISSION_DISABLED", "")
	t.Cleanup(func() { admission.SetAdmissionDependenciesReady(false) })
	tracker := admission.NewTracker(reader, admission.DefaultDependencies(), admission.DefaultNamePrefixes(), time.Hour)
	tracker.Set(admission.Status{CheckedAt: time.Now(), OverallReady: false})
	return tracker
}

func setAdmissionReady(t *testing.T) {
	t.Helper()
	t.Setenv("OPENBAO_UNSAFE_ADMISSION_DISABLED", "")
	admission.SetAdmissionDependenciesReady(true)
	t.Cleanup(func() {
		admission.SetAdmissionDependenciesReady(false)
	})
}

func TestOpenBaoRestoreReconciler_Reconcile_NotFound(t *testing.T) {
	setAdmissionReady(t)

	scheme := restoreTestScheme(t)
	require.NoError(t, corev1.AddToScheme(scheme))

	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	recorder := &recordingRestoreReconciler{}
	r := &OpenBaoRestoreReconciler{Client: c, RestoreReconciler: recorder}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "missing",
			Namespace: "default",
		},
	}

	result, err := r.Reconcile(t.Context(), req)
	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
	assert.Zero(t, recorder.calls)
}

func TestOpenBaoRestoreReconciler_AdmissionDependencyLoss(t *testing.T) {
	t.Run("deletion continues", func(t *testing.T) {
		scheme := restoreTestScheme(t)
		require.NoError(t, batchv1.AddToScheme(scheme))
		now := metav1.Now()
		restore := &openbaov1alpha1.OpenBaoRestore{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "deleting-restore",
				Namespace:         "default",
				DeletionTimestamp: &now,
				Finalizers:        []string{openbaov1alpha1.OpenBaoRestoreFinalizer},
			},
			Spec: openbaov1alpha1.OpenBaoRestoreSpec{Cluster: "missing-cluster"},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(restore).Build()
		r := &OpenBaoRestoreReconciler{
			Client:            c,
			AdmissionTracker:  unavailableAdmission(t, c),
			RestoreReconciler: appopenbaorestore.NewRestoreReconciler(appopenbaorestore.RestoreDependencies{Client: c, APIReader: c, Scheme: scheme}),
		}

		result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(restore)})
		require.NoError(t, err)
		assert.Equal(t, ctrl.Result{}, result)
		current := &openbaov1alpha1.OpenBaoRestore{}
		err = c.Get(t.Context(), client.ObjectKeyFromObject(restore), current)
		if err == nil {
			assert.NotContains(t, current.Finalizers, openbaov1alpha1.OpenBaoRestoreFinalizer)
		} else {
			assert.True(t, apierrors.IsNotFound(err))
		}
	})

	t.Run("normal reconcile remains paused", func(t *testing.T) {
		scheme := restoreTestScheme(t)
		restore := &openbaov1alpha1.OpenBaoRestore{
			ObjectMeta: metav1.ObjectMeta{Name: "active-restore", Namespace: "default"},
			Spec:       openbaov1alpha1.OpenBaoRestoreSpec{Cluster: "test-cluster"},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(restore).Build()
		r := &OpenBaoRestoreReconciler{
			Client:            c,
			AdmissionTracker:  unavailableAdmission(t, c),
			RestoreReconciler: appopenbaorestore.NewRestoreReconciler(appopenbaorestore.RestoreDependencies{Client: c, APIReader: c, Scheme: scheme}),
		}

		result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(restore)})
		require.NoError(t, err)
		assert.Equal(t, constants.RequeueShort, result.RequeueAfter)
		current := &openbaov1alpha1.OpenBaoRestore{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(restore), current))
		assert.Empty(t, current.Finalizers)
	})

	t.Run("committed execution continues observation", func(t *testing.T) {
		scheme := restoreTestScheme(t)
		restore := &openbaov1alpha1.OpenBaoRestore{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "committed-restore",
				Namespace: "default",
				UID:       types.UID("committed-restore-uid"),
			},
			Spec: openbaov1alpha1.OpenBaoRestoreSpec{Cluster: "test-cluster"},
			Status: openbaov1alpha1.OpenBaoRestoreStatus{
				Phase: openbaov1alpha1.RestorePhaseRunning,
				Execution: &openbaov1alpha1.RestoreExecutionStatus{
					OperationID: "committed-restore-uid",
					Stage:       openbaov1alpha1.RestoreExecutionStageCreated,
					JobName:     "restore-committed-restore",
				},
			},
		}
		restoreGetCalls := 0
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(restore).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*openbaov1alpha1.OpenBaoRestore); ok {
						restoreGetCalls++
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).
			Build()
		recorder := &recordingRestoreReconciler{result: recon.Result{RequeueAfter: 7 * time.Second}}
		r := &OpenBaoRestoreReconciler{
			Client:            c,
			AdmissionTracker:  unavailableAdmission(t, c),
			RestoreReconciler: recorder,
		}

		result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(restore)})
		require.NoError(t, err)
		assert.Equal(t, 7*time.Second, result.RequeueAfter)
		assert.Equal(t, 1, recorder.calls)
		assert.Equal(t, 1, restoreGetCalls)
		require.NotNil(t, recorder.observed)
		assert.Equal(t, restore.Name, recorder.observed.Name)
		assert.Equal(t, restore.Status.Execution.OperationID, recorder.observed.Status.Execution.OperationID)
	})
}

func TestOpenBaoRestoreReconciler_DeletingRecoveryAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, acknowledgement string
		restart, blocked      bool
	}{
		{name: "Resume", acknowledgement: "operation/Resume", blocked: true},
		{name: "Abandon", acknowledgement: "operation/Abandon"},
		{acknowledgement: "operation/"},
		{name: "restart after removal", restart: true, blocked: true},
		{name: "restart with foreign Abandon", restart: true, acknowledgement: "other/Abandon", blocked: true},
		{name: "restart with malformed Abandon", restart: true, acknowledgement: "operation/Abandon/extra", blocked: true},
		{name: "abandon restart", restart: true, acknowledgement: "operation/Abandon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := restoreTestScheme(t)
			now := metav1.Now()
			request := &openbaov1alpha1.OpenBaoRestore{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default", Name: "deleting", UID: "operation",
					DeletionTimestamp: &now,
					Finalizers:        []string{openbaov1alpha1.OpenBaoRestoreFinalizer},
					Annotations:       map[string]string{constants.AnnotationRestoreAcknowledge: tc.acknowledgement},
				},
				Status: openbaov1alpha1.OpenBaoRestoreStatus{
					Phase: openbaov1alpha1.RestorePhaseUnknown,
					Execution: &openbaov1alpha1.RestoreExecutionStatus{
						OperationID: "operation", Stage: openbaov1alpha1.RestoreExecutionStageUnknown,
					},
				},
			}
			if tc.restart {
				request.Status.Restart = &openbaov1alpha1.RestoreRestartStatus{}
			}
			if tc.acknowledgement == "" {
				request.Annotations = nil
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(request).Build()
			recorder := &recordingRestoreReconciler{}
			r := &OpenBaoRestoreReconciler{
				Client:            c,
				AdmissionTracker:  unavailableAdmission(t, c),
				RestoreReconciler: recorder,
			}

			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(request)})
			require.NoError(t, err)
			if tc.blocked {
				assert.Zero(t, recorder.calls)
				assert.Equal(t, constants.RequeueShort, result.RequeueAfter)
			} else {
				assert.Equal(t, 1, recorder.calls)
			}
		})
	}
}

func TestOpenBaoRestoreReconciler_SetupWithManager_RequiresRestoreReconciler(t *testing.T) {
	err := (&OpenBaoRestoreReconciler{}).SetupWithManager(t.Context(), nil)

	require.EqualError(t, err, "restore reconciler is not configured")
}

func TestRestoreReconcileMetrics_Lifecycle(t *testing.T) {
	t.Setenv("OPENBAO_UNSAFE_ADMISSION_DISABLED", "true")
	for _, tc := range []struct {
		name                                     string
		absent, deleting, removeFinalizer, clear bool
		result                                   recon.Result
		err                                      error
		readFailure                              bool
		wantReason                               string
	}{
		{name: "owner absent", absent: true, clear: true},
		{name: "completed finalization", deleting: true, removeFinalizer: true, clear: true},
		{name: "active request loses finalizer", removeFinalizer: true},
		{name: "committed execution draining", deleting: true, result: recon.Result{RequeueAfter: time.Second}},
		{name: "finalizer patch failed", deleting: true, removeFinalizer: true, err: errors.New("patch failed"), wantReason: "Error"},
		{name: "child Job not found", deleting: true, err: apierrors.NewNotFound(schema.GroupResource{Resource: "jobs"}, "child"), wantReason: "Error"},
		{name: "target cluster not found", err: apierrors.NewNotFound(schema.GroupResource{Resource: "openbaoclusters"}, "target"), wantReason: "Error"},
		{name: "request read failed", readFailure: true,
			err: operatorerrors.WithReason("ReadFailed", errors.New("read unavailable")), wantReason: "ReadFailed"},
		{name: "manager failed with retry", result: recon.Result{RequeueAfter: 3 * time.Second},
			err: operatorerrors.WithReason("RestoreBlocked", errors.New("blocked")), wantReason: "RestoreBlocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := client.ObjectKey{Namespace: "metrics", Name: t.Name()}
			restoreLists := 0
			builder := fake.NewClientBuilder().WithScheme(restoreTestScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, cached client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if tc.readFailure {
						return tc.err
					}
					return cached.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, cached client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*openbaov1alpha1.OpenBaoRestoreList); ok {
						restoreLists++
					}
					return cached.List(ctx, list, opts...)
				},
			})
			if !tc.absent {
				restore := &openbaov1alpha1.OpenBaoRestore{ObjectMeta: metav1.ObjectMeta{
					Namespace: key.Namespace, Name: key.Name,
					Finalizers: []string{openbaov1alpha1.OpenBaoRestoreFinalizer},
				}, Spec: openbaov1alpha1.OpenBaoRestoreSpec{Cluster: "target"}}
				if tc.deleting {
					now := metav1.Now()
					restore.DeletionTimestamp = &now
				}
				builder.WithObjects(restore)
			}
			recorder := &recordingRestoreReconciler{removeFinalizer: tc.removeFinalizer, result: tc.result, err: tc.err}
			r := &OpenBaoRestoreReconciler{Client: builder.Build(), RestoreReconciler: recorder}
			seedReconcileMetrics(t, key, controllerNameOpenBaoRestore)
			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, ctrl.Result{RequeueAfter: tc.result.RequeueAfter}, result)
			if tc.absent || tc.readFailure {
				require.Zero(t, recorder.calls)
			} else {
				require.Equal(t, 1, recorder.calls)
			}
			require.Zero(t, restoreLists, "restore polling must not list requests for metric updates")
			counts := reconcileMetricCounts(t, key, controllerNameOpenBaoRestore)
			if tc.clear {
				require.Empty(t, counts)
				return
			}
			want := map[string]float64{"duration": 2, "error/FirstReason": 1, "error/SecondReason": 1}
			if tc.wantReason != "" {
				want["error/"+tc.wantReason] = 1
			}
			require.Equal(t, want, counts)
		})
	}
}

func reconcileMetricCounts(t *testing.T, key client.ObjectKey, controller string) map[string]float64 {
	t.Helper()
	families, err := controllermetrics.Registry.Gather()
	require.NoError(t, err)
	counts := make(map[string]float64)
	for _, family := range families {
		if family.GetName() != "openbao_reconcile_duration_seconds" && family.GetName() != "openbao_reconcile_errors_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := make(map[string]string)
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["namespace"] != key.Namespace || labels["name"] != key.Name || labels["controller"] != controller {
				continue
			}
			if family.GetName() == "openbao_reconcile_duration_seconds" {
				counts["duration"] = float64(metric.GetHistogram().GetSampleCount())
			} else {
				counts["error/"+labels["reason"]] = metric.GetCounter().GetValue()
			}
		}
	}
	return counts
}

func seedReconcileMetrics(t *testing.T, key client.ObjectKey, controller string) {
	t.Helper()
	m := observability.NewReconcileMetrics(key.Namespace, key.Name, controller)
	t.Cleanup(m.Clear)
	m.ObserveDuration(1)
	m.IncrementError("FirstReason")
	m.IncrementError("SecondReason")
}
