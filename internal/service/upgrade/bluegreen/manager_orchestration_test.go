package bluegreen

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

const staleGreenRevision = "green-old"

func TestManager_StandaloneStrategy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                string
		requested, accepted openbaov1alpha1.UpdateStrategyType
		wait                bool
	}{
		{name: "nil upgrade config"},
		{name: "rolling strategy", requested: openbaov1alpha1.UpdateStrategyRollingUpdate},
		{name: "bluegreen strategy", requested: openbaov1alpha1.UpdateStrategyBlueGreen, wait: true},
		{name: "requested switch to bluegreen", requested: openbaov1alpha1.UpdateStrategyBlueGreen, accepted: openbaov1alpha1.UpdateStrategyRollingUpdate},
		{name: "requested switch to rolling", requested: openbaov1alpha1.UpdateStrategyRollingUpdate, accepted: openbaov1alpha1.UpdateStrategyBlueGreen, wait: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &openbaov1alpha1.OpenBaoCluster{}
			if tc.requested != "" {
				c.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{Strategy: tc.requested}
			}
			c.Status.AcceptedUpgradeStrategy = tc.accepted
			before := c.DeepCopy()
			// Only the selected strategy waits for initialization.
			report, err := (&Manager{}).Reconcile(t.Context(), logr.Discard(), c)
			require.NoError(t, err)
			require.Equal(t, &upgrade.BlueGreenObservation{}, report.BlueGreen)
			require.Equal(t, before, c)
			if tc.wait {
				require.Equal(t, constants.RequeueStandard, report.RequeueAfter)
			} else {
				require.Zero(t, report.RequeueAfter)
			}
		})
	}
}

const legacyOperationID = "legacy"

func TestManager_PromotionDuringPreflight(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		legacy, invalid bool
	}{
		{name: "legacy answer stays pending", legacy: true},
		{name: "unconfirmed offer withdrawn on hold"},
		{name: "unconfirmed offer withdrawn on failure", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := promotionCluster()
			bg := c.Status.BlueGreen
			c.Spec.Upgrade.Requests.Promote = "early"
			if tc.legacy {
				bg.Commitment, bg.OperationID = nil, legacyOperationID
			} else {
				bg.Commitment.Promotion = &openbaov1alpha1.BlueGreenPromotion{ID: "previous"}
			}
			if tc.invalid {
				bg.Commitment.BlueUID = ""
			} else {
				c.Status.BreakGlass = &openbaov1alpha1.BreakGlassStatus{Active: true, Nonce: "nonce"}
			}
			report, err := (&Manager{}).Reconcile(t.Context(), logr.Discard(), c)
			if tc.invalid {
				require.ErrorContains(t, err, "invalid BlueGreen commitment")
			} else {
				require.NoError(t, err)
			}
			require.Zero(t, report.Result)
			require.Equal(t, &upgrade.BlueGreenObservation{}, report.BlueGreen)
			if tc.legacy {
				require.Empty(t, report.Acknowledgements.Promote)
			} else {
				require.Equal(t, "early", report.Acknowledgements.Promote)
				require.Nil(t, bg.Commitment.Promotion)
			}
			require.Equal(t, openbaov1alpha1.PhaseSyncing, bg.Phase)
		})
	}
}

