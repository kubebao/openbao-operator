package adminops

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	backupmanager "github.com/kubebao/openbao-operator/internal/service/backup"
	upgrademanager "github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/bluegreen"
	rollingupgrade "github.com/kubebao/openbao-operator/internal/service/upgrade/rolling"
)

type fakeSubReconciler struct {
	result recon.Result
	err    error
}

func (f fakeSubReconciler) Reconcile(_ context.Context, _ logr.Logger, _ *openbaov1alpha1.OpenBaoCluster) (upgrademanager.ReconcileResult, error) {
	return upgrademanager.ReconcileResult{Result: f.result}, f.err
}

type fakeMutatingSubReconciler struct {
	result           recon.Result
	err              error
	mutate           func(*openbaov1alpha1.OpenBaoCluster)
	acknowledgements upgrademanager.RequestAcknowledgements
}

func (f fakeMutatingSubReconciler) Reconcile(_ context.Context, _ logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (upgrademanager.ReconcileResult, error) {
	if f.mutate != nil {
		f.mutate(cluster)
	}
	return upgrademanager.ReconcileResult{Result: f.result, Acknowledgements: f.acknowledgements}, f.err
}

type recordingSubReconciler struct {
	name                   string
	calls                  *[]string
	result                 recon.Result
	snapshotCleanupPending bool
}

func (f recordingSubReconciler) Reconcile(_ context.Context, _ logr.Logger, _ *openbaov1alpha1.OpenBaoCluster) (upgrademanager.ReconcileResult, error) {
	*f.calls = append(*f.calls, f.name)
	return upgrademanager.ReconcileResult{Result: f.result, SnapshotCleanupPending: f.snapshotCleanupPending}, nil
}

func applicationForTest(
	plan reconcilerPlan,
	patchStatus StatusPatcher,
	errorStatus ErrorStatusBuilder,
) *Application {
	if errorStatus == nil {
		errorStatus = defaultErrorStatus
	}
	return &Application{
		plan:         plan,
		requeueShort: 5 * time.Second,
		patchStatus:  patchStatus,
		errorStatus:  errorStatus,
	}
}

func TestSnapshotCleanupRetryAllowsBackup(t *testing.T) {
	for _, tc := range []struct {
		name        string
		backupDelay time.Duration
		wantDelay   time.Duration
	}{
		{"idle", 0, time.Minute},
		{"later backup", time.Hour, time.Minute},
		{"earlier backup", 5 * time.Second, 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			app := applicationForTest(reconcilerPlan{
				upgradeReconcilers: []subReconciler{
					recordingSubReconciler{name: "rolling", calls: &calls, snapshotCleanupPending: true},
				},
				backupReconciler: recordingSubReconciler{
					name: "backup", calls: &calls, result: recon.Result{RequeueAfter: tc.backupDelay},
				},
			}, nil, nil)
			cluster := &openbaov1alpha1.OpenBaoCluster{}
			result, err := app.Reconcile(t.Context(), logr.Discard(), cluster.DeepCopy(), cluster, nil)
			require.NoError(t, err)
			require.Equal(t, []string{"rolling", "backup"}, calls)
			require.Equal(t, tc.wantDelay, result.RequeueAfter)
			require.Nil(t, cluster.Status.AdminOps.LastError)
		})
	}
}

func TestReconcile_PreservesAcknowledgementsAcrossReadBack(t *testing.T) {
	t.Parallel()
	checkpointErr := errors.New("checkpoint failed")
	for _, tt := range []struct {
		name   string
		result recon.Result
		err    error
		reason string
	}{
		{"complete", recon.Result{}, nil, "adminops-complete"},
		{"requeue", recon.Result{RequeueAfter: time.Minute}, nil, "adminops-requeue"},
		{"error", recon.Result{}, checkpointErr, "adminops-error"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cluster := &openbaov1alpha1.OpenBaoCluster{}
			want := upgrademanager.RequestAcknowledgements{Rollback: "rollback", Retry: "retry"}
			patches := 0
			application := applicationForTest(reconcilerPlan{
				upgradeReconcilers: []subReconciler{
					fakeMutatingSubReconciler{acknowledgements: upgrademanager.RequestAcknowledgements{Rollback: "rollback"}},
					fakeMutatingSubReconciler{
						result:           tt.result,
						err:              tt.err,
						acknowledgements: upgrademanager.RequestAcknowledgements{Retry: "retry"},
						mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) {
							// An immediate checkpoint refreshes the observed AdminOps plane.
							cluster.Status.UpgradeRequests = nil
							cluster.Status.AdminOps = nil
						},
					},
				},
			}, func(_ context.Context, _ logr.Logger, _, cluster *openbaov1alpha1.OpenBaoCluster, acknowledgements upgrademanager.RequestAcknowledgements, reason string) error {
				patches++
				require.Equal(t, tt.reason, reason)
				require.Equal(t, want, acknowledgements)
				require.Nil(t, cluster.Status.UpgradeRequests, "pending intent must remain separate from observed status")
				return nil
			}, nil)
			result, err := application.Reconcile(t.Context(), logr.Discard(), cluster.DeepCopy(), cluster, nil)
			if tt.err != nil {
				require.ErrorIs(t, err, tt.err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.result, result)
			require.Equal(t, 1, patches)
		})
	}
}

