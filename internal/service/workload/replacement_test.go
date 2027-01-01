package workload

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

type rolloutLeader struct {
	target string
	calls  int
}

func (s *rolloutLeader) PrepareVoterStepDown(_ context.Context, _ *api.OpenBaoCluster, name string) (portopenbao.LeaderStepDown, error) {
	s.target = name
	return s, nil
}
func (s *rolloutLeader) StepDownLeader(context.Context) error {
	s.calls++
	return context.DeadlineExceeded
}

func setupReplacement(t *testing.T) (*Manager, *api.OpenBaoCluster, *appsv1.StatefulSet, *voterMembershipStub) {
	t.Helper()
	m, c, sts, observer := voterTemplateFixture(t)
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	sts.Spec.ServiceName = c.Name
	digest, err := portworkload.TemplateFingerprint(portworkload.StoredTemplate(&sts.Spec.Template))
	require.NoError(t, err)
	sts.Annotations[constants.AnnotationVoterRolloutTemplate] = digest
	sts.Annotations[constants.AnnotationVoterRolloutPending] = digest
	sts.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(c.UID)
	require.NoError(t, m.client.Update(t.Context(), sts))
	return m, c, sts, observer
}

func TestSelectReplacementSkipsHighestOrdinalLeader(t *testing.T) {
	ctx := t.Context()
	m, c, sts, raft := setupReplacement(t)
	pod := &corev1.Pod{}
	require.NoError(t, m.reader.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: "bao-2"}, pod))
	pod.Labels[appsv1.StatefulSetRevisionLabel] = previousRevision
	require.NoError(t, m.client.Update(ctx, pod))
	raft.configuration.Config.Servers[0].Leader = false
	raft.configuration.Config.Servers[2].Leader = true
	raft.state.Leader = "bao-2"

	var result portworkload.VoterRollout
	target, leader, err := m.selectReplacement(ctx, logr.Discard(), c, sts, &result)
	require.NoError(t, err)
	require.Empty(t, result.Completed)
	require.NotNil(t, target)
	require.Equal(t, "bao-1", target.Name)
	require.False(t, leader)
}

func TestSelectReplacementWaitsForPublishedVoter(t *testing.T) {
	ctx := t.Context()
	m, c, sts, raft := setupReplacement(t)
	raft.configuration.Config.Servers[0].Leader = false
	raft.configuration.Config.Servers[1].Leader = true
	raft.state.Leader = "bao-1"
	pod := &corev1.Pod{}
	require.NoError(t, m.reader.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: "bao-0"}, pod))
	require.NoError(t, m.client.Delete(ctx, pod))
	wait := func() {
		t.Helper()
		target, _, err := m.selectReplacement(ctx, logr.Discard(), c, sts, &portworkload.VoterRollout{})
		require.ErrorIs(t, err, portworkload.ErrVoterRolloutWaiting)
		require.Nil(t, target)
	}
	wait()
	pod.UID, pod.ResourceVersion = "new-0", ""
	pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, m.client.Create(ctx, pod))
	wait()

	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	require.NoError(t, m.client.Status().Update(ctx, pod))
	var result portworkload.VoterRollout
	target, leader, err := m.selectReplacement(ctx, logr.Discard(), c, sts, &result)
	require.NoError(t, err)
	require.Equal(t, []int32{2, 0}, result.Completed)
	require.NotNil(t, target)
	require.Equal(t, "bao-1", target.Name)
	require.True(t, leader)
}

