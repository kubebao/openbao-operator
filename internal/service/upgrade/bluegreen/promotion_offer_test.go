package bluegreen

import (
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/events"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

const boundAttempt = "bg-v2-p1-317fb8c8-4ed1-4fa9-9b26-ea12de566328"

func promotionCluster() *api.OpenBaoCluster {
	c := newPhaseMachineCluster()
	c.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{}
	bg := c.Status.BlueGreen
	core.CaptureBlueGreenTarget(c)
	bg.GreenRevision = upgrade.RequestedGreenRevision(&c.Spec)
	bg.OperationID, bg.Phase = boundAttempt, api.PhaseSyncing
	bg.ManualPromotionRequired = true
	bg.Commitment = &api.BlueGreenCommitment{
		BlueUID: "blue-uid", GreenUID: "green-uid", GreenControllerRevision: "green-1", GreenTemplateHash: strings.Repeat("a", 64),
		TargetHash: "target", SyncBinding: "candidate", MinSyncDuration: "0s", MaxJobFailures: 5, RollbackOnJobFailure: true, RollbackOnValidationFailure: true,
	}
	return c
}

func publishOffer(c *api.OpenBaoCluster) {
	bg := c.Status.BlueGreen
	c.Status.Operations = &api.ClusterOperationsStatus{Upgrade: &api.UpgradeReport{Active: &api.ActiveUpgrade{
		UpgradeExecution: api.UpgradeExecution{ExecutionID: bg.OperationID, Strategy: api.UpdateStrategyBlueGreen,
			FromVersion: c.Status.CurrentVersion, TargetVersion: bg.GreenVersion},
		Stage:     api.UpgradeStageAwaitingPromotion,
		Promotion: &api.PromotionOffer{ID: bg.Commitment.Promotion.ID, GreenRevision: bg.GreenRevision},
	}}}
}

func TestPromotionRequiresPreviousOffer(t *testing.T) {
	cluster := promotionCluster()
	cluster.Spec.Upgrade.Requests.Promote = "earlier"
	bg := cluster.Status.BlueGreen
	outcome, err := (&Manager{}).decideSyncPromotion(logr.Discard(), cluster, "candidate", "observed-sync")
	require.NoError(t, err)
	require.Empty(t, outcome.nextPhase, "an early answer cannot promote a candidate")
	require.True(t, outcome.observation.AwaitingPromotion)
	require.Equal(t, "earlier", outcome.acknowledgements.Promote)
	require.NotNil(t, bg.Commitment.Promotion)
	require.False(t, bg.Commitment.Promotion.Accepted)
	require.NotEmpty(t, bg.Commitment.Promotion.Binding)
	id := bg.Commitment.Promotion.ID
	require.Regexp(t, "^p1-[a-f0-9-]{36}$", id)

	// A partial status write cannot publish authority to approve.
	cluster.Spec.Upgrade.Requests.Promote = id
	outcome, err = (&Manager{}).decideSyncPromotion(logr.Discard(), cluster, "candidate", "observed-sync")
	require.NoError(t, err)
	require.Empty(t, outcome.nextPhase)
	require.NotEqual(t, id, bg.Commitment.Promotion.ID)
}

func TestRenewedOfferRejectsStaleAnswer(t *testing.T) {
	c := promotionCluster()
	decide := func() phaseOutcome {
		t.Helper()
		outcome, err := (&Manager{}).decideSyncPromotion(logr.Discard(), c, "candidate", "observed-sync")
		require.NoError(t, err)
		return outcome
	}
	require.True(t, decide().observation.AwaitingPromotion)
	publishOffer(c)
	first := c.Status.BlueGreen.Commitment.Promotion.DeepCopy()
	c = c.DeepCopy()
	require.True(t, decide().observation.AwaitingPromotion)
	require.Equal(t, first, c.Status.BlueGreen.Commitment.Promotion)

	c.Status.BlueGreen.Commitment.Promotion = nil
	c.Status.Operations = nil
	require.True(t, decide().observation.AwaitingPromotion)
	publishOffer(c)
	second := c.Status.BlueGreen.Commitment.Promotion.DeepCopy()
	require.NotEqual(t, first.ID, second.ID)
	c.Spec.Upgrade.Requests.Promote = first.ID
	ignored := decide()
	require.True(t, ignored.observation.AwaitingPromotion)
	require.Equal(t, first.ID, ignored.acknowledgements.Promote)
	require.Equal(t, second, c.Status.BlueGreen.Commitment.Promotion)

	c.Spec.Upgrade.Requests.Promote = second.ID
	accepted := decide()
	require.Equal(t, api.PhasePromoting, accepted.nextPhase)
	require.Equal(t, second.ID, accepted.acknowledgements.Promote)
	require.True(t, c.Status.BlueGreen.Commitment.Promotion.Accepted)
	require.False(t, accepted.observation.AwaitingPromotion)
}

func TestLegacyPromotionIgnoresBoundAnswer(t *testing.T) {
	c := promotionCluster()
	c.Status.BlueGreen.Commitment = nil
	c.Status.BlueGreen.OperationID = "bg-v2-legacy"
	c.Spec.Upgrade.Requests.Promote = "p1-deadbeef"
	outcome, err := (&Manager{}).decideSyncPromotion(logr.Discard(), c, "candidate", "observed-sync")
	require.NoError(t, err)
	require.Empty(t, outcome.nextPhase)
	require.True(t, outcome.observation.AwaitingPromotion)
	require.Equal(t, c.Spec.Upgrade.Requests.Promote, outcome.acknowledgements.Promote)
}

func TestRepeatedPromotionHoldDoesNotRepublishEvent(t *testing.T) {
	c := promotionCluster()
	recorder := events.NewFakeRecorder(4)
	m := &Manager{recorder: recorder}
	_, err := m.decideSyncPromotion(logr.Discard(), c, "candidate", "observed-sync")
	require.NoError(t, err)
	expectEventContains(t, recorder, "Normal", ReasonBlueGreenHoldEntered)
	publishOffer(c)
	id := c.Status.BlueGreen.Commitment.Promotion.ID
	next, err := m.decideSyncPromotion(logr.Discard(), c, "candidate", "observed-sync")
	require.NoError(t, err)
	require.True(t, next.observation.AwaitingPromotion)
	require.Equal(t, id, c.Status.BlueGreen.Commitment.Promotion.ID)
	require.Empty(t, recorder.Events)
}
