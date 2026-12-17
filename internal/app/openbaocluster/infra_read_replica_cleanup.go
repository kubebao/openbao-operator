package openbaocluster

import (
	"context"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func (r *infraReconciler) reconcileDisabledReadReplicas(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, readSpec workloadsvc.StatefulSetSpec, readCurrentSTS *appsv1.StatefulSet, readCurrentSTSFound bool) (bool, error) {
	workloadManager := r.newWorkloadManager()

	if readCurrentSTSFound {
		if readSpec.Replicas != 0 || !statefulSetSettledAtReplicas(readCurrentSTS, 0) {
			// reducePool owns every decrement. Never repeat a count change
			// from a stale observation while waiting for the reader drain.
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
