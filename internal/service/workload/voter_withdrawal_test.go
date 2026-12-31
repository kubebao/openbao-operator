package workload

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestSingleVoterWithdrawalWithMissingReadSet(t *testing.T) {
	for _, change := range []string{
		"new pool", "remaining Pod", "remaining claim", "remaining peer", "missing peer address", "voter in another pool", "no leader", "unknown membership",
		"status lag", "ready reader", "registered reader", "bound claim",
	} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			m, c, v, raft := voterTemplateFixture(t)
			c.Generation = 2
			c.Spec.Replicas = 1
			c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
			v.Spec.Replicas = ptr.To(int32(1))
			v.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(1))
			v.Status.Replicas, v.Status.CurrentReplicas, v.Status.ReadyReplicas = 1, 1, 1
			desired := v.DeepCopy()
			v.Spec.Template.Spec.Containers[0].Image = "held-target"
			v.Annotations = map[string]string{
				constants.AnnotationOpenBaoOwnerUID:      string(c.UID),
				constants.AnnotationVoterTemplateVersion: "2.7.3",
				constants.AnnotationResolvedMainImage:    "held-target",
				constants.AnnotationClusterGeneration:    "1",
			}
			meta := metav1.ObjectMeta{Namespace: c.Namespace, Name: resourceidentity.ReadReplicaStatefulSetName(c) + "-0"}
			raft.configuration.Config.Servers = raft.configuration.Config.Servers[:1]
			raft.configuration.Config.Servers[0].Address = fmt.Sprintf("%s-0.%s.%s.svc:8201", v.Name, c.Name, c.Namespace)
			switch change {
			case "remaining Pod":
				require.NoError(t, m.client.Create(ctx, &corev1.Pod{ObjectMeta: meta}))
			case "remaining claim":
				meta.Name = dataVolumeName + "-" + meta.Name
				require.NoError(t, m.client.Create(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: meta}))
			case "missing peer address":
				raft.configuration.Config.Servers = append(raft.configuration.Config.Servers, portopenbao.RaftServer{NodeID: meta.Name})
			case "remaining peer":
				raft.configuration.Config.Servers = append(raft.configuration.Config.Servers, portopenbao.RaftServer{
					NodeID: meta.Name, Address: fmt.Sprintf("%s.%s.%s.svc:8201", meta.Name, c.Name, c.Namespace),
				})
				members, err := portopenbao.MembersByPod(c, raft.configuration)
				require.NoError(t, err)
				require.True(t, members.HasVoters(v.Name, 1), "voter coverage alone does not exclude a reader")
			case "voter in another pool":
				raft.configuration.Config.Servers[0].Address = "other-0.bao.ns.svc:8201"
			case "no leader":
				raft.configuration.Config.Servers[0].Leader = false
			case "unknown membership":
				raft.configuration = nil
			case "status lag":
				c.Status.ReadReplicas = &api.ReadReplicaStatus{HealthyReplicas: ptr.To(int32(1))}
			case "ready reader":
				c.Status.ReadReplicas = &api.ReadReplicaStatus{ReadyReplicas: ptr.To(int32(1))}
			case "registered reader":
				c.Status.ReadReplicas = &api.ReadReplicaStatus{RegisteredReplicas: ptr.To(int32(1))}
			case "bound claim":
				c.Status.ReadReplicas = &api.ReadReplicaStatus{Storage: api.ReadReplicaStorageStatus{BoundPVCs: 1}}
			}
			err := m.guardPoolsOnWithdrawal(ctx, c, readVoterTemplate(v), desired)
			if change == "new pool" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
			}
		})
	}
}

// Withdrawal never rolls a reader back. It waits until every reader runs the
// original image or the previous pool has drained.
func TestReadersBeforeWithdrawal(t *testing.T) {
	const original, next = "example.test/bao:original", "example.test/bao:target"
	for name, allowed := range map[string]bool{
		"original image": true, "drained": true, "drained original image before adding readers": true,
		"target image": false, "one reader on the target": false, "revision in progress": false,
		"drained target before adding readers": false, "drained but registered": false, "other owner": false,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			m, c, v, _ := voterTemplateFixture(t)
			c.Generation, c.Spec.Replicas = 2, 1
			c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 2}
			v.Spec.Replicas = ptr.To(int32(1))
			desired := v.DeepCopy()
			desired.Annotations[constants.AnnotationResolvedMainImage] = original
			v.Annotations = map[string]string{constants.AnnotationVoterTemplateVersion: "2.7.3"}
			reads := v.DeepCopy()
			reads.Name, reads.UID, reads.ResourceVersion = resourceidentity.ReadReplicaStatefulSetName(c), "readers", ""
			reads.Spec.Replicas = ptr.To(int32(2))
			reads.Annotations = map[string]string{constants.AnnotationOpenBaoOwnerUID: string(c.UID), constants.AnnotationResolvedMainImage: original}
			reads.Spec.Template.Spec.Containers[0].Image = original
			reads.Status = appsv1.StatefulSetStatus{ObservedGeneration: reads.Generation, CurrentRevision: "old", UpdateRevision: "old", Replicas: 2, CurrentReplicas: 2, ReadyReplicas: 2}
			drain := func() {
				reads.Spec.Replicas = ptr.To(int32(0))
				reads.Status = appsv1.StatefulSetStatus{ObservedGeneration: reads.Generation}
			}
			target := func() {
				reads.Annotations[constants.AnnotationResolvedMainImage] = next
				reads.Spec.Template.Spec.Containers[0].Image = next
			}
			switch name {
			case "drained":
				drain()
				target()
				c.Spec.ReadReplicas = nil
			case "drained original image before adding readers":
				drain()
			case "drained target before adding readers":
				drain()
				target()
			case "drained but registered":
				drain()
				c.Spec.ReadReplicas = nil
				c.Status.ReadReplicas = &api.ReadReplicaStatus{RegisteredReplicas: ptr.To(int32(1))}
			case "target image":
				target()
			case "revision in progress":
				reads.Status.UpdateRevision = next
			case "other owner":
				reads.OwnerReferences[0].UID = otherVoterOwner
			}
			require.NoError(t, m.client.Create(ctx, reads))
			for i := range *reads.Spec.Replicas {
				reader := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
					Name: fmt.Sprintf("%s-%d", reads.Name, i), Namespace: reads.Namespace, UID: "reader",
					Labels:          map[string]string{appsv1.StatefulSetRevisionLabel: "old"},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(reads, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
				}, Spec: *reads.Spec.Template.Spec.DeepCopy()}
				if name == "one reader on the target" && i == 1 {
					reader.Spec.Containers[0].Image = next
				}
				reader.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
				require.NoError(t, m.client.Create(ctx, reader))
			}
			err := m.guardPoolsOnWithdrawal(ctx, c, readVoterTemplate(v), desired)
			if allowed {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, portworkload.ErrVoterTemplateRolloutPending)
		})
	}
}
