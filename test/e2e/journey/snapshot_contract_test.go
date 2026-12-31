package journey

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestSnapshotJobState(t *testing.T) {
	for _, tc := range []struct {
		name                                   string
		conditions                             []batch.JobConditionType
		active, terminating, failed, succeeded int32
		want                                   SnapshotState
	}{
		{name: "no attempt", want: SnapshotWaiting},
		{name: "failed Pod", failed: 1, want: SnapshotRetrying},
		{name: "retry executing", failed: 1, active: 1, want: SnapshotRetrying},
		{name: "success count after failed Pod", failed: 1, succeeded: 1, want: SnapshotWaiting},
		{name: "finishing failure", conditions: []batch.JobConditionType{"FailureTarget"}, failed: 2, want: SnapshotWaiting},
		{name: "finishing success", conditions: []batch.JobConditionType{"SuccessCriteriaMet"}, failed: 1, want: SnapshotWaiting},
		{name: "active terminal", conditions: []batch.JobConditionType{"Complete"}, active: 1, want: SnapshotWaiting},
		{name: "draining failure", conditions: []batch.JobConditionType{"Failed"}, failed: 4, terminating: 1, want: SnapshotWaiting},
		{name: "recovered", conditions: []batch.JobConditionType{"SuccessCriteriaMet", "Complete"}, failed: 1, want: SnapshotSucceeded},
		{name: "exhausted", conditions: []batch.JobConditionType{"FailureTarget", "Failed"}, failed: 4, want: SnapshotFailed},
		{name: "contradiction", conditions: []batch.JobConditionType{"Failed", "Complete"}},
		{name: "conflicting decision", conditions: []batch.JobConditionType{"FailureTarget", "Complete"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := batch.JobStatus{Failed: tc.failed, Succeeded: tc.succeeded, Active: tc.active, Terminating: &tc.terminating}
			for _, typ := range tc.conditions {
				s.Conditions = append(s.Conditions, batch.JobCondition{Type: typ, Status: core.ConditionTrue})
			}
			got, err := SnapshotJobState(s)
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("outcome %q, error %v", got, err)
			}
		})
	}
}

func executorPod(job string, uid, owner types.UID) core.Pod {
	return core.Pod{ObjectMeta: metav1.ObjectMeta{UID: uid, Namespace: "tenant", OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: job, UID: owner, Controller: ptr.To(true)}}},
		Status: core.PodStatus{Phase: core.PodFailed, ContainerStatuses: []core.ContainerStatus{{Name: "backup", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{StartedAt: metav1.NewTime(time.Unix(1, 0)), ExitCode: 1}}}}}}
}

func TestSnapshotRetryNeedsTwoExecutors(t *testing.T) {
	j := &batch.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "snapshot", UID: "job"}}
	failed := executorPod(j.Name, "original", "job")
	running := executorPod(j.Name, "retry", "job")
	running.Status.Phase = core.PodRunning
	running.Status.ContainerStatuses[0].State = core.ContainerState{Running: &core.ContainerStateRunning{}}
	if !RetriedSnapshot(j, []core.Pod{running, failed}) {
		t.Fatal("missed the retry in an unordered list")
	}
	for name, other := range map[string]core.Pod{"duplicate": failed, "foreign": executorPod(j.Name, "next", "another"), "helper": {ObjectMeta: metav1.ObjectMeta{UID: "jwt"}}, "unstarted": {ObjectMeta: running.ObjectMeta}} {
		t.Run(name, func(t *testing.T) {
			if RetriedSnapshot(j, []core.Pod{failed, other}) {
				t.Fatal("credited an unrelated or repeated observation")
			}
		})
	}
}

