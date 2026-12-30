package openbaocluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/test/lifecycle"
	"github.com/kubebao/openbao-operator/test/lifecycle/history"
	"github.com/kubebao/openbao-operator/test/lifecycle/workload"
	"github.com/kubebao/openbao-operator/test/simulation"
)

var errMissingWakeup = errors.New("no Lifecycle reconciliation within 30s of voter recovery")

type rolloutScenario string

const (
	uninterrupted rolloutScenario = "uninterrupted"
	loseResponse  rolloutScenario = "lost response and restart"
	rejectPatch   rolloutScenario = "conflict before commit"
	loseWakeup    rolloutScenario = "lost wake-up"
	pauseRelease  rolloutScenario = "pause before release"
	delayReturn   rolloutScenario = "delayed replacement after restart"
	resumeReading rolloutScenario = "restart after a healthy reference"
)

func TestVoterReplacementSimulation(t *testing.T) {
	var baseline []history.Release
	for _, scenario := range []rolloutScenario{
		uninterrupted, loseResponse, rejectPatch, loseWakeup, pauseRelease, delayReturn, resumeReading,
	} {
		t.Run(string(scenario), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newVoterWorld(t)
				w.scenario = scenario
				t.Cleanup(w.saveEvidence)
				err := w.run()
				if scenario == loseWakeup {
					require.True(t, w.wakeDropped)
					require.ErrorIs(t, err, errMissingWakeup)
					require.Equal(t, []int32{2}, w.committed)
					require.True(t, w.caughtUp)
					w.verifyEvidence(1)
					return
				}
				require.NoError(t, err, "schedule: %+v", w.schedule.Trace())
				w.verify()
				if scenario == uninterrupted {
					baseline = w.releases()
				} else if w.restarted && baseline != nil {
					require.Equal(t, baseline, w.releases())
				}
			})
		})
	}
}

func (w *voterWorld) releases() []history.Release {
	var steps []history.Release
	for _, e := range w.trace.Events {
		if e.Kind == history.Attempted {
			steps = append(steps, e.Release)
		}
	}
	return steps
}

// Go keeps the sanitized observations and schedule when run with -artifacts.
// Even a failed assertion leaves the prefix up to the first violation.
func (w *voterWorld) saveEvidence() {
	w.t.Helper()
	if w.schedule == nil {
		return
	}
	dir := w.t.ArtifactDir()
	write := func(name string, v any) {
		data, err := json.MarshalIndent(v, "", "  ")
		require.NoError(w.t, err)
		require.NoError(w.t, os.WriteFile(filepath.Join(dir, name), append(data, '\n'), 0600))
	}
	write("history.json", w.trace)
	write("schedule.json", w.schedule.Trace())
	write("findings.json", w.online)
}

func (w *voterWorld) verify() {
	t := w.t
	t.Helper()
	require.Equal(t, []int32{2, 1, 0}, w.committed)
	require.True(t, w.held)
	require.True(t, w.caughtUp)
	require.True(t, w.published)
	require.Equal(t, w.scenario == loseResponse || w.scenario == delayReturn || w.scenario == resumeReading, w.restarted)
	require.Equal(t, w.scenario != uninterrupted, w.faultUsed)
	require.True(t, w.availableObserved)
	require.GreaterOrEqual(t, w.unavailable, 3)
	require.Equal(t, int32(0), *w.set().Spec.UpdateStrategy.RollingUpdate.Partition)
	attempts := 3
	if w.scenario == rejectPatch {
		attempts++
	}
	w.verifyEvidence(attempts)
}

