package bluegreen

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func testBlueGreenAdminOpsMutator(c client.Client) adminops.StatusMutator {
	return adminopsstatus.NewMutator(c, c)
}

func newValidationHookLifecycleTest(t *testing.T) (*openbaov1alpha1.OpenBaoCluster, *openbaov1alpha1.ValidationHookConfig, client.WithWatch, *Manager) {
	t.Helper()
	scheme := newBlueGreenTestScheme(t)

	hook := &openbaov1alpha1.ValidationHookConfig{
		Image:   "registry.example.com/validation-hook:v1",
		Command: []string{"/bin/validate"},
		Args:    []string{"--green"},
	}
	cluster := &openbaov1alpha1.OpenBaoCluster{
		TypeMeta: metav1.TypeMeta{
			APIVersion: openbaov1alpha1.GroupVersion.String(),
			Kind:       "OpenBaoCluster",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
			UID:       types.UID("cluster-uid"),
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Upgrade: &openbaov1alpha1.UpgradeConfig{
				BlueGreen: &openbaov1alpha1.BlueGreenConfig{
					Verification: &openbaov1alpha1.VerificationConfig{PrePromotionHook: hook},
				},
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			BlueGreen: &openbaov1alpha1.BlueGreenStatus{
				Phase:         openbaov1alpha1.PhaseSyncing,
				OperationID:   "operation-1",
				GreenRevision: "green-revision",
			},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}, &batchv1.Job{}).
		WithObjects(cluster.DeepCopy()).
		WithInterceptorFuncs(interceptor.Funcs{Create: createWithJobUID}).
		Build()
	manager := (&Manager{client: k8sClient, reader: k8sClient, scheme: scheme}).
		WithAdminOpsStatusMutator(testBlueGreenAdminOpsMutator(k8sClient))
	return cluster, hook, k8sClient, manager
}

func prepareValidationHook(t *testing.T, cluster *openbaov1alpha1.OpenBaoCluster, hook *openbaov1alpha1.ValidationHookConfig, manager *Manager) {
	t.Helper()
	result, advanced, err := manager.reconcilePrePromotionHookJob(t.Context(), logr.Discard(), cluster, hook)
	require.NoError(t, err)
	require.Nil(t, result)
	require.True(t, advanced)
	require.NotNil(t, cluster.Status.BlueGreen.ValidationHook)
	require.Equal(t, openbaov1alpha1.BlueGreenValidationHookStagePrepared, cluster.Status.BlueGreen.ValidationHook.Stage)
}

func prepareAndCreateValidationHook(t *testing.T, cluster *openbaov1alpha1.OpenBaoCluster, hook *openbaov1alpha1.ValidationHookConfig, manager *Manager) *batchv1.Job {
	t.Helper()
	prepareValidationHook(t, cluster, hook, manager)
	result, advanced, err := manager.reconcilePrePromotionHookJob(t.Context(), logr.Discard(), cluster, hook)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Running)
	require.True(t, advanced)
	receipt := cluster.Status.BlueGreen.ValidationHook
	require.Equal(t, openbaov1alpha1.BlueGreenValidationHookStageCreated, receipt.Stage)
	job := &batchv1.Job{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: receipt.JobName}
	require.NoError(t, manager.client.Get(t.Context(), key, job))
	require.NotEmpty(t, receipt.JobUID)
	require.Equal(t, job.UID, receipt.JobUID)
	return job
}

