package rolling

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	openbaoapi "github.com/kubebao/openbao-operator/internal/platform/testutil/openbao"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

const (
	priorVoterImage      = "openbao:previous"
	oldRaftRevision      = "old"
	updatedRaftRevision  = "new"
	refreshedRaftContact = "500us"
)

type rollingMembershipStub struct {
	configuration *portopenbao.RaftConfigurationResponse
	state         *portopenbao.RaftAutopilotStateResponse
	observations  int
	afterRead     func()
}

func (s *rollingMembershipStub) ReadRaftConfiguration(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster) (*portopenbao.RaftConfigurationResponse, error) {
	return s.configuration, nil
}
func (s *rollingMembershipStub) ReadRaftAutopilotState(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster) (*portopenbao.RaftAutopilotStateResponse, error) {
	s.observations++
	if s.afterRead != nil {
		s.afterRead()
	}
	return s.state, nil
}

func rollingRaftConfig(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) *corev1.ConfigMap {
	const content = "fixture"
	config := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: resourceidentity.ConfigMapName(cluster), Namespace: cluster.Namespace,
			OwnerReferences: sts.OwnerReferences,
			Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
		},
		Data: map[string]string{"config.hcl": content},
	}
	sts.Spec.Template.Annotations = map[string]string{"openbao.org/config-hash": fmt.Sprintf("%x", sha256.Sum256([]byte(content)))}
	sts.Spec.Template.Spec.Volumes = []corev1.Volume{{
		Name: constants.VolumeConfig,
		VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: config.Name},
		}},
	}}
	return config
}

func rollingRaftFixture(t *testing.T, partition int32) (*Manager, *openbaov1alpha1.OpenBaoCluster, *appsv1.StatefulSet, *rollingMembershipStub) {
	t.Helper()
	scheme := newScheme()
	require.NoError(t, batchv1.AddToScheme(scheme))
	cluster := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: testNamespace, UID: "cluster", Generation: 1},
		Spec:   openbaov1alpha1.OpenBaoClusterSpec{Replicas: 3, Version: "2.7.2", Image: "openbao/openbao:2.7.2"},
		Status: openbaov1alpha1.OpenBaoClusterStatus{Initialized: true, CurrentVersion: "2.7.1", Upgrade: &openbaov1alpha1.UpgradeProgress{StartedAt: ptr.To(metav1.Now()), CurrentPartition: partition, TargetVersion: "2.7.2", FromVersion: "2.7.1"}}}
	for ordinal := int32(2); ordinal >= partition; ordinal-- {
		cluster.Status.Upgrade.CompletedPods = append(cluster.Status.Upgrade.CompletedPods, ordinal)
	}
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "bao", Namespace: testNamespace, UID: "set", Generation: 1,
		Annotations:     map[string]string{constants.AnnotationClusterGeneration: "1", constants.AnnotationVoterRolloutTemplate: "template"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))}},
		Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(3)), UpdateStrategy: appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType, RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: &partition}},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: cluster.Spec.Image}}}}},
		Status: appsv1.StatefulSetStatus{ObservedGeneration: 1, CurrentRevision: updatedRaftRevision, UpdateRevision: updatedRaftRevision, ReadyReplicas: 3, UpdatedReplicas: 3}}
	objects := []client.Object{withoutUpgradeStatus(cluster), sts, rollingRaftConfig(cluster, sts), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: cluster.Name + constants.SuffixTLSCA, Namespace: testNamespace}, Data: map[string][]byte{"ca.crt": []byte("test-ca")}}}
	observer := &rollingMembershipStub{configuration: &portopenbao.RaftConfigurationResponse{Config: portopenbao.RaftConfiguration{Index: 7}}, state: &portopenbao.RaftAutopilotStateResponse{Leader: "bao-0", Servers: map[string]portopenbao.RaftAutopilotServerState{}}}
	for ordinal := 0; ordinal < 3; ordinal++ {
		name := fmt.Sprintf("bao-%d", ordinal)
		labels := resourceidentity.VoterPodSelectorLabels(cluster)
		labels[appsv1.StatefulSetRevisionLabel] = updatedRaftRevision
		objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, UID: types.UID(name), Labels: labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: constants.ContainerBao, Image: cluster.Spec.Image}}},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}}})
		observer.configuration.Config.Servers = append(observer.configuration.Config.Servers, portopenbao.RaftServer{NodeID: name, Voter: true, Leader: ordinal == 0})
		observer.state.Voters = append(observer.state.Voters, name)
		observer.state.Servers[name] = portopenbao.RaftAutopilotServerState{ID: name, Healthy: true, NodeStatus: "alive", LastContact: "1ms", LastTerm: 3, LastIndex: 2000}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).Build()
	seedUpgradeStatus(t, c, cluster)
	m := newManagerWithClientFactory(c, scheme, nil, func(portopenbao.ClientConfig) (portopenbao.ClusterActions, error) {
		return &openbaoapi.MockClusterActions{IsHealthyFunc: func(context.Context) (bool, error) { return true, nil }}, nil
	}, nil).WithVoterRolloutGuard(workloadsvc.NewManager(c, scheme, "").WithRaftMembershipReader(observer)).
		WithAdminOpsStatusMutator(testAdminOpsMutator(c))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	return m, cluster, sts, observer
}

