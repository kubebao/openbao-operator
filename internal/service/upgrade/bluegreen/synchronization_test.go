package bluegreen

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

// The fake API does not assign a different UID when a Job name is reused.
func createWithJobUID(ctx context.Context, cli client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
	if job, ok := obj.(*batchv1.Job); ok && job.UID == "" {
		job.UID = uuid.NewUUID()
	}
	return cli.Create(ctx, obj, opts...)
}

func replaceGreenPod(t *testing.T, cli client.Client, key client.ObjectKey) {
	t.Helper()
	ctx := t.Context()
	pod := &corev1.Pod{}
	require.NoError(t, cli.Get(ctx, key, pod))
	require.NoError(t, cli.Delete(ctx, pod))
	pod.ResourceVersion = ""
	pod.UID = "new-" + pod.UID
	require.NoError(t, cli.Create(ctx, pod))
}

func syncJobKey(c *api.OpenBaoCluster) client.ObjectKey {
	bg := c.Status.BlueGreen
	run := bg.OperationID + "/sync-" + bg.Commitment.SyncBinding
	return client.ObjectKey{Namespace: c.Namespace, Name: upgrade.ExecutorJobName(c.Name, ActionWaitGreenSynced, run, bg.BlueRevision, bg.GreenRevision)}
}

func TestReplacementVoterNeedsFreshSync(t *testing.T) {
	for _, manual := range []bool{false, true} {
		name := "automatic"
		if manual {
			name = "manual"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			c, cli, key := syncedAttempt(t)
			require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(c), c))
			var oldAnswer string
			if manual {
				c = reconcileGreenAttempt(t, cli, c)
				oldAnswer = c.Status.Operations.Upgrade.Active.Promotion.ID
				c.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Promote: oldAnswer}
				c.Generation++
				require.NoError(t, cli.Update(ctx, c))
			} else {
				c.Status.BlueGreen.ManualPromotionRequired = false
				require.NoError(t, cli.Status().Update(ctx, c))
			}
			replaceGreenPod(t, cli, key)
			rebound := reconcileGreenAttempt(t, cli, c)
			require.Equal(t, api.PhaseSyncing, rebound.Status.BlueGreen.Phase)
			require.Nil(t, rebound.Status.BlueGreen.Commitment.Promotion)
			require.NotEmpty(t, rebound.Status.BlueGreen.Commitment.SyncBinding)
			require.NotEqual(t, c.Status.BlueGreen.Commitment.SyncBinding, rebound.Status.BlueGreen.Commitment.SyncBinding)
			require.True(t, apierrors.IsNotFound(cli.Get(ctx, syncJobKey(rebound), &batchv1.Job{})))
			wait := reconcileGreenAttempt(t, cli, c)
			require.Nil(t, wait.Status.Operations.Upgrade.Active.Promotion)
			fresh := &batchv1.Job{}
			require.NoError(t, cli.Get(ctx, syncJobKey(wait), fresh))
			require.Equal(t, boundAttempt+"/sync-"+wait.Status.BlueGreen.Commitment.SyncBinding, fresh.Annotations["openbao.org/upgrade-run-id"])
			require.NotEqual(t, syncJobKey(c).Name, fresh.Name)
			fresh.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			require.NoError(t, cli.Status().Update(ctx, fresh))
			synced := reconcileGreenAttempt(t, cli, c)
			if manual {
				require.Equal(t, api.PhaseSyncing, synced.Status.BlueGreen.Phase)
				require.NotNil(t, synced.Status.Operations.Upgrade.Active.Promotion)
				require.NotEqual(t, oldAnswer, synced.Status.Operations.Upgrade.Active.Promotion.ID)
				require.Equal(t, oldAnswer, synced.Status.UpgradeRequests.LastHandledPromote)
			} else {
				require.Equal(t, api.PhasePromoting, synced.Status.BlueGreen.Phase)
			}
		})
	}
}

