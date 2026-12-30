package bluegreen

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

func syncedAttempt(t *testing.T) (*api.OpenBaoCluster, client.WithWatch, client.ObjectKey) {
	t.Helper()
	c, set, pods := candidateFixture(t)
	c.Generation = 2
	c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	c.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade, Holder: core.UpgradeOperationLockHolder}
	c.Spec.Upgrade.Image = "upgrade-executor:0.1.0"
	c.Spec.Upgrade.JWTAuthRole = "executor"
	bg := c.Status.BlueGreen
	start := metav1.Now()
	bg.StartTime = &start
	blue := executionTestStatefulSet(c, bg.BlueRevision, bg.BlueReplicas, "openbao:2.4.4")
	blue.UID = bg.Commitment.BlueUID
	target, err := (&Manager{}).resolveGreen(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	bg.Commitment.TargetHash = target.hash
	bg.Commitment.SyncBinding, err = candidateBinding(c, set, pods)
	require.NoError(t, err)
	require.NotEmpty(t, bg.Commitment.SyncBinding)
	sync := succeededExecutorJobWithRunID(c, ActionWaitGreenSynced, boundAttempt+"/sync-"+bg.Commitment.SyncBinding)
	sync.UID = "original-sync"
	objects := candidateObjects(pods, c, blue, set, sync)
	cli := fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).
		WithObjects(objects...).WithStatusSubresource(c, &batchv1.Job{}).
		WithReturnManagedFields().WithInterceptorFuncs(interceptor.Funcs{Create: createWithJobUID}).Build()
	return c, cli, client.ObjectKeyFromObject(&pods[0])
}

func promotionJobKey(c *api.OpenBaoCluster) client.ObjectKey {
	bg := c.Status.BlueGreen
	return client.ObjectKey{Namespace: c.Namespace, Name: upgrade.ExecutorJobName(c.Name, ActionPromoteGreenVoters, bg.OperationID+"/", bg.BlueRevision, bg.GreenRevision)}
}

func requestDifferentTarget(c *api.OpenBaoCluster) {
	c.Spec.Version = "2.5.1"
	c.Spec.Image = "openbao/openbao:" + c.Spec.Version
}

func TestPromotionSurvivesRestartWithCurrentExecutorRole(t *testing.T) {
	c, cli, key := syncedAttempt(t)
	ctx := t.Context()
	first := reconcileGreenAttempt(t, cli, c)
	require.NotNil(t, first.Status.Operations.Upgrade.Active.Promotion)
	id := first.Status.Operations.Upgrade.Active.Promotion.ID
	still := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, first.Status.BlueGreen, still.Status.BlueGreen)
	require.Equal(t, first.Status.Operations, still.Status.Operations)
	require.Equal(t, first.Status.UpgradeRequests, still.Status.UpgradeRequests)
	require.True(t, first.Status.OperationLock.SameReservation(still.Status.OperationLock))
	pod := &corev1.Pod{}
	require.NoError(t, cli.Get(ctx, key, pod))
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, cli.Status().Update(ctx, pod))
	withdrawn := reconcileGreenAttempt(t, cli, c)
	require.Nil(t, withdrawn.Status.Operations.Upgrade.Active.Promotion)
	require.Nil(t, withdrawn.Status.BlueGreen.Commitment.Promotion)
	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	require.NoError(t, cli.Status().Update(ctx, pod))
	second := reconcileGreenAttempt(t, cli, c)
	require.NotNil(t, second.Status.Operations.Upgrade.Active.Promotion)
	newID := second.Status.Operations.Upgrade.Active.Promotion.ID
	require.NotEqual(t, id, newID)
	second.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Promote: id}
	require.NoError(t, cli.Update(ctx, second))
	stale := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, id, stale.Status.UpgradeRequests.LastHandledPromote)
	require.Equal(t, newID, stale.Status.Operations.Upgrade.Active.Promotion.ID)

	stale.Spec.Upgrade.Requests.Promote = newID
	stale.Spec.Upgrade.JWTAuthRole = "recovery-role"
	stale.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 120}}
	stale.Spec.PodMetadata = &api.PodMetadataConfig{Annotations: map[string]string{"example.org/change": "queued"}}
	stale.Generation++
	require.NoError(t, cli.Update(ctx, stale))
	accepted := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.PhasePromoting, accepted.Status.BlueGreen.Phase)
	require.Equal(t, newID, accepted.Status.UpgradeRequests.LastHandledPromote)
	require.True(t, accepted.Status.BlueGreen.Commitment.Promotion.Accepted)
	require.Nil(t, accepted.Status.Operations.Upgrade.Active.Promotion)
	job := &batchv1.Job{}
	require.True(t, apierrors.IsNotFound(cli.Get(ctx, promotionJobKey(c), job)))
	// A persisted decision still identifies the approved checks after the
	// synchronization Job expires and a different target is requested.
	syncJob := &batchv1.Job{}
	require.NoError(t, cli.Get(ctx, syncJobKey(accepted), syncJob))
	require.NoError(t, cli.Delete(ctx, syncJob))
	accepted.Spec.Upgrade.Requests = nil
	accepted.Spec.Replicas = 5
	requestDifferentTarget(accepted)
	accepted.Generation++
	require.NoError(t, cli.Update(ctx, accepted))
	resumed := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.PhasePromoting, resumed.Status.BlueGreen.Phase)
	require.NoError(t, cli.Get(ctx, promotionJobKey(c), job))
	require.Contains(t, job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: constants.EnvUpgradeJWTAuthRole, Value: "recovery-role"})
	require.Contains(t, job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: constants.EnvClusterReplicas, Value: "3"})
}

