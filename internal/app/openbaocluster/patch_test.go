package openbaocluster

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func TestHealthRetryRejectsReplacedVoters(t *testing.T) {
	t.Parallel()
	c := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "test", UID: "cluster", Generation: 3, ResourceVersion: "1"}}
	c.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{BlueRevision: "blue", GreenRevision: "green", Phase: openbaov1alpha1.PhaseDeployingGreen}
	live := c.DeepCopy()
	live.ResourceVersion = "2"
	_, err := statusForRetry(c, live, c.Status, constants.FieldOwnerStatus)
	require.NoError(t, err)
	live.Status.BlueGreen.Phase = openbaov1alpha1.PhaseCleanup
	_, err = statusForRetry(c, live, c.Status, constants.FieldOwnerStatus)
	require.ErrorContains(t, err, "active pool")
	live.Status.BlueGreen = c.Status.BlueGreen
	live.Status.Initialized = true
	_, err = statusForRetry(c, live, c.Status, constants.FieldOwnerStatus)
	require.ErrorContains(t, err, "initialization")
	live = c.DeepCopy()
	live.Status.BlueGreen.OperationID = "next"
	desired := openbaov1alpha1.OpenBaoClusterStatus{Voters: &openbaov1alpha1.VoterStatus{}}
	_, err = statusForRetry(c, live, desired, constants.FieldOwnerStatus)
	require.ErrorContains(t, err, "operation changed")
	live = c.DeepCopy()
	live.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{ExecutionID: "retry"}
	_, err = statusForRetry(c, live, desired, constants.FieldOwnerStatus)
	require.ErrorContains(t, err, "operation changed")
	live = c.DeepCopy()
	live.DeletionTimestamp = &metav1.Time{}
	_, err = statusForRetry(c, live, desired, constants.FieldOwnerStatus)
	require.ErrorContains(t, err, "deletion")
	live = c.DeepCopy()
	live.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
	_, err = statusForRetry(c, live, desired, constants.FieldOwnerStatus)
	require.ErrorContains(t, err, "active pool")
}

func TestPatchStatusOwnedFields_PreservesPointerClearsInApplyPayload(t *testing.T) {
	t.Parallel()

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "status-owned",
			UID:             "observed",
			ResourceVersion: "11",
			Namespace:       "default",
		},
	}

	zero := int32(0)
	cluster.Status.Voters = &openbaov1alpha1.VoterStatus{ReadyReplicas: &zero}
	cluster.Status.OpenBao = &openbaov1alpha1.OpenBaoStatus{SealedReplicas: &zero}
	scheme := newPatchTestScheme(t)
	var capturedOptions client.SubResourceApplyOptions
	var subResourceName string
	var payload []byte

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: func(_ context.Context, _ client.Client, subResource string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
				var err error
				payload, err = json.Marshal(obj)
				if err != nil {
					return err
				}
				subResourceName = subResource
				capturedOptions = *(&client.SubResourceApplyOptions{}).ApplyOpts(opts)
				return nil
			},
		}).
		Build()

	if err := PatchStatusOwnedFields(context.Background(), k8sClient, k8sClient, cluster); err != nil {
		t.Fatalf("PatchStatusOwnedFields() error = %v", err)
	}

	if subResourceName != "status" {
		t.Fatalf("subResourceName = %q, want status", subResourceName)
	}
	if capturedOptions.FieldManager != constants.FieldOwnerStatus {
		t.Fatalf("FieldManager = %q, want %q", capturedOptions.FieldManager, constants.FieldOwnerStatus)
	}
	gotPayload := string(payload)
	require.Contains(t, gotPayload, `"resourceVersion":"11"`)
	require.Contains(t, gotPayload, `"voters":{"readyReplicas":0}`)
	require.Contains(t, gotPayload, `"openbao":{"sealedReplicas":0}`)
	want := `"readReplicas":null`
	if !strings.Contains(gotPayload, want) {
		t.Fatalf("apply payload missing %s: %s", want, gotPayload)
	}

	cluster.Status.Voters = &openbaov1alpha1.VoterStatus{}
	cluster.Status.OpenBao = &openbaov1alpha1.OpenBaoStatus{}
	require.NoError(t, PatchStatusOwnedFields(t.Context(), k8sClient, k8sClient, cluster))
	require.NotContains(t, string(payload), `"voters"`)
	require.NotContains(t, string(payload), `"openbao"`)
}

