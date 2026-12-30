package workload

import (
	"testing"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestServingVoterIdentityOutlivesStrategy(t *testing.T) {
	const promoted = "promoted"
	c := &openbaov1alpha1.OpenBaoCluster{}
	c.Name = "bao"
	c.Status.Initialized = true
	c.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
	c.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: promoted, ControllerRevision: "controller"})
	if got := StableVoterStatefulSetName(c); got != "bao-promoted" || !IdlePromotion(c) {
		t.Fatalf("rolling after promotion selected %s", got)
	}
	c.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseIdle, BlueRevision: promoted}
	if !ServingPoolKnown(c) || StableVoterPodName(c, 1) != "bao-promoted-1" {
		t.Fatal("failed to retain the serving identity")
	}
	c.Status.BlueGreen.GreenRevision = "candidate"
	if ServingPoolKnown(c) || StableVoterRevision(c) != promoted {
		t.Fatal("an incomplete switch cannot redirect traffic or permit reconciliation")
	}
}