func TestRollbackOvertakesApprovalAndCountChange(t *testing.T) {
	c, cli, _ := syncedAttempt(t)
	current := reconcileGreenAttempt(t, cli, c)
	require.NotNil(t, current.Status.Operations.Upgrade.Active.Promotion)
	current.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Rollback: "discard", Promote: current.Status.Operations.Upgrade.Active.Promotion.ID}
	current.Spec.Replicas = 5
	current.Generation++
	require.NoError(t, cli.Update(t.Context(), current))
	rollback := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.PhaseRollbackCleanup, rollback.Status.BlueGreen.Phase)
	require.EqualValues(t, 3, rollback.Status.BlueGreen.GreenReplicas)
	require.Nil(t, rollback.Status.BlueGreen.Commitment.Promotion)
	require.Equal(t, "discard", rollback.Status.UpgradeRequests.LastHandledRollback)
	require.True(t, apierrors.IsNotFound(cli.Get(t.Context(), promotionJobKey(c), &batchv1.Job{})))
	observing := reconcileGreenAttempt(t, cli, c)
	bg := observing.Status.BlueGreen
	key := client.ObjectKey{Namespace: c.Namespace, Name: upgrade.ExecutorJobName(c.Name, ActionRemoveGreenPeers, rollbackRunID(bg), bg.BlueRevision, bg.GreenRevision)}
	job := &batchv1.Job{}
	require.NoError(t, cli.Get(t.Context(), key, job))
	require.Contains(t, job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: constants.EnvClusterReplicas, Value: "3"})

}

func acceptOffer(t *testing.T, c *api.OpenBaoCluster, cli client.Client) *api.OpenBaoCluster {
	t.Helper()
	pending := reconcileGreenAttempt(t, cli, c)
	require.NotNil(t, pending.Status.Operations.Upgrade.Active.Promotion)
	pending.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Promote: pending.Status.Operations.Upgrade.Active.Promotion.ID}
	pending.Generation++
	require.NoError(t, cli.Update(t.Context(), pending))
	accepted := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.PhasePromoting, accepted.Status.BlueGreen.Phase)
	return accepted
}

func TestPromotionObservesExistingJobBeforeRevalidating(t *testing.T) {
	for _, started := range []bool{false, true} {
		name := "not created"
		if started {
			name = "started before restart"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			c, cli, key := syncedAttempt(t)
			accepted := acceptOffer(t, c, cli)
			if started {
				job := succeededExecutorJobWithRunID(c, ActionPromoteGreenVoters, boundAttempt+"/")
				require.NoError(t, cli.Create(ctx, job))
			}
			pod := &corev1.Pod{}
			require.NoError(t, cli.Get(ctx, key, pod))
			pod.Status.Conditions = nil
			require.NoError(t, cli.Status().Update(ctx, pod))
			m := &Manager{client: cli, reader: cli, scheme: cli.Scheme(), workloadRuntime: &workloadRuntimeStub{}}
			outcome, err := m.handlePhasePromoting(ctx, logr.Discard(), accepted)
			if started {
				require.NoError(t, err)
				require.Equal(t, api.PhaseDemotingBlue, outcome.nextPhase)
				return
			}
			require.Error(t, err)
			require.True(t, apierrors.IsNotFound(cli.Get(ctx, promotionJobKey(c), &batchv1.Job{})))
		})
	}
}

func TestPromotionRejectsStaleExecution(t *testing.T) {
	c, cli, _ := syncedAttempt(t)
	accepted := acceptOffer(t, c, cli)
	ctx := t.Context()
	live := accepted.DeepCopy()
	live.Spec.Paused = true
	live.Generation++
	require.NoError(t, cli.Update(ctx, live))
	m := &Manager{client: cli, reader: cli, scheme: cli.Scheme(), workloadRuntime: &workloadRuntimeStub{}}
	_, err := m.handlePhasePromoting(ctx, logr.Discard(), accepted)
	require.Error(t, err)
	require.True(t, apierrors.IsNotFound(cli.Get(ctx, promotionJobKey(c), &batchv1.Job{})))
}

func TestUnstartedAutomaticPromotionChecksStricterRequirements(t *testing.T) {
	for name, change := range map[string]func(*api.UpgradeConfig){
		"manual":      func(u *api.UpgradeConfig) { u.BlueGreen.AutoPromote = false },
		"snapshot":    func(u *api.UpgradeConfig) { u.PreUpgradeSnapshot = true },
		"longer sync": func(u *api.UpgradeConfig) { u.BlueGreen.Verification = &api.VerificationConfig{MinSyncDuration: "20m"} },
		"hook": func(u *api.UpgradeConfig) {
			u.BlueGreen.Verification = &api.VerificationConfig{PrePromotionHook: &api.ValidationHookConfig{Image: "verify:1"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			c, cli, _ := syncedAttempt(t)
			require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(c), c))
			c.Status.BlueGreen.ManualPromotionRequired = false
			require.NoError(t, cli.Status().Update(ctx, c))
			c.Spec.Upgrade.BlueGreen.AutoPromote = true
			require.NoError(t, cli.Update(ctx, c))
			auto := reconcileGreenAttempt(t, cli, c)
			require.Equal(t, api.PhasePromoting, auto.Status.BlueGreen.Phase)
			require.True(t, auto.Status.BlueGreen.Commitment.Promotion.Accepted)
			change(auto.Spec.Upgrade)
			auto.Generation++
			require.NoError(t, cli.Update(ctx, auto))
			m := &Manager{client: cli, reader: cli, scheme: cli.Scheme(), workloadRuntime: &workloadRuntimeStub{}}
			_, err := m.handlePhasePromoting(ctx, logr.Discard(), auto)
			require.Error(t, err)
			require.True(t, apierrors.IsNotFound(cli.Get(ctx, promotionJobKey(c), &batchv1.Job{})))
		})
	}
}

