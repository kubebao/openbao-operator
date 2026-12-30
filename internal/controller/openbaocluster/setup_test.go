package openbaocluster

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/event"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestClusterPredicatesAtSameGeneration(t *testing.T) {
	t.Parallel()

	preparing := &api.ActiveUpgrade{
		UpgradeExecution: api.UpgradeExecution{
			ExecutionID: "attempt", Strategy: api.UpdateStrategyRollingUpdate,
			FromVersion: "2.6.3", TargetVersion: "2.6.4",
		},
		Stage: api.UpgradeStagePreparing,
	}
	snapshot := preparing.DeepCopy()
	snapshot.Stage = api.UpgradeStageTakingSnapshot
	from, target, retry := preparing.DeepCopy(), preparing.DeepCopy(), preparing.DeepCopy()
	from.FromVersion, target.TargetVersion, retry.ExecutionID = "2.6.2", "2.6.6", "retry"
	last := &api.UpgradeResult{UpgradeExecution: preparing.UpgradeExecution, Outcome: api.UpgradeCancelled}
	report := func(active *api.ActiveUpgrade, last *api.UpgradeResult) api.OpenBaoClusterStatus {
		return api.OpenBaoClusterStatus{Operations: &api.ClusterOperationsStatus{
			Upgrade: &api.UpgradeReport{Active: active, Last: last},
		}}
	}
	empty := api.OpenBaoClusterStatus{}
	started, cancelled := report(preparing, nil), report(nil, last)
	held := api.OpenBaoClusterStatus{OperationLock: &api.OperationLockStatus{
		Operation: api.ClusterOperationRestore, Holder: "restore", RequestUID: "external",
	}}
	renewed := held.DeepCopy()
	now := metav1.NewTime(time.Unix(100, 0))
	renewed.OperationLock.RenewedAt = &now
	failure := &api.ControllerErrorStatus{Reason: "ReadFailed"}

	for _, tc := range []struct {
		name              string
		before, after     api.OpenBaoClusterStatus
		health, lifecycle bool
	}{
		{"empty operations", empty, api.OpenBaoClusterStatus{Operations: &api.ClusterOperationsStatus{}}, false, false},
		{"empty report", empty, report(nil, nil), false, false},
		{"preparing", empty, started, true, false},
		{"snapshot", started, report(snapshot, nil), true, false},
		{"source version", started, report(from, nil), true, false},
		{"target version", started, report(target, nil), true, false},
		{"replacement", started, report(retry, nil), true, false},
		{"cleared", started, empty, true, false},
		{"cancelled", report(snapshot, nil), cancelled, true, false},
		{"retry with history", cancelled, report(retry, last), true, false},
		{"history only", empty, cancelled, false, false},
		{"history while active", report(retry, nil), report(retry, last), false, false},
		{"lock renewal", held, *renewed, false, false},
		{"external lock", empty, held, false, true},
		{"accepted strategy", empty, api.OpenBaoClusterStatus{AcceptedUpgradeStrategy: api.UpdateStrategyRollingUpdate}, false, true},
		{"health write", empty, api.OpenBaoClusterStatus{Phase: api.ClusterPhaseRunning,
			Conditions: []metav1.Condition{{Type: string(api.ConditionUpgrading), Status: metav1.ConditionFalse}}}, false, false},
		{"raw checkpoint", empty, api.OpenBaoClusterStatus{Upgrade: &api.UpgradeProgress{CurrentPartition: 2}}, true, true},
		{"backup", empty, api.OpenBaoClusterStatus{Backup: &api.BackupStatus{SuccessfulBackups: 1}}, true, true},
		{"serving voters", empty, api.OpenBaoClusterStatus{ControllerState: &api.ClusterControllerState{
			ServingVoters: &api.VoterPoolIdentity{Revision: "retained"}}}, true, true},
		{"break glass", empty, api.OpenBaoClusterStatus{BreakGlass: &api.BreakGlassStatus{Active: true}}, true, true},
		{"workload error", empty, api.OpenBaoClusterStatus{Workload: &api.WorkloadControllerStatus{LastError: failure}}, true, false},
		{"admin error", empty, api.OpenBaoClusterStatus{AdminOps: &api.AdminOpsControllerStatus{LastError: failure}}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Generation: 3, ResourceVersion: "41"}, Status: tc.before}
			next := old.DeepCopy()
			next.ResourceVersion, next.Status = "42", *tc.after.DeepCopy()
			update := event.UpdateEvent{ObjectOld: old, ObjectNew: next}
			if got := healthPredicate().Update(update); got != tc.health {
				t.Errorf("Health wake = %t, want %t", got, tc.health)
			}
			if got := lifecyclePredicate().Update(update); got != tc.lifecycle {
				t.Errorf("Lifecycle wake = %t, want %t", got, tc.lifecycle)
			}
		})
	}
}

func TestControllerRateLimitersKeepIndependentFailureCounts(t *testing.T) {
	t.Parallel()

	first := newControllerRateLimiter()
	second := newControllerRateLimiter()
	request := ctrl.Request{}

	if got := first.When(request); got != time.Second {
		t.Fatalf("first limiter initial delay = %s, want %s", got, time.Second)
	}
	if got := first.When(request); got != 2*time.Second {
		t.Fatalf("first limiter second delay = %s, want %s", got, 2*time.Second)
	}
	if got := second.When(request); got != time.Second {
		t.Fatalf("second limiter initial delay = %s, want %s", got, time.Second)
	}

	first.Forget(request)
	if got := second.When(request); got != 2*time.Second {
		t.Fatalf("second limiter delay after first limiter Forget = %s, want %s", got, 2*time.Second)
	}
}
