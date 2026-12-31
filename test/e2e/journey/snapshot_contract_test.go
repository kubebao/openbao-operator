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

type snapshotHistory struct {
	first, retry                                            *SnapshotAttempt
	firstEvents, retryEvents                                []*api.OpenBaoCluster
	withdrawn, reserved, bound, confirmed, published, final *api.OpenBaoCluster
}

func newSnapshotHistory(retryID string) snapshotHistory {
	start := func(gen int64, id, job string, last *api.UpgradeResult) (*SnapshotAttempt, *api.OpenBaoCluster, *api.OpenBaoCluster) {
		attempt := &SnapshotAttempt{ClusterUID: "cluster", PoolUID: "pool", From: "v1", Target: "v2", Voters: 3, Generation: gen, JobName: job}
		reserved := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{UID: "cluster", Generation: gen}}
		reserved.Spec.Version = "v2"
		execution := api.UpgradeExecution{ExecutionID: id, Strategy: "RollingUpdate", FromVersion: "v1", TargetVersion: "v2"}
		active := &api.ActiveUpgrade{UpgradeExecution: execution, Stage: "TakingSnapshot"}
		reserved.Status.Operations = &api.ClusterOperationsStatus{Upgrade: &api.UpgradeReport{Active: active, Last: last}}
		reserved.Status.SetRollingPreparation(&api.RollingPreparation{Attempt: id, FromVersion: "v1", TargetVersion: "v2",
			PoolUID: "pool", TargetHash: "hash", SnapshotJob: job})
		bound := reserved.DeepCopy()
		bound.Status.RollingPreparation().SnapshotUID = job + "-uid"
		return attempt, reserved, bound
	}

	first, firstReserved, firstBound := start(2, "A", "first", nil)
	withdrawn := firstBound.DeepCopy()
	withdrawn.Generation, withdrawn.Status.ObservedGeneration = 3, 3
	withdrawn.Spec.Version, withdrawn.Status.CurrentVersion = "v1", "v1"
	withdrawn.Status.Phase = api.ClusterPhaseRunning
	withdrawn.Status.SetRollingPreparation(nil)
	cancelled := &api.UpgradeResult{UpgradeExecution: firstBound.Status.Operations.Upgrade.Active.UpgradeExecution, Outcome: "Cancelled"}
	withdrawn.Status.Operations.Upgrade = &api.UpgradeReport{Last: cancelled}

	retry, reserved, bound := start(4, retryID, "second", cancelled.DeepCopy())
	retry.Previous = first
	confirmed := bound.DeepCopy()
	confirmed.Status.RollingPreparation().SnapshotComplete = true
	published := confirmed.DeepCopy()
	published.Status.SetRollingPreparation(nil)
	published.Status.Phase = api.ClusterPhaseRunning
	published.Status.CurrentVersion, published.Status.ObservedGeneration = "v2", 4
	active := published.Status.Operations.Upgrade.Active
	active.Stage, active.VoterReplicas = "UpdatingVoters", 3
	published.Status.Upgrade = &api.UpgradeProgress{ExecutionID: "wrapped-publication", PreUpgradeSnapshotJobName: "second", FromVersion: "v1", TargetVersion: "v2"}
	final := published.DeepCopy()
	final.Status.Upgrade = nil
	finished := metav1.NewTime(time.Unix(42, 0))
	success := &api.UpgradeResult{UpgradeExecution: active.UpgradeExecution, Outcome: "Succeeded", FinishedAt: &finished}
	final.Status.Operations.Upgrade = &api.UpgradeReport{Last: success}
	return snapshotHistory{
		first: first, retry: retry,
		firstEvents: []*api.OpenBaoCluster{firstReserved, firstBound, withdrawn},
		retryEvents: []*api.OpenBaoCluster{reserved, bound, confirmed, published, final},
		withdrawn:   withdrawn, reserved: reserved, bound: bound, confirmed: confirmed, published: published, final: final,
	}
}

