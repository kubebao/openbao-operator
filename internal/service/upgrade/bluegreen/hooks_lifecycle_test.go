package bluegreen

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func testBlueGreenAdminOpsMutator(c client.Client) adminops.StatusMutator {
	return adminopsstatus.NewMutator(c, c)
}

func newValidationHookLifecycleTest(t *testing.T) (*openbaov1alpha1.OpenBaoCluster, *openbaov1alpha1.ValidationHookConfig, client.Client, *Manager) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := openbaov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := batchv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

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
		Build()
	manager := (&Manager{client: k8sClient, reader: k8sClient, scheme: scheme}).
		WithAdminOpsStatusMutator(testBlueGreenAdminOpsMutator(k8sClient))
	return cluster, hook, k8sClient, manager
}

func prepareAndCreateValidationHook(t *testing.T, cluster *openbaov1alpha1.OpenBaoCluster, hook *openbaov1alpha1.ValidationHookConfig, manager *Manager) *batchv1.Job {
	t.Helper()

	result, receiptAdvanced, err := manager.reconcilePrePromotionHookJob(context.Background(), logr.Discard(), cluster, hook)
	if err != nil {
		t.Fatalf("prepare hook: %v", err)
	}
	if result != nil || !receiptAdvanced {
		t.Fatalf("prepare hook result = %+v, receiptAdvanced = %v", result, receiptAdvanced)
	}
	if cluster.Status.BlueGreen.ValidationHook == nil || cluster.Status.BlueGreen.ValidationHook.Stage != openbaov1alpha1.BlueGreenValidationHookStagePrepared {
		t.Fatalf("prepared receipt = %+v", cluster.Status.BlueGreen.ValidationHook)
	}

	result, receiptAdvanced, err = manager.reconcilePrePromotionHookJob(context.Background(), logr.Discard(), cluster, hook)
	if err != nil {
		t.Fatalf("create hook: %v", err)
	}
	if result == nil || !result.Running || !receiptAdvanced {
		t.Fatalf("create hook result = %+v, receiptAdvanced = %v", result, receiptAdvanced)
	}
	if cluster.Status.BlueGreen.ValidationHook.Stage != openbaov1alpha1.BlueGreenValidationHookStageCreated {
		t.Fatalf("created receipt = %+v", cluster.Status.BlueGreen.ValidationHook)
	}

	job := &batchv1.Job{}
	if err := manager.client.Get(context.Background(), client.ObjectKey{
		Namespace: cluster.Namespace,
		Name:      cluster.Status.BlueGreen.ValidationHook.JobName,
	}, job); err != nil {
		t.Fatalf("get validation hook Job: %v", err)
	}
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
	_, advanced, err := manager.reconcilePrePromotionHookJob(t.Context(), logr.Discard(), cluster, hook)
	require.NoError(t, err)
	require.True(t, advanced)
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
	_, advanced, err := manager.reconcilePrePromotionHookJob(t.Context(), logr.Discard(), cluster, hook)
	require.NoError(t, err)
	require.True(t, advanced)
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
	_, advanced, err = manager.reconcilePrePromotionHookJob(t.Context(), logr.Discard(), cluster, hook)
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
		handled, _, err := manager.reconcileValidationHookOutsideSyncing(t.Context(), logr.Discard(), next)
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
	_, _, err := manager.reconcilePrePromotionHookJob(t.Context(), logr.Discard(), cluster, hook)
	require.NoError(t, err)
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
	_, _, err = manager.reconcilePrePromotionHookJob(t.Context(), logr.Discard(), cluster, hook)
	require.ErrorContains(t, err, "commitment changed")
	manager.adminOpsMutator = persist

	for _, message := range []string{"is missing", "will not be recreated"} {
		next := &openbaov1alpha1.OpenBaoCluster{}
		require.NoError(t, live.Get(t.Context(), client.ObjectKeyFromObject(cluster), next))
		handled, _, err := manager.reconcileValidationHookOutsideSyncing(t.Context(), logr.Discard(), next)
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
	firstHash, err := validationHookSpecHash(hookWithDefaults)
	if err != nil {
		t.Fatal(err)
	}
	secondHash, err := validationHookSpecHash(hookWithExplicitDefaults)
	if err != nil {
		t.Fatal(err)
	}
	if firstHash != secondHash {
		t.Fatalf("normalized hashes differ: %q != %q", firstHash, secondHash)
	}

	base := validationHookJobName("cluster", "operation-1", "green-1", firstHash)
	if base != validationHookJobName("cluster", "operation-1", "green-1", firstHash) {
		t.Fatal("validation hook name is not stable")
	}
	if base == validationHookJobName("cluster", "operation-2", "green-1", firstHash) {
		t.Fatal("validation hook name does not include the operation ID")
	}
	if base == validationHookJobName("cluster", "operation-1", "green-2", firstHash) {
		t.Fatal("validation hook name does not include the Green revision")
	}
	changedHash, err := validationHookSpecHash(&openbaov1alpha1.ValidationHookConfig{Image: "example.com/hook:v2"})
	if err != nil {
		t.Fatal(err)
	}
	if base == validationHookJobName("cluster", "operation-1", "green-1", changedHash) {
		t.Fatal("validation hook name does not include the normalized hook specification")
	}
}

func TestValidationHookMissingAfterCreationBecomesUnknownWithoutReplay(t *testing.T) {
	t.Parallel()

	cluster, hook, k8sClient, manager := newValidationHookLifecycleTest(t)
	job := prepareAndCreateValidationHook(t, cluster, hook, manager)
	if err := k8sClient.Delete(context.Background(), job); err != nil {
		t.Fatal(err)
	}

	_, _, err := manager.reconcilePrePromotionHookJob(context.Background(), logr.Discard(), cluster, hook)
	if err == nil || !strings.Contains(err.Error(), "is Unknown") {
		t.Fatalf("missing Job error = %v, want Unknown", err)
	}
	if cluster.Status.BlueGreen.ValidationHook.Stage != openbaov1alpha1.BlueGreenValidationHookStageUnknown {
		t.Fatalf("stage = %q, want Unknown", cluster.Status.BlueGreen.ValidationHook.Stage)
	}

	_, _, err = manager.reconcilePrePromotionHookJob(context.Background(), logr.Discard(), cluster, hook)
	if err == nil || !strings.Contains(err.Error(), "will not be recreated") {
		t.Fatalf("Unknown receipt error = %v", err)
	}
	jobs := &batchv1.JobList{}
	if err := k8sClient.List(context.Background(), jobs, client.InNamespace(cluster.Namespace)); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) != 0 {
		t.Fatalf("Jobs recreated after Unknown receipt: %+v", jobs.Items)
	}
}

