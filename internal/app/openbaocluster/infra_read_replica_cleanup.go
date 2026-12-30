package openbaocluster

import (
	"context"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func (r *infraReconciler) reconcileDisabledReadReplicas(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, reads guardedStatefulSet,
) (bool, error) {
	workloadManager := r.newWorkloadManager()
	readSpec := reads.spec

	if reads.sts != nil {
		if reads.shrinking() {
			if err := resourceownership.RequireOwnerProof("scale workload StatefulSet", reads.sts, cluster); err != nil {
				return false, err
			}
			// Only the scale-down path can remove a peer and commit the count.
			return true, nil
		}
		if readSpec.Replicas != 0 || !portworkload.CurrentReplicasReady(reads.sts) {
			logger.Info(
				"Read replicas are disabled; waiting for read StatefulSet to drain before cleanup",
				"statefulset", readSpec.Name,
				"appliedReplicas", readSpec.Replicas,
			)
			return true, nil
		}

		if err := workloadManager.DeleteStatefulSetIfExists(ctx, logger, cluster, readSpec); err != nil {
			return false, err
		}
	}

	// A later request for readers creates a new pool. A retained claim
	// from the drained pool must not authorize its recreation.
	if installed := cluster.Status.Installation(); installed != nil {
		installed.Readers = nil
	}
	if err := workloadManager.DeleteConfigMapIfExists(ctx, logger, cluster, readSpec); err != nil {
		return false, err
	}

	return false, nil
}
