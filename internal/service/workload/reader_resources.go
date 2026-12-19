package workload

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// Bootstrap can create new PVCs only after the reduction. Check the
// existing template's required volumes without reading Secret contents.
func (m *Manager) checkReaderMounts(ctx context.Context, reads *appsv1.StatefulSet) error {
	for i := range reads.Spec.Template.Spec.Volumes {
		v := &reads.Spec.Template.Spec.Volumes[i]
		var kind, name string
		switch {
		case v.ConfigMap != nil && !ptr.Deref(v.ConfigMap.Optional, false):
			kind, name = "ConfigMap", v.ConfigMap.Name
		case v.Secret != nil && !ptr.Deref(v.Secret.Optional, false):
			kind, name = "Secret", v.Secret.SecretName
		case v.PersistentVolumeClaim != nil:
			kind, name = "PersistentVolumeClaim", v.PersistentVolumeClaim.ClaimName
		default:
			continue
		}
		metadata := &metav1.PartialObjectMetadata{}
		metadata.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind(kind))
		key := client.ObjectKey{Namespace: reads.Namespace, Name: name}
		if err := m.reader.Get(ctx, key, metadata); err != nil {
			return fmt.Errorf("check retained reader %s %s: %w", kind, key, err)
		}
		if metadata.DeletionTimestamp != nil {
			return fmt.Errorf("retained reader %s %s is terminating", kind, key)
		}
	}
	return nil
}

// Status can lag behind a deleted StatefulSet. Defer creation of the
// requested pool until after the voter reduction. Reject any remaining
// reader Pods, claims or Raft peers even when the status reports none.
func (m *Manager) confirmNoReaders(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, voters *appsv1.StatefulSet) error {
	set := resourceidentity.ReadReplicaStatefulSetName(cluster)
	for _, resource := range []struct{ kind, prefix string }{
		{"Pod", set}, {"PersistentVolumeClaim", dataVolumeName + "-" + set},
	} {
		list := &metav1.PartialObjectMetadataList{}
		list.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind(resource.kind + "List"))
		if err := m.reader.List(ctx, list, client.InNamespace(cluster.Namespace)); err != nil {
			return fmt.Errorf("check for remaining reader %s resources: %w", resource.kind, err)
		}
		for i := range list.Items {
			if _, found := resourceidentity.StatefulSetPodOrdinal(resource.prefix, list.Items[i].Name); found {
				return fmt.Errorf("waiting for reader %s %s to drain", resource.kind, list.Items[i].Name)
			}
		}
	}
	if m.raftMembership == nil {
		return fmt.Errorf("cannot confirm reader membership without the Raft configuration")
	}
	config, err := m.raftMembership.ReadRaftConfiguration(ctx, logger, cluster)
	if err != nil {
		return fmt.Errorf("check for remaining reader peers: %w", err)
	}
	if config == nil || len(config.Config.Servers) != int(*voters.Spec.Replicas) {
		return fmt.Errorf("cannot confirm voter-only Raft membership")
	}
	seen := make(map[int64]bool, len(config.Config.Servers))
	for _, peer := range config.Config.Servers {
		ordinal, ok := resourceidentity.StatefulSetPodOrdinal(voters.Name, peer.NodeID)
		if !peer.Voter || !ok || ordinal >= int64(*voters.Spec.Replicas) || seen[ordinal] {
			return fmt.Errorf("cannot confirm the remaining Raft members are the expected voters")
		}
		seen[ordinal] = true
	}
	return nil
}