func retryOrderPod(t *testing.T, m *Manager, name string) *corev1.Pod {
	t.Helper()
	pod := &corev1.Pod{}
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKey{Namespace: testNamespace, Name: name}, pod))
	return pod
}

func priorRollingVoter(t *testing.T, m *Manager, name string) *corev1.Pod {
	t.Helper()
	target := retryOrderPod(t, m, name)
	target.Labels[appsv1.StatefulSetRevisionLabel] = oldRaftRevision
	target.Spec.Containers[0].Image = priorVoterImage
	require.NoError(t, m.client.Update(t.Context(), target))
	return target
}

// Count attempts by the rolling writer, including no-op patches. The workload
// guard keeps its own client for the persisted Raft observation.
func rollingPartitionPatches(m *Manager) *int {
	attempts := 0
	m.client = interceptor.NewClient(m.client.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*appsv1.StatefulSet); ok {
				attempts++
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	return &attempts
}

func TestRollingPartitionDoesNotReleaseNextVoterWhilePreviousVoterLags(t *testing.T) {
	m, cluster, sts, observer := rollingRaftFixture(t, 2)
	// Retain converged aggregate status: fresh Pod observations must still hold
	// the partition when a target is old and a returning peer is behind.
	for _, name := range []string{"bao-0", "bao-1"} {
		pod := &corev1.Pod{}
		require.NoError(t, m.client.Get(t.Context(), client.ObjectKey{Namespace: testNamespace, Name: name}, pod))
		pod.Labels[appsv1.StatefulSetRevisionLabel] = oldRaftRevision
		require.NoError(t, m.client.Update(t.Context(), pod))
	}
	peer := observer.state.Servers["bao-2"]
	peer.Healthy = false
	peer.LastIndex = 10
	observer.state.Servers["bao-2"] = peer
	labelRollingLeader(t, m, "bao-0")
	_, err := m.performPodByPodUpgrade(t.Context(), logr.Discard(), cluster)
	require.ErrorIs(t, err, errPartitionRetry)
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.Empty(t, cluster.Status.Upgrade.CompletedPods[1:])
}

func TestRollingStartKeepsExistingTemplateRolloutUnownedUntilNewTemplateIsPublished(t *testing.T) {
	m, cluster, sts, _ := rollingRaftFixture(t, 2)
	cluster.Status.Upgrade = nil
	cluster.Generation++
	err := m.startUpgradeExecutionIfNeeded(t.Context(), logr.Discard(), cluster, "")
	require.ErrorIs(t, err, errPartitionRetry)
	require.Nil(t, cluster.Status.Upgrade, "the outer AdminOps status writer must not persist an unstarted upgrade and stop the existing template rollout")
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
}

func TestRollingResumeRequiresRaftCatchupEvenWhenTargetIsAlreadyReady(t *testing.T) {
	m, cluster, sts, observer := rollingRaftFixture(t, 1)
	peer := observer.state.Servers["bao-2"]
	peer.Healthy = false
	peer.LastIndex = 10
	observer.state.Servers["bao-2"] = peer
	completed, err := m.performPodByPodUpgrade(t.Context(), logr.Discard(), cluster)
	require.False(t, completed)
	require.ErrorIs(t, err, errPartitionRetry)
	require.EqualValues(t, 1, cluster.Status.Upgrade.CurrentPartition)
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 1, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	jobs := &batchv1.JobList{}
	require.NoError(t, m.client.List(t.Context(), jobs))
	require.Empty(t, jobs.Items)
}

func TestRollingFinalPodUsesOneAllVoterConfirmation(t *testing.T) {
	for _, change := range []string{"restart", "Pod replaced", "leader changed"} {
		t.Run(change, func(t *testing.T) {
			m, cluster, sts, observer := rollingRaftFixture(t, 1)
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(int32(0))
			require.NoError(t, m.client.Update(t.Context(), sts))

			reconcile := func(wantComplete bool) {
				t.Helper()
				// Reload progress and recreate the guard for each reconciliation.
				require.NoError(t, m.reader.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
				manager := *m
				manager.WithVoterRolloutGuard(workloadsvc.NewManager(m.client, m.scheme, "").WithRaftMembershipReader(observer))
				before := observer.observations
				_, err := manager.reconcileUpgradeExecution(t.Context(), logr.Discard(), cluster)
				require.NoError(t, err)
				require.Equal(t, before+1, observer.observations)
				require.Equal(t, wantComplete, cluster.Status.Upgrade.CompletedAt != nil)
				if wantComplete {
					require.Equal(t, cluster.Status.Upgrade.TargetVersion, cluster.Status.CurrentVersion)
					require.Zero(t, cluster.Status.Upgrade.CurrentPartition)
					require.Equal(t, []int32{2, 1, 0}, cluster.Status.Upgrade.CompletedPods)
				} else {
					require.Equal(t, cluster.Status.Upgrade.FromVersion, cluster.Status.CurrentVersion)
					require.EqualValues(t, 1, cluster.Status.Upgrade.CurrentPartition)
					require.Equal(t, []int32{2, 1}, cluster.Status.Upgrade.CompletedPods)
				}
			}
			reconcile(false)

			switch change {
			case "Pod replaced":
				pod := &corev1.Pod{}
				require.NoError(t, m.client.Get(t.Context(), client.ObjectKey{Namespace: cluster.Namespace, Name: "bao-0"}, pod))
				require.NoError(t, m.client.Delete(t.Context(), pod))
				pod.UID = "replacement"
				pod.ResourceVersion = ""
				require.NoError(t, m.client.Create(t.Context(), pod))
			case "leader changed":
				observer.state.Leader = "bao-1"
				for i := range observer.configuration.Config.Servers {
					server := &observer.configuration.Config.Servers[i]
					server.Leader = server.NodeID == observer.state.Leader
					peer := observer.state.Servers[server.NodeID]
					peer.LastTerm++
					observer.state.Servers[server.NodeID] = peer
				}
			}
			for name, peer := range observer.state.Servers {
				peer.LastContact = refreshedRaftContact
				observer.state.Servers[name] = peer
			}
			if change != "restart" {
				reconcile(false)
				for name, peer := range observer.state.Servers {
					peer.LastContact = "250us"
					observer.state.Servers[name] = peer
				}
			}
			reconcile(true)
		})
	}
}

// A controller can restart after the patch committed but before its own
// checkpoint. Re-reading a ready voter must not re-arm an earlier partition.
func TestActivationObservesReleasedVoter(t *testing.T) {
	for _, tc := range []struct {
		name       string
		partition  int32
		superseded bool
	}{
		{name: "below ordinal", partition: 1},
		{name: "at ordinal", partition: 2},
		{name: "new execution after Raft read", partition: 1, superseded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			m, cluster, sts, observer := rollingRaftFixture(t, 3)
			sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(tc.partition)
			require.NoError(t, m.client.Update(ctx, sts))
			attempts := rollingPartitionPatches(m)
			complete, err := m.performPodByPodUpgrade(ctx, logr.Discard(), cluster)
			require.False(t, complete)
			require.ErrorIs(t, err, errPartitionRetry)
			require.Zero(t, *attempts)
			require.Empty(t, cluster.Status.Upgrade.CompletedPods)
			observer.refresh()
			if tc.superseded {
				observer.afterRead = func() {
					live := &openbaov1alpha1.OpenBaoCluster{}
					require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), live))
					live.Status.Upgrade.ExecutionID = "superseding-execution"
					require.NoError(t, m.client.Status().Update(ctx, live))
				}
			}
			complete, err = m.performPodByPodUpgrade(ctx, logr.Discard(), cluster)
			require.False(t, complete)
			require.Equal(t, 2, observer.observations)
			require.Zero(t, *attempts)
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
			require.Equal(t, tc.partition, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
			if tc.superseded {
				require.ErrorIs(t, err, errPartitionRetry)
				require.Empty(t, cluster.Status.Upgrade.CompletedPods)
				require.EqualValues(t, 3, cluster.Status.Upgrade.CurrentPartition)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []int32{2}, cluster.Status.Upgrade.CompletedPods)
			require.EqualValues(t, 2, cluster.Status.Upgrade.CurrentPartition)
		})
	}
}