func prepareSyncHook(t *testing.T) (*api.OpenBaoCluster, client.WithWatch, client.ObjectKey) {
	t.Helper()
	ctx := t.Context()
	c, cli, key := syncedAttempt(t)
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(c), c))
	hook := &api.ValidationHookConfig{Image: "registry.example.org/validate:1.0"}
	c.Spec.Upgrade.BlueGreen.Verification = &api.VerificationConfig{PrePromotionHook: hook}
	c.Generation++
	require.NoError(t, cli.Update(ctx, c))
	reconcileGreenAttempt(t, cli, c)
	prepared := reconcileGreenAttempt(t, cli, c)
	receipt := prepared.Status.BlueGreen.ValidationHook
	require.NotNil(t, receipt)
	require.Equal(t, api.BlueGreenValidationHookStagePrepared, receipt.Stage)
	return prepared, cli, key
}

func TestReplacementNeedsFreshSyncBeforeStartingPreparedHook(t *testing.T) {
	ctx := t.Context()
	c, cli, key := prepareSyncHook(t)
	replaceGreenPod(t, cli, key)
	rebound := reconcileGreenAttempt(t, cli, c)
	require.NotEqual(t, c.Status.BlueGreen.Commitment.SyncBinding, rebound.Status.BlueGreen.Commitment.SyncBinding)
	require.Equal(t, c.Status.BlueGreen.ValidationHook, rebound.Status.BlueGreen.ValidationHook)
	hook := client.ObjectKey{Namespace: c.Namespace, Name: c.Status.BlueGreen.ValidationHook.JobName}
	require.True(t, apierrors.IsNotFound(cli.Get(ctx, hook, &batchv1.Job{})))
	started := completeExecutor(t, cli, rebound, ActionWaitGreenSynced)
	require.Equal(t, api.BlueGreenValidationHookStageCreated, started.Status.BlueGreen.ValidationHook.Stage)
	require.NoError(t, cli.Get(ctx, hook, &batchv1.Job{}))
	require.Nil(t, started.Status.BlueGreen.Commitment.Promotion)
}

func TestReplacementCannotReuseOrReplayCommittedHook(t *testing.T) {
	ctx := t.Context()
	c, cli, key := prepareSyncHook(t)
	started := reconcileGreenAttempt(t, cli, c)
	receipt := started.Status.BlueGreen.ValidationHook
	require.NotNil(t, receipt)
	require.Equal(t, api.BlueGreenValidationHookStageCreated, receipt.Stage)
	job := &batchv1.Job{}
	hookKey := client.ObjectKey{Namespace: c.Namespace, Name: receipt.JobName}
	require.NoError(t, cli.Get(ctx, hookKey, job))
	replaceGreenPod(t, cli, key)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cli.Status().Update(ctx, job))
	observed := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.BlueGreenValidationHookStageTerminalObserved, observed.Status.BlueGreen.ValidationHook.Stage)
	require.NoError(t, cli.Delete(ctx, job))
	for range 2 {
		m := &Manager{client: cli, reader: cli, scheme: cli.Scheme(), workloadRuntime: &workloadRuntimeStub{}, adminOpsMutator: testBlueGreenAdminOpsMutator(cli)}
		current := observed.DeepCopy()
		_, err := m.Reconcile(ctx, logr.Discard(), current)
		require.ErrorContains(t, err, "validation")
		require.Equal(t, api.PhaseSyncing, current.Status.BlueGreen.Phase)
		require.Nil(t, current.Status.BlueGreen.Commitment.Promotion)
		require.Equal(t, observed.Status.BlueGreen.ValidationHook, current.Status.BlueGreen.ValidationHook)
		require.True(t, apierrors.IsNotFound(cli.Get(ctx, hookKey, &batchv1.Job{})))
	}
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(c), observed))
	observed.Spec.Upgrade.Requests.Rollback = "discard-replaced-candidate"
	observed.Generation++
	require.NoError(t, cli.Update(ctx, observed))
	rollback := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.PhaseRollbackCleanup, rollback.Status.BlueGreen.Phase)
	require.Equal(t, observed.Spec.Upgrade.Requests.Rollback, rollback.Status.UpgradeRequests.LastHandledRollback)
	require.True(t, apierrors.IsNotFound(cli.Get(ctx, hookKey, &batchv1.Job{})))
}