func (w *voterWorld) verifyEvidence(attempts int) {
	t := w.t
	t.Helper()
	data, err := json.Marshal(w.trace)
	require.NoError(t, err)
	trace, err := history.Decode(data)
	require.NoError(t, err)
	replay, err := lifecycle.CheckReleases(trace)
	require.NoError(t, err)
	require.Equal(t, w.online, replay)
	require.Equal(t, history.Pass, lifecycle.Verdict(replay), "%+v", replay)
	require.Len(t, replay, 2*attempts)
	// Make sure this schedule actually delivered the old sample twice and
	// exposed a Ready voter with a current but unhealthy Raft observation.
	stale, lag := 0, 0
	var healthyLag []uint64
	counts := make(map[history.Kind]int)
	var before uint64
	for _, e := range trace.Events {
		counts[e.Kind]++
		if e.Kind != history.Sampled {
			continue
		}
		require.Len(t, e.Sample.Voters, 3)
		peer := e.Sample.Voters[2]
		require.Greater(t, e.ID, 1)
		view := trace.Events[e.ID-2].View
		if view.Partition == 3 {
			before = peer.Index
		}
		if view.Partition == 2 {
			require.Len(t, view.Pods, 3)
			require.True(t, view.Pods[2].Ready)
			require.Equal(t, editedRevision, view.Pods[2].Revision)
			if peer.Healthy && peer.Index == before && lag == 0 {
				require.Equal(t, "bao-2-original", peer.PodUID)
				stale++
			}
			if peer.Healthy && peer.Index < e.Sample.Voters[0].Index {
				require.Equal(t, "bao-2-edited", peer.PodUID)
				healthyLag = append(healthyLag, peer.Index)
				if peer.Index == 1995 && w.scenario == loseResponse {
					checkPrematureRelease(t, trace, e)
				}
			}
			if !peer.Healthy {
				lag++
				if lag == 1 && w.scenario == loseResponse {
					checkPrematureRelease(t, trace, e)
				}
			}
		}
	}
	require.GreaterOrEqual(t, stale, 2)
	require.Positive(t, lag)
	require.Contains(t, healthyLag, uint64(1990))
	require.Contains(t, healthyLag, uint64(1995))
	require.Equal(t, len(w.committed), counts[history.Committed])
	require.Equal(t, attempts-len(w.committed), counts[history.Rejected])
	lost, restarted := 0, 0
	if w.scenario == loseResponse || w.scenario == delayReturn {
		lost = 1
	}
	if w.restarted {
		restarted = 1
	}
	require.Equal(t, lost, counts[history.Lost])
	require.Equal(t, restarted, counts[history.Restarted])
	if w.scenario == resumeReading {
		// The first release needs a pre-restart reference and exactly one
		// fresh sample. A second new reading would hide a lost reference.
		var fresh, recovered int
		for _, e := range trace.Events[:replay[1].Attempt-1] {
			if e.Process == 2 && e.Kind == history.Sampled {
				fresh++
			}
			if e.View.RecoveredSample != 0 {
				recovered = e.View.RecoveredSample
			}
		}
		require.Equal(t, 1, fresh)
		require.Positive(t, recovered)
		require.Contains(t, replay[1].Evidence, recovered)
	}
	if w.scenario == rejectPatch {
		checkConflictReads(t, trace)
	}
}

// Check the retry at identical Raft values. A metadata conflict leaves
// the original comparison usable, but the actor has to read again.
func checkConflictReads(t *testing.T, trace history.Trace) {
	t.Helper()
	var before, after history.Event
	var rejected int
	for _, e := range trace.Events {
		switch e.Kind {
		case history.Rejected:
			rejected = e.ID
		case history.Sampled:
			if rejected == 0 {
				before = e
				continue
			}
			after = e
		}
		if after.ID != 0 {
			break
		}
	}
	require.Positive(t, before.ID)
	require.Greater(t, rejected, before.ID)
	require.Greater(t, after.ID, rejected)
	require.Equal(t, before.Sample, after.Sample)
	require.NotEqual(t, trace.Events[before.ID-2].View.ResourceVersion, trace.Events[after.ID-2].View.ResourceVersion)
}