func snapshotTrace(gen int64, id, job string) (*SnapshotAttempt, []*api.OpenBaoCluster) {
	a := &SnapshotAttempt{ClusterUID: "cluster", PoolUID: "pool", From: "v1", Target: "v2", Voters: 3, Generation: gen, JobName: job}
	accepted := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{UID: "cluster", Generation: gen}}
	accepted.Spec.Version = "v2"
	execution := api.UpgradeExecution{ExecutionID: id, Strategy: "RollingUpdate", FromVersion: "v1", TargetVersion: "v2"}
	accepted.Status.Operations = &api.ClusterOperationsStatus{Upgrade: &api.UpgradeReport{Active: &api.ActiveUpgrade{UpgradeExecution: execution, Stage: "TakingSnapshot"}}}
	accepted.Status.SetRollingPreparation(&api.RollingPreparation{Attempt: id, FromVersion: "v1", TargetVersion: "v2", PoolUID: "pool", TargetHash: "hash", SnapshotJob: job, SnapshotUID: job + "-uid"})
	final := accepted.DeepCopy()
	final.Status.SetRollingPreparation(nil)
	final.Status.Phase = api.ClusterPhaseRunning
	final.Status.CurrentVersion = "v2"
	final.Status.ObservedGeneration = gen
	report := final.Status.Operations.Upgrade
	report.Active = nil
	if gen == 2 {
		final.Generation = 3
		final.Status.CurrentVersion = "v1"
		final.Status.ObservedGeneration = 3
		final.Spec.Version = "v1"
		report.Last = &api.UpgradeResult{UpgradeExecution: execution, Outcome: "Cancelled"}
		return a, []*api.OpenBaoCluster{accepted, final}
	}
	cancelled := &api.UpgradeResult{UpgradeExecution: api.UpgradeExecution{ExecutionID: "A", Strategy: "RollingUpdate", FromVersion: "v1", TargetVersion: "v2"}, Outcome: "Cancelled"}
	accepted.Status.Operations.Upgrade.Last = cancelled
	confirmed := accepted.DeepCopy()
	confirmed.Status.RollingPreparation().SnapshotComplete = true
	published := final.DeepCopy()
	published.Status.Operations.Upgrade.Last = cancelled.DeepCopy()
	execution.VoterReplicas = 3
	published.Status.Operations.Upgrade.Active = &api.ActiveUpgrade{UpgradeExecution: execution, Stage: "UpdatingVoters"}
	published.Status.Upgrade = &api.UpgradeProgress{ExecutionID: "wrapped-publication", PreUpgradeSnapshotJobName: job, FromVersion: "v1", TargetVersion: "v2"}
	finished := metav1.NewTime(time.Unix(42, 0))
	report.Last = &api.UpgradeResult{UpgradeExecution: execution, Outcome: "Succeeded", FinishedAt: &finished}
	return a, []*api.OpenBaoCluster{accepted, confirmed, published, final}
}

func withUnboundReservation(events []*api.OpenBaoCluster) []*api.OpenBaoCluster {
	first := events[0].DeepCopy()
	first.Status.RollingPreparation().SnapshotUID = ""
	return append([]*api.OpenBaoCluster{first}, events...)
}

func TestSnapshotReceiptTransfer(t *testing.T) {
	type history struct {
		first, retry                       []*api.OpenBaoCluster
		bound, confirmed, published, final *api.OpenBaoCluster
	}
	for _, tc := range []struct {
		name   string
		accept bool
		change func(*history)
	}{
		{"valid", true, nil},
		{"no cancellation", false, func(h *history) { h.first = h.first[:2] }},
		{"reused public ID", false, func(h *history) {
			_, events := snapshotTrace(4, "A", "second")
			h.retry = withUnboundReservation(events)
		}},
		{"wrong cluster", false, func(h *history) { h.confirmed.UID = "replacement-cluster" }},
		{"wrong pool", false, func(h *history) {
			for _, c := range h.retry[:2] {
				c.Status.RollingPreparation().PoolUID = "foreign-pool"
			}
		}},
		{"unconfirmed", false, func(h *history) { h.confirmed.Status.RollingPreparation().SnapshotComplete = false }},
		{"wrong UID", false, func(h *history) {
			h.bound.Status.RollingPreparation().SnapshotUID = "replacement"
			h.confirmed.Status.RollingPreparation().SnapshotUID = "replacement"
		}},
		{"wrong transfer", false, func(h *history) { h.published.Status.Upgrade.PreUpgradeSnapshotJobName = "scheduled" }},
		{"same-write transfer", false, func(h *history) {
			h.confirmed.Status.Upgrade = h.published.Status.Upgrade.DeepCopy()
			h.retry = slices.Delete(h.retry, 3, 4)
		}},
		{"lost history", false, func(h *history) {
			later := h.final.DeepCopy()
			later.Status.Operations = nil
			h.retry = append(h.retry, later)
		}},
		{"replaced history", false, func(h *history) {
			later := h.final.DeepCopy()
			later.Status.Operations.Upgrade.Last.ExecutionID = "unrelated"
			h.retry = append(h.retry, later)
		}},
		{"temporary violation", false, func(h *history) {
			bad := h.published.DeepCopy()
			bad.Status.Upgrade.PreUpgradeSnapshotJobName = "first"
			h.retry = slices.Insert(h.retry, 3, bad)
		}},
		{"unrelated success", false, func(h *history) { h.final.Status.Operations.Upgrade.Last.ExecutionID = "foreign-attempt" }},
		{"missing result", false, func(h *history) { h.retry = h.retry[:4] }},
		{"receipt gap", false, func(h *history) {
			gap := h.confirmed.DeepCopy()
			gap.Status.SetRollingPreparation(nil)
			h.retry = slices.Insert(h.retry, 3, gap)
		}},
		{"replaced checkpoint", false, func(h *history) {
			swap := h.published.DeepCopy()
			swap.Status.Upgrade.ExecutionID = "foreign-checkpoint"
			h.retry = slices.Insert(h.retry, 4, swap)
		}},
		{"lost earlier cancellation", false, func(h *history) { h.published.Status.Operations.Upgrade.Last = nil }},
		{"replaced earlier cancellation", false, func(h *history) { h.confirmed.Status.Operations.Upgrade.Last.ExecutionID = "unrelated" }},
		{"staged cleanup", true, func(h *history) {
			locked := h.final.DeepCopy()
			locked.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade}
			retiring := locked.DeepCopy()
			retiring.Status.Upgrade = h.published.Status.Upgrade.DeepCopy()
			retiring.Status.Upgrade.CompletedAt = retiring.Status.Operations.Upgrade.Last.FinishedAt.DeepCopy()
			h.retry = slices.Insert(h.retry, 4, retiring, locked)
		}},
		{"adopted existing Job", false, func(h *history) { h.retry = h.retry[1:] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, failed := snapshotTrace(2, "A", "first")
			b, events := snapshotTrace(4, "B", "second")
			b.Previous = a
			h := history{
				first: withUnboundReservation(failed), retry: withUnboundReservation(events),
				bound: events[0], confirmed: events[1], published: events[2], final: events[3],
			}
			if tc.change != nil {
				tc.change(&h)
			}
			for _, c := range h.first {
				_ = a.ObserveCluster(c)
			}
			for _, c := range h.retry {
				_ = b.ObserveCluster(c)
			}
			err := CheckSnapshotRecovery(a, b, "first-uid", "second-uid")
			require.Equal(t, tc.accept, err == nil, "verdict: %v", err)
		})
	}
}