func TestSyncJobLossWithdrawsTheOffer(t *testing.T) {
	ctx := t.Context()
	c, cli, _ := syncedAttempt(t)
	offered := reconcileGreenAttempt(t, cli, c)
	old := offered.Status.Operations.Upgrade.Active.Promotion.ID
	offered.Spec.Upgrade.Requests.Promote = old
	offered.Generation++
	require.NoError(t, cli.Update(ctx, offered))
	sync := &batchv1.Job{}
	key := syncJobKey(c)
	require.NoError(t, cli.Get(ctx, key, sync))
	require.NoError(t, cli.Delete(ctx, sync))

	started := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.PhaseSyncing, started.Status.BlueGreen.Phase)
	require.Nil(t, started.Status.Operations.Upgrade.Active.Promotion)
	require.Nil(t, started.Status.BlueGreen.Commitment.Promotion)
	require.Equal(t, old, started.Status.UpgradeRequests.LastHandledPromote)
	fresh := &batchv1.Job{}
	require.NoError(t, cli.Get(ctx, key, fresh))
	require.Empty(t, fresh.Status.Conditions)
	fresh.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cli.Status().Update(ctx, fresh))
	renewed := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.PhaseSyncing, renewed.Status.BlueGreen.Phase)
	require.NotNil(t, renewed.Status.Operations.Upgrade.Active.Promotion)
	require.NotEqual(t, old, renewed.Status.Operations.Upgrade.Active.Promotion.ID)
}

func TestSyncRejectsAnotherJobAfterRestart(t *testing.T) {
	ctx := t.Context()
	c, cli, _ := syncedAttempt(t)
	job := &batchv1.Job{}
	require.NoError(t, cli.Get(ctx, syncJobKey(c), job))
	job.Annotations["openbao.org/upgrade-run-id"] = boundAttempt + "/sync-stale"
	require.NoError(t, cli.Update(ctx, job))
	for range 2 {
		m := &Manager{client: cli, reader: cli, scheme: cli.Scheme(), workloadRuntime: &workloadRuntimeStub{}}
		waiting := c.DeepCopy()
		_, err := m.Reconcile(ctx, logr.Discard(), waiting)
		require.ErrorContains(t, err, "does not match the recorded BlueGreen attempt")
		require.Nil(t, waiting.Status.BlueGreen.Commitment.Promotion)
		require.Equal(t, api.PhaseSyncing, waiting.Status.BlueGreen.Phase)
	}
}

func TestReplacementWhileReadingSyncResultPreventsPromotion(t *testing.T) {
	c, cli, pod := syncedAttempt(t)
	observed := false
	reader := interceptor.NewClient(cli, interceptor.Funcs{
		Get: func(ctx context.Context, live client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			err := live.Get(ctx, key, obj, opts...)
			if key == syncJobKey(c) && err == nil && !observed {
				observed = true
				replaceGreenPod(t, cli, pod)
			}
			return err
		},
	})
	m := &Manager{client: cli, reader: reader, scheme: cli.Scheme(), workloadRuntime: &workloadRuntimeStub{}}
	outcome, err := m.Reconcile(t.Context(), logr.Discard(), c)
	require.True(t, observed)
	require.ErrorContains(t, err, "candidate changed")
	require.False(t, outcome.BlueGreen.AwaitingPromotion)
	require.Nil(t, c.Status.BlueGreen.Commitment.Promotion)
	require.Equal(t, api.PhaseSyncing, c.Status.BlueGreen.Phase)
}

