package bluegreen

import (
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestBlueGreenAdmissionBindsSourceBeforeSnapshot(t *testing.T) {
	c := newPhaseMachineCluster()
	bg := c.Status.BlueGreen
	bg.Phase, bg.GreenRevision = api.PhaseIdle, ""
	c.Spec.Upgrade.PreUpgradeSnapshot = true
	c.Spec.Upgrade.BlueGreen.AutoPromote = false
	hook := &api.ValidationHookConfig{Image: "example.org/check:v1"}
	c.Spec.Upgrade.BlueGreen.Verification = &api.VerificationConfig{MinSyncDuration: "5m", PrePromotionHook: hook}
	blue := executionTestStatefulSet(c, bg.BlueRevision, c.Spec.Replicas, "openbao:2.4.4")
	cli := fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).WithObjects(blue).Build()
	m := &Manager{client: cli, reader: cli}
	outcome, err := m.handlePhaseIdle(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	require.Equal(t, phaseOutcomeRequeueAfter, outcome.kind)
	require.True(t, strings.HasPrefix(bg.OperationID, "bg-v2-p1-"))
	require.NotEmpty(t, bg.PreUpgradeSnapshotJobName)
	require.Empty(t, bg.GreenVersion)
	require.Empty(t, bg.GreenRevision)
	require.True(t, bg.ManualPromotionRequired)
	require.NotNil(t, bg.Commitment)
	require.Equal(t, blue.UID, bg.Commitment.BlueUID)
	require.True(t, bg.Commitment.SnapshotRequired)
	require.Equal(t, mustValidationHookSpecHash(t, hook), bg.Commitment.HookSpecHash)
	require.NotEmpty(t, bg.Commitment.TargetHash)
	require.NotEmpty(t, bg.Commitment.MinSyncDuration)
	jobs := &batchv1.JobList{}
	require.NoError(t, cli.List(t.Context(), jobs))
	require.Empty(t, jobs.Items)
}

func TestBlueGreenCannotRecoverMissingBoundCommitmentFromSpec(t *testing.T) {
	c := promotionCluster()
	c.Status.BlueGreen.Commitment = nil
	require.Error(t, (&Manager{}).ensureExecutionState(t.Context(), c))
}

func TestBoundTargetEditRespectsAcceptedDirection(t *testing.T) {
	for _, tc := range []struct {
		phase   api.BlueGreenPhase
		discard bool
	}{
		{api.PhaseSyncing, true},
		{api.PhasePromoting, false},
		{api.PhaseDemotingBlue, false},
		{api.PhaseCleanup, false},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			c := promotionCluster()
			bg := c.Status.BlueGreen
			bg.Phase = tc.phase
			bg.Commitment.Promotion = &api.BlueGreenPromotion{ID: "p1-reviewed", Binding: "checked", Accepted: !tc.discard}
			c.Spec.Version = "2.8.0"
			c.Spec.Replicas = 7
			handled, _, err := (&Manager{}).maybeHandleTargetRevisionDrift(t.Context(), logr.Discard(), c)
			require.NoError(t, err)
			require.Equal(t, tc.discard, handled)
			if tc.discard {
				require.Equal(t, api.PhaseRollbackCleanup, bg.Phase)
				require.Nil(t, bg.Commitment.Promotion)
			} else {
				require.Equal(t, tc.phase, bg.Phase)
				require.True(t, bg.Commitment.Promotion.Accepted)
			}
			require.EqualValues(t, 3, bg.GreenReplicas)
			require.Equal(t, "2.5.0", bg.GreenVersion)
		})
	}
}

func TestPromotionRetainsLongerSyncRequirement(t *testing.T) {
	c := promotionCluster()
	c.Status.BlueGreen.Commitment.MinSyncDuration = "10m"
	now := metav1.Now()
	c.Status.BlueGreen.StartTime = &now
	outcome, waiting, err := (&Manager{}).ensureMinimumSyncDuration(logr.Discard(), c)
	require.NoError(t, err)
	require.True(t, waiting)
	require.Greater(t, outcome.after, 9*time.Minute)
}

func TestTargetIdentityExcludesScheduleAndRequest(t *testing.T) {
	c := promotionCluster()
	c.Spec.Backup = &api.BackupSchedule{Schedule: "0 1 * * *"}
	m := &Manager{}
	resolve := func() string {
		t.Helper()
		target, err := m.resolveGreen(t.Context(), logr.Discard(), c)
		require.NoError(t, err)
		return target.hash
	}
	before := resolve()
	c.Spec.Upgrade.Requests.Promote = "changed"
	c.Spec.Backup.Schedule = "0 3 * * *"
	c.Generation++
	require.Equal(t, before, resolve())
	c.Spec.InitContainer.Image = "registry.example.org/custom-init:2"
	require.NotEqual(t, before, resolve())
}