func TestNewValidationWithdrawsOfferAndObservesOutstandingJob(t *testing.T) {
	ctx := t.Context()
	c, cli, _ := syncedAttempt(t)
	offered := reconcileGreenAttempt(t, cli, c)
	old := offered.Status.Operations.Upgrade.Active.Promotion.ID
	hook := &api.ValidationHookConfig{Image: "registry.example.org/validate:1.0"}
	offered.Spec.Upgrade.BlueGreen.Verification = &api.VerificationConfig{PrePromotionHook: hook}
	offered.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Promote: old}
	offered.Generation++
	require.NoError(t, cli.Update(ctx, offered))
	changed := reconcileGreenAttempt(t, cli, c)
	require.Nil(t, changed.Status.Operations.Upgrade.Active.Promotion)
	require.Nil(t, changed.Status.BlueGreen.Commitment.Promotion)
	require.Equal(t, old, changed.Status.UpgradeRequests.LastHandledPromote)
	require.Equal(t, mustValidationHookSpecHash(t, hook), changed.Status.BlueGreen.Commitment.HookSpecHash)
	prepared := reconcileGreenAttempt(t, cli, c)
	require.NotNil(t, prepared.Status.BlueGreen.ValidationHook)
	require.Equal(t, api.BlueGreenValidationHookStagePrepared, prepared.Status.BlueGreen.ValidationHook.Stage)
	started := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.BlueGreenValidationHookStageCreated, started.Status.BlueGreen.ValidationHook.Stage)
	job := &batchv1.Job{}
	key := client.ObjectKey{Namespace: c.Namespace, Name: started.Status.BlueGreen.ValidationHook.JobName}
	require.NoError(t, cli.Get(ctx, key, job))
	started.Spec.Upgrade.BlueGreen.Verification = nil
	started.Generation++
	require.NoError(t, cli.Update(ctx, started))
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cli.Status().Update(ctx, job))
	observed := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.BlueGreenValidationHookStageTerminalObserved, observed.Status.BlueGreen.ValidationHook.Stage)
	require.Nil(t, observed.Status.Operations.Upgrade.Active.Promotion)
	observed.Spec.Upgrade.BlueGreen.Verification = &api.VerificationConfig{PrePromotionHook: hook}
	observed.Generation++
	require.NoError(t, cli.Update(ctx, observed))
	renewed := reconcileGreenAttempt(t, cli, c)
	require.NotNil(t, renewed.Status.Operations.Upgrade.Active.Promotion)
	require.NotEqual(t, old, renewed.Status.Operations.Upgrade.Active.Promotion.ID)
	require.Equal(t, api.PhaseSyncing, renewed.Status.BlueGreen.Phase)
}

func TestValidationCommitRechecksReservation(t *testing.T) {
	ctx := t.Context()
	c, cli, _ := syncedAttempt(t)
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
	live := prepared.DeepCopy()
	live.Status.OperationLock = nil
	require.NoError(t, cli.Status().Update(ctx, live))
	m := &Manager{client: cli, reader: cli, scheme: cli.Scheme(), workloadRuntime: &workloadRuntimeStub{}, adminOpsMutator: testBlueGreenAdminOpsMutator(cli)}
	_, _, err := m.reconcilePrePromotionHookJob(ctx, logr.Discard(), prepared, hook)
	require.Error(t, err)
	require.True(t, apierrors.IsNotFound(cli.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: receipt.JobName}, &batchv1.Job{})))
}

func completeExecutor(t *testing.T, cli client.Client, c *api.OpenBaoCluster, action ExecutorAction) *api.OpenBaoCluster {
	t.Helper()
	ctx := t.Context()
	bg := c.Status.BlueGreen
	run := bg.OperationID + "/"
	if action == ActionWaitGreenSynced {
		require.NotEmpty(t, bg.Commitment.SyncBinding)
		run += "sync-" + bg.Commitment.SyncBinding
	}
	key := client.ObjectKey{Namespace: c.Namespace, Name: upgrade.ExecutorJobName(c.Name, action, run, bg.BlueRevision, bg.GreenRevision)}
	job := &batchv1.Job{}
	require.True(t, apierrors.IsNotFound(cli.Get(ctx, key, job)))
	started := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, bg.Phase, started.Status.BlueGreen.Phase)
	require.NoError(t, cli.Get(ctx, key, job))
	require.Equal(t, run, job.Annotations["openbao.org/upgrade-run-id"])
	require.Equal(t, string(action), job.Annotations["openbao.org/upgrade-action"])
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cli.Status().Update(ctx, job))
	return reconcileGreenAttempt(t, cli, c)
}