func TestReplacementRestartsSyncWaitAndRetryCount(t *testing.T) {
	ctx := t.Context()
	c, cli, key := syncedAttempt(t)
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(c), c))
	bg := c.Status.BlueGreen
	old := metav1.Unix(1, 0)
	bg.StartTime = &old
	bg.Commitment.MinSyncDuration = "1h0m0s"
	bg.JobFailureCount, bg.LastJobFailure = 2, "previous-sync"
	require.NoError(t, cli.Status().Update(ctx, c))
	replaceGreenPod(t, cli, key)
	rebound := reconcileGreenAttempt(t, cli, c)
	current := rebound.Status.BlueGreen
	require.NotEqual(t, bg.Commitment.SyncBinding, current.Commitment.SyncBinding)
	require.Zero(t, current.JobFailureCount)
	require.Empty(t, current.LastJobFailure)
	require.NotNil(t, current.StartTime)
	require.True(t, current.StartTime.After(old.Time))
	waiting := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, current, waiting.Status.BlueGreen)
	require.True(t, apierrors.IsNotFound(cli.Get(ctx, syncJobKey(waiting), &batchv1.Job{})))
}

func TestRecreatedSyncJobCannotReuseOfferAfterInterruptedWithdrawal(t *testing.T) {
	ctx := t.Context()
	c, cli, _ := syncedAttempt(t)
	offered := reconcileGreenAttempt(t, cli, c)
	old := offered.Status.Operations.Upgrade.Active.Promotion.ID
	offered.Spec.Upgrade.Requests.Promote = old
	offered.Generation++
	require.NoError(t, cli.Update(ctx, offered))
	key := syncJobKey(c)
	previous := &batchv1.Job{}
	require.NoError(t, cli.Get(ctx, key, previous))
	require.NotEmpty(t, previous.UID)
	require.NoError(t, cli.Delete(ctx, previous))

	// A crash can lose the status write after creating the replacement Job.
	m := &Manager{client: cli, reader: cli, scheme: cli.Scheme(), workloadRuntime: &workloadRuntimeStub{}}
	outcome, err := m.Reconcile(ctx, logr.Discard(), offered.DeepCopy())
	require.NoError(t, err)
	require.False(t, outcome.BlueGreen.AwaitingPromotion)
	replacement := &batchv1.Job{}
	require.NoError(t, cli.Get(ctx, key, replacement))
	require.NotEmpty(t, replacement.UID)
	require.NotEqual(t, previous.UID, replacement.UID)
	replacement.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cli.Status().Update(ctx, replacement))

	saved := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.PhaseSyncing, saved.Status.BlueGreen.Phase)
	require.Equal(t, old, saved.Status.UpgradeRequests.LastHandledPromote)
	require.NotNil(t, saved.Status.Operations.Upgrade.Active.Promotion)
	require.NotEqual(t, old, saved.Status.Operations.Upgrade.Active.Promotion.ID)
	require.NotEqual(t, offered.Status.BlueGreen.Commitment.Promotion.Binding, saved.Status.BlueGreen.Commitment.Promotion.Binding)
	accepted := acceptOffer(t, c, cli)
	require.Equal(t, api.PhasePromoting, accepted.Status.BlueGreen.Phase)
}

func TestMissingSyncJobUIDCannotStartPreparedHook(t *testing.T) {
	c, cli, _ := prepareSyncHook(t)
	reader := interceptor.NewClient(cli, interceptor.Funcs{
		Get: func(ctx context.Context, live client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := live.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if key == syncJobKey(c) {
				obj.SetUID("")
			}
			return nil
		},
	})
	m := &Manager{client: cli, reader: reader, scheme: cli.Scheme(), workloadRuntime: &workloadRuntimeStub{}, adminOpsMutator: testBlueGreenAdminOpsMutator(cli)}
	_, err := m.handlePhaseSyncing(t.Context(), logr.Discard(), c)
	require.ErrorContains(t, err, "UID")
	receipt := c.Status.BlueGreen.ValidationHook
	require.Equal(t, api.BlueGreenValidationHookStagePrepared, receipt.Stage)
	key := client.ObjectKey{Namespace: c.Namespace, Name: receipt.JobName}
	require.True(t, apierrors.IsNotFound(cli.Get(t.Context(), key, &batchv1.Job{})))
}