// Fork the real prefix while the returning voter is lagging. A rejected
// attempt must still fail. Losing the sample has a different result.
func checkPrematureRelease(t *testing.T, trace history.Trace, lag history.Event) {
	t.Helper()
	for _, gap := range []bool{false, true} {
		fork := history.Trace{Version: trace.Version, Events: slices.Clone(trace.Events[:lag.ID])}
		want := history.Fail
		if gap {
			fork.Events[lag.ID-1].Kind = history.Gap
			fork.Events[lag.ID-1].Sample = history.Sample{}
			want = history.Inconclusive
		}
		// Publish a new workload read after the gap. This leaves only
		// membership evidence uncertain for this attempt.
		view := trace.Events[lag.ID-2]
		require.Equal(t, history.Observed, view.Kind)
		view.At = lag.At
		fork.Record(view)
		step := history.Release{From: 2, To: 1}
		attempt := fork.Record(history.Event{
			Kind: history.Attempted, Actor: history.Lifecycle, At: lag.At,
			Process: lag.Process, Subject: lag.Subject, Release: step,
		})
		fork.Record(history.Event{
			Kind: history.Rejected, Actor: history.API, At: lag.At, Cause: attempt,
			Process: lag.Process, Subject: lag.Subject, Release: step,
		})
		got, err := lifecycle.CheckReleases(fork)
		require.NoError(t, err)
		require.Len(t, got, 4)
		require.Equal(t, history.Pass, lifecycle.Verdict(got[:3]))
		require.Equal(t, want, got[3].Verdict)
		require.Equal(t, attempt, got[3].Attempt)
		require.Equal(t, "VoterCaughtUpBeforeNextRelease", got[3].Rule)
		require.Contains(t, got[3].Evidence, lag.ID)
	}
}

func (w *voterWorld) run() error {
	w.t.Helper()
	w.seedRaft(3)
	w.start = time.Now().UTC()
	s := simulation.New(w.start, w.controllers)
	require.NoError(w.t, s.After(0, "edit voter template", w.edit))
	limits := simulation.Limits{MaxDuration: 3 * time.Minute, MaxReconciles: 50, MaxEvents: 85}
	if err := s.RunUntil(limits, func() bool { return w.settled && w.availableObserved }); err != nil {
		return err
	}
	// Probe idempotence once. A steady controller can legitimately go idle.
	attempts, calls := w.releases(), w.lifecycleCalls
	require.NoError(w.t, s.Trigger(0, string(history.Lifecycle)))
	if err := s.RunUntil(limits, func() bool { return w.lifecycleCalls > calls }); err != nil {
		return err
	}
	require.Equal(w.t, attempts, w.releases())
	return nil
}

func (w *voterWorld) controllers(s *simulation.Schedule) simulation.Controllers {
	w.schedule = s
	life, health := w.bind()
	if s.Process() == 1 {
		w.install(life)
	}
	// This test runs inside synctest. Advance Go's fake clock to each
	// dispatch so production time.Now calls see the same logical time.
	advance := func() { time.Sleep(time.Until(s.Now())) }
	return simulation.Controllers{
		string(history.Lifecycle): func() (time.Duration, error) {
			advance()
			return w.reconcile(life)
		},
		string(history.Health): func() (time.Duration, error) {
			advance()
			w.cache.Deliver(w.cluster())
			before := w.servingPool()
			res, err := health.Reconcile(w.t.Context(), w.req)
			if err == nil && !w.cluster().Spec.Paused {
				w.checkHealth(before)
			}
			return res.RequeueAfter, err
		},
	}
}

func (w *voterWorld) checkHealth(before workload.ServingPool) {
	w.t.Helper()
	report := w.voterReport(string(w.scenario))
	findings := lifecycle.CheckVoterStatus(len(w.schedule.Trace()), &before, report)
	require.Equal(w.t, history.Pass, lifecycle.Verdict(findings), "%+v", findings)
	require.NotNil(w.t, report.Ready)
	require.NotNil(w.t, report.Updated)
	if report.Available == "False" {
		w.unavailable++
	} else if report.TemplateCurrent == "True" {
		w.availableObserved = true
	}
}

