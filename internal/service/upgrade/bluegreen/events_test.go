package bluegreen

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func expectEventContains(t *testing.T, recorder *events.FakeRecorder, parts ...string) {
	t.Helper()

	select {
	case event := <-recorder.Events:
		for _, part := range parts {
			if !strings.Contains(event, part) {
				t.Fatalf("event %q does not contain %q", event, part)
			}
		}
	case <-time.After(time.Second):
		t.Fatal("expected event, got none")
	}
}

func TestHandlePhaseSyncing_EmitsManualHoldAndPromotionEvents(t *testing.T) {
	t.Parallel()

	t.Run("manual hold", func(t *testing.T) {
		t.Parallel()

		scheme := newBlueGreenTestScheme(t)
		cluster := newPhaseMachineCluster()
		cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseSyncing
		cluster.Status.BlueGreen.ManualPromotionRequired = true
		job := succeededExecutorJob(cluster, ActionWaitGreenSynced)
		recorder := events.NewFakeRecorder(10)
		manager := &Manager{
			client:   fake.NewClientBuilder().WithScheme(scheme).WithObjects(job).Build(),
			scheme:   scheme,
			recorder: recorder,
		}

		outcome, err := manager.handlePhaseSyncing(context.Background(), logr.Discard(), cluster)
		if err != nil {
			t.Fatalf("handlePhaseSyncing() error = %v", err)
		}
		if outcome.kind != phaseOutcomeHold {
			t.Fatalf("handlePhaseSyncing() outcome = %+v, want hold", outcome)
		}

		expectEventContains(t, recorder, "Normal", ReasonBlueGreenHoldEntered)
	})

	t.Run("promotion approved", func(t *testing.T) {
		t.Parallel()

		scheme := newBlueGreenTestScheme(t)
		cluster := newPhaseMachineCluster()
		cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseSyncing
		cluster.Status.BlueGreen.ManualPromotionRequired = true
		cluster.Spec.Upgrade.Requests = &openbaov1alpha1.UpgradeRequestConfig{
			Promote: "2026-03-10T12:00:00Z",
		}
		job := succeededExecutorJob(cluster, ActionWaitGreenSynced)
		recorder := events.NewFakeRecorder(10)
		manager := &Manager{
			client:   fake.NewClientBuilder().WithScheme(scheme).WithObjects(job).Build(),
			scheme:   scheme,
			recorder: recorder,
		}

		outcome, err := manager.handlePhaseSyncing(context.Background(), logr.Discard(), cluster)
		if err != nil {
			t.Fatalf("handlePhaseSyncing() error = %v", err)
		}
		if outcome.kind != phaseOutcomeAdvance || outcome.nextPhase != openbaov1alpha1.PhasePromoting {
			t.Fatalf("handlePhaseSyncing() outcome = %+v, want advance to promoting", outcome)
		}
		if outcome.acknowledgements.Promote != "2026-03-10T12:00:00Z" {
			t.Fatalf("promote acknowledgement = %q, want request token", outcome.acknowledgements.Promote)
		}
		if cluster.Status.UpgradeRequests != nil {
			t.Fatal("promotion decision changed observed request status")
		}

		expectEventContains(t, recorder, "Normal", ReasonBlueGreenPromotionApproved)
	})
}

func TestRecoverUpgrade_EmitsFailureAndRollbackStartedEvents(t *testing.T) {
	t.Parallel()
	cluster := newBlueGreenCluster()
	cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhasePromoting
	recorder := events.NewFakeRecorder(10)
	manager := &Manager{recorder: recorder}

	result, err := manager.recoverUpgrade(logr.Discard(), cluster, "promotion failed")
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.Equal(t, openbaov1alpha1.PhaseRollingBack, cluster.Status.BlueGreen.Phase)
	expectEventContains(t, recorder, "Warning", ReasonUpgradeFailed)
	expectEventContains(t, recorder, "Warning", ReasonRollbackStarted)
}

func TestHandleManualRollbackRequest_UnknownPhasePreservesRequest(t *testing.T) {
	t.Parallel()
	cluster := newBlueGreenCluster()
	cluster.Status.BlueGreen.Phase = "unrecognized"
	cluster.Spec.Upgrade.Requests = &openbaov1alpha1.UpgradeRequestConfig{Rollback: "pending"}
	before := cluster.DeepCopy()
	var ack upgrade.RequestAcknowledgements
	stop, result, err := (&Manager{}).handleManualRollbackRequest(logr.Discard(), cluster, &ack)
	require.ErrorContains(t, err, "unknown blue/green phase")
	require.True(t, stop)
	require.Zero(t, result)
	require.Empty(t, ack.Rollback)
	require.Equal(t, before, cluster)
}

func TestHandleManualRollbackRequest_EmitsRollbackStartedEvent(t *testing.T) {
	t.Parallel()

	cluster := newBlueGreenCluster()
	cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseDemotingBlue
	cluster.Status.BlueGreen.GreenRevision = deploymentNameSuffix
	cluster.Spec.Upgrade.Requests = &openbaov1alpha1.UpgradeRequestConfig{
		Rollback: "2026-03-10T12:05:00Z",
	}
	recorder := events.NewFakeRecorder(10)
	manager := &Manager{recorder: recorder}

	var acknowledgements upgrade.RequestAcknowledgements
	handled, result, err := manager.handleManualRollbackRequest(logr.Discard(), cluster, &acknowledgements)
	if err != nil {
		t.Fatalf("handleManualRollbackRequest() error = %v", err)
	}
	if !handled {
		t.Fatal("handled = false, want true")
	}
	if result.RequeueAfter <= 0 {
		t.Fatalf("result = %+v, want positive requeue", result)
	}
	if acknowledgements.Rollback != "2026-03-10T12:05:00Z" {
		t.Fatalf("rollback acknowledgement = %q, want request token", acknowledgements.Rollback)
	}
	if cluster.Status.UpgradeRequests != nil {
		t.Fatal("rollback decision changed observed request status")
	}

	expectEventContains(t, recorder, "Warning", ReasonRollbackStarted)
}

