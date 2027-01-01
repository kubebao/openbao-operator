package rolling

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

const queuedVersion = "2.4.5"

func acceptedTransition(t *testing.T) (*Manager, *api.OpenBaoCluster) {
	t.Helper()
	c := newPreUpgradeSnapshotCluster()
	c.Spec.Upgrade.PreUpgradeSnapshot = false
	sts := servingSnapshotVoters(c)
	m := readySnapshotManager(c, sts)
	require.NoError(t, m.reader.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	next := publishedCandidate(t, sts)
	next.VoterTarget = "proposed"
	m = m.WithCandidate(next)
	in, err := m.transitionInputs(c)
	require.NoError(t, err)
	p := core.NewUpgradeProgress(c.Status.CurrentVersion, c.Spec.Version, c.Spec.Replicas)
	p.ExecutionID, p.Inputs = "ondelete.accepted", in
	c.Status.Upgrade = p
	seedUpgradeStatus(t, m.client, c)
	return m, c
}

func TestVoterRecheckDoesNotAdoptReaderPool(t *testing.T) {
	m, c := acceptedTransition(t)
	ctx, logger := t.Context(), logr.Discard()
	readers := servingSnapshotVoters(c)
	readers.Name = resourceidentity.ReadReplicaStatefulSetName(c)
	readers.UID = "created-reader-pool"
	readers.Annotations[constants.AnnotationPoolAttempt] = c.Status.Upgrade.ExecutionID
	readers.Spec.Template.Labels = map[string]string{constants.LabelOpenBaoWorkloadPool: constants.LabelValueOpenBaoWorkloadPoolReadReplica}
	readers.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
	require.NoError(t, m.client.Create(ctx, readers))
	in := portworkload.Transition(c)
	in.ReadReplicas = *readers.Spec.Replicas
	target, err := portworkload.RollingTarget(readers)
	require.NoError(t, err)
	in.ReaderTarget = target

	require.ErrorIs(t, m.checkPublishedReaders(ctx, logger, c), portworkload.ErrVoterRolloutWaiting)
	require.Empty(t, in.ReaderUID)
	require.ErrorIs(t, m.reconcileReaders(ctx, logger, c), portworkload.ErrVoterRolloutWaiting)
	require.Equal(t, string(readers.UID), in.ReaderUID)
}

func TestReconcileRollingFailureReason(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure *api.ControllerErrorStatus
		queued  bool
	}{
		{name: "nil"},
		{name: "empty", failure: &api.ControllerErrorStatus{}},
		{name: "whitespace", failure: &api.ControllerErrorStatus{Reason: " \t", Message: "detail"}},
		{name: "queued edit", failure: &api.ControllerErrorStatus{}, queued: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			m, c := acceptedTransition(t)
			key := client.ObjectKeyFromObject(c)
			if tc.queued {
				c.Spec.Version = queuedVersion
				c.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 180}}
				require.NoError(t, m.client.Update(ctx, c))
			}
			c.Status.Upgrade.StartedAt = &metav1.Time{Time: time.Now().Add(-11 * time.Minute)}
			c.Status.Upgrade.Failure = tc.failure
			require.NoError(t, m.client.Status().Update(ctx, c))
			require.NoError(t, m.reader.Get(ctx, key, c))
			old := c.Status.Upgrade.DeepCopy()
			require.EqualValues(t, 600, old.Inputs.ReadinessSeconds)
			_, err := m.Reconcile(ctx, testLogger(), c)
			require.ErrorContains(t, err, "did not become ready within 10m")
			require.NoError(t, m.reader.Get(ctx, key, c))
			require.Equal(t, old.TargetVersion, c.Status.Upgrade.TargetVersion)
			require.Equal(t, old.Inputs, c.Status.Upgrade.Inputs)
			require.Equal(t, upgrade.ReasonPodNotReady, c.Status.Upgrade.Failure.Reason)
			require.True(t, core.IsUpgradeOperationLockHeldByUs(c.Status.OperationLock))

			_, err = m.Reconcile(ctx, testLogger(), c)
			require.NoError(t, err)
			require.NoError(t, m.reader.Get(ctx, key, c))
			require.Nil(t, c.Status.OperationLock)
			require.Equal(t, old.ExecutionID, c.Status.Upgrade.ExecutionID)
			if tc.queued {
				require.Equal(t, queuedVersion, c.Spec.Version)
			}
		})
	}
}

func TestReconcileFailedTransitionWaitsForRetry(t *testing.T) {
	ctx := t.Context()
	m, c := acceptedTransition(t)
	key := client.ObjectKeyFromObject(c)
	c.Status.Upgrade.Failure = &api.ControllerErrorStatus{Reason: " StepDownFailed "}
	require.NoError(t, m.client.Status().Update(ctx, c))
	require.NoError(t, m.reader.Get(ctx, key, c))
	old := c.Status.Upgrade.DeepCopy()
	_, err := m.Reconcile(ctx, testLogger(), c)
	require.NoError(t, err)
	require.NoError(t, m.reader.Get(ctx, key, c))
	require.Equal(t, old, c.Status.Upgrade)
	require.Nil(t, c.Status.OperationLock)

	c.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Retry: "repaired"}
	require.NoError(t, m.client.Update(ctx, c))
	_, err = m.Reconcile(ctx, testLogger(), c)
	require.NoError(t, err)
	require.NoError(t, m.reader.Get(ctx, key, c))
	require.Nil(t, c.Status.Upgrade.Failure)
	require.NotEmpty(t, c.Status.Upgrade.ExecutionID)
	require.NotEqual(t, old.ExecutionID, c.Status.Upgrade.ExecutionID)
	require.Equal(t, "repaired", c.Status.UpgradeRequests.LastHandledRetry)
}

func TestRollingPublicationRechecksExactFailureCheckpoint(t *testing.T) {
	ctx := t.Context()
	m, c := acceptedTransition(t)
	c.Status.Upgrade.Failure = &api.ControllerErrorStatus{Reason: " "}
	require.NoError(t, m.client.Status().Update(ctx, c))
	published := false
	m.candidate.PublishVoters = func(ctx context.Context, _ logr.Logger, live *api.OpenBaoCluster, recheck func() error) (recon.Result, error) {
		require.NoError(t, recheck())
		published = true
		changed := live.DeepCopy()
		changed.Status.Upgrade.Failure = nil
		require.NoError(t, m.client.Status().Update(ctx, changed))
		require.ErrorIs(t, recheck(), errRolloutRetry)
		return recon.Result{}, portworkload.ErrVoterRolloutWaiting
	}
	_, err := m.Reconcile(ctx, testLogger(), c)
	require.True(t, published)
	require.ErrorContains(t, err, "attempt changed")
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(c), c))
	require.Nil(t, c.Status.Upgrade.Failure)
}