// Abort precisely at the API boundary, before the old process can record
// success or handle an error. Re-throw any unrelated panic.
func (w *voterWorld) reconcile(controller reconcile.Reconciler) (delay time.Duration, err error) {
	defer func() {
		if cause := recover(); cause != nil {
			if e, ok := cause.(error); !ok || !errors.Is(e, simulation.ErrResponseLost) {
				panic(cause)
			}
			err = w.restart()
		}
	}()
	w.lifecycleCalls++
	w.reader.view = history.View{}
	w.reader.lastSample = 0
	w.reader.readSet = false
	w.reader.readPods = [3]bool{}
	result, err := controller.Reconcile(w.t.Context(), w.req)
	if err == nil && !w.published && w.set().Spec.Template.Annotations[editKey] == editedRevision {
		return result.RequeueAfter, w.schedule.After(0, "observe publication", w.observePublication)
	}
	if err != nil && w.scenario == rejectPatch && apierrors.IsConflict(err) {
		return time.Second, nil
	}
	if len(w.committed) == 1 && !w.pending && !w.caughtUp {
		w.held = true
	}
	if len(w.committed) == 3 && !w.pending {
		w.settled = true
	}
	return result.RequeueAfter, err
}

func TestRejectedRawPartitionPatch(t *testing.T) {
	ctx := t.Context()
	w := newVoterWorld(t)
	set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: w.req.Name, Namespace: w.req.Namespace, UID: "voters"}}
	set.Spec.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(3))}
	require.NoError(t, w.store.Create(ctx, set))
	w.subject = history.Subject{ClusterUID: string(w.cluster().UID), SetUID: string(set.UID), Revision: editedRevision}
	w.reader = &voterReader{world: w}

	// Both recorders see the same unmodified object. Only the patch skips
	// a voter, and its stale resourceVersion prevents the write.
	publication := &publicationClient{Client: w.store, w: w}
	rollout := &rolloutClient{Client: publication, world: w}
	patch := client.RawPatch(types.MergePatchType, []byte(`{
		"metadata":{"resourceVersion":"stale"},
		"spec":{"updateStrategy":{"rollingUpdate":{"partition":1}}}
	}`))
	w.schedule = simulation.New(w.start, func(*simulation.Schedule) simulation.Controllers {
		return simulation.Controllers{
			string(history.Lifecycle): func() (time.Duration, error) { return 0, rollout.Patch(ctx, set, patch) },
		}
	})
	require.NoError(t, w.schedule.Trigger(0, string(history.Lifecycle)))
	err := w.schedule.RunUntil(simulation.Limits{MaxEvents: 1, MaxReconciles: 1}, func() bool { return false })
	require.True(t, apierrors.IsConflict(err), "%v", err)
	require.EqualValues(t, 3, partitionOf(set))
	require.EqualValues(t, 3, partitionOf(w.set()))
	require.Equal(t, []int32{1}, publication.releases)
	require.Equal(t, []history.Release{{From: 3, To: 1}}, w.releases())
	require.Len(t, w.trace.Events, 2)
	require.Equal(t, history.Rejected, w.trace.Events[1].Kind)
	replay, err := lifecycle.CheckReleases(w.trace)
	require.NoError(t, err)
	require.Equal(t, replay, w.online)
	require.Equal(t, "VoterReleaseMatchesPublication", replay[0].Rule)
	require.Equal(t, history.Fail, replay[0].Verdict)
}

// The simple tracker applies the patch without enforcing resourceVersion.
// Only the backing client decides whether to accept the submission.
func (w *voterWorld) submittedRelease(ctx context.Context, set *appsv1.StatefulSet, patch client.Patch) history.Release {
	w.t.Helper()
	live := w.set()
	data, err := patch.Data(set.DeepCopy())
	require.NoError(w.t, err)
	sets := k8sfake.NewSimpleClientset(live.DeepCopy()).AppsV1().StatefulSets(set.Namespace)
	submitted, err := sets.Patch(ctx, set.Name, patch.Type(), data, metav1.PatchOptions{})
	require.NoError(w.t, err)
	return history.Release{From: partitionOf(live), To: partitionOf(submitted)}
}

