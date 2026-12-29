package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/statusapply"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

// Workload and Status use the observed resource version for the first apply.
// After a conflict, validate each new observation before retrying the write.
func applyObservedStatus(
	ctx context.Context,
	reader client.Reader,
	c client.Client,
	observed *openbaov1alpha1.OpenBaoCluster,
	status openbaov1alpha1.OpenBaoClusterStatus,
	owner client.FieldOwner,
	nulls ...string,
) error {
	if reader == nil {
		reader = c
	}
	target := &openbaov1alpha1.OpenBaoCluster{
		TypeMeta: metav1.TypeMeta{
			APIVersion: openbaov1alpha1.GroupVersion.String(),
			Kind:       "OpenBaoCluster",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:            observed.Name,
			Namespace:       observed.Namespace,
			ResourceVersion: observed.ResourceVersion,
		},
		Status: status,
	}
	// The apiserver can report an SSA conflict before checking resourceVersion.
	// Re-read a pre-transfer observation instead of proposing its old value.
	if owner == constants.FieldOwnerStatus && status.CurrentVersion != "" {
		target.ResourceVersion = ""
	}
	initialized, selfInitialized := newlyConfirmedInitialization(&observed.Status, &status)
	confirmed := owner == constants.FieldOwnerWorkloadStatus && (initialized || selfInitialized)
	retryable := func(err error) bool {
		if ctx.Err() != nil {
			return false
		}
		// A later pass may no longer be able to confirm initialization.
		// Share the conflict budget with failed refreshes in this pass.
		if confirmed && errors.Is(err, errTransientRead) {
			return true
		}
		return apierrors.IsConflict(err) && !apierrors.HasStatusCause(err, metav1.CauseTypeFieldManagerConflict)
	}
	return retry.OnError(retry.DefaultRetry, retryable, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if target.ResourceVersion == "" {
			var live openbaov1alpha1.OpenBaoCluster
			if err := reader.Get(ctx, client.ObjectKeyFromObject(observed), &live); err != nil {
				return fmt.Errorf("refresh cluster before status apply: %w", classifyReadError(err))
			}
			refreshed, err := statusForRetry(observed, &live, status, owner)
			if err != nil {
				return err
			}
			target.Status = refreshed
			target.ResourceVersion = live.ResourceVersion
		}
		config, err := statusapply.ToApplyConfigurationWithExplicitNulls(target, c, nulls...)
		if err != nil {
			return fmt.Errorf("convert cluster status to apply configuration: %w", err)
		}
		err = c.Status().Apply(ctx, config, owner)
		if err != nil {
			// A retry must validate the live object before reusing this projection.
			target.ResourceVersion = ""
		}
		return err
	})
}

// Older operators applied currentVersion with the observation fields.
// Omitting it would prune the baseline on the first Health write. Preserve
// the same value at the observed resource version until Lifecycle takes
// ownership by advancing it. Never replay a stale value after a conflict.
func legacyHealthVersion(cluster *openbaov1alpha1.OpenBaoCluster) string {
	var legacy string
	for _, fields := range cluster.ManagedFields {
		if fields.Subresource != "status" || fields.Operation != metav1.ManagedFieldsOperationApply || fields.FieldsV1 == nil ||
			!strings.Contains(fields.FieldsV1.GetRawString(), `"f:currentVersion"`) {
			continue
		}
		switch fields.Manager {
		case constants.FieldOwnerAdminOpsStatus:
			return ""
		case constants.FieldOwnerStatus:
			legacy = cluster.Status.CurrentVersion
		}
	}
	return legacy
}

func newlyConfirmedInitialization(observed, desired *openbaov1alpha1.OpenBaoClusterStatus) (initialized, selfInitialized bool) {
	return desired.Initialized && !observed.Initialized, desired.SelfInitialized && !observed.SelfInitialized
}

