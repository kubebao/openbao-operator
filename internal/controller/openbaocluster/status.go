package openbaocluster

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	appopenbaocluster "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/observability"
)

// patchStatusSSA publishes the Health controller's observation for this generation.
func (r *OpenBaoClusterReconciler) patchStatusSSA(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	cluster.Status.ObservedGeneration = cluster.Generation
	if err := appopenbaocluster.PatchStatusOwnedFields(ctx, r.APIReader, r.Client, cluster); err != nil {
		return err
	}
	// Blocked policies clear Voters but preserve the legacy ready count.
	metrics := observability.NewClusterMetrics(cluster.Namespace, cluster.Name)
	metrics.SetReadyReplicas(cluster.Status.Voters)
	metrics.SetPhase(cluster.Status.Phase)
	return nil
}

func (r *OpenBaoClusterReconciler) updateStatusForPaused(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	now := metav1.Now()
	appopenbaocluster.ApplyPausedStatusPolicy(cluster, now)

	if err := r.patchStatusSSA(ctx, cluster); err != nil {
		return fmt.Errorf("failed to update status for paused OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}

	logger.Info("Updated status for paused OpenBaoCluster")
	return nil
}

func (r *OpenBaoClusterReconciler) updateStatusForProfileNotSet(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) error {
	now := metav1.Now()
	appopenbaocluster.ApplyProfileNotSetStatusPolicy(cluster, now)

	if err := r.patchStatusSSA(ctx, cluster); err != nil {
		return fmt.Errorf("failed to update status for missing profile on OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}

	logger.Info("Updated status for OpenBaoCluster missing profile")
	return nil
}

func (r *OpenBaoClusterReconciler) updateStatus(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (ctrl.Result, error) {
	if r.Applications == nil {
		return ctrl.Result{}, fmt.Errorf("OpenBaoCluster applications are not configured")
	}

	// Capture original state to check for changes (e.g. ReadyReplicas), but NOT for patching merge.
	original := cluster.DeepCopy()

	// Set prerequisite conditions before observed-state policy runs.
	r.Applications.ReconcilePrerequisiteConditions(ctx, cluster)

	// 1. Gather all observed state (API calls).
	state, err := r.Applications.GatherStatusState(ctx, logger, cluster)
	if err != nil {
		return ctrl.Result{}, err
	}

	// 2. Refresh admission state and apply normal status policy.
	now := metav1.Now()
	admissionStatus, refreshErr := r.ensureAdmissionStatusFresh(ctx)
	if refreshErr != nil {
		logger.Info("Failed to refresh admission dependency status during status reconciliation", "error", refreshErr)
	}
	if admissionStatus == nil {
		admissionStatus = r.currentAdmissionStatus()
	}
	policyResult := appopenbaocluster.ApplyStatusPolicy(logger, appopenbaocluster.StatusPolicyInput{
		Original:       original,
		Cluster:        cluster,
		State:          state,
		AdmissionState: admissionStatus,
		Now:            now,
	})
	// Publish metrics only after the status writer accepts this observation.
	if err := r.patchStatusSSA(ctx, cluster); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update status for OpenBaoCluster %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}

	clusterMetrics := observability.NewClusterMetrics(cluster.Namespace, cluster.Name)
	if cluster.Status.ReadReplicas != nil {
		clusterMetrics.SetReadReplicaCounts(
			cluster.Status.ReadReplicas.DesiredReplicas,
			cluster.Status.ReadReplicas.ReadyReplicas,
			cluster.Status.ReadReplicas.RegisteredReplicas,
			cluster.Status.ReadReplicas.HealthyReplicas,
		)
	} else {
		clusterMetrics.SetReadReplicaCounts(0, 0, 0, 0)
	}

	if appopenbaocluster.ShouldWarnSelfInitDisabled(cluster.Spec.SelfInit) {
		logger.Info("SECURITY WARNING: SelfInit is disabled - root token will be stored in Secret",
			"cluster_namespace", cluster.Namespace,
			"cluster_name", cluster.Name,
			"secret_name", cluster.Name+"-root-token")
	}

	logger.V(1).Info("Updated status for OpenBaoCluster",
		"readyReplicas", state.ReadyReplicas,
		"readReplicaReadyReplicas", state.ReadReplicaReadyReplicas,
		"phase", cluster.Status.Phase,
		"currentVersion", cluster.Status.CurrentVersion)

	return ctrl.Result{RequeueAfter: policyResult.RequeueAfter}, nil
}
