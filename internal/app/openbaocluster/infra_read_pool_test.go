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
		refreshOnly   bool
		want          poolChange
	}{
		{"stable pools", stable, pool(2, 2, 2), false, publishPools},
		{"initial installation", guardedStatefulSet{}, guardedStatefulSet{}, false, publishPools},
		{"refresh before reader recovery", stable, shrinkReads, true, refreshVoters},
		{"refresh before reader creation", stable, guardedStatefulSet{}, true, refreshVoters},
		{"refresh before draining readers", stable, drainReads, true, refreshVoters},
		{"both pools shrinking", reducing, shrinkReads, false, reduceVoters},
		{"unobserved voter decrement", pending, shrinkReads, false, observeVoterDecrement},
		{"drain after voter decrement", pending, drainReads, false, observeVoterDecrement},
		{"voter decrement observed", stable, shrinkReads, false, reduceReaders},
		{"read pool unchanged", reducing, pool(2, 2, 2), false, reduceVoters},
		{"read pool growing", reducing, pool(1, 1, 2), false, reduceVoters},
		{"read pool absent", reducing, guardedStatefulSet{}, false, reduceVoters},
		{"voter pool absent", guardedStatefulSet{}, shrinkReads, false, reduceReaders},
		{"voters still scaling up", pool(5, 3, 5), shrinkReads, false, reduceReaders},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := assessPools(tt.voters, tt.reads, tt.refreshOnly); got != tt.want {
				t.Fatalf("assessPools() = %v, want %v", got, tt.want)
			}
		})
	}
}