func statusForRetry(
	observed, live *openbaov1alpha1.OpenBaoCluster,
	desired openbaov1alpha1.OpenBaoClusterStatus,
	owner client.FieldOwner,
) (openbaov1alpha1.OpenBaoClusterStatus, error) {
	if live.UID != observed.UID {
		return openbaov1alpha1.OpenBaoClusterStatus{}, fmt.Errorf("cluster UID changed before status apply")
	}
	if live.ResourceVersion == "" {
		return openbaov1alpha1.OpenBaoClusterStatus{}, fmt.Errorf("cluster resource version is missing")
	}
	if owner == constants.FieldOwnerStatus {
		desired.CurrentVersion = legacyHealthVersion(live)
	}
	if owner == constants.FieldOwnerWorkloadStatus {
		// Initialization is a fact about this cluster. Carry only new
		// confirmations and never clear flags confirmed by another pass.
		initialized, selfInitialized := newlyConfirmedInitialization(&observed.Status, &desired)
		if initialized && live.Status.Initialized {
			// Another pass recorded the initialization mode first. A later
			// self-init edit can produce an inert marker even on a cluster
			// initialized by the operator. Keep the published result and progress.
			desired.SelfInitialized = live.Status.SelfInitialized
			desired.Workload = live.Status.Workload
			return desired, nil
		}
		desired.Initialized = live.Status.Initialized || initialized
		desired.SelfInitialized = live.Status.SelfInitialized || selfInitialized
		progressChanged := !reflect.DeepEqual(observed.Status.Workload, live.Status.Workload)
		if (initialized || selfInitialized) && (live.Generation != observed.Generation || progressChanged) {
			// Carry the confirmation across the conflict. Omitting progress owned
			// by this field manager would clear it even on the same generation.
			desired.Workload = live.Status.Workload
			return desired, nil
		}
		if progressChanged && !reflect.DeepEqual(desired.Workload, live.Status.Workload) {
			return openbaov1alpha1.OpenBaoClusterStatus{}, fmt.Errorf("workload status changed before status apply")
		}
	}
	if live.Generation != observed.Generation {
		return openbaov1alpha1.OpenBaoClusterStatus{}, fmt.Errorf("cluster generation changed before status apply")
	}
	return desired, nil
}

// PatchStatusOwnedFields patches only status-controller owned status fields.
func PatchStatusOwnedFields(
	ctx context.Context, reader client.Reader, c client.Client, cluster *openbaov1alpha1.OpenBaoCluster,
) error {
	if cluster == nil {
		return fmt.Errorf("cluster is required")
	}

	var nulls []string
	if cluster.Status.ReadReplicas == nil {
		nulls = append(nulls, "status.readReplicas")
	}
	return applyObservedStatus(ctx, reader, c, cluster, openbaov1alpha1.OpenBaoClusterStatus{
		ObservedGeneration: cluster.Status.ObservedGeneration,
		Phase:              cluster.Status.Phase,
		ActiveLeader:       cluster.Status.ActiveLeader,
		ReadyReplicas:      cluster.Status.ReadyReplicas,
		ReadReplicas:       cluster.Status.ReadReplicas,
		CurrentVersion:     legacyHealthVersion(cluster),
		Conditions:         cluster.Status.Conditions,
	}, constants.FieldOwnerStatus, nulls...)
}

// PatchWorkloadOwnedFields patches only workload-controller owned status fields.
func PatchWorkloadOwnedFields(
	ctx context.Context,
	reader client.Reader,
	c client.Client,
	logger logr.Logger,
	original *openbaov1alpha1.OpenBaoCluster,
	cluster *openbaov1alpha1.OpenBaoCluster,
	reason string,
) error {
	if original == nil || cluster == nil {
		return nil
	}
	if cluster.UID != original.UID {
		return fmt.Errorf("cluster UID changed during workload reconciliation")
	}

	if original.Status.Initialized == cluster.Status.Initialized &&
		original.Status.SelfInitialized == cluster.Status.SelfInitialized &&
		reflect.DeepEqual(original.Status.Workload, cluster.Status.Workload) {
		return nil
	}

	workload := cluster.Status.Workload
	if workload == nil {
		workload = &openbaov1alpha1.WorkloadControllerStatus{}
	}

	err := applyObservedStatus(ctx, reader, c, original, openbaov1alpha1.OpenBaoClusterStatus{
		Initialized:     cluster.Status.Initialized,
		SelfInitialized: cluster.Status.SelfInitialized,
		Workload:        workload,
	}, constants.FieldOwnerWorkloadStatus)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(1).Info("Skipping workload status patch because OpenBaoCluster no longer exists", "reason", reason)
			return nil
		}
		return fmt.Errorf("failed to patch workload status (%s) for OpenBaoCluster %s/%s: %w", reason, cluster.Namespace, cluster.Name, err)
	}
	logger.V(1).Info("Patched OpenBaoCluster workload status (SSA)", "reason", reason, "fieldOwner", constants.FieldOwnerWorkloadStatus)
	return nil
}

