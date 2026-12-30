package rolling

import (
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func TestCommitProgressReportsOnlyAcceptedPreparations(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	stored := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ns", UID: "original"}}
	// The prior controller persisted this reservation without a public report.
	stored.Status.SetRollingPreparation(&api.RollingPreparation{
		Attempt: "first", PoolUID: "voters", TargetHash: "old", FromVersion: "2.7.2", TargetVersion: "2.7.3",
	})
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(stored).WithObjects(stored).Build()
	m := &Manager{adminOpsMutator: testAdminOpsMutator(c)}
	observed := stored.DeepCopy()
	observed.Status.RollingPreparation().Attempt = "stale"
	key := client.ObjectKeyFromObject(stored)
	replace := func(rejection error) func(*api.OpenBaoCluster) error {
		return func(obj *api.OpenBaoCluster) error {
			p := obj.Status.RollingPreparation()
			p.Attempt, p.TargetHash, p.SnapshotJob = "second", "edited-target", "backup-2"
			return rejection
		}
	}
	rejection := rollingAttemptChanged()
	err := m.commitProgress(t.Context(), observed, replace(rejection))
	require.ErrorIs(t, err, rejection)
	require.NoError(t, c.Get(t.Context(), key, stored))
	require.Nil(t, stored.Status.Operations)
	require.Equal(t, "first", stored.Status.RollingPreparation().Attempt)

	require.NoError(t, m.commitProgress(t.Context(), observed, replace(nil)))
	require.NoError(t, c.Get(t.Context(), key, stored))
	require.NotNil(t, stored.Status.Operations)
	report := stored.Status.Operations.Upgrade
	require.NotNil(t, report)
	require.NotNil(t, report.Active)
	require.Equal(t, "second", report.Active.ExecutionID)
	require.Equal(t, api.UpgradeStageTakingSnapshot, report.Active.Stage)
	require.NotNil(t, report.Last)
	require.Equal(t, "first", report.Last.ExecutionID)
	require.Equal(t, api.UpgradeCancelled, report.Last.Outcome)

	require.NoError(t, m.commitProgress(t.Context(), observed, func(obj *api.OpenBaoCluster) error {
		obj.Status.SetRollingPreparation(nil)
		return nil
	}))
	require.NoError(t, c.Get(t.Context(), key, stored))
	require.Nil(t, stored.Status.RollingPreparation())
	require.Nil(t, stored.Status.Operations.Upgrade.Active)
	require.Equal(t, "second", stored.Status.Operations.Upgrade.Last.ExecutionID)
	require.Equal(t, api.UpgradeCancelled, stored.Status.Operations.Upgrade.Last.Outcome)
}

func TestLateSnapshotJobErrorPreservesUpgradeReport(t *testing.T) {
	ctx := t.Context()
	m, c, _, job := lateRecovery(t, false, false)
	require.NotNil(t, c.Status.Operations)
	report := c.Status.Operations.Upgrade.DeepCopy()
	require.Equal(t, api.UpgradeStageTakingSnapshot, report.Active.Stage)
	require.Equal(t, c.Status.Upgrade.ExecutionID, report.Active.ExecutionID)
	require.Nil(t, report.Last)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	require.NoError(t, m.client.Status().Update(ctx, job))
	_, ready, err := m.prepareRollingSnapshot(ctx, testLogger(), c)
	require.False(t, ready)
	reason, ok := operatorerrors.Reason(err)
	require.True(t, ok)
	require.Equal(t, upgrade.ReasonPreUpgradeBackupFailed, reason)
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(c), c))
	require.Equal(t, report, c.Status.Operations.Upgrade)
	require.False(t, c.Status.RollingPreparation().SnapshotComplete)
	require.Nil(t, c.Status.Upgrade.Failure)
}
