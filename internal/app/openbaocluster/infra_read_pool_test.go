package openbaocluster

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"

	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func TestAssessPools(t *testing.T) {
	pool := func(current, observed, requested int32) guardedStatefulSet {
		return guardedStatefulSet{
			sts: &appsv1.StatefulSet{
				Spec:   appsv1.StatefulSetSpec{Replicas: &current},
				Status: appsv1.StatefulSetStatus{Replicas: observed},
			},
			spec: workloadsvc.StatefulSetSpec{Replicas: requested},
		}
	}
	stable := pool(3, 3, 3)
	reducing := pool(5, 5, 3)
	pending := pool(3, 4, 3)
	shrinkReads := pool(2, 2, 1)
	drainReads := pool(2, 2, 0)
	drainReads.spec.SkipReconciliation = true
	for _, tt := range []struct {
		name          string
		voters, reads guardedStatefulSet
		want          poolChange
	}{
		{"stable pools", stable, pool(2, 2, 2), publishPools},
		{"initial installation", guardedStatefulSet{}, guardedStatefulSet{}, publishPools},
		{"both pools shrinking", reducing, shrinkReads, reduceVoters},
		{"unobserved voter decrement", pending, shrinkReads, observeVoterDecrement},
		{"drain after voter decrement", pending, drainReads, observeVoterDecrement},
		{"voter decrement observed", stable, shrinkReads, reduceReaders},
		{"read pool unchanged", reducing, pool(2, 2, 2), reduceVoters},
		{"read pool growing", reducing, pool(1, 1, 2), reduceVoters},
		{"read pool absent", reducing, guardedStatefulSet{}, reduceVoters},
		{"voter pool absent", guardedStatefulSet{}, shrinkReads, reduceReaders},
		{"voters still scaling up", pool(5, 3, 5), shrinkReads, reduceReaders},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := assessPools(tt.voters, tt.reads); got != tt.want {
				t.Fatalf("assessPools() = %v, want %v", got, tt.want)
			}
		})
	}
}
