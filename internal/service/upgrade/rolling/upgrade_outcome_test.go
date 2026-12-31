package rolling

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestCommitProgressRecordsOnlyStoredOutcomes(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	stored := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "ns", UID: "original"}}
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
	require.Nil(t, stored.Status.LastUpgrade)
	require.Equal(t, "first", stored.Status.RollingPreparation().Attempt)

	require.NoError(t, m.commitProgress(t.Context(), observed, replace(nil)))
	require.NoError(t, c.Get(t.Context(), key, stored))
	require.NotNil(t, stored.Status.LastUpgrade)
	require.Equal(t, "first", stored.Status.LastUpgrade.ExecutionID)
	require.Equal(t, api.UpgradeCancelled, stored.Status.LastUpgrade.Outcome)

	require.NoError(t, m.commitProgress(t.Context(), observed, func(obj *api.OpenBaoCluster) error {
		obj.Status.SetRollingPreparation(nil)
		return nil
	}))
	require.NoError(t, c.Get(t.Context(), key, stored))
	require.Nil(t, stored.Status.RollingPreparation())
	require.Equal(t, "second", stored.Status.LastUpgrade.ExecutionID)
	require.Equal(t, api.UpgradeCancelled, stored.Status.LastUpgrade.Outcome)
}