func TestManager_AcquireUpgradeLock_Contention(t *testing.T) {
	t.Parallel()

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "lock-contention",
			Namespace: "default",
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			BlueGreen: &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseDeployingGreen},
			OperationLock: &openbaov1alpha1.OperationLockStatus{
				Operation: openbaov1alpha1.ClusterOperationBackup,
				Holder:    "backup-controller",
				Message:   "backup running",
			},
		},
	}
	newManager := func(observed *openbaov1alpha1.OpenBaoCluster) *Manager {
		scheme := newBlueGreenTestScheme(t)
		k8sClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
			WithObjects(observed).
			Build()
		return &Manager{client: k8sClient, reader: k8sClient, scheme: scheme}
	}

	t.Run("not active upgrade requeues on contention", func(t *testing.T) {
		pending := cluster.DeepCopy()
		pending.Status.BlueGreen.Phase = openbaov1alpha1.PhaseIdle
		pending.Status.CurrentVersion, pending.Spec.Version = "2.4.4", "2.5.0"
		handled, result, err := newManager(pending).acquireUpgradeLock(t.Context(), logr.Discard(), pending)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !handled {
			t.Fatalf("expected handled=true")
		}
		if result.RequeueAfter != opslifecycle.RequeueDelay(opslifecycle.RetryClassLockContention) {
			t.Fatalf("requeueAfter=%v, want %v", result.RequeueAfter, opslifecycle.RequeueDelay(opslifecycle.RetryClassLockContention))
		}
	})

	t.Run("active upgrade returns explicit error on contention", func(t *testing.T) {
		handled, result, err := newManager(cluster).acquireUpgradeLock(t.Context(), logr.Discard(), cluster.DeepCopy())
		if !handled {
			t.Fatalf("expected handled=true")
		}
		if result != (recon.Result{}) {
			t.Fatalf("result=%v, want zero", result)
		}
		if err == nil || !strings.Contains(err.Error(), "operation lock is held") {
			t.Fatalf("expected contention error, got %v", err)
		}
	})
}

func TestManager_IdleUpgradeRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		current   string
		requested string
		wantLock  bool
		wantDelay time.Duration
	}{
		{name: "current version not established", requested: "1.2.3", wantDelay: time.Minute},
		{name: "already on target version", current: "1.2.3", requested: "1.2.3"},
		{name: "upgrade still needed", current: "1.2.3", requested: "1.2.4", wantLock: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newBlueGreenCluster()
			cluster.Status.CurrentVersion, cluster.Spec.Version = tc.current, tc.requested
			cluster.Spec.Image = "openbao/openbao:" + tc.requested
			mgr := &Manager{}

			// A request cannot take a lock until the source is known.
			cluster.Status.BlueGreen = nil
			stop, result, err := mgr.prepareUpgradeTarget(t.Context(), logr.Discard(), cluster)
			require.True(t, stop)
			if tc.wantLock {
				require.ErrorContains(t, err, "blue/green status is nil")
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.wantDelay, result.RequeueAfter)
			}
			require.Nil(t, cluster.Status.OperationLock)

			// A historical Job name without a reservation must not affect admission.
			cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
				Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "blue", PreUpgradeSnapshotJobName: "previous-snapshot",
			}
			blue := executionTestStatefulSet(cluster, "blue", cluster.Spec.Replicas, "openbao/openbao:1.2.3")
			mgr.client = fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).
				WithStatusSubresource(cluster).WithObjects(cluster, blue).Build()
			stop, result, err = mgr.prepareUpgradeTarget(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Equal(t, !tc.wantLock, stop)
			require.Equal(t, recon.Result{RequeueAfter: tc.wantDelay}, result)
			require.Equal(t, tc.wantLock, core.IsUpgradeOperationLockHeldByUs(cluster.Status.OperationLock))
		})
	}
}