func TestAutomaticUpgradeResumesFromEachSavedPhase(t *testing.T) {
	ctx := t.Context()
	c, green, pods := candidateFixture(t)
	c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	c.Spec.Upgrade.Image = "upgrade-executor:0.1.0"
	c.Spec.Upgrade.JWTAuthRole = "executor"
	core.ResetBlueGreenTransientState(c.Status.BlueGreen)
	blue := executionTestStatefulSet(c, c.Status.BlueGreen.BlueRevision, c.Spec.Replicas, "openbao:2.4.4")
	source := newRevisionPod(c, c.Status.BlueGreen.BlueRevision, blue.Name+"-0")
	markPodReadyUnsealed(source)
	cli := fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).
		WithStatusSubresource(c, &batchv1.Job{}).WithObjects(c, blue, source).
		WithReturnManagedFields().WithInterceptorFuncs(interceptor.Funcs{Create: createWithJobUID}).Build()
	admitted := reconcileGreenAttempt(t, cli, c)
	bg := admitted.Status.BlueGreen
	require.Equal(t, api.PhaseDeployingGreen, bg.Phase)
	require.Equal(t, blue.UID, bg.Commitment.BlueUID)
	require.Nil(t, bg.Commitment.Promotion)
	require.Empty(t, bg.Commitment.GreenUID)
	jobs := &batchv1.JobList{}
	require.NoError(t, cli.List(ctx, jobs))
	require.Empty(t, jobs.Items)
	accounts := &corev1.ServiceAccountList{}
	require.NoError(t, cli.List(ctx, accounts))
	require.Empty(t, accounts.Items)
	runtime := &workloadRuntimeStub{}
	m := &Manager{client: cli, reader: cli, scheme: cli.Scheme(), workloadRuntime: runtime}
	_, err := m.Reconcile(ctx, logr.Discard(), admitted)
	require.NoError(t, err)
	require.False(t, runtime.ensureBlueGreenStatusCalled, "an accepted execution already identifies its source")
	require.True(t, runtime.ensureStatefulSetCalled)
	require.True(t, runtime.lastDisableSelfInit)
	require.Equal(t, bg.GreenRevision, runtime.lastRevision)
	require.Equal(t, bg.GreenImage, runtime.lastVerifiedImage)
	require.NoError(t, cli.Create(ctx, green))
	for i := range pods {
		require.NoError(t, cli.Create(ctx, &pods[i]))
	}
	joined := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.PhaseJoiningMesh, joined.Status.BlueGreen.Phase)
	require.Equal(t, green.UID, joined.Status.BlueGreen.Commitment.GreenUID)
	fingerprint, err := portworkload.TemplateFingerprint(&green.Spec.Template)
	require.NoError(t, err)
	require.Equal(t, fingerprint, joined.Status.BlueGreen.Commitment.GreenTemplateHash)
	joined.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 60}}
	joined.Generation++
	require.NoError(t, cli.Update(ctx, joined))
	syncing := completeExecutor(t, cli, joined, ActionJoinGreenNonVoters)
	require.Equal(t, api.PhaseSyncing, syncing.Status.BlueGreen.Phase)
	syncing.Spec.PodMetadata = &api.PodMetadataConfig{Annotations: map[string]string{"example.org/change": "queued"}}
	syncing.Generation++
	require.NoError(t, cli.Update(ctx, syncing))
	promoting := completeExecutor(t, cli, syncing, ActionWaitGreenSynced)
	require.Equal(t, api.PhasePromoting, promoting.Status.BlueGreen.Phase)
	require.True(t, promoting.Status.BlueGreen.Commitment.Promotion.Accepted)
	require.Nil(t, promoting.Status.Operations.Upgrade.Active.Promotion)
	promoting.Spec.Probes.Startup.FailureThreshold = 120
	promoting.Generation++
	require.NoError(t, cli.Update(ctx, promoting))
	demoting := completeExecutor(t, cli, promoting, ActionPromoteGreenVoters)
	require.Equal(t, api.PhaseDemotingBlue, demoting.Status.BlueGreen.Phase)
	demoting.Spec.Version = "2.7.7"
	demoting.Spec.Replicas = 5
	demoting.Generation++
	require.NoError(t, cli.Update(ctx, demoting))
	cleanup := completeExecutor(t, cli, demoting, ActionDemoteBlueNonVotersStepDown)
	require.Equal(t, api.PhaseCleanup, cleanup.Status.BlueGreen.Phase)
	removed := completeExecutor(t, cli, cleanup, ActionRemoveBluePeers)
	require.True(t, removed.Status.BlueGreen.Commitment.BluePeersRemoved)
	retiring := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.PhaseCleanup, retiring.Status.BlueGreen.Phase)
	require.NoError(t, cli.Delete(ctx, source))
	done := reconcileGreenAttempt(t, cli, c)
	require.Nil(t, done.Status.BlueGreen.Commitment)
	require.Equal(t, api.PhaseIdle, done.Status.BlueGreen.Phase)
	require.Equal(t, bg.GreenRevision, done.Status.BlueGreen.BlueRevision)
	require.Equal(t, bg.GreenReplicas, done.Status.BlueGreen.BlueReplicas)
	require.Equal(t, bg.GreenVersion, done.Status.BlueGreen.GreenVersion)
	require.Nil(t, done.Status.OperationLock)
}

func TestSuccessfulSyncRetryRemainsTheObservedJobUntilPromotion(t *testing.T) {
	ctx := t.Context()
	c, cli, _ := syncedAttempt(t)
	bg := c.Status.BlueGreen
	run := bg.OperationID + "/sync-" + bg.Commitment.SyncBinding
	base := succeededExecutorJobWithRunID(c, ActionWaitGreenSynced, run)
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(base), base))
	base.Status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}}
	require.NoError(t, cli.Status().Update(ctx, base))
	failed := reconcileGreenAttempt(t, cli, c)
	require.EqualValues(t, 1, failed.Status.BlueGreen.JobFailureCount)
	retry := succeededExecutorJobWithRunID(c, ActionWaitGreenSynced, run+"/retry-1")
	require.NoError(t, cli.Create(ctx, retry))
	offered := reconcileGreenAttempt(t, cli, c)
	require.NotNil(t, offered.Status.Operations.Upgrade.Active.Promotion)
	again := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, offered.Status.Operations.Upgrade.Active.Promotion, again.Status.Operations.Upgrade.Active.Promotion)
	accepted := acceptOffer(t, c, cli)
	require.Zero(t, accepted.Status.BlueGreen.JobFailureCount)
	require.Empty(t, accepted.Status.BlueGreen.LastJobFailure)
}