func TestValidationHookReplacesPromotionHoldInSameWrite(t *testing.T) {
	cluster, hook, live, manager := newValidationHookLifecycleTest(t)
	key := client.ObjectKeyFromObject(cluster)
	require.NoError(t, live.Get(t.Context(), key, cluster))
	cluster.Status.CurrentVersion = "2.4.0"
	cluster.Status.BlueGreen.GreenVersion = "2.5.0"
	cluster.Status.BlueGreen.ManualPromotionRequired = true
	cluster.Status.Operations = &openbaov1alpha1.ClusterOperationsStatus{Upgrade: &openbaov1alpha1.UpgradeReport{
		Active: &openbaov1alpha1.ActiveUpgrade{UpgradeExecution: openbaov1alpha1.UpgradeExecution{
			ExecutionID: "operation-1", Strategy: openbaov1alpha1.UpdateStrategyBlueGreen, FromVersion: "2.4.0", TargetVersion: "2.5.0",
		}, Stage: openbaov1alpha1.UpgradeStageAwaitingPromotion},
	}}
	require.NoError(t, live.Status().Update(t.Context(), cluster))
	original := cluster.DeepCopy()
	prepareValidationHook(t, cluster, hook, manager)
	// Interrupt the pass before the runner can publish any other change.
	stored := &openbaov1alpha1.OpenBaoCluster{}
	require.NoError(t, live.Get(t.Context(), key, stored))
	require.Equal(t, openbaov1alpha1.BlueGreenValidationHookStagePrepared, stored.Status.BlueGreen.ValidationHook.Stage)
	require.Equal(t, openbaov1alpha1.UpgradeStageSyncing, stored.Status.Operations.Upgrade.Active.Stage)
	require.NoError(t, upgrade.CommitTransition(t.Context(), manager.adminOpsMutator, original, cluster, upgrade.ReconcileResult{BlueGreen: &upgrade.BlueGreenObservation{}}))
	require.Equal(t, stored.Status, cluster.Status, "the outer decision must retain the saved receipt and report")
}

func TestValidationHookRejectsStaleCheckpoint(t *testing.T) {
	for name, change := range map[string]func(*openbaov1alpha1.OpenBaoCluster){
		"attempt":  func(c *openbaov1alpha1.OpenBaoCluster) { c.Status.BlueGreen.OperationID = "superseding-operation" },
		"revision": func(c *openbaov1alpha1.OpenBaoCluster) { c.Status.BlueGreen.GreenRevision = "updated-revision" },
		"phase":    func(c *openbaov1alpha1.OpenBaoCluster) { c.Status.BlueGreen.Phase = openbaov1alpha1.PhasePromoting },
		"receipt": func(c *openbaov1alpha1.OpenBaoCluster) {
			c.Status.BlueGreen.ValidationHook = &openbaov1alpha1.BlueGreenValidationHookStatus{Stage: openbaov1alpha1.BlueGreenValidationHookStageCommitted}
		},
	} {
		t.Run(name, func(t *testing.T) {
			cluster, hook, live, manager := newValidationHookLifecycleTest(t)
			key := client.ObjectKeyFromObject(cluster)
			stored := cluster.DeepCopy()
			require.NoError(t, live.Get(t.Context(), key, stored))
			change(stored)
			require.NoError(t, live.Status().Update(t.Context(), stored))
			_, _, err := manager.reconcilePrePromotionHookJob(t.Context(), logr.Discard(), cluster, hook)
			require.ErrorContains(t, err, "checkpoint changed")
			require.Nil(t, cluster.Status.BlueGreen.ValidationHook)
			got := &openbaov1alpha1.OpenBaoCluster{}
			require.NoError(t, live.Get(t.Context(), key, got))
			require.Equal(t, stored.Status.BlueGreen, got.Status.BlueGreen)
			require.Equal(t, stored.ResourceVersion, got.ResourceVersion)
		})
	}
}