// PatchAdminOpsOwnedFieldsWithReader persists pending application status changes.
// Backup, Upgrade, and Restore are persisted by their managers and preserved
// from the live read performed by the shared AdminOps mutation gateway.
// Request acknowledgements are applied from per-reconcile intent, never copied
// from the cluster's observed UpgradeRequests snapshot.
func PatchAdminOpsOwnedFieldsWithReader(
	ctx context.Context,
	reader client.Reader,
	c client.Client,
	logger logr.Logger,
	original *openbaov1alpha1.OpenBaoCluster,
	cluster *openbaov1alpha1.OpenBaoCluster,
	acknowledgements upgrade.RequestAcknowledgements,
	reason string,
) error {
	if original == nil || cluster == nil {
		return nil
	}
	if cluster.UID != original.UID {
		return fmt.Errorf("cluster UID changed during adminops reconciliation")
	}

	// Manager-owned fields do not trigger a final patch. When application fields
	// change, the gateway still applies the full current AdminOps plane so shared
	// SSA ownership does not clear sibling fields by omission.
	transitionChanged := !sameBlueGreenState(original, cluster)
	adminOpsChanged := !reflect.DeepEqual(original.Status.AdminOps, cluster.Status.AdminOps)
	if !transitionChanged && acknowledgements.IsEmpty() && !adminOpsChanged {
		return nil
	}

	adminOps := cluster.Status.AdminOps
	if adminOps == nil {
		adminOps = &openbaov1alpha1.AdminOpsControllerStatus{}
	}

	err := adminopsstatus.MutateWithReader(ctx, reader, c, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		pending := acknowledgements
		// Acknowledging a recovery hold can advance the rollback attempt.
		// Check and persist both parts of the transition together on every retry.
		if transitionChanged {
			enteringHold := enteringRollbackHold(original, cluster)
			// A pass that saw the Job running may have saved the same recovered
			// inputs. Record the failure only if the previous hold is unchanged.
			recovered := enteringHold && sameBlueGreenProgress(obj, cluster) &&
				reflect.DeepEqual(obj.Status.BreakGlass, original.Status.BreakGlass)
			if !recovered && !sameBlueGreenState(obj, original) && !sameBlueGreenState(obj, cluster) {
				return fmt.Errorf("upgrade strategy, recovery hold or BlueGreen status changed during reconciliation")
			}
			if enteringHold {
				pending = pending.ForRollbackHold(original, obj)
			}
			obj.Status.AcceptedUpgradeStrategy = cluster.Status.AcceptedUpgradeStrategy
			obj.Status.BlueGreen = cluster.Status.BlueGreen
			obj.Status.BreakGlass = cluster.Status.BreakGlass
			if err := publishPromotion(original, obj); err != nil {
				return err
			}
		}
		// Preserve a later diagnostic without blocking an independent transition.
		if adminOpsChanged && reflect.DeepEqual(obj.Status.AdminOps, original.Status.AdminOps) {
			obj.Status.AdminOps = adminOps
		}
		return pending.ApplyTo(original, obj)
	}, adminops.ForceOwnershipOnConflict)
	if err != nil {
		return fmt.Errorf("failed to patch adminops status (%s) for OpenBaoCluster %s/%s: %w", reason, cluster.Namespace, cluster.Name, err)
	}

	logger.V(1).Info("Patched OpenBaoCluster adminops status (SSA)", "reason", reason, "fieldOwner", constants.FieldOwnerAdminOpsStatus)
	return nil
}

func publishPromotion(original, live *openbaov1alpha1.OpenBaoCluster) error {
	if bg := live.Status.BlueGreen; bg == nil || bg.GreenVersion == "" {
		return nil
	}
	target := upgrade.BlueGreenCompletionVersion(live)
	if target == "" {
		return nil
	}
	if live.Status.CurrentVersion != original.Status.CurrentVersion && live.Status.CurrentVersion != target {
		return fmt.Errorf("upgrade baseline changed during promotion")
	}
	live.Status.CurrentVersion = target
	return nil
}

func enteringRollbackHold(before, after *openbaov1alpha1.OpenBaoCluster) bool {
	if before.Status.BreakGlass != nil && before.Status.BreakGlass.Active {
		return false
	}
	hold, bg := after.Status.BreakGlass, before.Status.BlueGreen
	return hold != nil && hold.Active && bg != nil &&
		(bg.Phase == openbaov1alpha1.PhaseRollingBack || bg.Phase == openbaov1alpha1.PhaseRollbackCleanup)
}

func sameBlueGreenState(a, b *openbaov1alpha1.OpenBaoCluster) bool {
	return sameBlueGreenProgress(a, b) && reflect.DeepEqual(a.Status.BreakGlass, b.Status.BreakGlass)
}

func sameBlueGreenProgress(a, b *openbaov1alpha1.OpenBaoCluster) bool {
	return a.Status.AcceptedUpgradeStrategy == b.Status.AcceptedUpgradeStrategy &&
		reflect.DeepEqual(a.Status.BlueGreen, b.Status.BlueGreen)
}