func TestReconcile_AcknowledgementsDoNotLeakBetweenPasses(t *testing.T) {
	t.Parallel()
	cluster := &openbaov1alpha1.OpenBaoCluster{}
	var recorded []upgrademanager.RequestAcknowledgements
	want := upgrademanager.RequestAcknowledgements{Promote: "promote"}
	application := applicationForTest(reconcilerPlan{
		upgradeReconcilers: []subReconciler{fakeMutatingSubReconciler{acknowledgements: want}},
	}, func(_ context.Context, _ logr.Logger, original, cluster *openbaov1alpha1.OpenBaoCluster, acknowledgements upgrademanager.RequestAcknowledgements, _ string) error {
		recorded = append(recorded, acknowledgements)
		return acknowledgements.ApplyTo(original, cluster)
	}, nil)
	_, err := application.Reconcile(t.Context(), logr.Discard(), cluster.DeepCopy(), cluster, nil)
	require.NoError(t, err)
	application.plan.upgradeReconcilers = []subReconciler{fakeSubReconciler{}}
	_, err = application.Reconcile(t.Context(), logr.Discard(), cluster.DeepCopy(), cluster, nil)
	require.NoError(t, err)
	require.Equal(t, []upgrademanager.RequestAcknowledgements{want, {}}, recorded)
	require.Equal(t, "promote", cluster.Status.UpgradeRequests.LastHandledPromote)
}

func TestReconcile_RunsCurrentOperationOwnerFirst(t *testing.T) {
	tests := []struct {
		name          string
		operationLock *openbaov1alpha1.OperationLockStatus
		wantCalls     []string
	}{
		{
			name: "backup lock runs backup before blocked upgrade",
			operationLock: &openbaov1alpha1.OperationLockStatus{
				Operation: openbaov1alpha1.ClusterOperationBackup,
				Holder:    "openbao-cluster/backup",
			},
			wantCalls: []string{"backup", "upgrade"},
		},
		{
			name:      "no lock keeps upgrade priority",
			wantCalls: []string{"upgrade"},
		},
		{
			name: "upgrade lock keeps upgrade priority",
			operationLock: &openbaov1alpha1.OperationLockStatus{
				Operation: openbaov1alpha1.ClusterOperationUpgrade,
				Holder:    "openbao-cluster/upgrade",
			},
			wantCalls: []string{"upgrade"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			application := applicationForTest(reconcilerPlan{
				upgradeReconcilers: []subReconciler{recordingSubReconciler{
					name:   "upgrade",
					calls:  &calls,
					result: recon.Result{RequeueAfter: time.Minute},
				}},
				backupReconciler: recordingSubReconciler{name: "backup", calls: &calls},
			}, nil, nil)

			cluster := &openbaov1alpha1.OpenBaoCluster{
				Status: openbaov1alpha1.OpenBaoClusterStatus{OperationLock: tt.operationLock},
			}
			result, err := application.Reconcile(
				context.Background(),
				logr.Discard(),
				cluster.DeepCopy(),
				cluster,
				nil,
			)
			if err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			if result.RequeueAfter != time.Minute {
				t.Fatalf("RequeueAfter = %v, want %v", result.RequeueAfter, time.Minute)
			}
			if !reflect.DeepEqual(calls, tt.wantCalls) {
				t.Fatalf("calls = %v, want %v", calls, tt.wantCalls)
			}
		})
	}
}