func TestValidationHookChecksGenerationAndCommitBeforeCreatingJob(t *testing.T) {
	cluster, hook, live, manager := newValidationHookLifecycleTest(t)
	stale := cluster.DeepCopy()
	stale.Generation++
	_, _, err := manager.reconcilePrePromotionHookJob(t.Context(), logr.Discard(), stale, hook)
	require.ErrorContains(t, err, "checkpoint changed")
	prepareValidationHook(t, cluster, hook, manager)
	persist := manager.adminOpsMutator
	manager.adminOpsMutator = func(ctx context.Context, c *openbaov1alpha1.OpenBaoCluster, change func(*openbaov1alpha1.OpenBaoCluster) error, policy adminops.OwnershipPolicy) error {
		if err := persist(ctx, c, change, policy); err != nil {
			return err
		}
		if c.Status.BlueGreen.Phase != openbaov1alpha1.PhaseSyncing {
			return nil
		}
		// A second writer starts rollback after the commitment and before
		// this pass observes the stored decision.
		updated := c.DeepCopy()
		updated.Generation++
		updated.Spec.Paused = true
		if err := live.Update(ctx, updated); err != nil {
			return err
		}
		updated.Status.BlueGreen.Phase = openbaov1alpha1.PhaseRollbackCleanup
		if err := live.Status().Update(ctx, updated); err != nil {
			return err
		}
		c.ResourceVersion = updated.ResourceVersion
		c.Status = updated.Status
		return nil
	}
	_, advanced, err := manager.reconcilePrePromotionHookJob(t.Context(), logr.Discard(), cluster, hook)
	require.NoError(t, err)
	require.True(t, advanced)
	manager.adminOpsMutator = persist
	for range 2 {
		next := &openbaov1alpha1.OpenBaoCluster{}
		require.NoError(t, live.Get(t.Context(), client.ObjectKeyFromObject(cluster), next))
		require.Equal(t, openbaov1alpha1.PhaseRollbackCleanup, next.Status.BlueGreen.Phase)
		require.Equal(t, "operation-1", next.Status.BlueGreen.OperationID)
		require.True(t, next.Spec.Paused)
		require.Equal(t, stale.Generation, next.Generation)
		handled, _, err := manager.settleValidationHook(t.Context(), logr.Discard(), next)
		require.NoError(t, err)
		require.False(t, handled, "a skipped Job must not block rollback")
		require.Nil(t, next.Status.BlueGreen.ValidationHook)
	}
	var jobs batchv1.JobList
	require.NoError(t, live.List(t.Context(), &jobs))
	require.Empty(t, jobs.Items)
}

func TestValidationHookPreservesAnAmbiguousCommitmentDuringRollback(t *testing.T) {
	cluster, hook, live, manager := newValidationHookLifecycleTest(t)
	prepareValidationHook(t, cluster, hook, manager)
	persist := manager.adminOpsMutator
	manager.adminOpsMutator = func(ctx context.Context, c *openbaov1alpha1.OpenBaoCluster, change func(*openbaov1alpha1.OpenBaoCluster) error, policy adminops.OwnershipPolicy) error {
		if err := persist(ctx, c, change, policy); err != nil {
			return err
		}
		c.Status.BlueGreen.Phase = openbaov1alpha1.PhaseRollingBack
		// The receipt belongs to a different write with the same Job name.
		other := metav1.Unix(1, 0)
		c.Status.BlueGreen.ValidationHook.CommittedAt = &other
		return live.Status().Update(ctx, c)
	}
	_, _, err := manager.reconcilePrePromotionHookJob(t.Context(), logr.Discard(), cluster, hook)
	require.ErrorContains(t, err, "commitment changed")
	manager.adminOpsMutator = persist

	for _, message := range []string{"is missing", "will not be recreated"} {
		next := &openbaov1alpha1.OpenBaoCluster{}
		require.NoError(t, live.Get(t.Context(), client.ObjectKeyFromObject(cluster), next))
		handled, _, err := manager.settleValidationHook(t.Context(), logr.Discard(), next)
		require.True(t, handled)
		require.ErrorContains(t, err, message)
		require.Equal(t, openbaov1alpha1.BlueGreenValidationHookStageUnknown, next.Status.BlueGreen.ValidationHook.Stage)
	}
	var jobs batchv1.JobList
	require.NoError(t, live.List(t.Context(), &jobs))
	require.Empty(t, jobs.Items)
}

