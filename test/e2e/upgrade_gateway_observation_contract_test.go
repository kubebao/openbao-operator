//go:build e2e

package e2e

import (
	"fmt"
	"testing"

	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestE2EFixtureGatewayRollingUpgradeRequiresObservedProgress(t *testing.T) {
	const from, to = "2.6.4", "2.7.1"
	for _, test := range []struct {
		name    string
		change  func(*api.OpenBaoCluster)
		skipped bool
	}{
		{name: "accepted upgrade"},
		{name: "waiting for acceptance", change: func(c *api.OpenBaoCluster) { c.Status.Upgrade = nil }},
		{name: "missing execution", change: func(c *api.OpenBaoCluster) { c.Status.Upgrade.ExecutionID = "" }},
		{name: "wrong source", change: func(c *api.OpenBaoCluster) { c.Status.Upgrade.FromVersion = "2.6.3" }},
		{name: "wrong target", change: func(c *api.OpenBaoCluster) { c.Status.Upgrade.TargetVersion = "2.7.0" }},
		{name: "request changed", change: func(c *api.OpenBaoCluster) { c.Spec.Version = "2.7.2" }},
		{name: "failed execution", change: func(c *api.OpenBaoCluster) { c.Status.Upgrade.Failure = &api.ControllerErrorStatus{Reason: "Failed"} }},
		{name: "completed without observing progress", skipped: true, change: func(c *api.OpenBaoCluster) {
			c.Status.CurrentVersion, c.Status.Upgrade = to, nil
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cluster := &api.OpenBaoCluster{
				Spec: api.OpenBaoClusterSpec{Version: to, ControllerJWTMode: api.ControllerJWTModeTarget},
				Status: api.OpenBaoClusterStatus{CurrentVersion: from, Upgrade: &api.UpgradeProgress{
					ExecutionID: "attempt", FromVersion: from, TargetVersion: to,
				}},
			}
			if test.change != nil {
				test.change(cluster)
			}
			var failure any
			func() {
				defer func() { failure = recover() }()
				g := NewGomega(func(message string, _ ...int) { panic(message) })
				expectGatewayRollingUpgrade(g, cluster, from, to)
			}()
			switch {
			case test.skipped:
				require.Implements(t, (*PollingSignalError)(nil), failure)
				require.Contains(t, fmt.Sprint(failure), "without observing")
			case test.change == nil:
				require.Nil(t, failure)
			default:
				require.IsType(t, "", failure, "incomplete progress must fail an assertion")
			}
		})
	}
}

func TestE2EFixtureGatewayUpgradeWaitsForEstablishedSource(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*api.OpenBaoCluster)
	}{
		{name: "established source"},
		{name: "initialized bootstrap without observed version", change: func(c *api.OpenBaoCluster) {
			c.Status.CurrentVersion, c.Status.ReadyReplicas, c.Status.Conditions = "", 1, nil
		}},
		{name: "target recorded without an upgrade", change: func(c *api.OpenBaoCluster) { c.Status.CurrentVersion = "2.5.5" }},
		{name: "source still scaling", change: func(c *api.OpenBaoCluster) { c.Status.ReadyReplicas = 1 }},
		{name: "target already requested", change: func(c *api.OpenBaoCluster) { c.Spec.Version = "2.5.5" }},
		{name: "unavailable", change: func(c *api.OpenBaoCluster) { c.Status.Conditions[0].Status = metav1.ConditionFalse }},
		{name: "availability unknown", change: func(c *api.OpenBaoCluster) { c.Status.Conditions = nil }},
		{name: "operation lock held", change: func(c *api.OpenBaoCluster) { c.Status.OperationLock = &api.OperationLockStatus{} }},
		{name: "upgrade already active", change: func(c *api.OpenBaoCluster) { c.Status.Upgrade = &api.UpgradeProgress{} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			cluster := &api.OpenBaoCluster{
				Spec: api.OpenBaoClusterSpec{
					ControllerJWTMode: api.ControllerJWTModeTarget, Version: "2.4.4", Replicas: 3},
				Status: api.OpenBaoClusterStatus{
					Initialized: true, CurrentVersion: "2.4.4", ReadyReplicas: 3,
					Conditions: []metav1.Condition{{Type: string(api.ConditionAvailable), Status: metav1.ConditionTrue}},
				},
			}
			if test.change != nil {
				test.change(cluster)
			}
			var failure any
			func() {
				defer func() { failure = recover() }()
				g := NewGomega(func(message string, _ ...int) { panic(message) })
				expectGatewayVersionReady(g, cluster, "2.4.4")
			}()
			if test.change == nil {
				require.Nil(t, failure)
			} else {
				require.IsType(t, "", failure, "an incomplete source must fail an assertion")
			}
		})
	}
}