func TestRetirementRejectsReplacementSurvivorAfterPeerRemoval(t *testing.T) {
	for _, phase := range []api.BlueGreenPhase{api.PhaseCleanup, api.PhaseRollbackCleanup} {
		t.Run(string(phase), func(t *testing.T) {
			ctx := t.Context()
			c, cli, _ := syncedAttempt(t)
			accepted := acceptOffer(t, c, cli)
			bg := accepted.Status.BlueGreen
			bg.Phase = phase
			require.NoError(t, cli.Status().Update(ctx, accepted))

			blue := executionTestStatefulSet(c, bg.BlueRevision, bg.BlueReplicas, "openbao:2.4.4")
			blue.UID = bg.Commitment.BlueUID
			_, green, _ := candidateFixture(t)
			survivor, retiring := green, blue
			action, run := ActionRemoveBluePeers, bg.OperationID+"/"
			if phase == api.PhaseRollbackCleanup {
				survivor, retiring = blue, green
				action, run = ActionRemoveGreenPeers, rollbackRunID(bg)
			}
			require.NoError(t, cli.Create(ctx, succeededExecutorJobWithRunID(c, action, run)))
			require.NoError(t, cli.Delete(ctx, survivor))
			survivor.UID = "replaced-survivor"
			require.NoError(t, cli.Create(ctx, survivor))
			m := &Manager{client: cli, reader: cli, scheme: cli.Scheme(), workloadRuntime: &workloadRuntimeStub{}, clusterOps: &clusterOpsStub{ok: true, podName: survivor.Name + "-0"}}
			_, err := m.reconcilePhase(ctx, logr.Discard(), accepted)
			require.Error(t, err)
			uid := retiring.UID
			require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(retiring), retiring))
			require.Equal(t, uid, retiring.UID)
		})
	}
}

func TestDisabledRetryStillObservesStartedAttempt(t *testing.T) {
	ctx := t.Context()
	c, cli, _ := syncedAttempt(t)
	accepted := acceptOffer(t, c, cli)
	bg := accepted.Status.BlueGreen
	bg.JobFailureCount = 1
	bg.LastJobFailure = promotionJobKey(c).Name
	require.NoError(t, cli.Status().Update(ctx, accepted))
	accepted.Spec.Upgrade.BlueGreen.AutoRollback = &api.AutoRollbackConfig{}
	accepted.Generation++
	require.NoError(t, cli.Update(ctx, accepted))
	held := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.PhasePromoting, held.Status.BlueGreen.Phase)
	retry := succeededExecutorJobWithRunID(c, ActionPromoteGreenVoters, bg.OperationID+"/retry-1")
	require.True(t, apierrors.IsNotFound(cli.Get(ctx, client.ObjectKeyFromObject(retry), &batchv1.Job{})))
	require.True(t, apierrors.IsNotFound(cli.Get(ctx, promotionJobKey(c), &batchv1.Job{})))
	require.NoError(t, cli.Create(ctx, retry))
	observed := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.PhaseDemotingBlue, observed.Status.BlueGreen.Phase)
	require.Zero(t, observed.Status.BlueGreen.JobFailureCount)
}

func TestEffectiveTargetDriftBeatsSimultaneousApproval(t *testing.T) {
	ctx := t.Context()
	c, cli, _ := syncedAttempt(t)
	offered := reconcileGreenAttempt(t, cli, c)
	answer := offered.Status.Operations.Upgrade.Active.Promotion.ID
	offered.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Promote: answer}
	offered.Spec.InitContainer.Image = "registry.example.org/replacement-init:3"
	offered.Generation++
	require.Equal(t, offered.Status.BlueGreen.GreenRevision, upgrade.RequestedGreenRevision(&offered.Spec))
	require.NoError(t, cli.Update(ctx, offered))
	saved := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.PhaseRollbackCleanup, saved.Status.BlueGreen.Phase)
	require.Equal(t, answer, saved.Status.UpgradeRequests.LastHandledPromote)
	require.Nil(t, saved.Status.Operations.Upgrade.Active.Promotion)
	require.Nil(t, saved.Status.BlueGreen.Commitment.Promotion)
	require.True(t, apierrors.IsNotFound(cli.Get(ctx, promotionJobKey(c), &batchv1.Job{})))
}

func TestCleanupSurvivesPeerRemovalJobExpiry(t *testing.T) {
	ctx := t.Context()
	c, cli, _ := syncedAttempt(t)
	accepted := acceptOffer(t, c, cli)
	bg := accepted.Status.BlueGreen
	bg.Phase = api.PhaseCleanup
	accepted.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: bg.GreenRevision})
	require.NoError(t, cli.Status().Update(ctx, accepted))
	job := succeededExecutorJobWithRunID(c, ActionRemoveBluePeers, bg.OperationID+"/")
	require.NoError(t, cli.Create(ctx, job))
	blue := executionTestStatefulSet(c, bg.BlueRevision, bg.BlueReplicas, "openbao:2.4.4")
	// The phase can be interrupted immediately after the Job succeeds.
	confirmed := reconcileGreenAttempt(t, cli, c)
	require.True(t, confirmed.Status.BlueGreen.Commitment.BluePeersRemoved)
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(blue), blue))
	retiring := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.PhaseCleanup, retiring.Status.BlueGreen.Phase)
	require.True(t, apierrors.IsNotFound(cli.Get(ctx, client.ObjectKeyFromObject(blue), blue)))
	require.NoError(t, cli.Delete(ctx, job))
	done := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, api.PhaseIdle, done.Status.BlueGreen.Phase)
	require.Nil(t, done.Status.OperationLock)
	require.Equal(t, bg.GreenRevision, done.Status.BlueGreen.BlueRevision)
	require.True(t, apierrors.IsNotFound(cli.Get(ctx, client.ObjectKeyFromObject(job), job)))
}