func TestManager_ReconcileBlueGreen_BlocksUnsupportedTargetVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		current       string
		target        string
		image         string
		wantErrSubstr string
		wantReason    string
	}{
		{
			name:          "invalid target version",
			current:       "2.4.4",
			target:        "latest",
			wantErrSubstr: "invalid target version",
			wantReason:    upgrade.ReasonInvalidVersion,
		},
		{
			name:          "downgrade target version",
			current:       "2.5.0",
			target:        "2.4.4",
			wantErrSubstr: "downgrade from 2.5.0 to 2.4.4 is not supported",
			wantReason:    upgrade.ReasonDowngradeBlocked,
		},
		{
			name:          "semver image tag mismatch",
			current:       "2.4.4",
			target:        "2.5.0",
			image:         "openbao/openbao:2.4.4",
			wantErrSubstr: "spec.image tag \"2.4.4\" does not match spec.version \"2.5.0\"",
			wantReason:    upgrade.ReasonImageVersionMismatch,
		},
		{
			name:          "OpenBao 2.6.0 mixed-version blue green incompatibility",
			current:       "2.5.5",
			target:        "2.6.0",
			wantErrSubstr: "upgrade from OpenBao 2.5.5 to 2.6.0 is blocked",
			wantReason:    upgrade.ReasonUpgradeVersionIncompatible,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := newBlueGreenTestScheme(t)
			cluster := newBlueGreenCluster()
			cluster.Spec.Version = tt.target
			cluster.Spec.Image = tt.image
			if cluster.Spec.Image == "" {
				cluster.Spec.Image = "openbao/openbao:" + tt.target
			}
			cluster.Status.CurrentVersion = tt.current
			cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseIdle

			client := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
				WithObjects(cluster).
				Build()
			mgr := &Manager{client: client, scheme: scheme}

			_, err := mgr.Reconcile(t.Context(), logr.Discard(), cluster)
			if err == nil || !strings.Contains(err.Error(), tt.wantErrSubstr) {
				t.Fatalf("Reconcile() error = %v, want contains %q", err, tt.wantErrSubstr)
			}
			if !errors.Is(err, operatorerrors.ErrPermanentConfig) {
				t.Fatalf("expected permanent config error, got %v", err)
			}
			reason, ok := operatorerrors.Reason(err)
			if !ok {
				t.Fatalf("expected reasoned error, got %v", err)
			}
			if reason != tt.wantReason {
				t.Fatalf("reason = %q, want %q", reason, tt.wantReason)
			}
			latest := &openbaov1alpha1.OpenBaoCluster{}
			if getErr := client.Get(context.Background(), types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}, latest); getErr != nil {
				t.Fatalf("failed to get cluster: %v", getErr)
			}
			if latest.Status.OperationLock != nil {
				t.Fatalf("expected operation lock to be released, got %+v", latest.Status.OperationLock)
			}
			if cluster.Status.OperationLock != nil {
				t.Fatalf("expected in-memory operation lock to be released, got %+v", cluster.Status.OperationLock)
			}
		})
	}
}

func TestManager_MaybeHandleTargetRevisionDrift(t *testing.T) {
	t.Parallel()

	t.Run("early phase schedules cleanup when desired revision changes", func(t *testing.T) {
		scheme := newBlueGreenTestScheme(t)
		cluster := newBlueGreenCluster()
		cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseSyncing
		cluster.Status.BlueGreen.GreenRevision = staleGreenRevision
		cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
			Operation: openbaov1alpha1.ClusterOperationUpgrade,
			Holder:    core.UpgradeOperationLockHolder,
			Message:   "blue/green upgrade phase Syncing",
		}

		greenWorkload := newManagedCleanupStatefulSet(cluster, cluster.Status.BlueGreen.GreenRevision)

		client := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
			WithObjects(cluster, greenWorkload).
			Build()
		mgr := &Manager{client: client, scheme: scheme}

		handled, result, err := mgr.maybeHandleTargetRevisionDrift(t.Context(), logr.Discard(), cluster)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !handled {
			t.Fatal("expected handled=true")
		}
		if result.RequeueAfter != constants.RequeueShort {
			t.Fatalf("requeueAfter=%v, want %v", result.RequeueAfter, constants.RequeueShort)
		}
		if cluster.Status.BlueGreen.Phase != openbaov1alpha1.PhaseRollbackCleanup || cluster.Status.BlueGreen.GreenRevision != staleGreenRevision || cluster.Status.OperationLock == nil {
			t.Fatal("drift must retain the original candidate and reservation until cleanup")
		}
	})

	for _, phase := range []openbaov1alpha1.BlueGreenPhase{
		openbaov1alpha1.PhaseCleanup,
		openbaov1alpha1.PhaseRestoringReadReplicas,
	} {
		t.Run("completes current target when desired revision changes in "+string(phase), func(t *testing.T) {
			cluster := newBlueGreenCluster()
			cluster.Status.BlueGreen.Phase = phase
			cluster.Status.BlueGreen.GreenRevision = staleGreenRevision

			mgr := &Manager{}
			handled, _, err := mgr.maybeHandleTargetRevisionDrift(t.Context(), logr.Discard(), cluster)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if handled {
				t.Fatal("expected handled=false so the current phase continues")
			}
			if cluster.Status.BlueGreen.Phase != phase {
				t.Fatalf("phase = %s, want %s", cluster.Status.BlueGreen.Phase, phase)
			}
			if cluster.Status.BlueGreen.RollbackStartTime != nil {
				t.Fatal("rollback started after Blue peer removal")
			}
		})
	}

	t.Run("late phase triggers rollback when desired revision changes", func(t *testing.T) {
		cluster := newBlueGreenCluster()
		cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseDemotingBlue
		cluster.Status.BlueGreen.GreenRevision = staleGreenRevision

		mgr := &Manager{}
		handled, result, err := mgr.maybeHandleTargetRevisionDrift(t.Context(), logr.Discard(), cluster)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !handled {
			t.Fatal("expected handled=true")
		}
		if result.RequeueAfter != constants.RequeueShort {
			t.Fatalf("requeueAfter=%v, want %v", result.RequeueAfter, constants.RequeueShort)
		}
		if cluster.Status.BlueGreen.Phase != openbaov1alpha1.PhaseRollingBack {
			t.Fatalf("phase = %s, want RollingBack", cluster.Status.BlueGreen.Phase)
		}
		if cluster.Status.BlueGreen.RollbackStartTime == nil {
			t.Fatal("expected rollback to be started")
		}
		if cluster.Status.BlueGreen.RollbackReason != upgrade.ReasonVersionMismatch {
			t.Fatalf("rollback reason = %q, want %q", cluster.Status.BlueGreen.RollbackReason, upgrade.ReasonVersionMismatch)
		}
	})
}

