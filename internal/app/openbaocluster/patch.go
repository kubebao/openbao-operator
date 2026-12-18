package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"reflect"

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

// PatchStatusOwnedFields patches only status-controller owned status fields.
func PatchStatusOwnedFields(ctx context.Context, c client.Client, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if cluster == nil {
		return fmt.Errorf("cluster is required")
	}

	applyCluster := &openbaov1alpha1.OpenBaoCluster{
		TypeMeta: metav1.TypeMeta{
			APIVersion: openbaov1alpha1.GroupVersion.String(),
			Kind:       "OpenBaoCluster",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      cluster.Name,
			Namespace: cluster.Namespace,
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			ObservedGeneration: cluster.Status.ObservedGeneration,
			Phase:              cluster.Status.Phase,
			ActiveLeader:       cluster.Status.ActiveLeader,
			ReadyReplicas:      cluster.Status.ReadyReplicas,
			ReadReplicas:       cluster.Status.ReadReplicas,
			CurrentVersion:     cluster.Status.CurrentVersion,
			Conditions:         cluster.Status.Conditions,
		},
	}

	explicitNullPaths := make([]string, 0, 1)
	if cluster.Status.ReadReplicas == nil {
		explicitNullPaths = append(explicitNullPaths, "status.readReplicas")
	}

	applyConfig, err := statusapply.ToApplyConfigurationWithExplicitNulls(applyCluster, c, explicitNullPaths...)
	if err != nil {
		return fmt.Errorf("failed to convert cluster to ApplyConfiguration: %w", err)
	}

	return c.Status().Apply(ctx, applyConfig, client.FieldOwner(constants.FieldOwnerStatus))
}

// applyWorkloadStatus binds the first write to the original observation. On a
// conflict, check the current cluster and preserve its initialization result.
func applyWorkloadStatus(
	ctx context.Context,
	reader client.Reader,
	c client.Client,
	observed *openbaov1alpha1.OpenBaoCluster,
	status openbaov1alpha1.OpenBaoClusterStatus,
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
	initialized, selfInitialized := newlyConfirmedInitialization(&observed.Status, &status)
	confirmed := initialized || selfInitialized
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
			refreshed, err := workloadStatusForRetry(observed, &live, status)
			if err != nil {
				return err
			}
			target.Status = refreshed
			target.ResourceVersion = live.ResourceVersion
		}
		config, err := statusapply.ToApplyConfiguration(target, c)
		if err != nil {
			return fmt.Errorf("convert cluster status to apply configuration: %w", err)
		}
		err = c.Status().Apply(ctx, config, client.FieldOwner(constants.FieldOwnerWorkloadStatus))
		if err != nil {
			// A retry must validate the live object before reusing this projection.
			target.ResourceVersion = ""
		}
		return err
	})
}

func newlyConfirmedInitialization(observed, desired *openbaov1alpha1.OpenBaoClusterStatus) (initialized, selfInitialized bool) {
	return desired.Initialized && !observed.Initialized, desired.SelfInitialized && !observed.SelfInitialized
}

func workloadStatusForRetry(
	observed, live *openbaov1alpha1.OpenBaoCluster,
	desired openbaov1alpha1.OpenBaoClusterStatus,
) (openbaov1alpha1.OpenBaoClusterStatus, error) {
	if live.UID != observed.UID {
		return openbaov1alpha1.OpenBaoClusterStatus{}, fmt.Errorf("cluster UID changed before status apply")
	}
	if live.ResourceVersion == "" {
		return openbaov1alpha1.OpenBaoClusterStatus{}, fmt.Errorf("cluster resource version is missing")
	}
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
	if live.Generation != observed.Generation {
		return openbaov1alpha1.OpenBaoClusterStatus{}, fmt.Errorf("cluster generation changed before status apply")
	}
	if progressChanged && !reflect.DeepEqual(desired.Workload, live.Status.Workload) {
		return openbaov1alpha1.OpenBaoClusterStatus{}, fmt.Errorf("workload status changed before status apply")
	}
	return desired, nil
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

	err := applyWorkloadStatus(ctx, reader, c, original, openbaov1alpha1.OpenBaoClusterStatus{
		Initialized:     cluster.Status.Initialized,
		SelfInitialized: cluster.Status.SelfInitialized,
		Workload:        workload,
	})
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
	transitionChanged := !sameStrategyAndBlueGreen(original, cluster)
	if !transitionChanged &&
		acknowledgements.IsEmpty() &&
		reflect.DeepEqual(original.Status.BreakGlass, cluster.Status.BreakGlass) &&
		reflect.DeepEqual(original.Status.AdminOps, cluster.Status.AdminOps) {
		return nil
	}

	adminOps := cluster.Status.AdminOps
	if adminOps == nil {
		adminOps = &openbaov1alpha1.AdminOpsControllerStatus{}
	}

	err := adminopsstatus.MutateWithReader(ctx, reader, c, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		// Check every fresh read, including conflict retries. A late completion
		// must not clear a newer attempt. Preserve the live fields on other writes.
		if transitionChanged {
			if !sameStrategyAndBlueGreen(obj, original) && !sameStrategyAndBlueGreen(obj, cluster) {
				return fmt.Errorf("upgrade strategy or BlueGreen status changed during reconciliation")
			}
			obj.Status.AcceptedUpgradeStrategy = cluster.Status.AcceptedUpgradeStrategy
			obj.Status.BlueGreen = cluster.Status.BlueGreen
		}
		acknowledgements.ApplyTo(&obj.Status)
		obj.Status.BreakGlass = cluster.Status.BreakGlass
		obj.Status.AdminOps = adminOps
		return nil
	}, adminops.ForceOwnershipOnConflict)
	if err != nil {
		return fmt.Errorf("failed to patch adminops status (%s) for OpenBaoCluster %s/%s: %w", reason, cluster.Namespace, cluster.Name, err)
	}

	logger.V(1).Info("Patched OpenBaoCluster adminops status (SSA)", "reason", reason, "fieldOwner", constants.FieldOwnerAdminOpsStatus)
	return nil
}

func sameStrategyAndBlueGreen(a, b *openbaov1alpha1.OpenBaoCluster) bool {
	return a.Status.AcceptedUpgradeStrategy == b.Status.AcceptedUpgradeStrategy &&
		reflect.DeepEqual(a.Status.BlueGreen, b.Status.BlueGreen)
}
