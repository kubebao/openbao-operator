package openbaocluster

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func (r *infraReconciler) reconcileDisabledReadReplicas(
	ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, reads guardedStatefulSet,
) (bool, error) {
	sts := reads.sts
	if sts != nil {
		if err := resourceownership.RequireOwnerProof("retire reader StatefulSet", sts, cluster); err != nil {
			return false, err
		}
		// Only the scale-down path can remove a peer and commit the count.
		if reads.spec.Replicas != 0 || !portworkload.CurrentReplicasReady(sts) || *sts.Spec.Replicas != 0 {
			logger.Info("Waiting for the reader StatefulSet to drain", "statefulset", sts.Name)
			return true, nil
		}
	}
	// Retire the recovery proof in a separate status write. A restart
	// after deletion must not tie new readers to the drained pool.
	if installed := cluster.Status.Installation(); installed != nil && installed.Readers != nil {
		installed.Readers = nil
		return true, nil
	}

	// Keep the configuration until deletion of the drained pool is observed.
	if sts != nil {
		return true, r.deleteRetiredReaderResource(ctx, cluster, sts)
	}
	cm := &corev1.ConfigMap{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ReadReplicaConfigMapName(cluster)}
	if err := r.deps.Kubernetes.Client.Get(ctx, key, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("read reader configuration %s: %w", key, err)
	}
	if err := resourceownership.RequireOwnerProof("delete reader configuration", cm, cluster); err != nil {
		return false, err
	}
	return false, r.deleteRetiredReaderResource(ctx, cluster, cm)
}

// Delete only the observed object. A new read by name could target an active pool.
func (r *infraReconciler) deleteRetiredReaderResource(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, obj client.Object,
) error {
	live, err := r.readTopology(ctx, cluster)
	if err != nil {
		return err
	}
	if installed := live.Status.Installation(); installed != nil && installed.Readers != nil {
		return errScaleDownChanged
	}
	uid, rv := obj.GetUID(), obj.GetResourceVersion()
	pre := client.Preconditions{UID: &uid, ResourceVersion: &rv}
	if err := r.deps.Kubernetes.Client.Delete(ctx, obj, pre); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete retired reader resource %s: %w", obj.GetName(), err)
	}
	return nil
}