func TestApplicationReconcile_UsesCurrentOperationLockOnEveryPass(t *testing.T) {
	var calls []string
	application := applicationForTest(reconcilerPlan{
		upgradeReconcilers: []subReconciler{recordingSubReconciler{name: "upgrade", calls: &calls}},
		backupReconciler:   recordingSubReconciler{name: "backup", calls: &calls},
	}, nil, nil)

	backupLocked := &openbaov1alpha1.OpenBaoCluster{
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			OperationLock: &openbaov1alpha1.OperationLockStatus{
				Operation: openbaov1alpha1.ClusterOperationBackup,
				Holder:    "openbao-cluster/backup",
			},
		},
	}
	if _, err := application.Reconcile(
		context.Background(),
		logr.Discard(),
		backupLocked.DeepCopy(),
		backupLocked,
		nil,
	); err != nil {
		t.Fatalf("first Reconcile() error = %v", err)
	}

	upgradeLocked := &openbaov1alpha1.OpenBaoCluster{
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			OperationLock: &openbaov1alpha1.OperationLockStatus{
				Operation: openbaov1alpha1.ClusterOperationUpgrade,
				Holder:    "openbao-cluster/upgrade",
			},
		},
	}
	if _, err := application.Reconcile(
		context.Background(),
		logr.Discard(),
		upgradeLocked.DeepCopy(),
		upgradeLocked,
		nil,
	); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}

	wantCalls := []string{"backup", "upgrade", "upgrade", "backup"}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("calls = %v, want %v", calls, wantCalls)
	}
}

func TestReconcile_AdminOpsErrorPaths(t *testing.T) {
	now := metav1.Now()
	tests := []struct {
		name             string
		reconcilerErr    error
		patchErr         error
		wantErrContains  string
		wantRequeueAfter time.Duration
		wantPatchReason  string
	}{
		{
			name:             "transient connection error requeues with delay",
			reconcilerErr:    operatorerrors.WrapTransientConnection(errors.New("dial tcp: connection refused")),
			wantRequeueAfter: 5 * time.Second,
			wantPatchReason:  "adminops-error",
		},
		{
			name:             "transient overloaded error requeues with longer delay",
			reconcilerErr:    operatorerrors.WrapTransientRemoteOverloaded(errors.New("http 429")),
			wantRequeueAfter: 15 * time.Second,
			wantPatchReason:  "adminops-error",
		},
		{
			name:             "transient cluster state error requeues with delay",
			reconcilerErr:    operatorerrors.WrapTransientClusterState(errors.New("no leader found in cluster")),
			wantRequeueAfter: 5 * time.Second,
			wantPatchReason:  "adminops-error",
		},
		{
			name:            "patch failure takes precedence",
			reconcilerErr:   operatorerrors.WrapPermanentConfig(errors.New("bad config")),
			patchErr:        errors.New("status patch failed"),
			wantErrContains: "status patch failed",
			wantPatchReason: "adminops-error",
		},
		{
			name:            "permanent error returns original error",
			reconcilerErr:   operatorerrors.WrapPermanentConfig(errors.New("invalid setting")),
			wantErrContains: "invalid setting",
			wantPatchReason: "adminops-error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var recorded []error
			var patchReasons []string
			patchStatus := func(_ context.Context, _ logr.Logger, _ *openbaov1alpha1.OpenBaoCluster, _ *openbaov1alpha1.OpenBaoCluster, _ upgrademanager.RequestAcknowledgements, reason string) error {
				patchReasons = append(patchReasons, reason)
				return tt.patchErr
			}
			application := applicationForTest(
				reconcilerPlan{upgradeReconcilers: []subReconciler{fakeSubReconciler{err: tt.reconcilerErr}}},
				patchStatus,
				func(err error) *openbaov1alpha1.ControllerErrorStatus {
					return &openbaov1alpha1.ControllerErrorStatus{Reason: "MappedError", Message: err.Error(), At: &now}
				},
			)

			cluster := &openbaov1alpha1.OpenBaoCluster{
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					AdminOps: &openbaov1alpha1.AdminOpsControllerStatus{},
				},
			}
			original := cluster.DeepCopy()

			result, err := application.Reconcile(
				context.Background(),
				logr.Discard(),
				original,
				cluster,
				func(err error) { recorded = append(recorded, err) },
			)

			if tt.wantErrContains != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErrContains) {
					t.Fatalf("expected error containing %q, got %v", tt.wantErrContains, err)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if tt.wantRequeueAfter != 0 && result.RequeueAfter != tt.wantRequeueAfter {
				t.Fatalf("RequeueAfter=%v, want %v", result.RequeueAfter, tt.wantRequeueAfter)
			}

			if len(recorded) != 1 {
				t.Fatalf("recorded errors=%d, want 1", len(recorded))
			}

			if cluster.Status.AdminOps == nil || cluster.Status.AdminOps.LastError == nil {
				t.Fatalf("expected LastError to be set")
			}
			if cluster.Status.AdminOps.LastError.Reason != "MappedError" {
				t.Fatalf("LastError.Reason=%q, want MappedError", cluster.Status.AdminOps.LastError.Reason)
			}

			if len(patchReasons) != 1 || patchReasons[0] != tt.wantPatchReason {
				t.Fatalf("patch reasons=%v, want [%s]", patchReasons, tt.wantPatchReason)
			}
		})
	}
}