func TestValidationHookIdentityIncludesAttemptRevisionAndNormalizedSpec(t *testing.T) {
	t.Parallel()

	hookWithDefaults := &openbaov1alpha1.ValidationHookConfig{Image: "example.com/hook:v1"}
	timeout := defaultValidationHookTimeoutSeconds
	hookWithExplicitDefaults := &openbaov1alpha1.ValidationHookConfig{
		Image:          "example.com/hook:v1",
		Command:        []string{},
		Args:           []string{},
		TimeoutSeconds: &timeout,
	}
	firstHash := mustValidationHookSpecHash(t, hookWithDefaults)
	require.Equal(t, firstHash, mustValidationHookSpecHash(t, hookWithExplicitDefaults))
	changedHash := mustValidationHookSpecHash(t, &openbaov1alpha1.ValidationHookConfig{Image: "example.com/hook:v2"})
	base := validationHookJobName("cluster", "operation-1", "green-1", firstHash)
	require.Equal(t, base, validationHookJobName("cluster", "operation-1", "green-1", firstHash))
	require.NotEqual(t, base, validationHookJobName("cluster", "operation-2", "green-1", firstHash))
	require.NotEqual(t, base, validationHookJobName("cluster", "operation-1", "green-2", firstHash))
	require.NotEqual(t, base, validationHookJobName("cluster", "operation-1", "green-1", changedHash))
}

func TestValidationHookLegacyAttemptCanReplaceOnlyPreparedHook(t *testing.T) {
	cluster, hook, live, manager := newValidationHookLifecycleTest(t)
	ctx := t.Context()
	prepareValidationHook(t, cluster, hook, manager)
	first := cluster.Status.BlueGreen.ValidationHook.JobName
	changed := hook.DeepCopy()
	changed.Args = []string{"--other-check"}
	cluster.Spec.Upgrade.BlueGreen.Verification.PrePromotionHook = changed
	cluster.Generation++
	require.NoError(t, live.Update(ctx, cluster))
	job := prepareAndCreateValidationHook(t, cluster, changed, manager)
	require.NotEqual(t, first, job.Name)
	created := cluster.Status.BlueGreen.ValidationHook.DeepCopy()
	require.Equal(t, mustValidationHookSpecHash(t, changed), created.SpecHash)

	cluster.Spec.Upgrade.BlueGreen.Verification.PrePromotionHook = hook
	cluster.Generation++
	require.NoError(t, live.Update(ctx, cluster))
	result, advanced, err := manager.reconcilePrePromotionHookJob(ctx, logr.Discard(), cluster, hook)
	require.ErrorContains(t, err, "specification changed after execution")
	require.False(t, advanced)
	require.Nil(t, result)
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Equal(t, created, cluster.Status.BlueGreen.ValidationHook)
	var jobs batchv1.JobList
	require.NoError(t, live.List(ctx, &jobs))
	require.Len(t, jobs.Items, 1)
	require.Equal(t, created.JobUID, jobs.Items[0].UID)
}

func requireMissingValidationHookUnknown(t *testing.T, cluster *openbaov1alpha1.OpenBaoCluster, hook *openbaov1alpha1.ValidationHookConfig, manager *Manager) {
	t.Helper()
	for _, message := range []string{"is Unknown", "will not be recreated"} {
		result, advanced, err := manager.reconcilePrePromotionHookJob(t.Context(), logr.Discard(), cluster, hook)
		require.ErrorContains(t, err, message)
		require.Nil(t, result)
		require.False(t, advanced)
		require.Equal(t, openbaov1alpha1.BlueGreenValidationHookStageUnknown, cluster.Status.BlueGreen.ValidationHook.Stage)
	}
	var jobs batchv1.JobList
	require.NoError(t, manager.client.List(t.Context(), &jobs))
	require.Empty(t, jobs.Items)
}

func TestValidationHookMissingAfterCreationBecomesUnknownWithoutReplay(t *testing.T) {
	t.Parallel()
	cluster, hook, live, manager := newValidationHookLifecycleTest(t)
	job := prepareAndCreateValidationHook(t, cluster, hook, manager)
	require.NoError(t, live.Delete(t.Context(), job))
	requireMissingValidationHookUnknown(t, cluster, hook, manager)
}