func TestBlueGreenAdmissionRechecksBlueAfterLockAcquisition(t *testing.T) {
	t.Parallel()
	c := newPhaseMachineCluster()
	c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	c.Spec.Upgrade.PreUpgradeSnapshot = true
	core.ResetBlueGreenTransientState(c.Status.BlueGreen)
	blue := executionTestStatefulSet(c, c.Status.BlueGreen.BlueRevision, c.Spec.Replicas, "openbao:2.4.4")
	changed := false
	cli := fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).WithStatusSubresource(c).
		WithObjects(c, blue).WithInterceptorFuncs(interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, cl client.Client, resource string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if err := cl.SubResource(resource).Patch(ctx, obj, patch, opts...); err != nil {
				return err
			}
			if cluster, ok := obj.(*api.OpenBaoCluster); ok && cluster.Status.OperationLock != nil && !changed {
				changed = true
				*blue.Spec.Replicas = 5
				return cl.Update(ctx, blue)
			}
			return nil
		},
	}).Build()

	saved := reconcileGreenAttempt(t, cli, c)
	require.True(t, changed)
	require.Nil(t, saved.Status.OperationLock)
	require.Equal(t, api.PhaseIdle, saved.Status.BlueGreen.Phase)
	require.Empty(t, saved.Status.BlueGreen.OperationID)
	require.Empty(t, saved.Status.BlueGreen.PreUpgradeSnapshotJobName)
	require.Nil(t, saved.Status.BlueGreen.Commitment)
}

func TestSnapshotScaleDownReleasesAndDefersReservation(t *testing.T) {
	ctx := t.Context()
	c := newPhaseMachineCluster()
	c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	c.Spec.Upgrade.PreUpgradeSnapshot = true
	c.Spec.Replicas = 5
	core.ResetBlueGreenTransientState(c.Status.BlueGreen)
	blue := executionTestStatefulSet(c, c.Status.BlueGreen.BlueRevision, c.Spec.Replicas, "openbao:2.4.4")
	cli := fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).WithStatusSubresource(c, &batchv1.Job{}).WithObjects(c, blue).Build()
	reserved := reconcileGreenAttempt(t, cli, c)
	bg := reserved.Status.BlueGreen
	require.NotNil(t, reserved.Status.OperationLock)
	require.NotEmpty(t, bg.PreUpgradeSnapshotJobName)
	job := managedBlueGreenJob(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: bg.PreUpgradeSnapshotJobName, Namespace: c.Namespace}}, c)
	require.NoError(t, cli.Create(ctx, job))
	reserved.Spec.Replicas = 3
	reserved.Generation++
	require.NoError(t, cli.Update(ctx, reserved))
	running := reconcileGreenAttempt(t, cli, c)
	require.True(t, reserved.Status.OperationLock.SameReservation(running.Status.OperationLock))
	require.Equal(t, bg.OperationID, running.Status.BlueGreen.OperationID)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cli.Status().Update(ctx, job))
	var releasedVersion string
	for range 3 {
		waiting := reconcileGreenAttempt(t, cli, c)
		if releasedVersion != "" {
			require.Equal(t, releasedVersion, waiting.ResourceVersion, "waiting for Blue must not reacquire the upgrade lock")
		}
		releasedVersion = waiting.ResourceVersion
		require.Nil(t, waiting.Status.OperationLock, "Workload must be free to reduce Blue")
		require.Equal(t, api.PhaseIdle, waiting.Status.BlueGreen.Phase)
		require.Empty(t, waiting.Status.BlueGreen.OperationID)
		require.Nil(t, waiting.Status.BlueGreen.Commitment)
	}
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(blue), blue))
	*blue.Spec.Replicas = 3
	require.NoError(t, cli.Update(ctx, blue))
	fresh := reconcileGreenAttempt(t, cli, c)
	require.NotNil(t, fresh.Status.OperationLock)
	require.NotEmpty(t, fresh.Status.BlueGreen.OperationID)
	require.NotEqual(t, bg.OperationID, fresh.Status.BlueGreen.OperationID)
	require.NotEqual(t, bg.PreUpgradeSnapshotJobName, fresh.Status.BlueGreen.PreUpgradeSnapshotJobName)
}

