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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
		lost := w.loseRemovalReply("example-2", "example-0", "example-1")
		w.depart()
		w.restart()
		w.healthUnavailable = true
		w.until(func() bool { return w.pass.healthErr != nil || w.view.Healthy != nil })
		require.ErrorIs(t, w.pass.healthErr, context.DeadlineExceeded, "first health read after restart")
		w.requireExposure(lost)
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
		require.Equal(t, lost.applied, w.view.Healthy, "retained voters after health recovery")
		require.EqualValues(t, 3, w.cluster().Spec.Replicas)
		w.nextDecision()
		require.Empty(t, w.writes, "the request was withdrawn during confirmation")
		w.updateCluster(func(c *api.OpenBaoCluster) { c.Spec.Replicas = 2 })
		w.restart()
		w.finish()
		require.Equal(t, []string{"example-2"}, w.removals)
		require.Len(t, w.writes, 1)
		require.Equal(t, membership.RemovalEvidence{Voters: lost.applied, Healthy: lost.applied}, w.writes[0])
	})

	t.Run("two to one needs a new acknowledgement", func(t *testing.T) {
		w := newRemovalWorld(t, 2, false)
		lost := w.loseRemovalReply("example-1", "example-0")
		w.restart()
		// Both Pods still report Ready. The survivor cannot establish the
		// old majority, even after the operator's next scheduled observation.
		for range 2 {
			w.nextRemovalCheck()
			require.NoError(t, w.pass.reply)
			require.Nil(t, w.pass.applied, "expected the peer to remain absent until external recovery")
			w.requireExposure(lost)
			require.Empty(t, w.writes)
			require.Equal(t, []string{"example-1"}, w.removals)
		}
		w.raft.peers[w.victim] = true // external recovery restores the original membership
		require.Equal(t, []string{"example-0", "example-1"}, w.peers(), "external rejoin")
		w.finish()
		require.Equal(t, lost.applied, w.peers())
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
		require.ErrorIs(t, w.pass.countReply, context.DeadlineExceeded, "count patch rejected before delivery")
		require.EqualValues(t, 4, *w.set(heldVoters).Spec.Replicas)
		w.restart()
		w.finish()
		require.Empty(t, w.removals)
		require.Len(t, w.writes, 2, "one rejected write and one committed write")
		require.Equal(t, w.initial.Annotations, w.set(heldVoters).Annotations)
	})
}

// A pass binds the replies seen by one reconciler to its scheduler dispatch.
// Only the Raft fixture can report which peers remain immediately after a removal.
type removalPass struct {
	actor            *infraReconciler
	event            simulation.Event
	checked          bool
	applied          []string
	reply, healthErr error
	countReply       error
}