func TestValidationHookMissingAfterCommitmentBecomesUnknown(t *testing.T) {
	t.Parallel()
	cluster, hook, live, manager := newValidationHookLifecycleTest(t)
	prepareValidationHook(t, cluster, hook, manager)
	cluster.Status.BlueGreen.ValidationHook.Stage = openbaov1alpha1.BlueGreenValidationHookStageCommitted
	now := metav1.Now()
	cluster.Status.BlueGreen.ValidationHook.CommittedAt = &now
	require.NoError(t, live.Status().Update(t.Context(), cluster))
	requireMissingValidationHookUnknown(t, cluster, hook, manager)
}

func TestValidationHookLostCreateReply(t *testing.T) {
	for _, tc := range []struct {
		name    string
		missing bool
		change  func(*batchv1.Job)
		wantErr string
	}{
		{name: "Job already complete"},
		{name: "Job missing", missing: true, wantErr: "is Unknown"},
		{name: "different owner", change: func(job *batchv1.Job) {
			job.OwnerReferences[0].UID = "other-cluster"
		}, wantErr: "requires managed controller owner"},
		{name: "different hook", change: func(job *batchv1.Job) {
			job.Annotations[AnnotationValidationHookSpecHash] = "other-hook"
		}, wantErr: "identity annotations"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster, hook, live, manager := newValidationHookLifecycleTest(t)
			ctx := t.Context()
			lost := errors.New("lost create reply")
			creates := 0
			manager.client = interceptor.NewClient(live, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					creates++
					if tc.missing {
						return lost
					}
					job := obj.(*batchv1.Job).DeepCopy()
					if tc.change != nil {
						tc.change(job)
					}
					job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
					require.NoError(t, c.Create(ctx, job, opts...))
					return lost
				},
			})
			prepareValidationHook(t, cluster, hook, manager)
			result, advanced, err := manager.reconcilePrePromotionHookJob(ctx, logr.Discard(), cluster, hook)
			stored := &openbaov1alpha1.OpenBaoCluster{}
			require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), stored))
			receipt := stored.Status.BlueGreen.ValidationHook.DeepCopy()
			require.NotNil(t, receipt)
			handled, _, settleErr := manager.settleValidationHook(ctx, logr.Discard(), stored)
			require.True(t, handled)
			require.Equal(t, 1, creates)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.ErrorContains(t, err, lost.Error())
				require.False(t, advanced)
				require.Nil(t, result)
				require.ErrorContains(t, settleErr, tc.wantErr)
				require.Equal(t, receipt, stored.Status.BlueGreen.ValidationHook)
				if tc.missing {
					require.ErrorIs(t, err, lost)
					require.Equal(t, openbaov1alpha1.BlueGreenValidationHookStageUnknown, receipt.Stage)
					return
				}
				require.Equal(t, openbaov1alpha1.BlueGreenValidationHookStageCommitted, receipt.Stage)
				return
			}
			require.NoError(t, err)
			require.True(t, advanced)
			require.NotNil(t, result)
			require.True(t, result.Succeeded)
			require.Equal(t, openbaov1alpha1.BlueGreenValidationHookStageCreated, receipt.Stage)
			require.NotEmpty(t, receipt.JobUID)
			require.Empty(t, receipt.TerminalResult)
			require.NoError(t, settleErr)
			require.Equal(t, openbaov1alpha1.BlueGreenValidationHookResultSucceeded, stored.Status.BlueGreen.ValidationHook.TerminalResult)
		})
	}
}

