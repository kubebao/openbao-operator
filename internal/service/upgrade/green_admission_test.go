package upgrade

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

const offeredID = "p1-first"

func promotionCluster() *api.OpenBaoCluster {
	c := &api.OpenBaoCluster{}
	c.Generation = 3
	c.UID = "installation"
	c.Spec.Upgrade = &api.UpgradeConfig{Requests: &api.UpgradeRequestConfig{Promote: offeredID}}
	c.Status.CurrentVersion = "2.6.4"
	c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	c.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade, Holder: core.UpgradeOperationLockHolder}
	c.Status.BlueGreen = &api.BlueGreenStatus{
		OperationID: "bg-v2-p1-one", Phase: api.PhaseSyncing, GreenVersion: "2.6.5", GreenRevision: nextRevision, ManualPromotionRequired: true,
		Commitment: &api.BlueGreenCommitment{BlueUID: "source", GreenUID: "admitted", GreenControllerRevision: "green-1", TargetHash: "target", Promotion: &api.BlueGreenPromotion{ID: offeredID, Binding: "validated"}},
	}
	return c
}

func TestPromotionOfferProjection(t *testing.T) {
	c := promotionCluster()
	before := c.Status.DeepCopy()
	reportBlueGreen(before, &c.Status, BlueGreenObservation{AwaitingPromotion: true})
	active := c.Status.Operations.Upgrade.Active
	require.Equal(t, api.UpgradeStageAwaitingPromotion, active.Stage)
	require.Equal(t, &api.PromotionOffer{ID: offeredID, GreenRevision: nextRevision}, active.Promotion)
	// An earlier observation must not resurrect an offer after validation was withdrawn.
	c.Status.BlueGreen.Commitment.Promotion = nil
	reportBlueGreen(before, &c.Status, BlueGreenObservation{AwaitingPromotion: true})
	active = c.Status.Operations.Upgrade.Active
	require.Equal(t, api.UpgradeStageSyncing, active.Stage)
	require.Nil(t, active.Promotion)
	core.ResetBlueGreenTransientState(c.Status.BlueGreen)
	require.Nil(t, c.Status.BlueGreen.Commitment)
}

func TestPromotionAnswerNeedsPublishedOffer(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*api.OpenBaoCluster, *api.OpenBaoCluster, *ReconcileResult)
	}{
		{"not published", func(c, _ *api.OpenBaoCluster, _ *ReconcileResult) { c.Status.Operations = nil }},
		{"another attempt", func(c, _ *api.OpenBaoCluster, _ *ReconcileResult) {
			c.Status.Operations.Upgrade.Active.ExecutionID = "earlier-execution"
		}},
		{"another revision", func(c, _ *api.OpenBaoCluster, _ *ReconcileResult) {
			c.Status.Operations.Upgrade.Active.Promotion.GreenRevision = "earlier-green"
		}},
		{"changed binding", func(_, next *api.OpenBaoCluster, _ *ReconcileResult) {
			next.Status.BlueGreen.Commitment.Promotion.Binding = "different-binding"
		}},
		{"missing receipt", func(_, _ *api.OpenBaoCluster, out *ReconcileResult) { out.Acknowledgements.Promote = "" }},
		{"missing approval", func(_, next *api.OpenBaoCluster, _ *ReconcileResult) {
			next.Status.BlueGreen.Commitment.Promotion = nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := promotionCluster()
			reportBlueGreen(c.Status.DeepCopy(), &c.Status, BlueGreenObservation{AwaitingPromotion: true})
			next := c.DeepCopy()
			next.Status.BlueGreen.Phase = api.PhasePromoting
			next.Status.BlueGreen.Commitment.Promotion.Accepted = true
			out := ReconcileResult{BlueGreen: &BlueGreenObservation{}, Acknowledgements: RequestAcknowledgements{Promote: offeredID}}
			tc.edit(c, next, &out)
			writer := func(_ context.Context, _ *api.OpenBaoCluster, apply func(*api.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
				return apply(c.DeepCopy())
			}
			require.Error(t, CommitTransition(t.Context(), writer, c, next, out))
		})
	}
}