// Raft membership and the API store survive a restart. The operator sees
// only the replies delivered in its current pass.
type removalWorld struct {
	*heldFixture
	client.Client
	schedule *simulation.Schedule
	initial  *appsv1.StatefulSet
	victim   string

	pass     removalPass
	view     membership.RemovalEvidence
	removals []string
	writes   []membership.RemovalEvidence

	loseReply, healthUnavailable     bool
	withdraw, rejectPatch, committed bool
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
			event := w.schedule.Current()
			require.Equal(t, w.schedule.Process(), event.Process)
			if w.pass.actor != nil && event.Process != w.pass.event.Process {
				require.NotSame(t, w.pass.actor, r, "reused the previous reconciler after restart")
			}
			w.pass = removalPass{actor: r, event: event}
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

func (w *removalWorld) nextRemovalCheck() {
	w.t.Helper()
	previous := w.pass.event.ID
	w.until(func() bool { return w.pass.event.ID != previous && w.pass.checked })
}

func (w *removalWorld) loseRemovalReply(peer string, retained ...string) removalPass {
	w.t.Helper()
	require.Equal(w.t, append(slices.Clone(retained), peer), w.peers())
	w.loseReply = true
	w.nextRemovalCheck()
	require.Equal(w.t, []string{peer}, w.removals, "submitted removal")
	require.Equal(w.t, retained, w.pass.applied, "membership immediately after delivery")
	require.Equal(w.t, retained, w.peers(), "membership after the reply was lost")
	require.ErrorIs(w.t, w.pass.reply, simulation.ErrResponseLost)
	require.Empty(w.t, w.view.Acknowledged)
	require.Empty(w.t, w.writes, "count submitted without confirmation")
	return w.pass
}

func (w *removalWorld) requireExposure(lost removalPass) {
	w.t.Helper()
	require.Greater(w.t, w.pass.event.Process, lost.event.Process, "no restart before observation")
	require.NotSame(w.t, lost.actor, w.pass.actor, "reused the original reconciler")
	require.Equal(w.t, lost.applied, w.peers(), "membership repaired before observation")
	require.Equal(w.t, int32(len(lost.applied)), w.cluster().Spec.Replicas)
	require.Equal(w.t, w.initial.UID, w.set(heldVoters).UID)
	require.Empty(w.t, w.view.Acknowledged)
	require.Len(w.t, w.removals, 1, "another removal before recovery")
}

func (w *removalWorld) restart() {
	w.t.Helper()
	w.schedule.Restart()
	require.Greater(w.t, w.schedule.Process(), w.pass.event.Process, "restart did not advance process")
	require.NoError(w.t, w.schedule.Trigger(0, "infra"))
}

func (w *removalWorld) until(done func() bool) {
	w.t.Helper()
	limits := simulation.Limits{MaxDuration: time.Minute, MaxEvents: 10, MaxReconciles: 10}
	err := w.schedule.RunUntil(limits, done)
	require.NoError(w.t, err, "schedule: %+v", w.schedule.Trace())
	require.NotNil(w.t, w.pass.actor)
	require.Equal(w.t, w.schedule.Process(), w.pass.event.Process)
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
	require.ErrorIs(w.t, w.pass.countReply, simulation.ErrResponseLost, "lost count patch reply")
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

func (w *removalWorld) requireInstallation(cluster *api.OpenBaoCluster) {
	w.t.Helper()
	require.True(w.t, metav1.IsControlledBy(w.initial, cluster), "unexpected cluster UID %s", cluster.UID)
	installed := cluster.Status.Installation()
	require.NotNil(w.t, installed)
	require.NotNil(w.t, installed.Voters)
	require.Equal(w.t, string(w.initial.UID), installed.Voters.StatefulSetUID)
}

func (w *removalWorld) peers() []string {
	return slices.Sorted(maps.Keys(w.raft.peers))
}

func (w *removalWorld) PrepareScaleDown(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster,
	name string, from, to int32, check func(context.Context) error,
) (ack bool, reply error) {
	live := w.set(heldVoters)
	w.requireInstallation(cluster)
	require.Equal(w.t, w.initial.UID, live.UID)
	require.Equal(w.t, live.Name, name)
	require.Equal(w.t, *live.Spec.Replicas, from)
	require.Equal(w.t, from-1, to)
	require.Equal(w.t, cluster.Spec.Replicas, to)
	peer := fmt.Sprintf("%s-%d", name, from-1)
	// The check runs before deletion. Capture the change below that hook
	// and the actual reply at the return to the reconciler.
	var applied []string
	w.raft.after = func() { applied = w.peers() }
	defer func() {
		w.raft.after = nil
		w.pass.applied, w.pass.reply = applied, reply
		if ack {
			require.NoError(w.t, reply)
			require.NotNil(w.t, applied, "acknowledgement without a membership change")
			w.view.Acknowledged = peer
		}
	}()
	removed, err := w.raft.PrepareScaleDown(ctx, logger, cluster, name, from, to, func(ctx context.Context) error {
		if err := check(ctx); err != nil {
			return err
		}
		w.removals = append(w.removals, peer)
		return nil
	})
	w.pass.checked = true
	if !removed || err != nil {
		return false, err
	}
	if w.loseReply {
		w.loseReply = false
		return false, simulation.ErrResponseLost
	}
	return true, nil
}

func (w *removalWorld) ReadRaftConfiguration(
	_ context.Context, _ logr.Logger, cluster *api.OpenBaoCluster,
) (*bao.RaftConfigurationResponse, error) {
	w.requireInstallation(cluster)
	out := &bao.RaftConfigurationResponse{}
	voters := w.peers()
	for _, name := range voters {
		out.Config.Servers = append(out.Config.Servers, bao.RaftServer{
			NodeID: name, Address: name + ".example.default.svc:8201", Voter: true, Leader: name == "example-0",
		})
	}
	w.view.Voters = voters
	return out, nil
}

func (w *removalWorld) ReadRaftAutopilotState(
	_ context.Context, _ logr.Logger, cluster *api.OpenBaoCluster,
) (out *bao.RaftAutopilotStateResponse, err error) {
	w.requireInstallation(cluster)
	defer func() { w.pass.healthErr = err }()
	w.view.Healthy = nil
	if w.healthUnavailable {
		return nil, context.DeadlineExceeded
	}
	if w.withdraw {
		w.updateCluster(func(c *api.OpenBaoCluster) { c.Spec.Replicas = *w.initial.Spec.Replicas })
		w.withdraw = false
	}
	out = &bao.RaftAutopilotStateResponse{Leader: "example-0", Servers: map[string]bao.RaftAutopilotServerState{}}
	healthy := w.peers()
	for _, name := range healthy {
		out.Servers[name] = bao.RaftAutopilotServerState{
			ID: name, Address: name + ".example.default.svc:8201", Healthy: true,
		}
	}
	w.view.Healthy = healthy
	return out, nil
}

func (w *removalWorld) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) (reply error) {
	sts, ok := obj.(*appsv1.StatefulSet)
	if !ok {
		return w.Client.Patch(ctx, obj, patch, opts...)
	}
	// The reconciler can handle a lost reply internally. Record what
	// the client returned before that error is handled.
	defer func() { w.pass.countReply = reply }()
	w.writes = append(w.writes, w.view)
	live := w.set(heldVoters)
	require.Equal(w.t, w.initial.UID, live.UID)
	require.Equal(w.t, live.UID, sts.UID)
	require.Equal(w.t, live.ResourceVersion, sts.ResourceVersion)
	patch = requireReplicaDecrement(w.t, live, sts, patch)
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
