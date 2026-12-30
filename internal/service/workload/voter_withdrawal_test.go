package workload

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const (
	readerBuild          = "earlier target with build metadata"
	readerAmbiguous      = "earlier target with ambiguous registration"
	reenableReaders      = "drained re-enabled"
	restoreBeforeScaleUp = "drained re-enabled on target"
)

func TestSingleVoterReaderRecoveryRequiresObservedPrefixHold(t *testing.T) {
	_, cluster, voters, _ := voterTemplateFixture(t)
	cluster.Generation = 2
	cluster.Spec.Replicas = 1
	voters.Spec.Replicas = ptr.To(int32(1))
	voters.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(1))
	voters.Status.Replicas, voters.Status.CurrentReplicas, voters.Status.ReadyReplicas = 1, 1, 1
	voters.Annotations = map[string]string{
		constants.AnnotationOpenBaoOwnerUID:      string(cluster.UID),
		constants.AnnotationVoterPrefixHold:      string(voters.UID),
		constants.AnnotationVoterTemplateVersion: "v" + cluster.Status.CurrentVersion,
		constants.AnnotationResolvedMainImage:    portworkload.OpenBaoContainerImage(&voters.Spec.Template.Spec),
		constants.AnnotationClusterGeneration:    "1",
	}
	held := readVoterTemplate(voters)
	require.True(t, held.canRestoreReaderImage(cluster))
	_, published := held.publication(cluster)
	require.False(t, published, "reader recovery must not authorize voter release")
	for name, change := range map[string]func(*appsv1.StatefulSet){
		"retained partition": func(s *appsv1.StatefulSet) { delete(s.Annotations, constants.AnnotationVoterPrefixHold) },
		"replaced set":       func(s *appsv1.StatefulSet) { s.UID = "next-set-uid" },
		"stale status":       func(s *appsv1.StatefulSet) { s.Generation++ },
		"released voter":     func(s *appsv1.StatefulSet) { *s.Spec.UpdateStrategy.RollingUpdate.Partition = 0 },
		"unready voter":      func(s *appsv1.StatefulSet) { s.Status.ReadyReplicas = 0 },
		"repair":             func(s *appsv1.StatefulSet) { s.Annotations[constants.AnnotationVoterTemplateRepair] = "pending-repair" },
		"other image": func(s *appsv1.StatefulSet) {
			s.Annotations[constants.AnnotationResolvedMainImage] = "example.test/other:2.7.2"
		},
		"other owner":    func(s *appsv1.StatefulSet) { s.OwnerReferences[0].UID = otherVoterOwner },
		"new generation": func(s *appsv1.StatefulSet) { s.Annotations[constants.AnnotationClusterGeneration] = "2" },
		"other version":  func(s *appsv1.StatefulSet) { s.Annotations[constants.AnnotationVoterTemplateVersion] = "1.0.0" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := voters.DeepCopy()
			change(changed)
			require.False(t, readVoterTemplate(changed).canRestoreReaderImage(cluster))
		})
	}
}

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
				constants.AnnotationVoterPrefixHold:      string(v.UID),
				constants.AnnotationVoterTemplateVersion: "v" + c.Status.CurrentVersion,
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