func TestSnapshotReceiptTransfer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		accept bool
		change func(*snapshotHistory)
	}{
		{"valid", true, nil},
		{"no cancellation", false, func(h *snapshotHistory) { h.firstEvents = h.firstEvents[:2] }},
		{"reused public ID", false, func(h *snapshotHistory) { *h = newSnapshotHistory("A") }},
		{"wrong cluster", false, func(h *snapshotHistory) { h.confirmed.UID = "replacement-cluster" }},
		{"wrong pool", false, func(h *snapshotHistory) {
			for _, c := range []*api.OpenBaoCluster{h.reserved, h.bound} {
				c.Status.RollingPreparation().PoolUID = "foreign-pool"
			}
		}},
		{"unconfirmed", false, func(h *snapshotHistory) { h.confirmed.Status.RollingPreparation().SnapshotComplete = false }},
		{"wrong UID", false, func(h *snapshotHistory) {
			h.bound.Status.RollingPreparation().SnapshotUID = "replacement"
			h.confirmed.Status.RollingPreparation().SnapshotUID = "replacement"
		}},
		{"wrong transfer", false, func(h *snapshotHistory) { h.published.Status.Upgrade.PreUpgradeSnapshotJobName = "scheduled" }},
		{"same-write transfer", false, func(h *snapshotHistory) {
			h.confirmed.Status.Upgrade = h.published.Status.Upgrade.DeepCopy()
			h.retryEvents = slices.Delete(h.retryEvents, 3, 4)
		}},
		{"lost history", false, func(h *snapshotHistory) {
			later := h.final.DeepCopy()
			later.Status.Operations = nil
			h.retryEvents = append(h.retryEvents, later)
		}},
		{"replaced history", false, func(h *snapshotHistory) {
			later := h.final.DeepCopy()
			later.Status.Operations.Upgrade.Last.ExecutionID = "unrelated"
			h.retryEvents = append(h.retryEvents, later)
		}},
		{"temporary violation", false, func(h *snapshotHistory) {
			bad := h.published.DeepCopy()
			bad.Status.Upgrade.PreUpgradeSnapshotJobName = "first"
			h.retryEvents = slices.Insert(h.retryEvents, 3, bad)
		}},
		{"unrelated success", false, func(h *snapshotHistory) { h.final.Status.Operations.Upgrade.Last.ExecutionID = "foreign-attempt" }},
		{"missing result", false, func(h *snapshotHistory) { h.retryEvents = h.retryEvents[:4] }},
		{"receipt gap", false, func(h *snapshotHistory) {
			gap := h.confirmed.DeepCopy()
			gap.Status.SetRollingPreparation(nil)
			h.retryEvents = slices.Insert(h.retryEvents, 3, gap)
		}},
		{"replaced checkpoint", false, func(h *snapshotHistory) {
			swap := h.published.DeepCopy()
			swap.Status.Upgrade.ExecutionID = "foreign-checkpoint"
			h.retryEvents = slices.Insert(h.retryEvents, 4, swap)
		}},
		{"lost earlier cancellation", false, func(h *snapshotHistory) { h.published.Status.Operations.Upgrade.Last = nil }},
		{"replaced earlier cancellation", false, func(h *snapshotHistory) { h.confirmed.Status.Operations.Upgrade.Last.ExecutionID = "unrelated" }},
		{"staged cleanup", true, func(h *snapshotHistory) {
			locked := h.final.DeepCopy()
			locked.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade}
			retiring := locked.DeepCopy()
			retiring.Status.Upgrade = h.published.Status.Upgrade.DeepCopy()
			retiring.Status.Upgrade.CompletedAt = retiring.Status.Operations.Upgrade.Last.FinishedAt.DeepCopy()
			h.retryEvents = slices.Insert(h.retryEvents, 4, retiring, locked)
		}},
		{"adopted existing Job", false, func(h *snapshotHistory) { h.retryEvents = h.retryEvents[1:] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSnapshotHistory("B")
			if tc.change != nil {
				tc.change(&h)
			}
			for _, c := range h.firstEvents {
				_ = h.first.ObserveCluster(c)
			}
			for _, c := range h.retryEvents {
				_ = h.retry.ObserveCluster(c)
			}
			err := CheckSnapshotRecovery(h.first, h.retry, "first-uid", "second-uid")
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
			h := newSnapshotHistory("B")
			for _, c := range h.firstEvents {
				require.NoError(t, h.first.ObserveCluster(c))
			}
			withdrawn, secondBinding, success := h.withdrawn.DeepCopy(), h.bound.DeepCopy(), h.final.DeepCopy()
			switch name {
			case "repeated reservation":
				withdrawn = h.reserved.DeepCopy()
			case "lost cancellation before new request":
				withdrawn.Status.Operations.Upgrade.Last = nil
			case "lost unbound reservation":
				withdrawn = h.reserved.DeepCopy()
				h.reserved.Status.RollingPreparation().SnapshotJob = ""
			case "lost Job binding":
				secondBinding.Status.RollingPreparation().SnapshotUID = ""
			case "lost preparation before confirmation":
				secondBinding.Status.SetRollingPreparation(nil)
			case "active at success":
				success.Status.Operations.Upgrade.Active = h.published.Status.ActiveUpgrade().DeepCopy()
			case "old version at success":
				success.Status.CurrentVersion = "v1"
			case "missing finish time":
				success.Status.Operations.Upgrade.Last.FinishedAt = nil
				h.final.Status.Operations.Upgrade.Last.FinishedAt = nil
			case "unfinished checkpoint":
				success.Status.Upgrade = h.published.Status.Upgrade.DeepCopy()
			case "unrelated finish time":
				early := metav1.NewTime(time.Unix(41, 0))
				success.Status.Upgrade = h.published.Status.Upgrade.DeepCopy()
				success.Status.Upgrade.CompletedAt = &early
			}
			for _, c := range []*api.OpenBaoCluster{
				withdrawn, h.reserved, h.bound, secondBinding, h.confirmed, h.published, success, h.final,
			} {
				_ = h.retry.ObserveCluster(c)
			}
			err := CheckSnapshotRecovery(h.first, h.retry, "first-uid", "second-uid")
			if (err == nil) != (name == "repeated reservation" || name == "withdrawal still settled") {
				t.Fatalf("unexpected verdict %v", err)
			}
		})
	}
}

func TestSnapshotFinalization(t *testing.T) {
	h := newSnapshotHistory("B")
	for _, c := range h.firstEvents {
		require.NoError(t, h.first.ObserveCluster(c))
	}
	for _, c := range h.retryEvents {
		require.NoError(t, h.retry.ObserveCluster(c))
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
			Owner:    &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: "tenant", UID: "cluster"}},
			Before:   []types.UID{"a", "b", "c"},
			Retrying: job("first", ""), Failed: job("first", "Failed"),
			Executors:   []core.Pod{executorPod("first", "p1", "first-uid"), executorPod("first", "p2", "first-uid")},
			AfterRepair: job("first", "Failed"), Withdrawn: h.withdrawn.DeepCopy(), Released: job("first", "Failed"),
			Successful: job("second", "Complete"), Protected: []types.UID{"a", "b", "c"},
			Final: h.final.DeepCopy(), Replaced: []types.UID{"d", "e", "f"},
		}
		e.Released.Spec.TTLSecondsAfterFinished = ptr.To(int32(3600))
		return e
	}
	ok := sample()
	require.NoError(t, ok.Verify(h.first, h.retry))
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
			require.Error(t, e.Verify(h.first, h.retry), "unearned credit")
		})
	}
}