func TestValidationHookRollbackObservesCommittedJobWithoutHookInputs(t *testing.T) {
	cluster, hook, live, manager := newValidationHookLifecycleTest(t)
	ctx := t.Context()
	readErr := errors.New("Job lookup failed")
	manager.client = interceptor.NewClient(live, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			require.NoError(t, c.Create(ctx, obj, opts...))
			return errors.New("lost create reply")
		},
	})
	manager.reader = interceptor.NewClient(live, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return readErr
		},
	})
	prepareValidationHook(t, cluster, hook, manager)
	_, _, err := manager.reconcilePrePromotionHookJob(ctx, logr.Discard(), cluster, hook)
	require.ErrorIs(t, err, readErr)
	require.Equal(t, openbaov1alpha1.BlueGreenValidationHookStageCommitted, cluster.Status.BlueGreen.ValidationHook.Stage)

	manager.reader = live
	cluster.Spec.Upgrade = nil
	require.NoError(t, live.Update(ctx, cluster))
	cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhaseRollingBack
	require.NoError(t, live.Status().Update(ctx, cluster))
	job := &batchv1.Job{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Status.BlueGreen.ValidationHook.JobName}
	require.NoError(t, live.Get(ctx, key, job))
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	require.NoError(t, live.Status().Update(ctx, job))
	for _, stage := range []openbaov1alpha1.BlueGreenValidationHookStage{
		openbaov1alpha1.BlueGreenValidationHookStageCreated, openbaov1alpha1.BlueGreenValidationHookStageTerminalObserved,
	} {
		handled, result, err := manager.settleValidationHook(ctx, logr.Discard(), cluster)
		require.NoError(t, err)
		require.True(t, handled)
		require.Equal(t, requeueShort(), result)
		require.Equal(t, stage, cluster.Status.BlueGreen.ValidationHook.Stage)
		require.Equal(t, job.UID, cluster.Status.BlueGreen.ValidationHook.JobUID)
	}
	require.Equal(t, openbaov1alpha1.BlueGreenValidationHookResultFailed, cluster.Status.BlueGreen.ValidationHook.TerminalResult)
	require.NoError(t, live.Delete(ctx, job))
	job.ResourceVersion = ""
	job.UID = "replacement"
	require.NoError(t, live.Create(ctx, job))
	handled, _, err := manager.settleValidationHook(ctx, logr.Discard(), cluster)
	require.True(t, handled)
	require.ErrorContains(t, err, "does not match receipt UID")
	require.NotNil(t, cluster.Status.BlueGreen.ValidationHook)
	require.NoError(t, live.Get(ctx, key, job))

	// Once the other Job is gone, a terminal receipt can be retired.
	require.NoError(t, live.Delete(ctx, job))
	handled, _, err = manager.settleValidationHook(ctx, logr.Discard(), cluster)
	require.NoError(t, err)
	require.True(t, handled)
	require.Nil(t, cluster.Status.BlueGreen.ValidationHook)
}

func TestValidationHookRetainedUntilTerminalReceiptAndPhaseAdvance(t *testing.T) {
	t.Parallel()
	cluster, hook, live, manager := newValidationHookLifecycleTest(t)
	ctx := t.Context()
	job := prepareAndCreateValidationHook(t, cluster, hook, manager)
	version := cluster.ResourceVersion
	result, advanced, err := manager.reconcilePrePromotionHookJob(ctx, logr.Discard(), cluster, hook)
	require.NoError(t, err)
	require.False(t, advanced)
	require.NotNil(t, result)
	require.True(t, result.Running)
	require.Equal(t, version, cluster.ResourceVersion)

	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	job.Status.Succeeded = 1
	require.NoError(t, live.Status().Update(ctx, job))
	result, advanced, err = manager.reconcilePrePromotionHookJob(ctx, logr.Discard(), cluster, hook)
	require.NoError(t, err)
	require.True(t, advanced)
	require.NotNil(t, result)
	require.True(t, result.Succeeded)
	require.Equal(t, openbaov1alpha1.BlueGreenValidationHookStageTerminalObserved, cluster.Status.BlueGreen.ValidationHook.Stage)
	handled, _, err := manager.settleValidationHook(ctx, logr.Discard(), cluster)
	require.NoError(t, err)
	require.False(t, handled)
	key := client.ObjectKeyFromObject(job)
	require.NoError(t, live.Get(ctx, key, &batchv1.Job{}))

	cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhasePromoting
	require.NoError(t, live.Status().Update(ctx, cluster))
	handled, after, err := manager.settleValidationHook(ctx, logr.Discard(), cluster)
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, requeueShort(), after)
	require.Nil(t, cluster.Status.BlueGreen.ValidationHook)
	require.True(t, apierrors.IsNotFound(live.Get(ctx, key, &batchv1.Job{})))
}
