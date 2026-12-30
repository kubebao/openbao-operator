package workload

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestRollingStrategyAndServingPool(t *testing.T) {
	const rolling = openbaov1alpha1.UpdateStrategyRollingUpdate
	const retired = openbaov1alpha1.UpdateStrategyBlueGreen
	for _, tt := range []struct {
		name                          string
		requested, accepted           openbaov1alpha1.UpdateStrategyType
		initialized, legacy, recorded bool
		desired                       openbaov1alpha1.UpdateStrategyType
		compatible, known             bool
	}{
		{name: "implicit rolling", desired: rolling, compatible: true, known: true},
		{name: "retired request before initialization", requested: retired, desired: retired},
		{name: "initialized original pool", initialized: true, desired: rolling, compatible: true, known: true},
		{name: "retired request before status migration", initialized: true, requested: retired, desired: retired},
		{name: "unconfirmed switch", initialized: true, legacy: true, requested: rolling, desired: rolling},
		{name: "previous acceptance cannot authorize retired request", requested: retired, accepted: rolling, desired: retired},
		{name: "handoff awaits verification", initialized: true, legacy: true, accepted: rolling, desired: rolling, compatible: true},
		{name: "recorded handoff", initialized: true, legacy: true, recorded: true, accepted: rolling, desired: rolling,
			compatible: true, known: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &openbaov1alpha1.OpenBaoCluster{}
			if tt.requested != "" {
				cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{Strategy: tt.requested}
			}
			cluster.Status.Initialized = tt.initialized
			cluster.Status.AcceptedUpgradeStrategy = tt.accepted
			if tt.legacy {
				cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "retained"}
			}
			if tt.recorded {
				cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "retained"})
			}
			if got := DesiredStrategy(cluster); got != tt.desired {
				t.Fatalf("DesiredStrategy() = %q, want %q", got, tt.desired)
			}
			if err := RequireRollingUpdate(cluster); (err == nil) != tt.compatible {
				t.Fatalf("RequireRollingUpdate() = %v, want compatible %t", err, tt.compatible)
			}
			if got := ServingPoolKnown(cluster); got != tt.known {
				t.Fatalf("ServingPoolKnown() = %t, want %t", got, tt.known)
			}
		})
	}
	if DesiredStrategy(nil) != rolling || RequireRollingUpdate(nil) == nil || ServingPoolKnown(nil) {
		t.Fatal("a nil cluster has a default strategy but cannot authorize a workload")
	}
}

func TestStableVoterWorkloadIdentity(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "bao"},
	}

	if got := StableVoterStatefulSetName(cluster); got != "bao" {
		t.Fatalf("StableVoterStatefulSetName() = %q, want bao", got)
	}
	if got := StableVoterPodName(cluster, 2); got != "bao-2" {
		t.Fatalf("StableVoterPodName() = %q, want bao-2", got)
	}

	cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
	cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "retained"}
	if got := StableVoterStatefulSetName(cluster); got != "bao-retained" {
		t.Fatalf("StableVoterStatefulSetName() = %q, want bao-retained", got)
	}
	if got := StableVoterPodName(cluster, 1); got != "bao-retained-1" {
		t.Fatalf("StableVoterPodName() = %q, want bao-retained-1", got)
	}
}