func TestManagerWithClientFactoryUsesProvidedFactory(t *testing.T) {
	t.Parallel()

	scheme := newBlueGreenTestScheme(t)
	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	sentinel := errors.New("factory called")
	called := false
	factory := func(_ portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
		called = true
		return nil, sentinel
	}

	mgr := newManagerWithClientFactory(client, scheme, nil, nil, factory, portopenbao.ClientConfig{}, nil, nil, "")
	if mgr.clusterOps == nil {
		t.Fatal("expected clusterOps to be initialized")
	}
	if _, err := mgr.clientFactory(portopenbao.ClientConfig{}); !errors.Is(err, sentinel) {
		t.Fatalf("expected custom client factory to be installed, got %v", err)
	}
	if !called {
		t.Fatal("expected custom client factory to be invoked")
	}
}

func TestManager_FinalizeUpgradeTerminalState(t *testing.T) {
	t.Parallel()

	t.Run("foreign lock is ignored", func(t *testing.T) {
		cluster := newBlueGreenCluster()
		cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
			Operation: openbaov1alpha1.ClusterOperationBackup,
			Holder:    "backup-controller",
			Message:   "backup running",
		}
		mgr := &Manager{}

		foreign := cluster.Status.OperationLock.DeepCopy()
		require.NoError(t, mgr.finalizeUpgradeTerminalState(t.Context(), logr.Discard(), cluster, false))
		require.Equal(t, foreign, cluster.Status.OperationLock)
		require.Equal(t, openbaov1alpha1.PhaseIdle, cluster.Status.BlueGreen.Phase)
	})

	t.Run("owned lock is released", func(t *testing.T) {
		scheme := newBlueGreenTestScheme(t)
		cluster := newBlueGreenCluster()
		cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
			Operation: openbaov1alpha1.ClusterOperationUpgrade,
			Holder:    core.UpgradeOperationLockHolder,
			Message:   "blue/green upgrade phase Syncing",
		}
		client := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
			WithObjects(cluster).
			Build()
		mgr := &Manager{client: client, scheme: scheme}

		require.NoError(t, mgr.finalizeUpgradeTerminalState(t.Context(), logr.Discard(), cluster, false))
		require.Nil(t, cluster.Status.OperationLock)
		require.Equal(t, openbaov1alpha1.PhaseIdle, cluster.Status.BlueGreen.Phase)
	})
}

type workloadRuntimeStub struct {
	ensureBlueGreenStatusCalled bool
	lastCluster                 *openbaov1alpha1.OpenBaoCluster
	ensureStatefulSetCalled     bool
	lastConfigContent           string
	lastVerifiedImage           string
	lastVerifiedInitImage       string
	lastRevision                string
	lastDisableSelfInit         bool
	readErr                     error
	ensureStatefulSetErr        error
	checkedGreen                *appsv1.StatefulSet
	greenTemplateErr            error
}