// Observe the attempted patch before calling the backing API. An API error
// cannot erase an unsafe attempt. The model never filters a production call.
func (c *rolloutClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	w := c.world
	set, ok := obj.(*appsv1.StatefulSet)
	if !ok || !w.recording() {
		return c.Client.Patch(ctx, obj, patch, opts...)
	}
	step := w.submittedRelease(ctx, set, patch)
	if step.From <= step.To {
		// Treat the stored value as opaque. Associate a changed value only
		// with a sample delivered during this dispatch and an accepted write.
		key := constants.AnnotationVoterRolloutObservation
		before := w.set().Annotations[key]
		if err := c.Client.Patch(ctx, obj, patch, opts...); err != nil {
			return err
		}
		if value := set.Annotations[key]; before != value {
			w.reference.value = ""
			if w.reader.lastSample != 0 {
				w.reference.value, w.reference.sample = value, w.reader.lastSample
			}
		}
		return nil
	}
	w.reader.record()
	attempt := w.record(history.Event{Actor: history.Lifecycle, Kind: history.Attempted, Release: step})
	events := w.trace.Events
	w.online = append(w.online, lifecycle.AssessRelease(events[:attempt-1], events[attempt-1])...)
	outcome := history.Event{Actor: history.API, Cause: attempt, Release: step, Kind: history.Rejected}
	if w.scenario == rejectPatch && !w.faultUsed {
		w.faultUsed = true
		// Change only metadata. The real optimistic patch must lose the race.
		live := w.set()
		metav1.SetMetaDataAnnotation(&live.ObjectMeta, "example.org/other", "updated")
		require.NoError(w.t, w.store.Update(ctx, live))
	}
	applied := set.DeepCopy()
	if err := c.Client.Patch(ctx, applied, patch, opts...); err != nil {
		w.record(outcome)
		if w.scenario == rejectPatch {
			require.True(w.t, apierrors.IsConflict(err))
		}
		return err
	}
	outcome.Kind = history.Committed
	commit := w.record(outcome)
	w.committed = append(w.committed, step.To)
	w.replaceAfterCommit(step.To)
	if (w.scenario == loseResponse || w.scenario == delayReturn) && !w.faultUsed {
		w.faultUsed = true
		w.record(history.Event{Actor: history.API, Cause: commit, Kind: history.Lost, Release: step})
		panic(simulation.ErrResponseLost)
	}
	*set = *applied
	return nil
}

func (w *voterWorld) restart() error {
	w.schedule.Restart()
	w.record(history.Event{Kind: history.Restarted, Actor: history.Lifecycle})
	w.restarted = true
	return w.schedule.Trigger(0, string(history.Lifecycle))
}

func (w *voterWorld) replicate() error {
	for i := range w.raft.Voters {
		w.raft.Voters[i].Index++
	}
	if w.scenario == resumeReading && !w.faultUsed {
		require.Empty(w.t, w.committed)
		w.faultUsed = true
		return w.restart()
	}
	return nil
}

func (w *voterWorld) replaceAfterCommit(ordinal int32) {
	w.t.Helper()
	require.False(w.t, w.pending)
	if ordinal < 2 {
		require.True(w.t, w.caughtUp, "second release before recovery")
	}
	w.pending = true
	s := w.schedule
	require.NoError(w.t, s.After(time.Second, "voter unavailable", func() error {
		set := w.set()
		key := client.ObjectKey{Namespace: set.Namespace, Name: fmt.Sprintf("%s-%d", set.Name, ordinal)}
		pod := &corev1.Pod{}
		ctx := w.t.Context()
		require.NoError(w.t, w.store.Get(ctx, key, pod))
		pod.Status.Conditions[0].Status = corev1.ConditionFalse
		require.NoError(w.t, w.store.Status().Update(ctx, pod))
		set.Status.ReadyReplicas--
		set.Status.AvailableReplicas--
		require.NoError(w.t, w.store.Status().Update(ctx, set))
		return s.Trigger(0, string(history.Health))
	}))
	delay := 2 * time.Second
	if ordinal == 2 && w.scenario == delayReturn {
		delay = 12 * time.Second
	}
	require.NoError(w.t, s.After(delay, "replace voter", func() error {
		w.replace(ordinal)
		return s.Trigger(0, string(history.Health))
	}))
}