func TestWithdrawPrefixWithPublishedReaders(t *testing.T) {
	const restoreHardened = "restore Hardened"
	const earlierTarget = "earlier target"
	const registeredLate = "reader registered before patch"
	const keepHardened = "keep Hardened"
	const revertProfile = "restore Development"
	const restoredRevision = "restored"
	const drained = "drained"
	for _, change := range []string{
		"restore", "remove readers", revertProfile, keepHardened, restoreHardened,
		drained, "drained older image", "drained stale generation", "drained still registered", "drained terminating", reenableReaders, restoreBeforeScaleUp, "drained other owner",
		"stale request", "other owner", "partial rollout", "another version", "another image", "another reader image", "absent voter",
		earlierTarget, readerBuild, readerAmbiguous, registeredLate, "earlier target with missing Pod", "earlier target with no registration", "earlier target with another version",
		"earlier target with mixed images", "earlier target with old revision", "earlier target with another owner",
	} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			m, cluster, voters, _ := voterTemplateFixture(t)
			cluster.Spec.Image = portworkload.OpenBaoContainerImage(&voters.Spec.Template.Spec)
			pending := "example.test/bao@sha256:" + strings.Repeat("a", 64)
			cluster.Spec.Profile = api.ProfileDevelopment
			build := configureReaderBuild(m, cluster, change)
			if change == keepHardened || change == restoreHardened {
				cluster.Spec.Profile = api.ProfileHardened
			}
			if cluster.Spec.Profile == api.ProfileHardened || build {
				cluster.Spec.Image = "example.test/bao@sha256:" + strings.Repeat("b", 64)
				for i := range *voters.Spec.Replicas {
					voter := &corev1.Pod{}
					require.NoError(t, m.client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: fmt.Sprintf("%s-%d", voters.Name, i)}, voter))
					voter.Spec.Containers[0].Image = cluster.Spec.Image
					require.NoError(t, m.client.Update(ctx, voter))
				}
			}
			cluster.Generation = 2
			cluster.Spec.Replicas = 1
			cluster.Spec.ReadReplicas = readerRequestDuringWithdrawal(change)
			require.NoError(t, m.client.Update(ctx, cluster))
			voters.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
			voters.Annotations[constants.AnnotationVoterTemplateVersion] = "v" + cluster.Status.CurrentVersion
			voters.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + strings.Repeat("a", 64)
			voters.Annotations[constants.AnnotationResolvedMainImage] = pending
			voters.Annotations[constants.AnnotationClusterGeneration] = "1"
			voters.Spec.Template.Spec.Containers[0].Image = pending
			voters.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(3))
			if change == "partial rollout" {
				voters.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(2))
			}
			if change == "another version" {
				voters.Annotations[constants.AnnotationVoterTemplateVersion] = "2.7.5"
			}
			require.NoError(t, m.client.Update(ctx, voters))
			voters.Status.Replicas, voters.Status.CurrentReplicas, voters.Status.ReadyReplicas = 3, 3, 3
			voters.Status.ObservedGeneration = voters.Generation
			require.NoError(t, m.client.Status().Update(ctx, voters))
			pod := &corev1.Pod{}
			require.NoError(t, m.client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: "bao-2"}, pod))
			pod.Labels[appsv1.StatefulSetRevisionLabel] = voters.Status.CurrentRevision
			require.NoError(t, m.client.Update(ctx, pod))
			if change == "absent voter" {
				require.NoError(t, m.client.Delete(ctx, pod))
			}

			reads := voters.DeepCopy()
			reads.Labels = resourceidentity.Labels(cluster)
			reads.Labels[constants.LabelOpenBaoProfile] = string(api.ProfileDevelopment)
			if change == revertProfile || change == keepHardened || change == "stale request" {
				reads.Labels[constants.LabelOpenBaoProfile] = string(api.ProfileHardened)
				reads.Labels[constants.LabelOpenBaoDigestEnforcement] = constants.LabelValueDigestEnforcementRequired
			}
			reads.Name, reads.UID, reads.ResourceVersion = resourceidentity.ReadReplicaStatefulSetName(cluster), "readers", ""
			reads.Spec.Replicas = ptr.To(int32(2))
			reads.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(0))
			reads.Annotations = map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID), constants.AnnotationResolvedMainImage: pending}
			reads.Status = appsv1.StatefulSetStatus{ObservedGeneration: reads.Generation, CurrentRevision: "target", UpdateRevision: "target", Replicas: 2, CurrentReplicas: 2, ReadyReplicas: 2}
			if change == "other owner" {
				reads.OwnerReferences[0].UID = otherVoterOwner
			}
			if change == "another reader image" {
				reads.Spec.Template.Spec.Containers[0].Image = "other-image"
			}
			if change == restoreHardened {
				reads.Spec.Template.Spec.InitContainers = []corev1.Container{
					{Name: "other", Image: pending},
					{Name: configInitContainerName, Image: "example.test/init:dev", Args: []string{"reader"}},
				}
			}
			if strings.HasPrefix(change, earlierTarget) {
				earlier := "example.test/bao@sha256:" + strings.Repeat("c", 64)
				reads.Annotations[constants.AnnotationResolvedMainImage] = earlier
				reads.Spec.Template.Spec.Containers[0].Image = earlier
				seedEarlierReaders(t, m.client, reads, pod, cluster.Status.CurrentVersion, change)
			}
			empty := configureReaderDrain(cluster, reads, change)
			require.NoError(t, m.client.Create(ctx, reads))
			key := client.ObjectKeyFromObject(reads)
			if change == registeredLate {
				// A reader can finish starting while Workload rechecks the cluster.
				m.WithReader(registerReaderBeforePatch(t, m.client, reads, pod))
			}
			if change == "stale request" {
				newer := cluster.DeepCopy()
				newer.Spec.Profile = api.ProfileHardened
				newer.Generation++
				require.NoError(t, m.client.Update(ctx, newer))
			}
			desired := voters.DeepCopy()
			if change == restoreHardened {
				desired.Spec.Template.Spec.InitContainers = []corev1.Container{{
					Name: configInitContainerName, Image: "example.test/init@sha256:" + strings.Repeat("e", 64), Args: []string{"voter"},
				}}
			}
			if change == "another image" {
				desired.Spec.Template.Spec.Containers[0].Image = "other-image"
			} else {
				desired.Spec.Template.Spec.Containers[0].Image = cluster.Spec.Image
			}
			desired.Annotations[constants.AnnotationResolvedMainImage] = desired.Spec.Template.Spec.Containers[0].Image
			plan := assessVoters(cluster, voters, StatefulSetSpec{Replicas: cluster.Spec.Replicas})
			require.Equal(t, VoterChange{Replicas: 3, Action: WithdrawVoterUpgrade}, plan)
			count := plan.Replicas
			prepare := func() error {
				return m.prepareVoterTemplateRollout(ctx, cluster, StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: count}, voters, desired)
			}
			if change == restoreBeforeScaleUp {
				// Restore the reader template before publishing the voters. Keep the pool at zero.
				require.ErrorIs(t, prepare(), portworkload.ErrVoterTemplateRolloutPending)
				require.NoError(t, m.client.Get(ctx, key, reads))
				require.EqualValues(t, 0, *reads.Spec.Replicas)
				require.Equal(t, cluster.Spec.Image, portworkload.OpenBaoContainerImage(&reads.Spec.Template.Spec))
				reads.Status.ObservedGeneration = reads.Generation
				require.NoError(t, m.client.Status().Update(ctx, reads))
			}
			if empty {
				desired.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
				require.NoError(t, prepare())
				// The next pass can reconcile the requested reader count.
				refresh := assessVoters(cluster, desired, StatefulSetSpec{Replicas: cluster.Spec.Replicas}).RefreshOnly()
				require.False(t, refresh)
				return
			}
			require.ErrorIs(t, prepare(), portworkload.ErrVoterTemplateRolloutPending)
			live := &appsv1.StatefulSet{}
			require.NoError(t, m.client.Get(ctx, key, live))
			switch change {
			case "restore", "remove readers", revertProfile, keepHardened, restoreHardened, earlierTarget, readerBuild:
			default:
				require.Equal(t, reads.ResourceVersion, live.ResourceVersion)
				return
			}
			expect := reads.DeepCopy()
			if change == revertProfile {
				expect.Labels[constants.LabelOpenBaoProfile] = string(api.ProfileDevelopment)
				delete(expect.Labels, constants.LabelOpenBaoDigestEnforcement)
			}
			if change == restoreHardened {
				expect.Labels[constants.LabelOpenBaoProfile] = string(api.ProfileHardened)
				expect.Labels[constants.LabelOpenBaoDigestEnforcement] = constants.LabelValueDigestEnforcementRequired
				expect.Spec.Template.Spec.InitContainers[1].Image = desired.Spec.Template.Spec.InitContainers[0].Image
			}
			require.Equal(t, expect.Labels, live.Labels)
			expect.Spec.Template.Spec.Containers[0].Image = cluster.Spec.Image
			expect.Annotations[constants.AnnotationResolvedMainImage] = cluster.Spec.Image
			require.Equal(t, expect.Spec, live.Spec)
			require.Equal(t, expect.Annotations, live.Annotations)
			require.ErrorIs(t, prepare(), portworkload.ErrVoterTemplateRolloutPending)
			for i := range *live.Spec.Replicas {
				reader := pod.DeepCopy()
				reader.Name = fmt.Sprintf("%s-%d", live.Name, i)
				reader.UID, reader.ResourceVersion = types.UID(reader.Name), ""
				reader.Labels[appsv1.StatefulSetRevisionLabel] = restoredRevision
				reader.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(live, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
				if strings.HasPrefix(change, earlierTarget) {
					require.NoError(t, m.client.Delete(ctx, reader))
				}
				require.NoError(t, m.client.Create(ctx, reader))
			}
			live.Status.CurrentRevision, live.Status.UpdateRevision = restoredRevision, restoredRevision
			live.Status.ObservedGeneration = live.Generation
			require.NoError(t, m.client.Status().Update(ctx, live))
			require.NoError(t, prepare())
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(voters), live))
			require.EqualValues(t, 3, portworkload.VoterPartition(live))
			require.EqualValues(t, 3, *live.Spec.Replicas)
		})
	}
}