func (s *workloadRuntimeStub) EnsureBlueGreenStatus(_ context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	s.ensureBlueGreenStatusCalled = true
	s.lastCluster = cluster
	return s.readErr
}

func (s *workloadRuntimeStub) CheckGreenTemplate(_ context.Context, cluster *openbaov1alpha1.OpenBaoCluster, set *appsv1.StatefulSet, config, image, initImage string) error {
	s.lastCluster, s.checkedGreen = cluster, set
	s.lastConfigContent, s.lastVerifiedImage, s.lastVerifiedInitImage = config, image, initImage
	return s.greenTemplateErr
}

func (s *workloadRuntimeStub) EnsureStatefulSetWithRevision(_ context.Context, _ logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, configContent string, verifiedImageDigest string, verifiedInitContainerDigest string, revision string, disableSelfInit bool) error {
	s.ensureStatefulSetCalled = true
	s.lastCluster = cluster
	s.lastConfigContent = configContent
	s.lastVerifiedImage = verifiedImageDigest
	s.lastVerifiedInitImage = verifiedInitContainerDigest
	s.lastRevision = revision
	s.lastDisableSelfInit = disableSelfInit
	return s.ensureStatefulSetErr
}

func TestManager_SettleBlueVersion(t *testing.T) {
	t.Parallel()

	t.Run("discovery error preserves the last checkpoint", func(t *testing.T) {
		cluster := newBlueGreenCluster()
		before := cluster.DeepCopy()
		readErr := errors.New("serving pool is ambiguous")
		mgr := &Manager{workloadRuntime: &workloadRuntimeStub{readErr: readErr}}
		completed, err := mgr.settleBlueVersion(t.Context(), logr.Discard(), cluster)
		require.ErrorIs(t, err, readErr)
		require.False(t, completed)
		require.Equal(t, before, cluster)
	})

	t.Run("nil workload runtime is a no-op", func(t *testing.T) {
		cluster := newBlueGreenCluster()
		before := cluster.DeepCopy()
		done, err := (&Manager{}).settleBlueVersion(t.Context(), logr.Discard(), cluster)
		require.NoError(t, err)
		require.False(t, done)
		require.Equal(t, before, cluster)
	})

	t.Run("recovers a legacy execution from the workload", func(t *testing.T) {
		cluster := newBlueGreenCluster()
		workload := &workloadRuntimeStub{}
		mgr := &Manager{workloadRuntime: workload}
		done, err := mgr.settleBlueVersion(t.Context(), logr.Discard(), cluster)
		require.NoError(t, err)
		require.False(t, done)
		require.True(t, workload.ensureBlueGreenStatusCalled)
		require.Same(t, cluster, workload.lastCluster)
	})

	t.Run("preserves the reserved source in Idle", func(t *testing.T) {
		cluster := newBlueGreenCluster()
		bg := cluster.Status.BlueGreen
		bg.Phase = openbaov1alpha1.PhaseIdle
		bg.OperationID = upgrade.BlueGreenCommitmentPrefix + "attempt"
		bg.Commitment = &openbaov1alpha1.BlueGreenCommitment{BlueUID: "reserved"}
		workload := &workloadRuntimeStub{}
		mgr := &Manager{workloadRuntime: workload}
		done, err := mgr.settleBlueVersion(t.Context(), logr.Discard(), cluster)
		require.NoError(t, err)
		require.False(t, done)
		require.False(t, workload.ensureBlueGreenStatusCalled)
	})
}

func TestRequestedGreenRevision(t *testing.T) {
	t.Parallel()

	cluster := newBlueGreenCluster()

	first := upgrade.RequestedGreenRevision(&cluster.Spec)
	second := upgrade.RequestedGreenRevision(&cluster.DeepCopy().Spec)
	if first == "" {
		t.Fatal("expected non-empty revision")
	}
	if first != second {
		t.Fatalf("expected deterministic revision, got %q and %q", first, second)
	}

	modified := cluster.DeepCopy()
	modified.Spec.Image = "openbao/openbao:2.6.0"
	if got := upgrade.RequestedGreenRevision(&modified.Spec); got == first {
		t.Fatalf("expected revision to change when spec changes, still got %q", got)
	}
}