func TestActivationRetainsOtherStrategyFields(t *testing.T) {
	ctx := t.Context()
	m, cluster, sts, observer := rollingRaftFixture(t, 2)
	one := intstr.FromInt32(1)
	sts.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable = &one
	require.NoError(t, m.client.Update(ctx, sts))
	attempts := rollingPartitionPatches(m)
	_, err := m.performPodByPodUpgrade(ctx, logr.Discard(), cluster)
	require.ErrorIs(t, err, errPartitionRetry)
	require.Zero(t, *attempts)
	observer.refresh()
	_, err = m.performPodByPodUpgrade(ctx, logr.Discard(), cluster)
	require.NoError(t, err)
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 1, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.Equal(t, &one, sts.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable)
	require.Equal(t, 1, *attempts)
}

// A stale active label can outlive a transfer. The authenticated membership
// must agree that the target is no longer leader before it can be released.
func TestActivationRequiresTransferredLeadership(t *testing.T) {
	ctx := t.Context()
	m, cluster, sts, observer := rollingRaftFixture(t, 1)
	priorRollingVoter(t, m, "bao-0")
	labelRollingLeader(t, m, "bao-1")
	for _, contact := range []string{"1ms", refreshedRaftContact} {
		for name, peer := range observer.state.Servers {
			peer.LastContact = contact
			observer.state.Servers[name] = peer
		}
		done, err := m.performPodByPodUpgrade(ctx, logr.Discard(), cluster)
		require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
		require.EqualValues(t, 1, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
		require.ErrorIs(t, err, errPartitionRetry)
		require.False(t, done)
	}
}

func labelRollingLeader(t *testing.T, m *Manager, leader string) {
	t.Helper()
	for _, name := range []string{"bao-0", "bao-1", "bao-2"} {
		pod := retryOrderPod(t, m, name)
		pod.Labels[portopenbao.LabelActive] = strconv.FormatBool(name == leader)
		require.NoError(t, m.client.Update(t.Context(), pod))
	}
}

// Kubernetes accepted the release, but the client never received the reply.
// A new reconciliation must wait for the released instance, without either
// rearming it or authorizing its successor.
func TestActivationObservesLostRelease(t *testing.T) {
	t.Run("timeout", func(t *testing.T) { checkLostRelease(t, context.DeadlineExceeded) })
	t.Run("response stream", func(t *testing.T) {
		checkLostRelease(t, fmt.Errorf("read response: %w", http2.StreamError{StreamID: 7, Code: http2.ErrCodeInternal}))
	})
}

func checkLostRelease(t *testing.T, lost error) {
	t.Helper()
	ctx := t.Context()
	m, cluster, sts, observer := rollingRaftFixture(t, 3)
	target := priorRollingVoter(t, m, "bao-2")
	labelRollingLeader(t, m, "bao-0")
	_, err := m.performPodByPodUpgrade(ctx, logr.Discard(), cluster)
	require.ErrorIs(t, err, errPartitionRetry)
	observer.refresh()
	patches := 0
	m.client = interceptor.NewClient(m.client.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			require.NoError(t, c.Patch(ctx, obj, patch, opts...))
			patches++
			return lost
		},
	})
	result, err := m.reconcileUpgradeExecution(ctx, logr.Discard(), cluster)
	require.NoError(t, err)
	require.NotZero(t, result.RequeueAfter)
	require.Nil(t, cluster.Status.Upgrade.Failure)
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	complete, err := m.performPodByPodUpgrade(ctx, logr.Discard(), cluster)
	require.NoError(t, err)
	require.False(t, complete)
	require.Equal(t, target.UID, retryOrderPod(t, m, target.Name).UID)
	require.Equal(t, 1, patches)
	require.EqualValues(t, 3, cluster.Status.Upgrade.CurrentPartition)
	require.Empty(t, cluster.Status.Upgrade.CompletedPods)
}