func TestPatchStatusOwnedFields_RejectsFieldOwnershipConflict(t *testing.T) {
	t.Parallel()

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "owned", Namespace: "default", UID: "original", ResourceVersion: "11"},
	}
	conflict := apierrors.NewApplyConflict([]metav1.StatusCause{{
		Type: metav1.CauseTypeFieldManagerConflict, Field: "status.currentVersion",
	}}, "field is owned by another manager")
	applies := 0
	c := fake.NewClientBuilder().WithScheme(newPatchTestScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			t.Fatal("an ownership conflict cannot be resolved by refreshing the resource version")
			return nil
		},
		SubResourceApply: func(context.Context, client.Client, string, runtime.ApplyConfiguration, ...client.SubResourceApplyOption) error {
			applies++
			return conflict
		},
	}).Build()
	require.ErrorIs(t, PatchStatusOwnedFields(t.Context(), c, c, cluster), conflict)
	require.Equal(t, 1, applies)
}

func TestWorkloadConfirmationReadBudget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		confirmed bool
		err       error
		reads     int
	}{
		{"interrupted refresh", true, io.ErrUnexpectedEOF, retry.DefaultRetry.Steps - 1},
		{"permanent failure", true, apierrors.NewUnauthorized("denied"), 1},
		{"progress only", false, io.ErrUnexpectedEOF, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default", UID: "original", ResourceVersion: "11"},
			}
			desired := original.DeepCopy()
			desired.Status.Initialized = tc.confirmed
			desired.Status.Workload = &openbaov1alpha1.WorkloadControllerStatus{PolicyRevision: "new"}
			reads, writes := 0, 0
			c := fake.NewClientBuilder().WithScheme(newPatchTestScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					reads++
					return tc.err
				},
				SubResourceApply: func(context.Context, client.Client, string, runtime.ApplyConfiguration, ...client.SubResourceApplyOption) error {
					writes++
					return apierrors.NewConflict(schema.GroupResource{Resource: "openbaoclusters"}, original.Name, nil)
				},
			}).Build()
			require.ErrorIs(t, PatchWorkloadOwnedFields(t.Context(), c, c, logr.Discard(), original, desired, "test"), tc.err)
			require.Equal(t, tc.reads, reads)
			require.Equal(t, 1, writes)
		})
	}
}

func TestClusterStatusRejectsMixedObservations(t *testing.T) {
	t.Parallel()

	original := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "reused", Namespace: "default", UID: "original"},
	}
	next := original.DeepCopy()
	next.UID = "successor"
	c := fake.NewClientBuilder().WithScheme(newPatchTestScheme(t)).Build()
	require.ErrorContains(t, PatchWorkloadOwnedFields(t.Context(), c, c, logr.Discard(), original, next, "test"), "UID changed")
	require.ErrorContains(t, upgrade.CommitTransition(t.Context(), adminopsstatus.NewMutator(c, c), original, next, upgrade.ReconcileResult{}), "UID changed")
}

