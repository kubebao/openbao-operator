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
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/statusapply"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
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
		return ctx.Err() == nil && retryStatusWrite(err, confirmed)
	}
	return retry.OnError(retry.DefaultRetry, retryable, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if target.ResourceVersion == "" {
			if err := refreshStatusTarget(ctx, reader, observed, target, status, owner); err != nil {
				return err
			}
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

func retryStatusWrite(err error, confirmed bool) bool {
	// A later pass might not observe initialization again. Retain the
	// confirmation across transient reads within this retry budget.
	if confirmed && errors.Is(err, errTransientRead) {
		return true
	}
	return apierrors.IsConflict(err) && !apierrors.HasStatusCause(err, metav1.CauseTypeFieldManagerConflict)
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

func refreshStatusTarget(
	ctx context.Context,
	reader client.Reader,
	observed, target *openbaov1alpha1.OpenBaoCluster,
	status openbaov1alpha1.OpenBaoClusterStatus,
	owner client.FieldOwner,
) error {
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
	return nil
}

func newlyConfirmedInitialization(observed, desired *openbaov1alpha1.OpenBaoClusterStatus) (initialized, selfInitialized bool) {
	return desired.Initialized && !observed.Initialized, desired.SelfInitialized && !observed.SelfInitialized
}

func checkStatusIdentity(observed, live *openbaov1alpha1.OpenBaoCluster) error {
	if live.UID != observed.UID {
		return fmt.Errorf("cluster UID changed before status apply")
	}
	if live.ResourceVersion == "" {
		return fmt.Errorf("cluster resource version is missing")
	}
	return nil
}

// A replacement can keep the same name and cluster generation. Never
// replay observations from the previous pool after recovery.
func retryHealthStatus(observed, live *openbaov1alpha1.OpenBaoCluster, desired openbaov1alpha1.OpenBaoClusterStatus) (openbaov1alpha1.OpenBaoClusterStatus, error) {
	if live.Generation != observed.Generation {
		return openbaov1alpha1.OpenBaoClusterStatus{}, fmt.Errorf("cluster generation changed before status apply")
	}
	if live.DeletionTimestamp != nil || live.Spec.Paused != observed.Spec.Paused {
		return openbaov1alpha1.OpenBaoClusterStatus{}, fmt.Errorf("cluster deletion or pause changed before status apply")
	}
	if !portworkload.ServingPoolKnown(live) || !reflect.DeepEqual(observed.Status.ServingVoters(), live.Status.ServingVoters()) ||
		observed.Status.AcceptedUpgradeStrategy != live.Status.AcceptedUpgradeStrategy ||
		observed.Status.Initialized != live.Status.Initialized || observed.Status.SelfInitialized != live.Status.SelfInitialized {
		return openbaov1alpha1.OpenBaoClusterStatus{}, fmt.Errorf("active pool or initialization changed before status apply")
	}
	if (desired.Voters != nil || desired.OpenBao != nil || desired.ReadReplicas != nil || len(desired.Conditions) > 0) && !sameHealthInputs(&observed.Status, &live.Status) {
		return openbaov1alpha1.OpenBaoClusterStatus{}, fmt.Errorf("workload or operation changed before status apply")
	}
	desired.CurrentVersion = legacyHealthVersion(live)
	return desired, nil
}

// Compare the facts used to build conditions, excluding lock renewals and
// Health's own fields. One generation can span multiple attempts.
func sameHealthInputs(observed, live *openbaov1alpha1.OpenBaoClusterStatus) bool {
	return observed.CurrentVersion == live.CurrentVersion &&
		reflect.DeepEqual(observed.RollingPreparation(), live.RollingPreparation()) &&
		reflect.DeepEqual(observed.Upgrade, live.Upgrade) &&
		reflect.DeepEqual(observed.BlueGreen, live.BlueGreen) &&
		reflect.DeepEqual(observed.BreakGlass, live.BreakGlass) &&
		reflect.DeepEqual(observed.Backup, live.Backup) &&
		reflect.DeepEqual(observed.Restore, live.Restore) &&
		reflect.DeepEqual(observed.AdminOps, live.AdminOps) &&
		sameWorkloadProgress(observed, live)
}

func sameWorkloadProgress(a, b *openbaov1alpha1.OpenBaoClusterStatus) bool {
	return reflect.DeepEqual(a.Workload, b.Workload) && reflect.DeepEqual(a.Installation(), b.Installation())
}

// Each field manager applies only its own checkpoints. In particular, the
// workload writer never takes ownership of a concurrent operation or backup.
func workloadStatus(s *openbaov1alpha1.OpenBaoClusterStatus) openbaov1alpha1.OpenBaoClusterStatus {
	status := openbaov1alpha1.OpenBaoClusterStatus{
		Initialized: s.Initialized, SelfInitialized: s.SelfInitialized, Workload: s.Workload,
	}
	if installed := s.Installation(); installed != nil {
		status.ControllerState = &openbaov1alpha1.ClusterControllerState{Installation: installed}
	}
	return status
}

func statusForRetry(
	observed, live *openbaov1alpha1.OpenBaoCluster,
	desired openbaov1alpha1.OpenBaoClusterStatus,
	owner client.FieldOwner,
) (openbaov1alpha1.OpenBaoClusterStatus, error) {
	if err := checkStatusIdentity(observed, live); err != nil {
		return openbaov1alpha1.OpenBaoClusterStatus{}, err
	}
	if owner == constants.FieldOwnerStatus {
		return retryHealthStatus(observed, live, desired)
	}
	if owner == constants.FieldOwnerWorkloadStatus {
		// Initialization is a fact about this cluster. Carry only new
		// confirmations and never clear flags confirmed by another pass.
		initialized, selfInitialized := newlyConfirmedInitialization(&observed.Status, &desired)
		if initialized && live.Status.Initialized {
			// Another pass recorded the initialization mode first. A later
			// self-init edit can produce an inert marker even on a cluster
			// initialized by the operator. Keep the published result and progress.
			return workloadStatus(&live.Status), nil
		}
		desired.Initialized = live.Status.Initialized || initialized
		desired.SelfInitialized = live.Status.SelfInitialized || selfInitialized
		progressChanged := !sameWorkloadProgress(&observed.Status, &live.Status)
		if (initialized || selfInitialized) && (live.Generation != observed.Generation || progressChanged) {
			// Carry the confirmation across the conflict. Omitting progress owned
			// by this field manager would clear it even on the same generation.
			progress := workloadStatus(&live.Status)
			progress.Initialized, progress.SelfInitialized = desired.Initialized, desired.SelfInitialized
			return progress, nil
		}
		if progressChanged && !sameWorkloadProgress(&desired, &live.Status) {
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

	// Omit an empty section so apply prunes our last observation. Applying
	// an empty object over its last field can leave a null value, which the
	// status schema rejects. A pointer to a measured zero is still a value.
	voters, server := cluster.Status.Voters, cluster.Status.OpenBao
	if voters != nil && *voters == (openbaov1alpha1.VoterStatus{}) {
		voters = nil
	}
	if server != nil && *server == (openbaov1alpha1.OpenBaoStatus{}) {
		server = nil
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
		Voters:             voters,
		OpenBao:            server,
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
		sameWorkloadProgress(&original.Status, &cluster.Status) {
		return nil
	}

	status := workloadStatus(&cluster.Status)
	if status.Workload == nil {
		status.Workload = &openbaov1alpha1.WorkloadControllerStatus{}
	}
	err := applyObservedStatus(ctx, reader, c, original, status, constants.FieldOwnerWorkloadStatus)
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