func (s *rollingMembershipStub) refresh() {
	for id, peer := range s.state.Servers {
		peer.LastContact = refreshedRaftContact
		s.state.Servers[id] = peer
	}
}

// A successful Raft read does not preserve the operator's authority to act.
func TestActivationRechecksRequest(t *testing.T) {
	for _, change := range []string{"pause", "new attempt", "restore hold", "pod recreated"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			m, cluster, sts, observer := rollingRaftFixture(t, 2)
			target := priorRollingVoter(t, m, "bao-1")
			labelRollingLeader(t, m, "bao-0")
			_, err := m.performPodByPodUpgrade(ctx, logr.Discard(), cluster)
			require.ErrorIs(t, err, errPartitionRetry)
			observer.refresh()
			observer.afterRead = func() {
				live := &openbaov1alpha1.OpenBaoCluster{}
				require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), live))
				switch change {
				case "pause":
					live.Spec.Paused = true
					require.NoError(t, m.client.Update(ctx, live))
				case "new attempt":
					live.Status.Upgrade.ExecutionID = "another-request"
					require.NoError(t, m.client.Status().Update(ctx, live))
				case "restore hold":
					live.Annotations = map[string]string{constants.AnnotationRestoreHold: "restore"}
					require.NoError(t, m.client.Update(ctx, live))
				case "pod recreated":
					pod := retryOrderPod(t, m, target.Name)
					require.NoError(t, m.client.Delete(ctx, pod))
					pod.UID, pod.ResourceVersion = "another-pod", ""
					require.NoError(t, m.client.Create(ctx, pod))
				}
			}
			done, err := m.performPodByPodUpgrade(ctx, logr.Discard(), cluster)
			require.Equal(t, 2, observer.observations)
			require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(sts), sts))
			require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
			require.ErrorIs(t, err, errPartitionRetry)
			require.False(t, done)
		})
	}
}