func TestReconcile_AdminOpsRequeueAndSuccess(t *testing.T) {
	t.Run("successful subreconciler requeue clears last error and is propagated", func(t *testing.T) {
		var patchReasons []string
		application := applicationForTest(
			reconcilerPlan{upgradeReconcilers: []subReconciler{fakeSubReconciler{result: recon.Result{RequeueAfter: 7 * time.Second}}}},
			func(_ context.Context, _ logr.Logger, _ *openbaov1alpha1.OpenBaoCluster, _ *openbaov1alpha1.OpenBaoCluster, _ upgrademanager.RequestAcknowledgements, reason string) error {
				patchReasons = append(patchReasons, reason)
				return nil
			},
			nil,
		)
		cluster := &openbaov1alpha1.OpenBaoCluster{
			Status: openbaov1alpha1.OpenBaoClusterStatus{
				AdminOps: &openbaov1alpha1.AdminOpsControllerStatus{LastError: &openbaov1alpha1.ControllerErrorStatus{Reason: "old"}},
			},
		}

		result, err := application.Reconcile(
			context.Background(),
			logr.Discard(),
			cluster.DeepCopy(),
			cluster,
			nil,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result.RequeueAfter != 7*time.Second {
			t.Fatalf("RequeueAfter=%v, want 7s", result.RequeueAfter)
		}
		if len(patchReasons) != 1 || patchReasons[0] != "adminops-requeue" {
			t.Fatalf("patch reasons=%v, want [adminops-requeue]", patchReasons)
		}
		if cluster.Status.AdminOps.LastError != nil {
			t.Fatalf("expected LastError to be cleared after an error-free requeue")
		}
	})

	t.Run("success clears last error and patches complete", func(t *testing.T) {
		cluster := &openbaov1alpha1.OpenBaoCluster{
			Status: openbaov1alpha1.OpenBaoClusterStatus{
				AdminOps: &openbaov1alpha1.AdminOpsControllerStatus{LastError: &openbaov1alpha1.ControllerErrorStatus{Reason: "old"}},
			},
		}
		var patchReasons []string
		application := applicationForTest(
			reconcilerPlan{upgradeReconcilers: []subReconciler{fakeSubReconciler{}}},
			func(_ context.Context, _ logr.Logger, _ *openbaov1alpha1.OpenBaoCluster, _ *openbaov1alpha1.OpenBaoCluster, _ upgrademanager.RequestAcknowledgements, reason string) error {
				patchReasons = append(patchReasons, reason)
				return nil
			},
			nil,
		)

		result, err := application.Reconcile(
			context.Background(),
			logr.Discard(),
			cluster.DeepCopy(),
			cluster,
			nil,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result != (recon.Result{}) {
			t.Fatalf("result=%v, want zero result", result)
		}
		if len(patchReasons) != 1 || patchReasons[0] != "adminops-complete" {
			t.Fatalf("patch reasons=%v, want [adminops-complete]", patchReasons)
		}
		if cluster.Status.AdminOps.LastError != nil {
			t.Fatalf("expected LastError to be cleared after success")
		}
	})

	t.Run("success recreates adminops status if a subreconciler refresh clears it", func(t *testing.T) {
		cluster := &openbaov1alpha1.OpenBaoCluster{
			Status: openbaov1alpha1.OpenBaoClusterStatus{
				AdminOps: &openbaov1alpha1.AdminOpsControllerStatus{LastError: &openbaov1alpha1.ControllerErrorStatus{Reason: "old"}},
			},
		}
		var patchReasons []string
		application := applicationForTest(
			reconcilerPlan{upgradeReconcilers: []subReconciler{fakeMutatingSubReconciler{
				mutate: func(cluster *openbaov1alpha1.OpenBaoCluster) {
					cluster.Status.AdminOps = nil
				},
			}}},
			func(_ context.Context, _ logr.Logger, _ *openbaov1alpha1.OpenBaoCluster, _ *openbaov1alpha1.OpenBaoCluster, _ upgrademanager.RequestAcknowledgements, reason string) error {
				patchReasons = append(patchReasons, reason)
				return nil
			},
			nil,
		)

		result, err := application.Reconcile(
			context.Background(),
			logr.Discard(),
			cluster.DeepCopy(),
			cluster,
			nil,
		)
		if err != nil {
			t.Fatalf("unexpected error on refreshed success path: %v", err)
		}
		if result != (recon.Result{}) {
			t.Fatalf("result=%v, want zero result", result)
		}
		if cluster.Status.AdminOps == nil {
			t.Fatalf("expected AdminOps status to be recreated")
		}
		if cluster.Status.AdminOps.LastError != nil {
			t.Fatalf("expected recreated AdminOps status to have nil LastError")
		}
		if len(patchReasons) != 1 || patchReasons[0] != "adminops-complete" {
			t.Fatalf("patch reasons=%v, want [adminops-complete]", patchReasons)
		}
	})
}

func TestReconcile_InitializesAdminOpsStatus(t *testing.T) {
	application := applicationForTest(
		reconcilerPlan{upgradeReconcilers: []subReconciler{fakeSubReconciler{}}},
		nil,
		nil,
	)

	cluster := &openbaov1alpha1.OpenBaoCluster{}
	_, err := application.Reconcile(
		context.Background(),
		logr.Discard(),
		cluster.DeepCopy(),
		cluster,
		nil,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cluster.Status.AdminOps == nil {
		t.Fatalf("expected AdminOps status to be initialized")
	}
}

func assertRecorderInjected(t *testing.T, value any) {
	t.Helper()

	field := reflect.ValueOf(value).Elem().FieldByName("recorder")
	if !field.IsValid() {
		t.Fatal("recorder field not found")
	}
	if field.IsNil() {
		t.Fatal("recorder field is nil")
	}
}

func TestNewApplication_BuildsReconcilersAndInjectsRecorder(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	recorder := events.NewFakeRecorder(10)

	application := NewApplication(Dependencies{
		Client:       k8sClient,
		APIReader:    k8sClient,
		Scheme:       scheme,
		Recorder:     recorder,
		RequeueShort: 9 * time.Second,
	}, nil, nil)
	if application.requeueShort != 9*time.Second {
		t.Fatalf("requeueShort = %v, want 9s", application.requeueShort)
	}
	if application.errorStatus == nil {
		t.Fatal("errorStatus is nil")
	}
	orderedReconcilers := application.plan.orderedFor(&openbaov1alpha1.OpenBaoCluster{})

	if len(orderedReconcilers) != 4 {
		t.Fatalf("len(reconcilers) = %d, want 4", len(orderedReconcilers))
	}

	if _, ok := orderedReconcilers[0].(reconcilerWithoutRequests).inner.(*upgrademanager.StrategyTransitionManager); !ok {
		t.Fatalf("reconcilers[0] = %T, want *upgrade.StrategyTransitionManager", orderedReconcilers[0])
	}

	blueGreenMgr, ok := orderedReconcilers[1].(*bluegreen.Manager)
	if !ok {
		t.Fatalf("reconcilers[1] = %T, want *bluegreen.Manager", orderedReconcilers[1])
	}
	assertRecorderInjected(t, blueGreenMgr)

	rollingMgr, ok := orderedReconcilers[2].(*rollingupgrade.Manager)
	if !ok {
		t.Fatalf("reconcilers[2] = %T, want *rollingupgrade.Manager", orderedReconcilers[2])
	}
	assertRecorderInjected(t, rollingMgr)

	backupMgr, ok := orderedReconcilers[3].(reconcilerWithoutRequests).inner.(*backupmanager.Manager)
	if !ok {
		t.Fatalf("reconcilers[3] = %T, want *backup.Manager", orderedReconcilers[3])
	}
	assertRecorderInjected(t, backupMgr)
}
