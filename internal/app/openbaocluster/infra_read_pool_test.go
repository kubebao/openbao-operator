package openbaocluster

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"

	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func TestPlanReadPool(t *testing.T) {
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
		want          readPoolAction
	}{
		{"refresh before reader recovery", stable, shrinkReads, true, holdReadPool},
		{"refresh before reader creation", stable, guardedStatefulSet{}, true, holdReadPool},
		{"refresh before draining readers", stable, drainReads, true, holdReadPool},
		{"both pools shrinking", reducing, shrinkReads, false, resumeReadScaleDownOnly},
		{"unobserved voter decrement", pending, shrinkReads, false, resumeReadScaleDownOnly},
		{"drain after voter decrement", pending, drainReads, false, resumeReadScaleDownOnly},
		{"voter decrement observed", stable, shrinkReads, false, reconcileReads},
		{"read pool unchanged", reducing, pool(2, 2, 2), false, reconcileReads},
		{"read pool growing", reducing, pool(1, 1, 2), false, reconcileReads},
		{"read pool absent", reducing, guardedStatefulSet{}, false, reconcileReads},
		{"voter pool absent", guardedStatefulSet{}, shrinkReads, false, reconcileReads},
		{"voters still scaling up", pool(5, 3, 5), shrinkReads, false, reconcileReads},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := planReadPool(tt.voters, tt.reads, tt.refreshOnly); got != tt.want {
				t.Fatalf("planReadPool() = %v, want %v", got, tt.want)
			}
		})
	}
}
