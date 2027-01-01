package rolling

import (
	"testing"

	"github.com/stretchr/testify/require"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

const testTargetVersion = "2.5.0"

func TestDecideUpgrade(t *testing.T) {
	t.Parallel()
	failure := &openbaov1alpha1.ControllerErrorStatus{Reason: upgrade.ReasonUpgradeFailed}
	tests := []struct {
		name             string
		specVersion      string
		currentVersion   string
		targetVersion    string
		unstarted        bool
		failure          *openbaov1alpha1.ControllerErrorStatus
		retry            string
		handledRetry     string
		wantAction       upgradeAction
		wantRetry        string
		wantIgnoredRetry string
	}{
		{name: "initial version", wantAction: upgradeIdle},
		{name: "matching version", currentVersion: "2.5.0", wantAction: upgradeIdle},
		{name: "new version", currentVersion: "2.4.0", wantAction: upgradeStart},
		{name: "downgrade still needs validation", currentVersion: "2.6.0", wantAction: upgradeStart},
		{name: "v prefix on spec only", specVersion: "v2.5.0", currentVersion: "2.5.0", wantAction: upgradeIdle},
		{name: "v prefix on current only", currentVersion: "v2.5.0", wantAction: upgradeIdle},
		{name: "v prefix with new version", specVersion: "v2.5.0", currentVersion: "2.4.0", wantAction: upgradeStart},
		{name: "retry without observed version", retry: "retry-1", wantAction: upgradeIdle, wantIgnoredRetry: "retry-1"},
		{name: "retry while idle", currentVersion: "2.5.0", retry: "retry-1", wantAction: upgradeIdle, wantIgnoredRetry: "retry-1"},
		{name: "retry before start", currentVersion: "2.4.0", retry: "retry-1", wantAction: upgradeStart, wantIgnoredRetry: "retry-1"},
		{name: "active upgrade", targetVersion: "2.5.0", wantAction: upgradeResume},
		{name: "empty failure is not failed", targetVersion: "2.5.0", failure: &openbaov1alpha1.ControllerErrorStatus{}, wantAction: upgradeResume},
		{name: "retry during healthy upgrade", targetVersion: "2.5.0", retry: "retry-1", wantAction: upgradeResume, wantIgnoredRetry: "retry-1"},
		{name: "failed without retry", targetVersion: "2.5.0", failure: failure, wantAction: upgradeWaitForRetry},
		{name: "failed with empty retry", targetVersion: "2.5.0", failure: failure, retry: " \t", wantAction: upgradeWaitForRetry},
		{name: "failed with handled retry", targetVersion: "2.5.0", failure: failure, retry: " retry-1 ", handledRetry: "retry-1", wantAction: upgradeWaitForRetry},
		{name: "failed with fresh retry", targetVersion: "2.5.0", failure: failure, retry: " retry-2 ", handledRetry: "retry-1", wantAction: upgradeRetry, wantRetry: "retry-2"},
		{name: "active older target", targetVersion: "2.4.1", wantAction: upgradeHoldTarget},
		{name: "failed older target", targetVersion: "2.4.1", failure: failure, retry: "retry-1", wantAction: upgradeWaitForRetry, wantIgnoredRetry: "retry-1"},
		{name: "unstarted same target", targetVersion: "2.5.0", unstarted: true, wantAction: upgradeReject},
		{name: "unstarted different target", targetVersion: "2.4.1", unstarted: true, wantAction: upgradeReject},
		{name: "unstarted failure without retry", targetVersion: "2.5.0", unstarted: true, failure: failure, wantAction: upgradeWaitForRetry},
		{name: "unstarted failure with retry", targetVersion: "2.5.0", unstarted: true, failure: failure, retry: "retry-1", wantAction: upgradeReject, wantRetry: "retry-1"},
		{name: "unstarted failure for another target", targetVersion: "2.4.1", unstarted: true, failure: failure, retry: "retry-1", wantAction: upgradeReject, wantIgnoredRetry: "retry-1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			specVersion := tt.specVersion
			if specVersion == "" {
				specVersion = testTargetVersion
			}
			cluster := &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Version: specVersion,
					Upgrade: &openbaov1alpha1.UpgradeConfig{Requests: &openbaov1alpha1.UpgradeRequestConfig{Retry: tt.retry}},
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					CurrentVersion:  tt.currentVersion,
					UpgradeRequests: &openbaov1alpha1.UpgradeRequestStatus{LastHandledRetry: tt.handledRetry},
				},
			}
			if tt.targetVersion != "" {
				cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{TargetVersion: tt.targetVersion, Failure: tt.failure}
				if !tt.unstarted {
					cluster.Status.Upgrade.ExecutionID = "attempt"
				}
			}
			before := cluster.DeepCopy()
			decision := decideUpgrade(cluster)
			require.Equal(t, upgradeDecision{
				action: tt.wantAction, retryRequest: tt.wantRetry,
				ignoredRetry: tt.wantIgnoredRetry,
			}, decision)
			require.Equal(t, before, cluster, "decisions must preserve observed state")
		})
	}
}