func TestHandleManualRollbackRequest_RefusedAfterBluePeerRemoval(t *testing.T) {
	t.Parallel()

	for _, phase := range []openbaov1alpha1.BlueGreenPhase{
		openbaov1alpha1.PhaseCleanup,
		openbaov1alpha1.PhaseRestoringReadReplicas,
	} {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()

			cluster := newBlueGreenCluster()
			cluster.Status.BlueGreen.Phase = phase
			cluster.Status.BlueGreen.GreenRevision = deploymentNameSuffix
			cluster.Spec.Upgrade.Requests = &openbaov1alpha1.UpgradeRequestConfig{
				Rollback: "2026-03-10T12:10:00Z",
			}
			recorder := events.NewFakeRecorder(10)
			manager := &Manager{recorder: recorder}

			var acknowledgements upgrade.RequestAcknowledgements
			handled, _, err := manager.handleManualRollbackRequest(logr.Discard(), cluster, &acknowledgements)
			if err != nil {
				t.Fatalf("handleManualRollbackRequest() error = %v", err)
			}
			if handled {
				t.Fatal("handled = true, want false after Blue peer removal started")
			}
			if cluster.Status.BlueGreen.Phase != phase {
				t.Fatalf("phase = %s, want %s", cluster.Status.BlueGreen.Phase, phase)
			}
			if acknowledgements.Rollback != "2026-03-10T12:10:00Z" {
				t.Fatalf("rollback acknowledgement = %q, want request token", acknowledgements.Rollback)
			}

			expectEventContains(t, recorder, "Warning", ReasonRollbackRefused)
		})
	}
}

func TestHandleManualRollbackRequest_IgnoresStaleRequestWhenIdle(t *testing.T) {
	t.Parallel()

	cluster := newBlueGreenCluster()
	cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseIdle
	cluster.Spec.Upgrade.Requests = &openbaov1alpha1.UpgradeRequestConfig{
		Rollback: "2026-03-10T12:15:00Z",
	}
	manager := &Manager{}

	var acknowledgements upgrade.RequestAcknowledgements
	handled, result, err := manager.handleManualRollbackRequest(logr.Discard(), cluster, &acknowledgements)
	if err != nil {
		t.Fatalf("handleManualRollbackRequest() error = %v", err)
	}
	if handled {
		t.Fatalf("handled = true, want false with result %+v", result)
	}
	if acknowledgements.Rollback != "2026-03-10T12:15:00Z" {
		t.Fatalf("rollback acknowledgement = %q, want request token", acknowledgements.Rollback)
	}
	if cluster.Status.UpgradeRequests != nil {
		t.Fatal("ignored rollback request changed observed request status")
	}
}

func TestBreakGlassEvents(t *testing.T) {
	t.Parallel()

	t.Run("entered", func(t *testing.T) {
		t.Parallel()

		cluster := newBlueGreenCluster()
		recorder := events.NewFakeRecorder(10)
		manager := &Manager{recorder: recorder}

		manager.enterBreakGlassRollbackConsensusRepairFailed(logr.Discard(), cluster, "rollback-job")

		if cluster.Status.BreakGlass == nil || !cluster.Status.BreakGlass.Active {
			t.Fatal("break glass not activated")
		}

		expectEventContains(t, recorder, "Warning", ReasonBreakGlassEntered)
	})

	t.Run("entered for rollback cleanup peer removal", func(t *testing.T) {
		t.Parallel()

		cluster := newBlueGreenCluster()
		recorder := events.NewFakeRecorder(10)
		manager := &Manager{recorder: recorder}

		manager.enterBreakGlassRollbackCleanupPeerRemovalFailed(logr.Discard(), cluster, "rollback-cleanup-job")

		if cluster.Status.BreakGlass == nil || !cluster.Status.BreakGlass.Active {
			t.Fatal("break glass not activated")
		}

		expectEventContains(t, recorder, "Warning", ReasonBreakGlassEntered)
	})

	t.Run("acknowledged", func(t *testing.T) {
		t.Parallel()

		cluster := newBlueGreenCluster()
		cluster.Status.BreakGlass = &openbaov1alpha1.BreakGlassStatus{
			Active: true,
			Nonce:  "nonce-1",
			Reason: openbaov1alpha1.BreakGlassReasonRollbackConsensusRepairFailed,
		}
		cluster.Spec.BreakGlassAck = "nonce-1"
		cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseRollingBack

		recorder := events.NewFakeRecorder(10)
		manager := &Manager{recorder: recorder}

		handled, result := manager.handleBreakGlassAck(logr.Discard(), cluster)
		if !handled {
			t.Fatal("handled = false, want true")
		}
		if result.RequeueAfter <= 0 {
			t.Fatalf("result = %+v, want positive requeue", result)
		}

		expectEventContains(t, recorder, "Normal", ReasonBreakGlassAcknowledged)
	})
}