func TestPromotionAnswerCommit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		intervene func(*api.OpenBaoCluster)
	}{
		{"same observation", nil},
		{"answer already handled", func(c *api.OpenBaoCluster) { MarkPromoteRequestHandled(&c.Status, offeredID) }},
		{"revoked answer", func(c *api.OpenBaoCluster) { c.Spec.Upgrade.Requests.Promote = "" }},
		{"new answer", func(c *api.OpenBaoCluster) { c.Generation++; c.Spec.Upgrade.Requests.Promote = "changed" }},
		{"settings changed", func(c *api.OpenBaoCluster) { c.Generation++ }},
		{"different cluster", func(c *api.OpenBaoCluster) { c.UID = "replaced" }},
		{"terminating", func(c *api.OpenBaoCluster) { now := metav1.Now(); c.DeletionTimestamp = &now }},
		{"paused", func(c *api.OpenBaoCluster) { c.Spec.Paused = true }},
		{"stolen reservation", func(c *api.OpenBaoCluster) { c.Status.OperationLock = nil }},
		{"new reservation", func(c *api.OpenBaoCluster) { now := metav1.Now(); c.Status.OperationLock.AcquiredAt = &now }},
		{"new candidate", func(c *api.OpenBaoCluster) { c.Status.BlueGreen.Commitment.GreenUID = "replacement-uid" }},
		{"validation withdrawn", func(c *api.OpenBaoCluster) { c.Status.BlueGreen.Commitment.Promotion = nil }},
		{"different offer", func(c *api.OpenBaoCluster) { c.Status.BlueGreen.Commitment.Promotion.ID = "p1-second" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := promotionCluster()
			reportBlueGreen(before.Status.DeepCopy(), &before.Status, BlueGreenObservation{AwaitingPromotion: true})
			next := before.DeepCopy()
			next.Status.BlueGreen.Phase = api.PhasePromoting
			next.Status.BlueGreen.Commitment.Promotion.Accepted = true
			outcome := ReconcileResult{BlueGreen: &BlueGreenObservation{}, Acknowledgements: RequestAcknowledgements{Promote: offeredID}}
			live := before.DeepCopy()
			var concurrent *api.UpgradeRequestStatus
			writer := func(_ context.Context, _ *api.OpenBaoCluster, apply func(*api.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
				// The API server rejects the first resourceVersion. Re-run the same decision on a fresh object.
				if err := apply(before.DeepCopy()); err != nil {
					return err
				}
				if tc.intervene != nil {
					tc.intervene(live)
					concurrent = live.Status.UpgradeRequests.DeepCopy()
				}
				retry := live.DeepCopy()
				if err := apply(retry); err != nil {
					return err
				}
				live = retry
				return nil
			}
			err := CommitTransition(t.Context(), writer, before, next, outcome)
			if tc.intervene != nil {
				require.Error(t, err)
				require.Equal(t, concurrent, live.Status.UpgradeRequests)
				require.Equal(t, api.PhaseSyncing, live.Status.BlueGreen.Phase)
				return
			}
			require.NoError(t, err)
			require.Equal(t, offeredID, live.Status.UpgradeRequests.LastHandledPromote)
			require.True(t, live.Status.BlueGreen.Commitment.Promotion.Accepted)
			active := live.Status.Operations.Upgrade.Active
			require.Nil(t, active.Promotion)
			require.Equal(t, api.UpgradeStagePromoting, active.Stage)
		})
	}
}