func TestStaleSnapshotCannotReleaseUpgradeReservation(t *testing.T) {
	ctx := t.Context()
	c := newPhaseMachineCluster()
	c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	c.Spec.Upgrade.PreUpgradeSnapshot = true
	c.Spec.Replicas = 5
	core.ResetBlueGreenTransientState(c.Status.BlueGreen)
	blue := executionTestStatefulSet(c, c.Status.BlueGreen.BlueRevision, c.Spec.Replicas, "openbao:2.4.4")
	scheme := newBlueGreenTestScheme(t)
	initial := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(c).WithObjects(c, blue).Build()
	stale := reconcileGreenAttempt(t, initial, c)
	stale.Generation++
	stale.Spec.Replicas = 3
	for _, tc := range []struct {
		name    string
		change  func(*api.OpenBaoCluster)
		running bool
	}{
		{name: "request restored", change: func(live *api.OpenBaoCluster) { live.Spec.Replicas = 5; live.Generation++ }},
		{name: "new execution", change: func(live *api.OpenBaoCluster) { live.Status.BlueGreen.OperationID = boundAttempt }},
		{name: "different snapshot", change: func(live *api.OpenBaoCluster) { live.Status.BlueGreen.PreUpgradeSnapshotJobName = "new-snapshot" }},
		{name: "same holder new reservation", change: func(live *api.OpenBaoCluster) {
			later := metav1.NewTime(live.Status.OperationLock.AcquiredAt.Add(time.Minute))
			live.Status.OperationLock.AcquiredAt = &later
		}},
		{name: "snapshot started", running: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := stale.DeepCopy()
			builder := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(live)
			if tc.running {
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: live.Status.BlueGreen.PreUpgradeSnapshotJobName, Namespace: live.Namespace}}
				builder.WithObjects(managedBlueGreenJob(job, live))
			} else {
				tc.change(live)
			}
			cli := builder.WithObjects(live, blue).Build()
			m := &Manager{client: cli, reader: cli, scheme: scheme}
			old := stale.DeepCopy()
			_, err := m.blueForUpgrade(ctx, logr.Discard(), old)
			require.Error(t, err)
			require.Equal(t, stale.Status.BlueGreen, old.Status.BlueGreen)
			saved := &api.OpenBaoCluster{}
			require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(c), saved))
			require.Equal(t, live.Status.OperationLock, saved.Status.OperationLock)
			require.Equal(t, live.Status.BlueGreen, saved.Status.BlueGreen)
		})
	}
}

func TestChangedTargetRetiresSnapshotBeforeCheckingPreviousHook(t *testing.T) {
	ctx := t.Context()
	c := newPhaseMachineCluster()
	c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
	c.Spec.Upgrade.PreUpgradeSnapshot = true
	c.Spec.Upgrade.BlueGreen.Verification = &api.VerificationConfig{PrePromotionHook: &api.ValidationHookConfig{Image: "registry.example.org/test:1"}}
	core.ResetBlueGreenTransientState(c.Status.BlueGreen)
	blue := executionTestStatefulSet(c, c.Status.BlueGreen.BlueRevision, c.Spec.Replicas, "openbao:2.4.4")
	cli := fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).WithStatusSubresource(c, &batchv1.Job{}).WithObjects(c, blue).Build()
	reserved := reconcileGreenAttempt(t, cli, c)
	old := reserved.Status.BlueGreen
	job := managedBlueGreenJob(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: old.PreUpgradeSnapshotJobName, Namespace: c.Namespace}}, c)
	require.NoError(t, cli.Create(ctx, job))
	requestDifferentTarget(reserved)
	reserved.Spec.Upgrade.BlueGreen.Verification.PrePromotionHook.Image = "registry.example.org/test:2"
	reserved.Generation++
	require.NoError(t, cli.Update(ctx, reserved))
	running := reconcileGreenAttempt(t, cli, c)
	require.Equal(t, old.OperationID, running.Status.BlueGreen.OperationID)
	require.True(t, reserved.Status.OperationLock.SameReservation(running.Status.OperationLock))
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cli.Status().Update(ctx, job))
	withdrawn := reconcileGreenAttempt(t, cli, c)
	require.Nil(t, withdrawn.Status.OperationLock)
	require.Empty(t, withdrawn.Status.BlueGreen.OperationID)
	require.Nil(t, withdrawn.Status.BlueGreen.Commitment)
	replacement := reconcileGreenAttempt(t, cli, c)
	fresh := replacement.Status.BlueGreen
	require.NotNil(t, fresh.Commitment)
	require.NotEqual(t, old.OperationID, fresh.OperationID)
	require.NotEqual(t, old.PreUpgradeSnapshotJobName, fresh.PreUpgradeSnapshotJobName)
	require.Equal(t, mustValidationHookSpecHash(t, reserved.Spec.Upgrade.BlueGreen.Verification.PrePromotionHook), fresh.Commitment.HookSpecHash)
}

func TestExecutorRechecksAuthorityAfterServiceAccountWrite(t *testing.T) {
	for _, tc := range []struct {
		name         string
		withdrawLock bool
		wantError    string
	}{
		{name: "reservation withdrawn", withdrawLock: true, wantError: "reservation changed"},
		{name: "candidate no longer ready", wantError: "candidate changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c, cli, podKey := syncedAttempt(t)
			accepted := acceptOffer(t, c, cli)
			changed := false
			writer := interceptor.NewClient(cli, interceptor.Funcs{Create: func(ctx context.Context, live client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if err := live.Create(ctx, obj, opts...); err != nil {
					return err
				}
				if _, ok := obj.(*corev1.ServiceAccount); !ok {
					return nil
				}
				if tc.withdrawLock {
					now := &api.OpenBaoCluster{}
					require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(c), now))
					now.Status.OperationLock = nil
					require.NoError(t, live.Status().Update(ctx, now))
				} else {
					pod := &corev1.Pod{}
					require.NoError(t, live.Get(ctx, podKey, pod))
					pod.Status.Conditions = nil
					require.NoError(t, live.Status().Update(ctx, pod))
				}
				changed = true
				return nil
			}})
			m := &Manager{client: writer, reader: cli, scheme: cli.Scheme(), workloadRuntime: &workloadRuntimeStub{}}
			_, err := m.handlePhasePromoting(ctx, logr.Discard(), accepted)
			require.True(t, changed)
			require.ErrorContains(t, err, tc.wantError)
			require.True(t, apierrors.IsNotFound(cli.Get(ctx, promotionJobKey(c), &batchv1.Job{})))
		})
	}
}