func TestValidationHookMissingAfterCommitmentBecomesUnknown(t *testing.T) {
	t.Parallel()

	cluster, hook, k8sClient, manager := newValidationHookLifecycleTest(t)
	_, receiptAdvanced, err := manager.reconcilePrePromotionHookJob(context.Background(), logr.Discard(), cluster, hook)
	if err != nil || !receiptAdvanced {
		t.Fatalf("prepare hook: receiptAdvanced = %v, error = %v", receiptAdvanced, err)
	}
	cluster.Status.BlueGreen.ValidationHook.Stage = openbaov1alpha1.BlueGreenValidationHookStageCommitted
	now := metav1.Now()
	cluster.Status.BlueGreen.ValidationHook.CommittedAt = &now
	if err := k8sClient.Status().Update(t.Context(), cluster); err != nil {
		t.Fatal(err)
	}

	_, _, err = manager.reconcilePrePromotionHookJob(context.Background(), logr.Discard(), cluster, hook)
	if err == nil || !strings.Contains(err.Error(), "is Unknown") {
		t.Fatalf("committed missing Job error = %v, want Unknown", err)
	}
	if cluster.Status.BlueGreen.ValidationHook.Stage != openbaov1alpha1.BlueGreenValidationHookStageUnknown {
		t.Fatalf("stage = %q, want Unknown", cluster.Status.BlueGreen.ValidationHook.Stage)
	}
	jobs := &batchv1.JobList{}
	if err := k8sClient.List(context.Background(), jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) != 0 {
		t.Fatalf("unexpected Jobs after committed receipt recovery: %+v", jobs.Items)
	}
}

func TestValidationHookRetainedUntilTerminalReceiptAndPhaseAdvance(t *testing.T) {
	t.Parallel()

	cluster, hook, k8sClient, manager := newValidationHookLifecycleTest(t)
	job := prepareAndCreateValidationHook(t, cluster, hook, manager)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	job.Status.Succeeded = 1
	if err := k8sClient.Status().Update(context.Background(), job); err != nil {
		t.Fatal(err)
	}

	result, receiptAdvanced, err := manager.reconcilePrePromotionHookJob(context.Background(), logr.Discard(), cluster, hook)
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || !result.Succeeded || !receiptAdvanced {
		t.Fatalf("terminal observation result = %+v, receiptAdvanced = %v", result, receiptAdvanced)
	}
	if cluster.Status.BlueGreen.ValidationHook.Stage != openbaov1alpha1.BlueGreenValidationHookStageTerminalObserved {
		t.Fatalf("terminal receipt = %+v", cluster.Status.BlueGreen.ValidationHook)
	}
	if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(job), &batchv1.Job{}); err != nil {
		t.Fatalf("terminal Job was removed before phase advancement: %v", err)
	}

	cluster.Status.BlueGreen.Phase = openbaov1alpha1.PhasePromoting
	if err := k8sClient.Status().Update(t.Context(), cluster); err != nil {
		t.Fatal(err)
	}
	handled, resultAfter, err := manager.reconcileValidationHookOutsideSyncing(context.Background(), logr.Discard(), cluster)
	if err != nil {
		t.Fatal(err)
	}
	if !handled || resultAfter.RequeueAfter <= 0 {
		t.Fatalf("cleanup handled = %v, result = %+v", handled, resultAfter)
	}
	if cluster.Status.BlueGreen.ValidationHook != nil {
		t.Fatalf("validation hook receipt not cleared: %+v", cluster.Status.BlueGreen.ValidationHook)
	}
	if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(job), &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Fatalf("terminal Job still exists after durable phase advancement: %v", err)
	}
}