func (w *voterWorld) replace(ordinal int32) {
	w.t.Helper()
	ctx := w.t.Context()
	set := w.set()
	key := client.ObjectKey{Namespace: set.Namespace, Name: fmt.Sprintf("%s-%d", set.Name, ordinal)}
	old := &corev1.Pod{}
	require.NoError(w.t, w.store.Get(ctx, key, old))
	require.NoError(w.t, w.store.Delete(ctx, old))
	w.pod(set, ordinal, editedRevision)
	claim := &corev1.PersistentVolumeClaim{}
	require.NoError(w.t, w.store.Get(ctx, client.ObjectKey{Namespace: set.Namespace, Name: "data-" + key.Name}, claim))
	require.Equal(w.t, fmt.Sprintf("claim-%d", ordinal), string(claim.UID))
	set.Status.UpdatedReplicas++
	set.Status.ReadyReplicas++
	set.Status.AvailableReplicas++
	set.Status.CurrentReplicas--
	if ordinal == 0 {
		set.Status.CurrentRevision = editedRevision
		set.Status.CurrentReplicas = 3
	}
	require.NoError(w.t, w.store.Status().Update(ctx, set))
	w.pending = false
	if ordinal == 2 {
		w.holdReplication()
		return
	}

	w.raft.Voters[ordinal].PodUID = key.Name + "-" + editedRevision
	require.NoError(w.t, w.schedule.After(6*time.Second, "fresh follower contact", w.replicate))
}

// Deliver the old healthy sample twice, then a current but lagging one.
// Fresh observations arrive without a controller trigger. Only the returned
// requeue can drive the next Lifecycle pass.
func (w *voterWorld) holdReplication() {
	w.t.Helper()
	s := w.schedule
	require.NoError(w.t, s.After(10*time.Second, "observe lag", func() error {
		p := &w.raft.Voters[2]
		p.PodUID = "bao-2-edited"
		p.Index = 1
		p.Healthy = false
		return nil
	}))
	// These replies are healthy and show replication progress, but the
	// follower has not yet reached the leader index of its first sample.
	require.NoError(w.t, s.After(15*time.Second, "healthy follower behind", func() error {
		p := &w.raft.Voters[2]
		p.Healthy = true
		p.Index = 1990
		return nil
	}))
	require.NoError(w.t, s.After(20*time.Second, "follower advances", func() error {
		w.raft.Voters[2].Index = 1995
		return nil
	}))
	require.NoError(w.t, s.After(25*time.Second, "catch up", func() error {
		p := &w.raft.Voters[2]
		p.Index = w.raft.Voters[0].Index
		p.Healthy = true
		w.caughtUp = true
		if w.scenario == loseWakeup {
			w.wakeDropped = s.DropRequeue(string(history.Lifecycle))
			calls := w.lifecycleCalls
			return s.After(30*time.Second, "progress deadline", func() error {
				if w.lifecycleCalls == calls {
					return errMissingWakeup
				}
				return nil
			})
		}
		if w.scenario == pauseRelease {
			w.pause(true)
			return s.After(12*time.Second, "resume", func() error {
				require.Equal(w.t, []int32{2}, w.committed)
				w.pause(false)
				w.faultUsed = true
				require.NoError(w.t, s.After(time.Second, "replicate after resume", w.replicate))
				return s.Trigger(0, string(history.Lifecycle))
			})
		}
		return nil
	}))

}

func (w *voterWorld) pause(paused bool) {
	w.t.Helper()
	cluster := w.cluster()
	cluster.Generation++
	cluster.Spec.Paused = paused
	require.NoError(w.t, w.store.Update(w.t.Context(), cluster))
}