func TestStricterManualApprovalAppliesToBoundAttempt(t *testing.T) {
	c := promotionCluster()
	c.Status.BlueGreen.ManualPromotionRequired = false
	c.Spec.Upgrade.BlueGreen.AutoPromote = false
	outcome, err := (&Manager{}).decideSyncPromotion(logr.Discard(), c, c.Status.BlueGreen.Commitment.SyncBinding, "observed-sync")
	require.NoError(t, err)
	require.True(t, outcome.observation.AwaitingPromotion)
	require.Empty(t, outcome.nextPhase)
}

func TestBoundAttemptRejectsIncompleteEvidence(t *testing.T) {
	for name, clear := range map[string]func(*api.BlueGreenStatus){
		"population":       func(bg *api.BlueGreenStatus) { bg.GreenReplicas = 0 },
		"source":           func(bg *api.BlueGreenStatus) { bg.BlueReplicas = 0 },
		"image":            func(bg *api.BlueGreenStatus) { bg.GreenImage = "" },
		"controller":       func(bg *api.BlueGreenStatus) { bg.Commitment.GreenControllerRevision = "" },
		"missing template": func(bg *api.BlueGreenStatus) { bg.Commitment.GreenTemplateHash = "" },
		"invalid template": func(bg *api.BlueGreenStatus) { bg.Commitment.GreenTemplateHash = "invalid" },
		"missing UID":      func(bg *api.BlueGreenStatus) { bg.Phase = api.PhaseDeployingGreen; bg.Commitment.GreenUID = "" },
		"snapshot":         func(bg *api.BlueGreenStatus) { bg.Commitment.SnapshotRequired = true },
		"decision":         func(bg *api.BlueGreenStatus) { bg.Phase = api.PhasePromoting },
	} {
		t.Run(name, func(t *testing.T) {
			c := promotionCluster()
			clear(c.Status.BlueGreen)
			require.Error(t, (&Manager{}).ensureExecutionState(t.Context(), c))
		})
	}
}

func TestBoundRequirementsOnlyTighten(t *testing.T) {
	c := promotionCluster()
	bg := c.Status.BlueGreen
	bg.ManualPromotionRequired = false
	u := c.Spec.Upgrade.BlueGreen
	u.AutoPromote = false
	u.AutoRollback = &api.AutoRollbackConfig{}
	hook := &api.ValidationHookConfig{Image: "test/verify:v1"}
	u.Verification = &api.VerificationConfig{MinSyncDuration: "15m", PrePromotionHook: hook}
	changed, err := strengthenRequirements(c)
	require.True(t, changed)
	require.NoError(t, err)
	require.True(t, bg.ManualPromotionRequired)
	require.Equal(t, mustValidationHookSpecHash(t, hook), bg.Commitment.HookSpecHash)
	require.Equal(t, "15m0s", bg.Commitment.MinSyncDuration)
	u.AutoPromote = true
	u.AutoRollback = nil
	u.Verification.MinSyncDuration = "10s"
	changed, err = strengthenRequirements(c)
	require.NoError(t, err)
	require.False(t, changed)
	require.True(t, bg.ManualPromotionRequired)
	auto, _ := permittedRollback(c)
	require.False(t, auto.OnJobFailure)
	require.False(t, auto.OnValidationFailure)
	u.Verification.PrePromotionHook = nil
	_, err = strengthenRequirements(c)
	require.ErrorContains(t, err, "hook")
	u.Verification.PrePromotionHook = &api.ValidationHookConfig{Image: "test/verify:v2"}
	_, err = strengthenRequirements(c)
	require.ErrorContains(t, err, "hook")
}

func TestGreenProposalUsesEffectiveStartupProbeBudget(t *testing.T) {
	c := promotionCluster()
	m := &Manager{}
	original, err := m.resolveGreen(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	c.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 60}}
	equivalent, err := m.resolveGreen(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	require.Equal(t, original.hash, equivalent.hash)
	c.Spec.Probes.Startup.FailureThreshold = 120
	extended, err := m.resolveGreen(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	require.NotEqual(t, original.hash, extended.hash)
}
