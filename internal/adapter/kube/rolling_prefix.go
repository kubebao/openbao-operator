package kube

import (
	"context"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// ObservePrefixRollout binds an idle rolling upgrade or backup decision to the
// current workload generation and its published voter images.
func ObservePrefixRollout(ctx context.Context, reader client.Reader, cluster *api.OpenBaoCluster) (portworkload.PrefixRollout, error) {
	sts := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: portworkload.StableVoterStatefulSetName(cluster)}
	err := reader.Get(ctx, key, sts)
	if !portworkload.NeedsVoterImageCheck(cluster, sts) {
		if portworkload.PrefixCorrectionPending(cluster, sts) {
			return portworkload.PrefixWaiting, nil
		}
		return portworkload.PrefixUnchanged, client.IgnoreNotFound(err)
	}
	if err != nil {
		return portworkload.PrefixWaiting, client.IgnoreNotFound(err)
	}
	if sts.DeletionTimestamp != nil || sts.Annotations[constants.AnnotationClusterGeneration] != strconv.FormatInt(cluster.Generation, 10) {
		return portworkload.PrefixWaiting, nil
	}
	if err := resourceownership.RequireOwnerProof("observe rolling image", sts, cluster); err != nil {
		return portworkload.PrefixWaiting, err
	}
	return portworkload.ComparePrefixRollout(cluster, sts, func(name string) (*corev1.Pod, error) {
		pod := &corev1.Pod{}
		if err := reader.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: name}, pod); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		return pod, nil
	})
}
