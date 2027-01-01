package rolling

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

func TestReconcileRejectsUnstartedLegacyProgressBeforeLock(t *testing.T) {
	owned := heldUpgradeLock()
	old := metav1.NewTime(time.Now().Add(-time.Hour))
	owned.AcquiredAt, owned.RenewedAt = &old, &old
	competing := &api.OperationLockStatus{Operation: api.ClusterOperationBackup, Holder: "backup"}
	for _, tc := range []struct {
		name                     string
		lock                     *api.OperationLockStatus
		queued, failed, snapshot bool
		retry, handled           string
	}{
		{name: "same target"},
		{name: "queued target", queued: true},
		{name: "owned lock", lock: owned, retry: "ignored", handled: "ignored"},
		{name: "competing lock", lock: competing, queued: true},
		{name: "failed different target", queued: true, failed: true, lock: owned, retry: "other", handled: "other"},
		{name: "failed same target keeps retry", failed: true, retry: "recover"},
		{name: "pending snapshot keeps retry", queued: true, lock: owned, snapshot: true, retry: "snapshot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c := newPreUpgradeSnapshotCluster()
			c.Generation = 2
			c.Status.Upgrade = &api.UpgradeProgress{FromVersion: c.Status.CurrentVersion, TargetVersion: c.Spec.Version, CurrentPartition: c.Spec.Replicas}
			c.Status.OperationLock = tc.lock.DeepCopy()
			if tc.queued {
				c.Spec.Version = queuedVersion
			}
			if tc.failed {
				c.Status.Upgrade.Failure = &api.ControllerErrorStatus{Reason: upgrade.ReasonUpgradeFailed}
			}
			c.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Retry: tc.retry}
			var objects []client.Object
			if tc.snapshot {
				job := newPreUpgradeSnapshotJob(c, batchv1.JobStatus{Active: 1})
				job.Name, job.Labels = snapshotJobPrefix(c)+"1", snapshotLabels(c)
				c.Status.SetRollingPreparation(&api.RollingPreparation{SnapshotJob: job.Name, SnapshotUID: string(job.UID)})
				objects = append(objects, job)
			}
			m := newPreUpgradeSnapshotManager(c, objects...)
			m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
			key := client.ObjectKeyFromObject(c)
			require.NoError(t, m.reader.Get(ctx, key, c))
			before := c.DeepCopy()
			for range 2 {
				_, err := m.Reconcile(ctx, testLogger(), c)
				require.ErrorIs(t, err, operatorerrors.ErrPermanentConfig)
				require.ErrorContains(t, err, "previous controller")
				require.NoError(t, m.reader.Get(ctx, key, c))
				require.Equal(t, before.Status.OperationLock, c.Status.OperationLock)
				require.Equal(t, before.Status.Upgrade, c.Status.Upgrade)
				require.Equal(t, before.Status.RollingPreparation(), c.Status.RollingPreparation())
				require.Equal(t, before.Spec.Version, c.Spec.Version)
				if tc.handled != "" {
					require.Equal(t, tc.handled, c.Status.UpgradeRequests.LastHandledRetry)
				} else {
					require.Nil(t, c.Status.UpgradeRequests)
				}
				if tc.snapshot {
					job, err := m.preparedSnapshot(ctx, c, c.Status.RollingPreparation())
					require.NoError(t, err)
					require.Nil(t, job.Spec.ActiveDeadlineSeconds)
					require.Nil(t, job.Spec.TTLSecondsAfterFinished)
				}
			}
		})
	}
}

func TestReconcileCompletesLegacyProgressBeforeQueuedRequest(t *testing.T) {
	ctx := t.Context()
	c := newPreUpgradeSnapshotCluster()
	target := c.Spec.Version
	c.Spec.Version = queuedVersion
	completed := metav1.Now()
	c.Status.Upgrade = &api.UpgradeProgress{FromVersion: c.Status.CurrentVersion, TargetVersion: target, CompletedAt: &completed}
	m := newPreUpgradeSnapshotManager(c)
	m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
	for range 2 {
		require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(c), c))
		_, err := m.Reconcile(ctx, testLogger(), c)
		require.NoError(t, err)
	}
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(c), c))
	require.Equal(t, target, c.Status.CurrentVersion)
	require.Equal(t, queuedVersion, c.Spec.Version)
	require.Nil(t, c.Status.Upgrade)
	require.Nil(t, c.Status.OperationLock)
}

func TestReconcileProtectsActiveLegacyUpgrade(t *testing.T) {
	ctx := t.Context()
	c, _ := rollingLifecycleObjects(true)
	c.Status.Initialized = true
	m := newPreUpgradeSnapshotManager(c)
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(c), c))
	before := c.Status.Upgrade.DeepCopy()
	_, err := m.Reconcile(ctx, testLogger(), c)
	require.ErrorIs(t, err, operatorerrors.ErrPermanentConfig)
	require.ErrorContains(t, err, "previous controller")
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(c), c))
	require.True(t, core.IsUpgradeOperationLockHeldByUs(c.Status.OperationLock))
	require.Equal(t, before, c.Status.Upgrade)
}

func TestReconcileIncompleteTransitionIdentity(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		omitID, omitStart, retry bool
	}{
		{name: "missing ID", omitID: true},
		{name: "missing start", omitStart: true},
		{name: "neither", omitID: true, omitStart: true},
		{name: "retry after lost ID", omitID: true, retry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			m, c := acceptedTransition(t)
			if tc.retry {
				c.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Retry: "restore-identity"}
				require.NoError(t, m.client.Update(ctx, c))
				core.SetUpgradeFailed(&c.Status, upgrade.ReasonUpgradeFailed, "execution identity was not persisted")
			}
			if tc.omitID {
				c.Status.Upgrade.ExecutionID = ""
			}
			if tc.omitStart {
				c.Status.Upgrade.StartedAt = nil
			}
			require.NoError(t, m.client.Status().Update(ctx, c))
			before := c.Status.Upgrade.DeepCopy()
			_, err := m.Reconcile(ctx, testLogger(), c)
			require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(c), c))
			if tc.retry {
				require.NoError(t, err)
				require.NotEmpty(t, c.Status.Upgrade.ExecutionID)
				require.Nil(t, c.Status.Upgrade.Failure)
				require.Equal(t, "restore-identity", c.Status.UpgradeRequests.LastHandledRetry)
				return
			}
			require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
			require.Nil(t, c.Status.OperationLock)
			require.Equal(t, before, c.Status.Upgrade)
		})
	}
}

func TestReconcileRechecksProgressBeforeLock(t *testing.T) {
	ctx := t.Context()
	m, c := acceptedTransition(t)
	current := c.DeepCopy()
	current.Status.Upgrade = &api.UpgradeProgress{FromVersion: c.Status.CurrentVersion, TargetVersion: c.Spec.Version}
	require.NoError(t, m.client.Status().Update(ctx, current))
	_, err := m.Reconcile(ctx, testLogger(), c)
	require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(c), c))
	require.Nil(t, c.Status.OperationLock)
	require.Equal(t, current.Status.Upgrade, c.Status.Upgrade)
}