func TestReplacementSurvivesLostDeleteAndLeadershipTransfer(t *testing.T) {
	ctx := t.Context()
	m, c, sts, raft := setupReplacement(t)
	base := m.client.(client.WithWatch)
	leader := &rolloutLeader{}
	var deletes []types.UID
	writer := interceptor.NewClient(base, interceptor.Funcs{Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		persisted := &appsv1.StatefulSet{}
		require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(sts), persisted))
		require.Equal(t, sts.UID, persisted.UID)
		pod := &corev1.Pod{}
		require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(obj), pod))
		require.Equal(t, string(pod.UID), persisted.Annotations[constants.AnnotationVoterReplacement])
		pre := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
		require.NotNil(t, pre)
		require.Equal(t, &pod.UID, pre.UID)
		require.Equal(t, &pod.ResourceVersion, pre.ResourceVersion)
		deletes = append(deletes, obj.GetUID())
		require.NoError(t, cl.Delete(ctx, obj, opts...))
		return context.DeadlineExceeded
	}})
	pass := func(fresh bool) {
		t.Helper()
		if fresh {
			for name, v := range raft.state.Servers {
				v.LastIndex++
				raft.state.Servers[name] = v
			}
		}
		// Only the API state survives the next pass.
		manager := NewManager(writer, testScheme, "").WithRaftMembershipReader(raft)
		manager.leaders = leader
		_, err := manager.ReconcileVoterRollout(ctx, logr.Discard(), c)
		require.NoError(t, err)
		require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	}
	old := &corev1.Pod{}
	key := client.ObjectKey{Name: "bao-1", Namespace: c.Namespace}
	require.NoError(t, base.Get(ctx, key, old))
	// Raft identifies bao-1 as a standby despite its stale active label.
	old.Labels[portopenbao.LabelActive] = "true"
	require.NoError(t, base.Update(ctx, old))
	for range 3 {
		pass(true)
	}
	require.Equal(t, []types.UID{old.UID}, deletes)
	require.Equal(t, string(old.UID), sts.Annotations[constants.AnnotationVoterReplacement])
	require.Zero(t, leader.calls)
	pass(true)
	require.True(t, apierrors.IsNotFound(base.Get(ctx, key, &corev1.Pod{})))
	require.Equal(t, string(old.UID), sts.Annotations[constants.AnnotationVoterReplacement])
	require.Len(t, deletes, 1)
	old.ResourceVersion, old.UID = "", "replacement"
	old.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
	require.NoError(t, base.Create(ctx, old))
	pass(true)
	require.Empty(t, sts.Annotations[constants.AnnotationVoterReplacement])
	// A replacement can be Ready while Raft still reports stale state.
	lagging := raft.state.Servers[old.Name]
	lagging.LastIndex = 1
	raft.state.Servers[old.Name] = lagging
	for range 3 {
		pass(true)
	}
	require.Zero(t, leader.calls)
	lagging.LastIndex = raft.state.Servers["bao-0"].LastIndex
	raft.state.Servers[old.Name] = lagging
	pass(true)
	pass(false)
	require.Zero(t, leader.calls)
	pass(true)
	require.Equal(t, "bao-0", leader.target)
	require.Equal(t, 1, leader.calls)
	pass(false)
	pass(false)
	require.Equal(t, 1, leader.calls, "a lost step-down reply needs fresh authority")
	require.Len(t, deletes, 1)
	raft.configuration.Config.Servers[0].Leader = false
	raft.configuration.Config.Servers[2].Leader = true
	raft.state.Leader = "bao-2"
	for range 3 {
		pass(true)
	}
	require.Equal(t, []types.UID{"bao-1", "bao-0"}, deletes)
}

func TestUnreadyReplacementAllowsCorrectionWithoutAnotherDelete(t *testing.T) {
	ctx := t.Context()
	m, c, sts, _ := setupReplacement(t)
	key := client.ObjectKey{Namespace: c.Namespace, Name: "bao-1"}
	pod := &corev1.Pod{}
	require.NoError(t, m.reader.Get(ctx, key, pod))
	sts.Annotations[constants.AnnotationVoterReplacement] = string(pod.UID)
	require.NoError(t, m.client.Update(ctx, sts))
	require.NoError(t, m.client.Delete(ctx, pod))
	pass := func() {
		t.Helper()
		result, err := m.ReconcileVoterRollout(ctx, logr.Discard(), c)
		require.NoError(t, err)
		require.Equal(t, constants.RequeueShort, result.RequeueAfter)
		require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	}
	pass()
	require.Equal(t, string(pod.UID), sts.Annotations[constants.AnnotationVoterReplacement])

	pod.UID, pod.ResourceVersion = "failed-replacement", ""
	pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, m.client.Create(ctx, pod))
	pass()
	require.Empty(t, sts.Annotations[constants.AnnotationVoterReplacement])
	pass()
	require.Empty(t, sts.Annotations[constants.AnnotationVoterReplacement])
	require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterRolloutPending])
	require.NoError(t, m.reader.Get(ctx, key, pod))
	require.Equal(t, types.UID("failed-replacement"), pod.UID)

	// A later edit can repair this Pod without waiting for it to become Ready.
	c.Generation++
	desired := sts.DeepCopy()
	desired.Spec.Template.Spec.Containers[0].Image = "corrected"
	spec := StatefulSetSpec{Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: *sts.Spec.Replicas}
	require.NoError(t, m.prepareOnDelete(ctx, c, spec, sts, desired, ""))
	require.NotEqual(t, sts.Annotations[constants.AnnotationVoterRolloutPending], desired.Annotations[constants.AnnotationVoterRolloutPending])
}

