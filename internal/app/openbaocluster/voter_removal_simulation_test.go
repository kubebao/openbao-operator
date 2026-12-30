package openbaocluster

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	bao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/test/lifecycle/history"
	"github.com/kubebao/openbao-operator/test/lifecycle/membership"
	"github.com/kubebao/openbao-operator/test/simulation"
)

func TestVoterRemovalSimulation(t *testing.T) {
	t.Run("three to two after lost reply", func(t *testing.T) {
		w := newRemovalWorld(t, 3, false)
		w.until(func() bool { return len(w.removals) > 0 })
		w.depart()
		w.restart()
		w.healthUnavailable = true
		w.until(func() bool { return w.healthBlocked })
		require.Empty(t, w.writes)
		require.Equal(t, []string{"example-0", "example-1"}, w.view.Voters)

		// A capture gap differs from a known failed health read. Inserting a
		// count attempt here must fail even if the next attempt succeeds.
		early := w.view
		require.Equal(t, history.Fail, membership.CheckRemoval(heldVoters, 3, early))
		early.Gap = true
		require.Equal(t, history.Inconclusive, membership.CheckRemoval(heldVoters, 3, early))

		w.healthUnavailable = false
		w.withdraw = true
		w.until(func() bool { return !w.withdraw })
		require.EqualValues(t, 3, w.cluster().Spec.Replicas)
		w.nextDecision()
		require.Empty(t, w.writes, "the request was withdrawn during confirmation")
		w.updateCluster(func(c *api.OpenBaoCluster) { c.Spec.Replicas = 2 })
		w.restart()
		w.finish()
		require.Equal(t, []string{"example-2"}, w.removals)
		require.Len(t, w.writes, 1)
	})

	t.Run("two to one needs a new acknowledgement", func(t *testing.T) {
		w := newRemovalWorld(t, 2, false)
		w.until(func() bool { return len(w.removals) > 0 })
		w.restart()
		// Both Pods still report Ready. The survivor cannot establish the
		// old majority, even after the operator's next scheduled observation.
		for range 2 {
			w.absent = false
			w.until(func() bool { return w.absent })
			require.Empty(t, w.writes)
			require.Equal(t, []string{"example-1"}, w.removals)
		}
		w.raft.peers[w.victim] = true // external recovery restores the original membership
		w.finish()
		require.Equal(t, []string{"example-1", "example-1"}, w.removals)
		require.Len(t, w.writes, 1)
		require.Equal(t, w.victim, w.writes[0].Acknowledged)
	})

	t.Run("four to three with frozen upgrade", func(t *testing.T) {
		w := newRemovalWorld(t, 4, true)
		// An older operator already removed this voter under a full partition.
		delete(w.raft.peers, w.victim)
		w.until(func() bool { return len(w.view.Voters) == 3 })
		require.Empty(t, w.writes, "departing Pod still reports Ready")
		w.depart()
		w.rejectPatch = true
		w.until(func() bool { return len(w.writes) > 0 })
		require.EqualValues(t, 4, *w.set(heldVoters).Spec.Replicas)
		w.restart()
		w.finish()
		require.Empty(t, w.removals)
		require.Len(t, w.writes, 2, "one rejected write and one committed write")
		require.Equal(t, w.initial.Annotations, w.set(heldVoters).Annotations)
	})
}

// Raft membership and the API store survive a restart. The operator sees
// only the replies delivered in its current pass.
type removalWorld struct {
	*heldFixture
	client.Client
	schedule *simulation.Schedule
	initial  *appsv1.StatefulSet
	victim   string

	view     membership.RemovalEvidence
	removals []string
	writes   []membership.RemovalEvidence

	healthUnavailable, healthBlocked bool
	absent, withdraw                 bool
	rejectPatch, committed           bool
}