func TestRollingRaftGateUsesPublishedReplicasDuringScaleDown(t *testing.T) {
	m, cluster, sts, observer := rollingRaftFixture(t, 2)
	cluster.Spec.Replicas = 1
	peer := observer.state.Servers["bao-2"]
	peer.Healthy = false
	observer.state.Servers["bao-2"] = peer
	pod := &corev1.Pod{}
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKey{Namespace: cluster.Namespace, Name: "bao-1"}, pod))
	pod.Labels[appsv1.StatefulSetRevisionLabel] = oldRaftRevision
	require.NoError(t, m.client.Update(t.Context(), pod))
	require.ErrorIs(t, m.checkRaftVoterRollout(t.Context(), logr.Discard(), cluster, sts, pod, true), errPartitionRetry)
	labelRollingLeader(t, m, "bao-0")
	_, err := m.performPodByPodUpgrade(t.Context(), logr.Discard(), cluster)
	require.ErrorIs(t, err, errPartitionRetry)
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
}

func TestRollingStartLocksAndRecordsPublishedReplicas(t *testing.T) {
	cluster, objects := rollingLifecycleObjects(false)
	cluster.Spec.Replicas = 1
	for _, object := range objects {
		if sts, ok := object.(*appsv1.StatefulSet); ok {
			sts.Spec.Replicas = ptr.To(int32(3))
			setStartPublication(cluster, sts)
		}
	}
	c := fake.NewClientBuilder().WithScheme(newRollingEventTestScheme(t)).WithObjects(append(objects, cluster)...).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).Build()
	cached := interceptor.NewClient(c, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		err := c.Get(ctx, key, obj, opts...)
		if sts, ok := obj.(*appsv1.StatefulSet); ok && err == nil {
			sts.Spec.Replicas = ptr.To(int32(1)) // The cache has not observed all voters.
		}
		return err
	}})
	m := &Manager{client: cached, reader: c, adminOpsMutator: testAdminOpsMutator(c), voterRolloutGuard: renderingRetryGuard{}}
	require.NoError(t, m.startUpgradeExecutionIfNeeded(t.Context(), logr.Discard(), cluster, ""))
	require.EqualValues(t, 3, cluster.Status.Upgrade.CurrentPartition)
	sts := &appsv1.StatefulSet{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), sts))
	require.EqualValues(t, 3, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.EqualValues(t, 1, cluster.Spec.Replicas)
}

func TestRollingRaftGateSkipsOnlyPublishedSingleVoter(t *testing.T) {
	for _, actual := range []*int32{nil, ptr.To(int32(0)), ptr.To(int32(1))} {
		name := "unset"
		if actual != nil {
			name = fmt.Sprint(*actual)
		}
		t.Run(name, func(t *testing.T) {
			m, cluster, sts, _ := rollingRaftFixture(t, 2)
			m.voterRolloutGuard = nil
			sts.Spec.Replicas = actual
			require.NoError(t, m.client.Update(t.Context(), sts))
			err := m.checkRaftVoterRollout(t.Context(), logr.Discard(), cluster, sts, retryOrderPod(t, m, "bao-0"), true)
			if actual != nil && *actual == 1 {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, errPartitionRetry)
				_, err = m.performPodByPodUpgrade(t.Context(), logr.Discard(), cluster)
				require.ErrorIs(t, err, errPartitionRetry)
				require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
				require.EqualValues(t, 2, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
			}
		})
	}
}

func TestRollingRetryHoldsAllPublishedVotersDuringScaleDown(t *testing.T) {
	m, cluster, sts, _ := raftRetryFixture(t)
	cluster.Spec.Replicas = 1
	m.voterRolloutGuard = nil
	require.Error(t, m.resetRolloutPodsForRetry(t.Context(), logr.Discard(), cluster))
	require.NoError(t, m.client.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterRetryHold])
}