// A later correction cannot undo an invalid transfer or early success.
// Repeat the relevant observation so each case changes just one fact.
func TestSnapshotReceiptContinuity(t *testing.T) {
	for _, name := range []string{
		"repeated reservation", "withdrawal still settled", "lost cancellation before new request",
		"lost Job binding", "lost preparation before confirmation", "lost unbound reservation",
		"active at success", "old version at success", "missing finish time", "unfinished checkpoint", "unrelated finish time",
	} {
		t.Run(name, func(t *testing.T) {
			a, failed := snapshotTrace(2, "A", "first")
			b, recovered := snapshotTrace(4, "B", "second")
			b.Previous = a
			for _, c := range withUnboundReservation(failed) {
				require.NoError(t, a.ObserveCluster(c))
			}
			withdrawn := failed[1].DeepCopy()
			reserved := withUnboundReservation(recovered)[0]
			bound, confirmed, published, final := recovered[0], recovered[1], recovered[2], recovered[3]
			secondBinding, success := bound.DeepCopy(), final.DeepCopy()
			switch name {
			case "repeated reservation":
				withdrawn = reserved.DeepCopy()
			case "lost cancellation before new request":
				withdrawn.Status.Operations.Upgrade.Last = nil
			case "lost unbound reservation":
				withdrawn = reserved.DeepCopy()
				reserved.Status.RollingPreparation().SnapshotJob = ""
			case "lost Job binding":
				secondBinding.Status.RollingPreparation().SnapshotUID = ""
			case "lost preparation before confirmation":
				secondBinding.Status.SetRollingPreparation(nil)
			case "active at success":
				success.Status.Operations.Upgrade.Active = published.Status.ActiveUpgrade().DeepCopy()
			case "old version at success":
				success.Status.CurrentVersion = "v1"
			case "missing finish time":
				success.Status.Operations.Upgrade.Last.FinishedAt = nil
				final = success.DeepCopy()
			case "unfinished checkpoint":
				success.Status.Upgrade = published.Status.Upgrade.DeepCopy()
			case "unrelated finish time":
				early := metav1.NewTime(time.Unix(41, 0))
				success.Status.Upgrade = published.Status.Upgrade.DeepCopy()
				success.Status.Upgrade.CompletedAt = &early
			}
			for _, c := range []*api.OpenBaoCluster{withdrawn, reserved, bound, secondBinding, confirmed, published, success, final} {
				_ = b.ObserveCluster(c)
			}
			err := CheckSnapshotRecovery(a, b, "first-uid", "second-uid")
			if (err == nil) != (name == "repeated reservation" || name == "withdrawal still settled") {
				t.Fatalf("unexpected verdict %v", err)
			}
		})
	}
}

