package workload

import (
	"testing"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRequireRollingUpdate(t *testing.T) {
	t.Parallel()
	const rolling = api.UpdateStrategyRollingUpdate
	const retired = api.UpdateStrategyBlueGreen
	var fresh api.OpenBaoCluster
	if err := RequireRollingUpdate(&fresh); err != nil {
		t.Fatalf("implicit RollingUpdate: %v", err)
	}
	deployed := api.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "vault"},
		Spec:       api.OpenBaoClusterSpec{Upgrade: &api.UpgradeConfig{Strategy: rolling}},
		Status: api.OpenBaoClusterStatus{Initialized: true, CurrentVersion: "2.7.3", AcceptedUpgradeStrategy: rolling, BlueGreen: &api.BlueGreenStatus{
			Phase: api.PhaseIdle, BlueRevision: "promoted", BlueImage: "openbao/openbao:2.7.3", BlueReplicas: 3,
		}},
	}
	if err := RequireRollingUpdate(&deployed); err != nil {
		t.Fatalf("completed switch: %v", err)
	}
	if got := StableVoterStatefulSetName(&deployed); got != "vault-promoted" {
		t.Fatalf("lost promoted set: %q", got)
	}
	for name, mutate := range map[string]func(*api.OpenBaoCluster){
		"requested":             func(c *api.OpenBaoCluster) { c.Spec.Upgrade.Strategy = retired },
		"unknown strategy":      func(c *api.OpenBaoCluster) { c.Spec.Upgrade.Strategy = "unsupported" },
		"unacknowledged":        func(c *api.OpenBaoCluster) { c.Status.AcceptedUpgradeStrategy = retired },
		"unverified":            func(c *api.OpenBaoCluster) { c.Status.AcceptedUpgradeStrategy = "" },
		"retired configuration": func(c *api.OpenBaoCluster) { c.Spec.Upgrade.BlueGreen = &api.BlueGreenConfig{} },
		"retired request":       func(c *api.OpenBaoCluster) { c.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Promote: "yes"} },
		"rollback request":      func(c *api.OpenBaoCluster) { c.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Rollback: "yes"} },
		"unknown phase":         func(c *api.OpenBaoCluster) { c.Status.BlueGreen.Phase = "" },
		"switchover":            func(c *api.OpenBaoCluster) { c.Status.BlueGreen.Phase = api.PhaseCleanup },
		"candidate":             func(c *api.OpenBaoCluster) { c.Status.BlueGreen.GreenRevision = "new" },
		"candidate image":       func(c *api.OpenBaoCluster) { c.Status.BlueGreen.GreenImage = "other" },
		"pending validation":    func(c *api.OpenBaoCluster) { c.Status.BlueGreen.ValidationHook = &api.BlueGreenValidationHookStatus{} },
		"started":               func(c *api.OpenBaoCluster) { c.Status.BlueGreen.StartTime = &metav1.Time{} },
		"pending rollback":      func(c *api.OpenBaoCluster) { c.Status.BlueGreen.RollbackStartTime = &metav1.Time{} },
		"operation":             func(c *api.OpenBaoCluster) { c.Status.BlueGreen.OperationID = "attempt" },
		"approval":              func(c *api.OpenBaoCluster) { c.Status.BlueGreen.ManualPromotionRequired = true },
		"failed":                func(c *api.OpenBaoCluster) { c.Status.BlueGreen.JobFailureCount = 1 },
		"conflicting identity":  func(c *api.OpenBaoCluster) { c.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: "other"}) },
	} {
		t.Run(name, func(t *testing.T) {
			c := deployed.DeepCopy()
			mutate(c)
			if err := RequireRollingUpdate(c); err == nil {
				t.Fatal("expected blocked installation")
			}
		})
	}
}