func TestRepublishingPromotionRequiresCurrentReservation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*api.OpenBaoCluster)
	}{
		{"same reservation", nil},
		{"released", func(c *api.OpenBaoCluster) { c.Status.OperationLock = nil }},
		{"reacquired", func(c *api.OpenBaoCluster) { now := metav1.Now(); c.Status.OperationLock.AcquiredAt = &now }},
		{"different workload", func(c *api.OpenBaoCluster) { c.UID = "replaced" }},
		{"paused", func(c *api.OpenBaoCluster) { c.Spec.Paused = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := promotionCluster()
			live := before.DeepCopy()
			if tc.change != nil {
				tc.change(live)
			}
			writer := func(_ context.Context, _ *api.OpenBaoCluster, apply func(*api.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
				return apply(live)
			}
			outcome := ReconcileResult{BlueGreen: &BlueGreenObservation{AwaitingPromotion: true}}
			err := CommitTransition(t.Context(), writer, before, before.DeepCopy(), outcome)
			if tc.change != nil {
				require.Error(t, err)
				require.Nil(t, live.Status.Operations)
				return
			}
			require.NoError(t, err)
			require.Equal(t, offeredID, PublishedPromotion(live, "validated"))
		})
	}
}

func TestCommittedRollbackAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		phase  api.BlueGreenPhase
		reason api.BreakGlassReason
	}{
		{"consensus", api.PhaseRollingBack, api.BreakGlassReasonRollbackConsensusRepairFailed},
		{"cleanup", api.PhaseRollbackCleanup, api.BreakGlassReasonRollbackCleanupPeerRemovalFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := promotionCluster()
			before.Spec.BreakGlassAck = "resume"
			before.Status.BlueGreen.Phase = tc.phase
			before.Status.BreakGlass = &api.BreakGlassStatus{Active: true, Reason: tc.reason, Nonce: before.Spec.BreakGlassAck}
			next := before.DeepCopy()
			now := metav1.Now()
			next.Status.BlueGreen.RollbackAttempt++
			next.Status.BreakGlass.Active = false
			next.Status.BreakGlass.AcknowledgedAt = &now

			for _, test := range []struct {
				name   string
				change func(*api.OpenBaoCluster)
			}{
				{"current", nil},
				{"new hold", func(c *api.OpenBaoCluster) { c.Status.BreakGlass.Nonce = "replacement-nonce" }},
				{"different answer", func(c *api.OpenBaoCluster) { c.Spec.BreakGlassAck = "another" }},
				{"reservation replaced", func(c *api.OpenBaoCluster) { c.Status.OperationLock.AcquiredAt = &now }},
				{"operation replaced", func(c *api.OpenBaoCluster) { c.Status.BlueGreen.OperationID = "bg-v2-p1-replacement" }},
				{"new request", func(c *api.OpenBaoCluster) { c.Generation++ }},
				{"paused", func(c *api.OpenBaoCluster) { c.Spec.Paused = true }},
			} {
				t.Run(test.name, func(t *testing.T) {
					live := before.DeepCopy()
					if test.change != nil {
						test.change(live)
					}
					require.Error(t, CheckGreenReservation(before, live), "an acknowledgement never authorizes other effects")
					writer := func(_ context.Context, _ *api.OpenBaoCluster, apply func(*api.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
						return apply(live)
					}
					err := CommitTransition(t.Context(), writer, before, next.DeepCopy(), ReconcileResult{BlueGreen: &BlueGreenObservation{}})
					if test.change != nil {
						require.Error(t, err)
						require.True(t, live.Status.BreakGlass.Active)
						return
					}
					require.NoError(t, err)
					require.False(t, live.Status.BreakGlass.Active)
					require.Equal(t, next.Status.BlueGreen.RollbackAttempt, live.Status.BlueGreen.RollbackAttempt)
				})
			}
		})
	}
}