func TestOrdinaryRolloutRechecksLiveAuthority(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*api.OpenBaoCluster)
	}{
		{"paused", func(c *api.OpenBaoCluster) { c.Spec.Paused = true }},
		{"restore", func(c *api.OpenBaoCluster) {
			c.Annotations = map[string]string{constants.AnnotationRestoreHold: "restore"}
		}},
		{"backup", func(c *api.OpenBaoCluster) {
			c.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationBackup}
		}},
		{"new upgrade", func(c *api.OpenBaoCluster) { c.Status.Upgrade = &api.UpgradeProgress{ExecutionID: "other"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, c, sts, raft := setupReplacement(t)
			ctx := t.Context()
			for i := range 3 {
				if i == 2 {
					raft.onRead = func(kind string, _ *api.OpenBaoCluster) {
						if kind != sampleAutopilot {
							return
						}
						live := &api.OpenBaoCluster{}
						require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(c), live))
						tc.change(live)
						require.NoError(t, m.client.Update(ctx, live))
					}
				}
				for n, v := range raft.state.Servers {
					v.LastIndex++
					raft.state.Servers[n] = v
				}
				_, err := m.ReconcileVoterRollout(ctx, logr.Discard(), c)
				require.NoError(t, err)
			}
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
			require.Equal(t, "bao-1", sts.Annotations[constants.AnnotationVoterReplacement])
			pod := &corev1.Pod{}
			require.NoError(t, m.client.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: "bao-1"}, pod))
			require.Nil(t, pod.DeletionTimestamp)
		})
	}
}

func TestLegacyAdoptionRequiresSettledVoters(t *testing.T) {
	m, c, sts, _ := voterTemplateFixture(t)
	ctx := t.Context()
	sts.Spec.ServiceName = c.Name
	sts.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(c.UID)
	require.NoError(t, m.client.Update(ctx, sts))
	held, err := m.AdoptVoters(ctx, c, sts)
	require.True(t, held)
	require.ErrorContains(t, err, "previous controller")
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.NotNil(t, sts.Spec.UpdateStrategy.RollingUpdate)
	sts.Spec.UpdateStrategy.RollingUpdate = nil
	require.NoError(t, m.client.Update(ctx, sts))
	sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, CurrentRevision: previousRevision, UpdateRevision: previousRevision, Replicas: 3, ReadyReplicas: 3, CurrentReplicas: 3, UpdatedReplicas: 3}
	require.NoError(t, m.client.Status().Update(ctx, sts))
	_, err = m.AdoptVoters(ctx, c, sts)
	require.Error(t, err, "a counter cannot override a mixed Pod inventory")
	pod := &corev1.Pod{}
	require.NoError(t, m.reader.Get(ctx, client.ObjectKey{Name: "bao-2", Namespace: c.Namespace}, pod))
	pod.Labels[appsv1.StatefulSetRevisionLabel] = previousRevision
	require.NoError(t, m.client.Update(ctx, pod))
	before := sts.Spec.Template.DeepCopy()
	held, err = m.AdoptVoters(ctx, c, sts)
	require.NoError(t, err)
	require.True(t, held)
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	require.Equal(t, before, &sts.Spec.Template)
}

const previousRevision = "old"