func newRemovalWorld(t *testing.T, from int32, frozen bool) *removalWorld {
	t.Helper()
	f := newHeldFixture(t, func(o *heldObjects) {
		o.cluster.Spec.Maintenance = nil
		o.cluster.Spec.Replicas = from - 1
		o.cluster.Spec.ReadReplicas = nil
		*o.reads.Spec.Replicas = 0
		settleHeldPool(o.reads)
		*o.voters.Spec.Replicas = from
		settleHeldPool(o.voters)
		if frozen {
			(&scaleDownResumeFixture{cluster: o.cluster, voters: o.voters}).freezeVoters()
			*o.voters.Spec.UpdateStrategy.RollingUpdate.Partition = from
			o.voters.Status.UpdatedReplicas = 0
		}
	})
	w := &removalWorld{
		heldFixture: f, Client: f.c, initial: f.set(heldVoters), victim: fmt.Sprintf("%s-%d", heldVoters, from-1),
	}
	for i := range from {
		pod := &corev1.Pod{}
		w.get(fmt.Sprintf("%s-%d", heldVoters, i), pod)
		pod.Labels[appsv1.StatefulSetRevisionLabel] = w.initial.Status.CurrentRevision
		require.NoError(t, w.c.Update(t.Context(), pod))
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		require.NoError(t, w.c.Status().Update(t.Context(), pod))
	}
	w.schedule = simulation.New(time.Unix(0, 0).UTC(), func(*simulation.Schedule) simulation.Controllers {
		r := NewInfraReconciler(InfraDependencies{
			Kubernetes: InfraKubernetesRuntime{Client: w, APIReader: w, Scheme: w.Scheme()},
			ScaleDown:  InfraScaleDownRuntime{Runtime: w, Membership: w},
		})
		return simulation.Controllers{"infra": func() (time.Duration, error) {
			w.view = membership.RemovalEvidence{}
			result, err := r.Reconcile(t.Context(), logr.Discard(), w.cluster())
			if w.committed && errors.Is(err, simulation.ErrResponseLost) {
				return 0, nil // the scenario restarts the operator at this point
			}
			return result.RequeueAfter, err
		}}
	})
	require.NoError(t, w.schedule.Trigger(0, "infra"))
	return w
}

func (w *removalWorld) restart() {
	w.t.Helper()
	w.schedule.Restart()
	require.NoError(w.t, w.schedule.Trigger(0, "infra"))
}

func (w *removalWorld) until(done func() bool) {
	w.t.Helper()
	limits := simulation.Limits{MaxDuration: time.Minute, MaxEvents: 10, MaxReconciles: 10}
	err := w.schedule.RunUntil(limits, done)
	require.NoError(w.t, err, "schedule: %+v", w.schedule.Trace())
	want := w.initial.Spec.DeepCopy()
	if w.committed {
		*want.Replicas--
	}
	require.Equal(w.t, *want, w.set(heldVoters).Spec)
}

func (w *removalWorld) nextDecision() {
	w.t.Helper()
	before := len(w.schedule.Trace())
	w.until(func() bool { return len(w.schedule.Trace()) > before })
}

func (w *removalWorld) finish() {
	w.t.Helper()
	w.until(func() bool { return w.committed })
	// The API committed the count but lost its reply. Restart before the
	// StatefulSet controller has observed the new count.
	w.restart()
	w.nextDecision()
	require.NotContains(w.t, w.raft.peers, w.victim)
	for _, e := range w.writes {
		require.Equal(w.t, history.Pass, membership.CheckRemoval(heldVoters, *w.initial.Spec.Replicas, e), "%+v", e)
	}
}

func (w *removalWorld) depart() {
	w.t.Helper()
	pod := &corev1.Pod{}
	w.get(w.victim, pod)
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(w.t, w.c.Status().Update(w.t.Context(), pod))
	sts := w.set(heldVoters)
	sts.Status.ReadyReplicas--
	sts.Status.AvailableReplicas--
	require.NoError(w.t, w.c.Status().Update(w.t.Context(), sts))
}

