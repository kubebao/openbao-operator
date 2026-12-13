package bluegreen

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

func TestBlueGreenWaitsBeforeStartingAnotherUpgrade(t *testing.T) {
	for _, name := range []string{"legacy", "new version", "change strategy", "recovered label"} {
		t.Run(name, func(t *testing.T) {
			cluster := newBlueGreenCluster()
			cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
			cluster.Spec.Upgrade.PreUpgradeSnapshot = true
			bg := cluster.Status.BlueGreen
			bg.Phase = openbaov1alpha1.PhaseIdle
			bg.BlueRevision = upgrade.OpenBaoClusterRevision(cluster.Spec.Version, cluster.Spec.Image, cluster.Spec.Replicas)
			target := cluster.Spec.Version
			switch name {
			case "recovered label":
				// Recovery can read a Pod version without the requested v prefix.
				bg.GreenVersion = target
				cluster.Status.CurrentVersion = target
				cluster.Spec.Version = "v" + target
				bg.BlueRevision = upgrade.OpenBaoClusterRevision(cluster.Spec.Version, cluster.Spec.Image, cluster.Spec.Replicas)
				target = cluster.Spec.Version
			case "new version":
				bg.GreenVersion = target
				cluster.Spec.Version = "2.5.1"
				cluster.Spec.Image = "openbao/openbao:2.5.1"
			case "change strategy":
				bg.GreenVersion = target
				cluster.Spec.Upgrade.Strategy = openbaov1alpha1.UpdateStrategyRollingUpdate
			}
			scheme := newBlueGreenTestScheme(t)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
			_, err := upgrade.NewStrategyTransitionManager(c).Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Equal(t, openbaov1alpha1.UpdateStrategyBlueGreen, cluster.Status.AcceptedUpgradeStrategy)

			manager := &Manager{client: c, reader: c, scheme: scheme}
			result, err := manager.Reconcile(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.Positive(t, result.RequeueAfter)
			require.Nil(t, cluster.Status.OperationLock)
			require.Empty(t, bg.OperationID)
			require.Empty(t, bg.GreenRevision)
			require.Empty(t, bg.PreUpgradeSnapshotJobName)
			require.Equal(t, target, upgrade.BlueGreenCompletionVersion(cluster))
		})
	}
}

func TestBlueGreenReleaseFailurePreservesCompletionInputs(t *testing.T) {
	cluster := newPhaseMachineCluster()
	cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseCleanup
	core.CaptureBlueGreenTarget(cluster)
	cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
		Operation: openbaov1alpha1.ClusterOperationUpgrade, Holder: core.UpgradeOperationLockHolder,
	}
	before := cluster.Status.BlueGreen.DeepCopy()
	scheme := newBlueGreenTestScheme(t)
	interrupted := errors.New("interrupted lock release")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).
		WithStatusSubresource(cluster).WithInterceptorFuncs(interceptor.Funcs{
		SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
			return interrupted
		},
	}).Build()
	manager := &Manager{client: c, reader: c, scheme: scheme}
	_, err := manager.completeBlueGreenUpgrade(t.Context(), logr.Discard(), cluster)
	require.ErrorIs(t, err, interrupted)
	require.Equal(t, before, cluster.Status.BlueGreen)
}