func seedEarlierReaders(t *testing.T, c client.Client, reads *appsv1.StatefulSet, pod *corev1.Pod, version, change string) {
	t.Helper()
	for i := range *reads.Spec.Replicas {
		reader := pod.DeepCopy()
		reader.Name = fmt.Sprintf("%s-%d", reads.Name, i)
		reader.UID, reader.ResourceVersion = types.UID(reader.Name), ""
		reader.Labels[appsv1.StatefulSetRevisionLabel] = reads.Status.CurrentRevision
		reader.Labels[portopenbao.LabelVersion] = "v" + strings.Replace(version, "+", "-", 1)
		reader.Spec.Containers[0].Image = reads.Annotations[constants.AnnotationResolvedMainImage]
		reader.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(reads, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
		if i == 1 {
			switch change {
			case "earlier target with missing Pod":
				continue
			case "earlier target with no registration":
				delete(reader.Labels, portopenbao.LabelVersion)
			case "earlier target with another version":
				reader.Labels[portopenbao.LabelVersion] = "2.7.5"
			case "earlier target with mixed images":
				reader.Spec.Containers[0].Image = "another-image"
			case "earlier target with old revision":
				reader.Labels[appsv1.StatefulSetRevisionLabel] = "previous-reader-revision"
			case "earlier target with another owner":
				reader.OwnerReferences[0].UID = otherVoterOwner
			}
		}
		require.NoError(t, c.Create(t.Context(), reader))
	}
}

func readerRequestDuringWithdrawal(change string) *api.ReadReplicaConfig {
	if change == "remove readers" || (strings.HasPrefix(change, "drained") && change != reenableReaders && change != restoreBeforeScaleUp) {
		return nil
	}
	return &api.ReadReplicaConfig{Replicas: 1}
}

// configureReaderDrain returns whether the withdrawal can finish without
// waiting for a reader image change.
func configureReaderDrain(cluster *api.OpenBaoCluster, reads *appsv1.StatefulSet, change string) bool {
	if !strings.HasPrefix(change, "drained") {
		return false
	}
	reads.Spec.Replicas = ptr.To(int32(0))
	reads.Status = appsv1.StatefulSetStatus{ObservedGeneration: reads.Generation}
	switch change {
	case "drained":
		cluster.Status.ReadReplicas = &api.ReadReplicaStatus{Storage: api.ReadReplicaStorageStatus{BoundPVCs: 1}}
		return true
	case "drained older image":
		reads.Annotations[constants.AnnotationResolvedMainImage] = "earlier"
		reads.Spec.Template.Spec.Containers[0].Image = "earlier"
		return true
	case "drained stale generation":
		reads.Generation++
	case "drained still registered":
		cluster.Status.ReadReplicas = &api.ReadReplicaStatus{RegisteredReplicas: ptr.To(int32(1))}
	case "drained terminating":
		reads.Status.Replicas = 1
	case reenableReaders:
		reads.Annotations[constants.AnnotationResolvedMainImage] = cluster.Spec.Image
		reads.Spec.Template.Spec.Containers[0].Image = cluster.Spec.Image
		return true
	case restoreBeforeScaleUp:
		return true
	case "drained other owner":
		reads.OwnerReferences[0].UID = otherVoterOwner
	}
	return false
}

func TestSingleVoterPrefixLockBeforePublication(t *testing.T) {
	_, cluster, voters, _ := voterTemplateFixture(t)
	cluster.Generation = 3
	cluster.Spec.Replicas = 1
	cluster.Spec.Version = strings.TrimPrefix(cluster.Status.CurrentVersion, "v")
	cluster.Status.CurrentVersion = "v" + cluster.Spec.Version
	cluster.Spec.Image = "example.test/pending:" + cluster.Spec.Version
	voters.Spec.Replicas = ptr.To(int32(1))
	voters.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(1))
	voters.Status.Replicas, voters.Status.CurrentReplicas, voters.Status.ReadyReplicas = 1, 1, 1
	voters.Status.UpdateRevision = voters.Status.CurrentRevision
	voters.Status.UpdatedReplicas = 1
	voters.Annotations = map[string]string{
		constants.AnnotationOpenBaoOwnerUID:      string(cluster.UID),
		constants.AnnotationVoterPrefixHold:      string(voters.UID),
		constants.AnnotationVoterTemplateVersion: cluster.Status.CurrentVersion,
		constants.AnnotationResolvedMainImage:    portworkload.OpenBaoContainerImage(&voters.Spec.Template.Spec),
		constants.AnnotationClusterGeneration:    "2",
	}

	// The partition patch can succeed before the new voter template is applied.
	request := StatefulSetSpec{Replicas: 1, Image: cluster.Spec.Image}
	refresh := assessVoters(cluster, voters, request).RefreshOnly()
	require.False(t, refresh, "the initial partition lock must allow the new reader image")
	require.False(t, readVoterTemplate(voters).withdrawalRequested(cluster, cluster.Spec.Image))

	voters.Generation++
	require.True(t, readVoterTemplate(voters).withdrawalRequested(cluster, cluster.Spec.Image), "wait for observation")
	voters.Status.ObservedGeneration = voters.Generation
	voters.Status.UpdateRevision = rolloutNewRevision
	voters.Status.UpdatedReplicas = 0
	require.True(t, readVoterTemplate(voters).withdrawalRequested(cluster, cluster.Spec.Image), "a held target still protects the readers")
}

