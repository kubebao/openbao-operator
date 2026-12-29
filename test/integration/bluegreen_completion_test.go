//go:build integration

package integration

import (
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"

	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func TestBlueGreenCompletionHandoffAfterManagerRestart(t *testing.T) {
	cluster := newMinimalClusterObj(newTestNamespace(t), "promoted")
	cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{
		Strategy: openbaov1alpha1.UpdateStrategyBlueGreen, Image: "openbao-upgrade:dev", JWTAuthRole: "upgrade",
	}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	operator := newControllerClient(t)
	logger := logr.Discard()
	key := client.ObjectKeyFromObject(cluster)
	read := func() *openbaov1alpha1.OpenBaoCluster {
		t.Helper()
		current := &openbaov1alpha1.OpenBaoCluster{}
		require.NoError(t, operator.Get(ctx, key, current))
		return current
	}
	// Rebuild Lifecycle on every pass. Health does not run.
	reconcile := func() time.Duration {
		t.Helper()
		current := read()
		manager := app.NewOperationFactory(app.RuntimeApplicationsConfig{Kubernetes: app.RuntimeKubernetesConfig{
			Client: operator, APIReader: operator, Scheme: k8sScheme,
		}})(nil)
		result, err := manager.Reconcile(ctx, logger, current, app.DefaultWorkloadResultPolicy(), nil)
		require.NoError(t, err)
		return result.RequeueAfter
	}

	original := cluster.DeepCopy()
	cluster.Status.Initialized = true
	require.NoError(t, app.PatchWorkloadOwnedFields(ctx, operator, operator, logger, original, cluster, "fixture"))
	seedLegacyVersion(t, operator, cluster, testPreviousOpenBaoVersion)
	target := cluster.Spec.Version
	revision := portworkload.OpenBaoClusterRevision(target, cluster.Spec.Image, cluster.Spec.Replicas)
	// Cleanup promoted Green. The read pool is no longer requested, so the
	// next pass can finish restoring readers and release the upgrade lock.
	mutate := adminopsstatus.NewMutator(operator, operator)
	require.NoError(t, mutate(ctx, cluster, func(c *openbaov1alpha1.OpenBaoCluster) error {
		c.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
		c.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
			Phase: openbaov1alpha1.PhaseRestoringReadReplicas, OperationID: "promoted-attempt",
			BlueRevision: revision, BlueImage: c.Spec.Image, BlueReplicas: c.Spec.Replicas,
			GreenVersion: target, GreenImage: c.Spec.Image, GreenReplicas: c.Spec.Replicas,
		}
		return nil
	}, adminops.RespectOwnership))
	require.Positive(t, reconcile())

	current := read()
	require.Equal(t, target, current.Status.CurrentVersion, "publish the promoted version in the terminal write")
	require.Nil(t, current.Status.OperationLock)
	require.Equal(t, openbaov1alpha1.PhaseIdle, current.Status.BlueGreen.Phase)
	require.Equal(t, revision, current.Status.BlueGreen.BlueRevision)
	require.Empty(t, current.Status.BlueGreen.GreenRevision)
	require.Empty(t, current.Status.BlueGreen.OperationID)
	require.NotNil(t, current.Status.Operations)
	require.NotNil(t, current.Status.Operations.Upgrade)
	report := current.Status.Operations.Upgrade.DeepCopy()
	require.Nil(t, report.Active)
	require.NotNil(t, report.Last)
	require.Equal(t, openbaov1alpha1.UpgradeSucceeded, report.Last.Outcome)
	require.Equal(t, "promoted-attempt", report.Last.ExecutionID)
	require.Equal(t, target, report.Last.TargetVersion)
	current.Spec.Image = "mirror.example/openbao:" + target
	require.NoError(t, k8sClient.Update(ctx, current))
	require.Zero(t, reconcile())
	current = read()
	require.Empty(t, current.Status.BlueGreen.GreenVersion)
	require.Equal(t, report, current.Status.Operations.Upgrade)
	require.Equal(t, revision, current.Status.BlueGreen.BlueRevision)
	require.Nil(t, current.Status.OperationLock)
}

func TestBlueGreenCompletionRejectsSupersededAttempt(t *testing.T) {
	cluster := createMinimalCluster(t, newTestNamespace(t), "superseded")
	operator := newControllerClient(t)
	mutate := adminopsstatus.NewMutator(operator, operator)
	require.NoError(t, mutate(ctx, cluster, func(current *openbaov1alpha1.OpenBaoCluster) error {
		current.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
		current.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
			Phase: openbaov1alpha1.PhaseCleanup, OperationID: "earlier", BlueRevision: "blue", GreenRevision: "green",
			GreenVersion: current.Spec.Version,
		}
		return nil
	}, adminops.RespectOwnership))
	original := cluster.DeepCopy()
	completed := original.DeepCopy()
	completed.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
		Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "green", GreenVersion: cluster.Spec.Version,
	}

	require.NoError(t, mutate(ctx, cluster, func(current *openbaov1alpha1.OpenBaoCluster) error {
		current.Status.BlueGreen.OperationID = "later"
		return nil
	}, adminops.RespectOwnership))
	patch := func(desired *openbaov1alpha1.OpenBaoCluster) error {
		return upgrade.CommitTransition(ctx, adminopsstatus.NewMutator(operator, operator), original, desired, upgrade.ReconcileResult{})
	}
	require.Error(t, patch(completed))
	// An unrelated write from the same observation must preserve the newer attempt.
	unrelated := original.DeepCopy()
	require.NoError(t, app.RecordOperationError(ctx, adminopsstatus.NewMutator(operator, operator), original, unrelated, &openbaov1alpha1.ControllerErrorStatus{Reason: "Deferred"}))
	current := &openbaov1alpha1.OpenBaoCluster{}
	require.NoError(t, operator.Get(ctx, client.ObjectKeyFromObject(cluster), current))
	require.Equal(t, "later", current.Status.BlueGreen.OperationID)
	require.Equal(t, openbaov1alpha1.PhaseCleanup, current.Status.BlueGreen.Phase)
}
