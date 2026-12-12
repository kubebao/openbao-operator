package openbaocluster

import (
	"context"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func (r *infraReconciler) reconcileDisabledReadReplicas(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, reads guardedStatefulSet,
) (bool, error) {
	workloadManager := r.newWorkloadManager()
	readSpec := reads.spec

	if reads.sts != nil {
		if readSpec.Replicas != 0 || !statefulSetSettledAtReplicas(reads.sts, 0) {
			if err := workloadManager.ScaleStatefulSetIfExists(ctx, logger, cluster, readSpec, readSpec.Replicas); err != nil {
				return false, err
			}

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

	if err := workloadManager.DeleteConfigMapIfExists(ctx, logger, cluster, readSpec); err != nil {
		return false, err
	}

	return false, nil
}