func TestUpgradeTransitionPreservesUnrelatedFields(t *testing.T) {
	t.Parallel()

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "adminops-status",
			Namespace: "default",
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			BlueGreen: &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseSyncing},
			Backup: &openbaov1alpha1.BackupStatus{
				LastFailureReason: "existing-backup-state",
			},
		},
	}
	original := cluster.DeepCopy()
	desired := cluster.DeepCopy()
	desired.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhasePromoting}
	desired.Status.UpgradeRequests = &openbaov1alpha1.UpgradeRequestStatus{LastHandledPromote: "req-1"}
	desired.Status.Backup = &openbaov1alpha1.BackupStatus{LastFailureReason: "should-not-be-patched"}
	desired.Status.BreakGlass = &openbaov1alpha1.BreakGlassStatus{
		Active:  true,
		Reason:  openbaov1alpha1.BreakGlassReasonRollbackConsensusRepairFailed,
		Message: "manual recovery required",
	}
	desired.Status.AdminOps = &openbaov1alpha1.AdminOpsControllerStatus{
		LastError: &openbaov1alpha1.ControllerErrorStatus{Reason: "Test", Message: "boom"},
	}

	scheme := newPatchTestScheme(t)
	var capturedOptions client.SubResourceApplyOptions
	var applyCalls int
	var subResourceName string

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster.DeepCopy()).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: func(ctx context.Context, c client.Client, subResource string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
				applyCalls++
				subResourceName = subResource
				capturedOptions = *(&client.SubResourceApplyOptions{}).ApplyOpts(opts)
				return c.Status().Apply(ctx, obj, opts...)
			},
		}).
		Build()

	if err := upgrade.CommitTransition(context.Background(), adminopsstatus.NewMutator(k8sClient, k8sClient), original, desired, upgrade.ReconcileResult{Acknowledgements: upgrade.RequestAcknowledgements{Promote: "req-1"}}); err != nil {
		t.Fatalf("CommitTransition() error = %v", err)
	}

	if applyCalls < 1 {
		t.Fatalf("status apply calls = %d, want >=1", applyCalls)
	}
	if subResourceName != "status" {
		t.Fatalf("subResourceName = %q, want status", subResourceName)
	}
	if capturedOptions.FieldManager != constants.FieldOwnerAdminOpsStatus {
		t.Fatalf("FieldManager = %q, want %q", capturedOptions.FieldManager, constants.FieldOwnerAdminOpsStatus)
	}
	if applyCalls > 1 {
		if capturedOptions.Force == nil || !*capturedOptions.Force {
			t.Fatalf("Force = %v, want true on conflict-retry apply", capturedOptions.Force)
		}
	} else if capturedOptions.Force != nil && *capturedOptions.Force {
		t.Fatalf("Force = %v, want unset/false when no retry is needed", capturedOptions.Force)
	}

	stored := &openbaov1alpha1.OpenBaoCluster{}
	if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(cluster), stored); err != nil {
		t.Fatalf("Get() error = %v", err)
	}

	require.Equal(t, desired.Status.BlueGreen, stored.Status.BlueGreen)
	require.Equal(t, desired.Status.UpgradeRequests, stored.Status.UpgradeRequests)
	require.Equal(t, desired.Status.BreakGlass, stored.Status.BreakGlass)
	require.Equal(t, original.Status.AdminOps, stored.Status.AdminOps)
	require.Equal(t, original.Status.Backup, stored.Status.Backup)
}