func TestPublishedGreenSurvivesLaterProposalDuringRetirement(t *testing.T) {
	for name, edit := range map[string]func(*api.OpenBaoClusterSpec){
		"default probe": func(s *api.OpenBaoClusterSpec) {
			s.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 60}}
		},
		"larger probe budget": func(s *api.OpenBaoClusterSpec) {
			s.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 120}}
		},
		"pod metadata": func(s *api.OpenBaoClusterSpec) {
			s.PodMetadata = &api.PodMetadataConfig{Annotations: map[string]string{"example.org/change": "later"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			c, cli, _ := syncedAttempt(t)
			accepted := acceptOffer(t, c, cli)
			bg := accepted.Status.BlueGreen
			bg.Phase = api.PhaseCleanup
			bg.Commitment.BluePeersRemoved = true
			accepted.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: bg.GreenRevision})
			require.NoError(t, cli.Status().Update(ctx, accepted))
			edit(&accepted.Spec)
			accepted.Generation++
			require.NoError(t, cli.Update(ctx, accepted))
			retiring := reconcileGreenAttempt(t, cli, c)
			require.Equal(t, bg.Commitment, retiring.Status.BlueGreen.Commitment)
			blue := executionTestStatefulSet(c, bg.BlueRevision, bg.BlueReplicas, "openbao:2.4.4")
			require.True(t, apierrors.IsNotFound(cli.Get(ctx, client.ObjectKeyFromObject(blue), blue)))
			done := reconcileGreenAttempt(t, cli, c)
			require.Equal(t, api.PhaseIdle, done.Status.BlueGreen.Phase)
			require.Equal(t, bg.GreenRevision, done.Status.BlueGreen.BlueRevision)
			require.Nil(t, done.Status.OperationLock)
		})
	}
}

func TestRetirementRejectsChangedTemplateOnAcceptedGreenUID(t *testing.T) {
	ctx := t.Context()
	c, cli, _ := syncedAttempt(t)
	accepted := acceptOffer(t, c, cli)
	bg := accepted.Status.BlueGreen
	bg.Phase = api.PhaseCleanup
	bg.Commitment.BluePeersRemoved = true
	require.NoError(t, cli.Status().Update(ctx, accepted))
	m := &Manager{client: cli, reader: cli, scheme: cli.Scheme(), workloadRuntime: &workloadRuntimeStub{}, clusterOps: &clusterOpsStub{ok: true, podName: "green-0"}}
	set, found, err := m.getGreenStatefulSet(ctx, accepted, bg.GreenRevision)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, bg.Commitment.GreenUID, set.UID)
	fingerprint := bg.Commitment.GreenTemplateHash
	set.Spec.Template.Annotations["example.org/drift"] = "unapproved-edit"
	require.NoError(t, cli.Update(ctx, set))
	_, err = m.reconcilePhase(ctx, logr.Discard(), accepted)
	require.ErrorContains(t, err, "installed Green template changed")
	require.Equal(t, fingerprint, bg.Commitment.GreenTemplateHash)
	blue := executionTestStatefulSet(c, bg.BlueRevision, bg.BlueReplicas, "openbao:2.4.4")
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(blue), blue))
	require.Equal(t, bg.Commitment.BlueUID, blue.UID)
}

// A previous writer released the reservation and stopped before committing
// Idle. The first call on the upgraded operator must reach the workflow.
func TestCleanupCanResumeBeforeRecordingServingPool(t *testing.T) {
	ctx := t.Context()
	c, cli, _ := syncedAttempt(t)
	accepted := acceptOffer(t, c, cli)
	bg := accepted.Status.BlueGreen
	bg.Phase = api.PhaseCleanup
	bg.Commitment.BluePeersRemoved = true
	accepted.Status.OperationLock = nil
	require.Nil(t, accepted.Status.ServingVoters())
	require.NotEmpty(t, accepted.Status.CurrentVersion)
	require.NoError(t, cli.Status().Update(ctx, accepted))
	blue := executionTestStatefulSet(c, bg.BlueRevision, bg.BlueReplicas, "openbao:2.4.4")
	require.NoError(t, cli.Delete(ctx, blue))
	m := &Manager{client: cli, reader: cli, scheme: cli.Scheme(), adminOpsMutator: testBlueGreenAdminOpsMutator(cli),
		workloadRuntime: &workloadRuntimeStub{}, clusterOps: &clusterOpsStub{ok: true, podName: "example-blue-0"}}
	run := upgrade.Runner{Strategy: upgrade.NewStrategyTransitionManager(cli), BlueGreen: m.Reconcile, Mutate: m.adminOpsMutator}
	for range 3 {
		fresh := &api.OpenBaoCluster{}
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(c), fresh))
		_, err := run.Reconcile(ctx, logr.Discard(), fresh)
		require.NoError(t, err)
		if fresh.Status.BlueGreen.Phase == api.PhaseIdle && fresh.Status.ServingVoters() != nil {
			require.Equal(t, bg.GreenRevision, fresh.Status.ServingVoters().Revision)
			require.Nil(t, fresh.Status.OperationLock)
			return
		}
	}
	t.Fatal("cleanup failed to record the promoted pool")
}
