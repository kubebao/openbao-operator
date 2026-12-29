package operations_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/kubebao/openbao-operator/cli/internal/operations"
	"github.com/kubebao/openbao-operator/client/adapter"
	"github.com/kubebao/openbao-operator/client/evidence"
)

func TestRestartBlockersDrivePreparation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		want   operations.RestartBlocker
		change func(*evidence.Cluster)
	}{
		{operations.RestartGenerationUnconfirmed, func(c *evidence.Cluster) {
			c.ObservedGeneration = assessmentInteger(0)
			c.ReadyReplicas = evidence.Integer{State: evidence.ValueUnknown}
		}},
		{operations.RestartPaused, func(c *evidence.Cluster) {
			c.Paused = evidence.Boolean{State: evidence.ValueReported, Value: new(true)}
		}},
		{operations.RestartPauseUnknown, func(c *evidence.Cluster) { c.Paused = evidence.Boolean{State: evidence.ValueUnknown} }},
		{operations.RestartRequestedStrategy, func(c *evidence.Cluster) { c.UpgradeStrategy = restartText("BlueGreen") }},
		{operations.RestartEffectiveStrategy, func(c *evidence.Cluster) { c.AcceptedUpgradeStrategy = restartText("BlueGreen") }},
		{operations.RestartStrategyUnknown, func(c *evidence.Cluster) {
			c.UpgradeStrategy = evidence.Text{State: evidence.ValueUnknown}
			c.AcceptedUpgradeStrategy = c.UpgradeStrategy
		}},
		{operations.RestartBlueGreen, func(c *evidence.Cluster) { c.BlueGreen.State = evidence.ObjectReported }},
		{operations.RestartBlueGreenUnknown, func(c *evidence.Cluster) { c.BlueGreen.State = evidence.ObjectInvalid }},
		{operations.RestartOperationLock, func(c *evidence.Cluster) { c.OperationLock.State = evidence.ObjectReported }},
		{operations.RestartOperationLockUnknown, func(c *evidence.Cluster) { c.OperationLock.State = evidence.ObjectUnknown }},
		{operations.RestartRestoreHold, func(c *evidence.Cluster) { c.RestoreHold = restartText("CANARY") }},
		{operations.RestartRestoreHoldUnknown, func(c *evidence.Cluster) { c.RestoreHold = evidence.Text{State: evidence.ValueInvalid} }},
		{operations.RestartBreakGlass, func(c *evidence.Cluster) {
			c.BreakGlass.State = evidence.ObjectReported
			c.BreakGlass.Active = evidence.Boolean{State: evidence.ValueReported, Value: new(true)}
		}},
		{operations.RestartBreakGlassUnknown, func(c *evidence.Cluster) {
			c.BreakGlass.State = evidence.ObjectReported
			c.BreakGlass.Active = evidence.Boolean{State: evidence.ValueUnknown}
		}},
	} {
		t.Run(string(tc.want), func(t *testing.T) {
			c := restartCluster(t, assessmentTime, 1, true)
			tc.change(&c)
			got := operations.RestartBlockers(c)
			if !slices.Equal(got, []operations.RestartBlocker{tc.want}) || got[0].Summary() == "" ||
				strings.Contains(got[0].Summary(), "CANARY") {
				t.Fatalf("unexpected restrictions %v", got)
			}
			if _, err := operations.PrepareRestart(
				c,
				adapter.KubeBaoV1Alpha1,
				restartMarker,
			); !errors.Is(
				err,
				operations.ErrRestartBlocked,
			) {
				t.Fatalf("restart preparation did not enforce %s: %v", tc.want, err)
			}
		})
	}
}

func TestRestartBlockersRetainMultipleRestrictions(t *testing.T) {
	t.Parallel()
	c := restartCluster(t, assessmentTime, 1, true)
	c.Maintenance.Enabled = evidence.Boolean{State: evidence.ValueReported, Value: new(true)}
	if len(operations.RestartBlockers(c)) != 0 {
		t.Fatal("maintenance is not a restart restriction")
	}
	c.Paused = evidence.Boolean{State: evidence.ValueReported, Value: new(true)}
	c.OperationLock.State = evidence.ObjectReported
	c.RestoreHold = restartText("CANARY")
	c.BreakGlass.State = evidence.ObjectUnknown
	want := []operations.RestartBlocker{
		operations.RestartPaused,
		operations.RestartOperationLock,
		operations.RestartRestoreHold,
		operations.RestartBreakGlassUnknown,
	}
	if got := operations.RestartBlockers(c); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