func (w *removalWorld) PrepareScaleDown(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster,
	name string, from, to int32, check func(context.Context) error,
) (bool, error) {
	live := w.set(heldVoters)
	require.Equal(w.t, w.initial.UID, live.UID)
	require.Equal(w.t, live.Name, name)
	require.Equal(w.t, *live.Spec.Replicas, from)
	require.Equal(w.t, from-1, to)
	removed, err := w.raft.PrepareScaleDown(ctx, logger, cluster, name, from, to, func(ctx context.Context) error {
		if err := check(ctx); err != nil {
			return err
		}
		w.removals = append(w.removals, fmt.Sprintf("%s-%d", name, from-1))
		return nil
	})
	if !removed || err != nil {
		w.absent = err == nil
		return false, err
	}
	if len(w.removals) == 1 {
		return false, simulation.ErrResponseLost
	}
	w.view.Acknowledged = w.removals[len(w.removals)-1]
	return true, nil
}

func (w *removalWorld) ReadRaftConfiguration(
	context.Context, logr.Logger, *api.OpenBaoCluster,
) (*bao.RaftConfigurationResponse, error) {
	out := &bao.RaftConfigurationResponse{}
	w.view.Voters = slices.Sorted(maps.Keys(w.raft.peers))
	for _, name := range w.view.Voters {
		out.Config.Servers = append(out.Config.Servers, bao.RaftServer{
			NodeID: name, Address: name + ".example.default.svc:8201", Voter: true, Leader: name == "example-0",
		})
	}
	return out, nil
}

func (w *removalWorld) ReadRaftAutopilotState(
	context.Context, logr.Logger, *api.OpenBaoCluster,
) (*bao.RaftAutopilotStateResponse, error) {
	w.view.Healthy = nil
	if w.healthUnavailable {
		w.healthBlocked = true
		return nil, context.DeadlineExceeded
	}
	if w.withdraw {
		w.updateCluster(func(c *api.OpenBaoCluster) { c.Spec.Replicas = *w.initial.Spec.Replicas })
		w.withdraw = false
	}
	out := &bao.RaftAutopilotStateResponse{Leader: "example-0", Servers: map[string]bao.RaftAutopilotServerState{}}
	w.view.Healthy = slices.Sorted(maps.Keys(w.raft.peers))
	for _, name := range w.view.Healthy {
		out.Servers[name] = bao.RaftAutopilotServerState{
			ID: name, Address: name + ".example.default.svc:8201", Healthy: true,
		}
	}
	return out, nil
}

func (w *removalWorld) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	sts, ok := obj.(*appsv1.StatefulSet)
	if !ok {
		return w.Client.Patch(ctx, obj, patch, opts...)
	}
	w.writes = append(w.writes, w.view)
	live := w.set(heldVoters)
	require.Equal(w.t, w.initial.UID, live.UID)
	require.Equal(w.t, live.UID, sts.UID)
	require.Equal(w.t, live.ResourceVersion, sts.ResourceVersion)
	// Evaluate even a rejected attempt against an isolated copy. Only the
	// count can change. A second submission against a new version must fail.
	probe := fake.NewClientBuilder().WithScheme(w.Scheme()).WithObjects(live.DeepCopy()).Build()
	result := sts.DeepCopy()
	require.NoError(w.t, probe.Patch(ctx, result, patch, opts...))
	want := live.Spec.DeepCopy()
	*want.Replicas--
	require.Equal(w.t, *want, result.Spec)
	require.Equal(w.t, live.UID, result.UID)
	require.Equal(w.t, live.Annotations, result.Annotations)
	require.Equal(w.t, live.Labels, result.Labels)
	require.True(w.t, apierrors.IsConflict(probe.Patch(ctx, sts.DeepCopy(), patch, opts...)), "stale count accepted")
	if w.rejectPatch {
		w.rejectPatch = false
		return context.DeadlineExceeded
	}
	if err := w.Client.Patch(ctx, sts.DeepCopy(), patch, opts...); err != nil {
		return err
	}
	w.committed = true
	return simulation.ErrResponseLost
}