func TestUpgradeGuardsRollbackTransitions(t *testing.T) {
	t.Parallel()
	observed := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "rollback", Namespace: "default"}}
	observed.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
	observed.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{Phase: openbaov1alpha1.PhaseRollingBack, RollbackAttempt: 1}
	observed.Status.BreakGlass = &openbaov1alpha1.BreakGlassStatus{Nonce: "previous"}
	failure := observed.DeepCopy()
	failure.Status.BreakGlass = &openbaov1alpha1.BreakGlassStatus{
		Active: true, Nonce: "failure", Reason: openbaov1alpha1.BreakGlassReasonRollbackConsensusRepairFailed,
	}
	live := observed.DeepCopy()
	upgrade.MarkPromoteRequestHandled(&live.Status, "newer")
	upgrade.MarkRollbackRequestHandled(&live.Status, "newer")
	ack := upgrade.RequestAcknowledgements{Promote: "older", Rollback: "older"}
	patch := func(before, desired, current *openbaov1alpha1.OpenBaoCluster) error {
		c := fake.NewClientBuilder().WithScheme(newPatchTestScheme(t)).
			WithStatusSubresource(current).WithObjects(current.DeepCopy()).Build()
		return upgrade.CommitTransition(t.Context(), adminopsstatus.NewMutator(c, c), before, desired, upgrade.ReconcileResult{Acknowledgements: ack})
	}

	// A second Job failure needs a new hold even if both ignored requests changed.
	desired := failure.DeepCopy()
	require.NoError(t, patch(observed, desired, live))
	require.Equal(t, failure.Status.BreakGlass, desired.Status.BreakGlass)
	require.Equal(t, live.Status.UpgradeRequests, desired.Status.UpgradeRequests)

	// Another pass saved the same recovered count before seeing the Job fail.
	failure.Status.BlueGreen.BlueReplicas = 3
	recovered := live.DeepCopy()
	recovered.Status.BlueGreen.BlueReplicas = 3
	desired = failure.DeepCopy()
	require.NoError(t, patch(observed, desired, recovered))
	require.Equal(t, failure.Status.BreakGlass, desired.Status.BreakGlass)
	require.Equal(t, live.Status.UpgradeRequests, desired.Status.UpgradeRequests)

	const changed = "BlueGreen status changed"
	newAttempt := recovered.DeepCopy()
	newAttempt.Status.BlueGreen.RollbackAttempt++
	require.ErrorContains(t, patch(observed, failure.DeepCopy(), newAttempt), changed)
	otherCount := recovered.DeepCopy()
	otherCount.Status.BlueGreen.BlueReplicas = 2
	require.ErrorContains(t, patch(observed, failure.DeepCopy(), otherCount), changed)
	otherStrategy := recovered.DeepCopy()
	otherStrategy.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
	require.ErrorContains(t, patch(observed, failure.DeepCopy(), otherStrategy), changed)
	otherHold := recovered.DeepCopy()
	otherHold.Status.BreakGlass.Nonce = "later"
	require.ErrorContains(t, patch(observed, failure.DeepCopy(), otherHold), changed)

	// Starting rollback depends on the request. A different receipt stops it.
	start := observed.DeepCopy()
	start.Status.BlueGreen.Phase = openbaov1alpha1.PhaseSyncing
	latest := start.DeepCopy()
	upgrade.MarkRollbackRequestHandled(&latest.Status, "newer")
	require.ErrorContains(t, patch(start, observed.DeepCopy(), latest), "acknowledgement")
}

func TestOperationPreservesNewerError(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"unchanged", "clear", "replace"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			original := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "newer-error", Namespace: "default"}}
			original.Status.AdminOps = &openbaov1alpha1.AdminOpsControllerStatus{
				LastError: &openbaov1alpha1.ControllerErrorStatus{Reason: "Initial"},
			}
			desired := original.DeepCopy()
			switch action {
			case "clear":
				desired.Status.AdminOps.LastError = nil
			case "replace":
				desired.Status.AdminOps.LastError.Reason = "EarlierPass"
			}
			live := original.DeepCopy()
			live.Status.AdminOps.LastError.Reason = "LaterPass"
			c := fake.NewClientBuilder().WithScheme(newPatchTestScheme(t)).
				WithStatusSubresource(live).WithObjects(live).Build()
			require.NoError(t, RecordOperationError(t.Context(), adminopsstatus.NewMutator(c, c), original, desired, desired.Status.AdminOps.LastError))
			ack := upgrade.RequestAcknowledgements{Promote: "handled"}
			require.NoError(t, upgrade.CommitTransition(t.Context(), adminopsstatus.NewMutator(c, c), original, desired, upgrade.ReconcileResult{Acknowledgements: ack}))
			require.Equal(t, live.Status.AdminOps, desired.Status.AdminOps)
			require.Equal(t, "handled", desired.Status.UpgradeRequests.LastHandledPromote)
		})
	}
}