func TestClearBoundSnapshot(t *testing.T) {
	before := promotionCluster()
	before.Status.BlueGreen.Phase = api.PhaseIdle
	before.Status.BlueGreen.GreenRevision = ""
	next := before.DeepCopy()
	next.Status.BlueGreen.OperationID = ""
	next.Status.BlueGreen.Commitment = nil
	next.Status.OperationLock = nil
	for _, tc := range []struct {
		name   string
		change func(*api.OpenBaoCluster)
	}{
		{"after release", nil},
		{"reacquired", func(c *api.OpenBaoCluster) { c.Status.OperationLock = before.Status.OperationLock.DeepCopy() }},
		{"new request", func(c *api.OpenBaoCluster) { c.Generation++ }},
		{"different cluster", func(c *api.OpenBaoCluster) { c.UID = "another" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := before.DeepCopy()
			live.Status.OperationLock = nil
			if tc.change != nil {
				tc.change(live)
			}
			writer := func(_ context.Context, _ *api.OpenBaoCluster, apply func(*api.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
				return apply(live)
			}
			err := CommitTransition(t.Context(), writer, before, next.DeepCopy(), ReconcileResult{})
			if tc.change != nil {
				require.Error(t, err)
				require.NotNil(t, live.Status.BlueGreen.Commitment)
				return
			}
			require.NoError(t, err)
			require.Nil(t, live.Status.BlueGreen.Commitment)
		})
	}
}

func TestUpdateBoundSnapshot(t *testing.T) {
	before := promotionCluster()
	b := before.Status.BlueGreen
	b.Phase = api.PhaseIdle
	b.GreenRevision = ""
	b.Commitment.Promotion = nil
	for _, tc := range []struct {
		name   string
		change func(*api.OpenBaoCluster)
	}{
		{"current", nil},
		{"request changed", func(c *api.OpenBaoCluster) { c.Generation++ }},
		{"released", func(c *api.OpenBaoCluster) { c.Status.OperationLock = nil }},
		{"reacquired", func(c *api.OpenBaoCluster) { now := metav1.Now(); c.Status.OperationLock.AcquiredAt = &now }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live, next := before.DeepCopy(), before.DeepCopy()
			if tc.change != nil {
				tc.change(live)
			}
			next.Status.BlueGreen.Commitment.HookSpecHash = "old-request"
			writer := func(_ context.Context, _ *api.OpenBaoCluster, apply func(*api.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
				return apply(live)
			}
			err := CommitTransition(t.Context(), writer, before, next, ReconcileResult{})
			if tc.change != nil {
				require.Error(t, err)
				require.Empty(t, live.Status.BlueGreen.Commitment.HookSpecHash)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "old-request", live.Status.BlueGreen.Commitment.HookSpecHash)
		})
	}
}

// Kubernetes can reject the first status write after Green starts leading.
// Replay the decision against a new read, preserving another writer's fields.
func TestServingCutoverCommit(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "workload observation", true: "different serving pool"}[changed], func(t *testing.T) {
			before := promotionCluster()
			before.Status.BlueGreen.Phase = api.PhaseDemotingBlue
			before.Status.BlueGreen.Commitment.Promotion.Accepted = true
			before.Status.SetServingVoters(&api.VoterPoolIdentity{ControllerRevision: "first"})
			next := before.DeepCopy()
			next.Status.BlueGreen.Phase = api.PhaseCleanup
			next.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: nextRevision})
			live := before.DeepCopy()
			live.Status.SetInstalledNetworkGrants([]string{"new-grant"})
			if changed {
				live.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: "concurrent"})
			}
			writer := func(_ context.Context, _ *api.OpenBaoCluster, apply func(*api.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
				require.NoError(t, apply(before.DeepCopy()))
				return apply(live)
			}
			err := CommitTransition(t.Context(), writer, before, next, ReconcileResult{BlueGreen: &BlueGreenObservation{}})
			require.Equal(t, []string{"new-grant"}, live.Status.InstalledNetworkGrants())
			if changed {
				require.Error(t, err)
				require.Equal(t, api.PhaseDemotingBlue, live.Status.BlueGreen.Phase)
				require.Equal(t, "concurrent", live.Status.ServingVoters().Revision)
				return
			}
			require.NoError(t, err)
			require.Equal(t, api.PhaseCleanup, live.Status.BlueGreen.Phase)
			require.Equal(t, next.Status.ServingVoters(), live.Status.ServingVoters())
		})
	}
}