func registerReaderBeforePatch(t *testing.T, c client.Client, reads *appsv1.StatefulSet, voter *corev1.Pod) client.Reader {
	t.Helper()
	reader := voter.DeepCopy()
	reader.Name, reader.UID, reader.ResourceVersion = reads.Name+"-0", "pending-reader", ""
	reader.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(reads, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
	reader.Spec.Containers[0].Image = reads.Annotations[constants.AnnotationResolvedMainImage]
	reader.Status = corev1.PodStatus{Phase: corev1.PodPending}
	delete(reader.Labels, portopenbao.LabelVersion)
	require.NoError(t, c.Create(t.Context(), reader))
	observed, registered := false, false
	t.Cleanup(func() { require.True(t, registered) })
	return interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, live client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := live.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if key == client.ObjectKeyFromObject(reader) {
				observed = true
			}
			if _, ok := obj.(*api.OpenBaoCluster); ok && observed && !registered {
				reader.Labels[portopenbao.LabelVersion] = "2.7.99"
				require.NoError(t, live.Update(ctx, reader))
				registered = true
			}
			return nil
		},
	})
}

func configureReaderBuild(m *Manager, cluster *api.OpenBaoCluster, change string) bool {
	if change != readerBuild && change != readerAmbiguous {
		return false
	}
	cluster.Spec.Version = "2.7.2+build.1"
	cluster.Status.CurrentVersion = cluster.Spec.Version
	m.WithPodVersionReader(func(_ context.Context, _ client.Reader, c *api.OpenBaoCluster, name string) (string, error) {
		if change == readerAmbiguous && strings.HasSuffix(name, "-1") {
			return "2.7.2-build.1", nil
		}
		return c.Status.CurrentVersion, nil
	})
	return true
}