func TestPatchAdminOpsOwnedFields_IgnoresManagerOwnedChanges(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		mutate func(*openbaov1alpha1.OpenBaoClusterStatus)
	}{
		{name: "backup", mutate: func(status *openbaov1alpha1.OpenBaoClusterStatus) {
			status.Backup.LastFailureReason = "new-backup-state"
		}},
		{name: "upgrade", mutate: func(status *openbaov1alpha1.OpenBaoClusterStatus) {
			status.Upgrade.CurrentPartition = 1
		}},
		{name: "restore", mutate: func(status *openbaov1alpha1.OpenBaoClusterStatus) {
			status.Restore.UID = "new-restore"
		}},
		{name: "restore-clear", mutate: func(status *openbaov1alpha1.OpenBaoClusterStatus) {
			status.Restore = nil
		}},
		{name: "observed-request", mutate: func(status *openbaov1alpha1.OpenBaoClusterStatus) {
			status.UpgradeRequests.LastHandledPromote = "observed"
		}},
		{name: "observed-request-clear", mutate: func(status *openbaov1alpha1.OpenBaoClusterStatus) {
			status.UpgradeRequests = nil
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cluster := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "adminops-manager-owned", Namespace: "default"},
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					Backup:          &openbaov1alpha1.BackupStatus{LastFailureReason: "existing-backup-state"},
					Upgrade:         &openbaov1alpha1.UpgradeProgress{TargetVersion: "2.6.2", CurrentPartition: 2},
					Restore:         &openbaov1alpha1.ClusterRestoreStatus{Name: "restore", UID: "existing-restore"},
					UpgradeRequests: &openbaov1alpha1.UpgradeRequestStatus{LastHandledPromote: "initial"},
				},
			}
			original := cluster.DeepCopy()
			desired := cluster.DeepCopy()
			tt.mutate(&desired.Status)
			applies := 0
			c := fake.NewClientBuilder().WithScheme(newPatchTestScheme(t)).
				WithStatusSubresource(cluster).WithObjects(cluster.DeepCopy()).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceApply: func(ctx context.Context, c client.Client, subresource string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
						applies++
						return c.SubResource(subresource).Apply(ctx, obj, opts...)
					},
				}).Build()

			require.NoError(t, upgrade.CommitTransition(t.Context(), adminopsstatus.NewMutator(c, c), original, desired, upgrade.ReconcileResult{}))
			require.Zero(t, applies, "manager-owned changes must not trigger a final status write")
			stored := &openbaov1alpha1.OpenBaoCluster{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), stored))
			require.Equal(t, original.Status, stored.Status)
		})
	}
}

func TestWorkloadRetryKeepsFirstInitialization(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name                string
		published, proposed bool
	}{
		{name: "standard then self-init", proposed: true},
		{name: "self-init then standard", published: true},
		{name: "two self-init confirmations", published: true, proposed: true},
		{name: "two standard confirmations"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			observed := &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{UID: "same", ResourceVersion: "1"},
			}
			live := observed.DeepCopy()
			live.ResourceVersion = "2"
			live.Status.Initialized = true
			live.Status.SelfInitialized = tt.published
			live.Status.Workload = &openbaov1alpha1.WorkloadControllerStatus{PolicyRevision: "current"}
			proposed := openbaov1alpha1.OpenBaoClusterStatus{
				Initialized: true, SelfInitialized: tt.proposed,
				Workload: &openbaov1alpha1.WorkloadControllerStatus{PolicyRevision: "stale"},
			}
			got, err := statusForRetry(observed, live, proposed, constants.FieldOwnerWorkloadStatus)
			require.NoError(t, err)
			require.Equal(t, live.Status, got)
		})
	}
}

func TestPatchWorkloadOwnedFields_IgnoresDeletedCluster(t *testing.T) {
	t.Parallel()

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "workload-deleted",
			Namespace: "default",
		},
	}
	original := cluster.DeepCopy()
	desired := cluster.DeepCopy()
	desired.Status.Workload = &openbaov1alpha1.WorkloadControllerStatus{
		LastError: &openbaov1alpha1.ControllerErrorStatus{
			Reason:  "Test",
			Message: "status update raced with deletion",
		},
	}

	scheme := newPatchTestScheme(t)
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(cluster).
		WithObjects(cluster.DeepCopy()).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: func(context.Context, client.Client, string, runtime.ApplyConfiguration, ...client.SubResourceApplyOption) error {
				return apierrors.NewNotFound(schema.GroupResource{Group: openbaov1alpha1.GroupVersion.Group, Resource: "openbaoclusters"}, cluster.Name)
			},
		}).
		Build()

	if err := PatchWorkloadOwnedFields(context.Background(), k8sClient, k8sClient, logr.Discard(), original, desired, "workload-deleted"); err != nil {
		t.Fatalf("PatchWorkloadOwnedFields() error = %v", err)
	}
}

func newPatchTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := openbaov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme() error = %v", err)
	}

	return scheme
}