func TestSnapshotFinalization(t *testing.T) {
	first, events := snapshotTrace(2, "A", "first")
	retry, next := snapshotTrace(4, "B", "second")
	retry.Previous = first
	for _, c := range withUnboundReservation(events) {
		require.NoError(t, first.ObserveCluster(c))
	}
	for _, c := range withUnboundReservation(next) {
		require.NoError(t, retry.ObserveCluster(c))
	}
	job := func(name string, condition batch.JobConditionType) *batch.Job {
		j := &batch.Job{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name + "-uid"), Namespace: "tenant", Labels: map[string]string{"openbao.org/backup-type": "pre-upgrade"}}}
		j.Annotations = map[string]string{"openbao.org/owner-uid": "cluster"}
		j.OwnerReferences = []metav1.OwnerReference{{APIVersion: api.GroupVersion.String(), Kind: "OpenBaoCluster", Name: "source", UID: "cluster", Controller: ptr.To(true)}}
		j.Spec.BackoffLimit = ptr.To(int32(3))
		if condition == "" {
			j.Status.Failed = 1
		} else {
			j.Status.Conditions = []batch.JobCondition{{Type: condition, Status: core.ConditionTrue}}
		}
		return j
	}
	sample := func() SnapshotEvidence {
		e := SnapshotEvidence{
			Owner:     &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: "tenant", UID: "cluster"}},
			Withdrawn: events[len(events)-1].DeepCopy(), Final: next[len(next)-1].DeepCopy(),
			Retrying: job("first", ""), Failed: job("first", "Failed"), AfterRepair: job("first", "Failed"), Released: job("first", "Failed"), Successful: job("second", "Complete"),
			Before: []types.UID{"a", "b", "c"}, Protected: []types.UID{"a", "b", "c"}, Replaced: []types.UID{"d", "e", "f"},
			Executors: []core.Pod{executorPod("first", "p1", "first-uid"), executorPod("first", "p2", "first-uid")}}
		e.Released.Spec.TTLSecondsAfterFinished = ptr.To(int32(3600))
		return e
	}
	ok := sample()
	require.NoError(t, ok.Verify(first, retry))
	for name, change := range map[string]func(*SnapshotEvidence){
		"missed retry":           func(e *SnapshotEvidence) { e.Retrying = nil },
		"wrong retry Pod":        func(e *SnapshotEvidence) { e.Executors[1].OwnerReferences[0].UID = "other" },
		"omitted repair recheck": func(e *SnapshotEvidence) { e.AfterRepair = nil },
		"replaced failed Job":    func(e *SnapshotEvidence) { e.AfterRepair.UID = "other" },
		"premature TTL":          func(e *SnapshotEvidence) { e.Failed.Spec.TTLSecondsAfterFinished = ptr.To(int32(1)) },
		"missing TTL":            func(e *SnapshotEvidence) { e.Released.Spec.TTLSecondsAfterFinished = nil },
		"scheduled result": func(e *SnapshotEvidence) {
			e.Successful.Annotations["openbao.org/backup-key"] = "scheduled.snap"
		},
		"lock held": func(e *SnapshotEvidence) {
			e.Final.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade}
		},
		"wrong final phase":     func(e *SnapshotEvidence) { e.Final.Status.Phase = api.ClusterPhaseUpgrading },
		"stale withdrawal":      func(e *SnapshotEvidence) { e.Withdrawn.Status.ObservedGeneration = 2 },
		"wrong current version": func(e *SnapshotEvidence) { e.Final.Status.CurrentVersion = "v1" },
		"wrong final prior": func(e *SnapshotEvidence) {
			e.Final.Status.Operations.Upgrade.Last.ExecutionID = "foreign-attempt-result"
		},
		"missing owner":            func(e *SnapshotEvidence) { e.Successful.OwnerReferences = nil },
		"wrong budget":             func(e *SnapshotEvidence) { e.Failed.Spec.BackoffLimit = ptr.To(int32(0)) },
		"moved executor":           func(e *SnapshotEvidence) { e.Executors[1].Namespace = "foreign" },
		"foreign Job namespace":    func(e *SnapshotEvidence) { e.Failed.Namespace = "foreign" },
		"missing owner annotation": func(e *SnapshotEvidence) { delete(e.Successful.Annotations, "openbao.org/owner-uid") },
		"retiring Job":             func(e *SnapshotEvidence) { e.Successful.DeletionTimestamp = &metav1.Time{} },
		"incomplete Job":           func(e *SnapshotEvidence) { e.Successful.Status.Active = 1 },
		"wrong Job type":           func(e *SnapshotEvidence) { e.Successful.Labels["openbao.org/backup-type"] = "scheduled" },
		"missing boundary":         func(e *SnapshotEvidence) { e.Protected = nil },
		"changed original":         func(e *SnapshotEvidence) { e.Protected[0] = "new" },
		"same voter":               func(e *SnapshotEvidence) { e.Replaced[0] = "c" },
	} {
		t.Run(name, func(t *testing.T) {
			e := sample()
			change(&e)
			require.Error(t, e.Verify(first, retry), "unearned credit")
		})
	}
}
