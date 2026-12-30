package rolling

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/test/lifecycle"
	evidence "github.com/kubebao/openbao-operator/test/lifecycle/backup"
	"github.com/kubebao/openbao-operator/test/lifecycle/history"
	"github.com/kubebao/openbao-operator/test/lifecycle/recovery"
	contract "github.com/kubebao/openbao-operator/test/lifecycle/upgrade"
	"github.com/kubebao/openbao-operator/test/simulation"
)

func (w *snapshotWorld) record(e lifecycle.SnapshotEvent) {
	e.Process = w.schedule.Process()
	e.Dispatch = w.schedule.Current().ID
	w.observations = append(w.observations, e)
}

// Keep proposals distinct from accepted operations. Only the persisted
// checkpoint read by the manager can establish acceptance. Stable aliases
// hide generated execution IDs after we compare the actual identities.
func (w *snapshotWorld) observeRequest(c *api.OpenBaoCluster) {
	target := w.set()
	target.Spec.Template.Spec.Containers[0].Image = w.image
	hash, err := portworkload.RollingTarget(target)
	require.NoError(w.t, err)
	if w.scenario.accepted() {
		p := c.Status.Upgrade
		require.NotNil(w.t, p)
		w.request = contract.Attempt{
			ClusterUID: string(c.UID), From: p.FromVersion, Target: p.TargetVersion,
			Transition: "existing", AttemptID: snapshotFailedID,
			PoolUID: string(target.UID), TargetHash: hash,
		}
		if p.ExecutionID == snapshotFailedID {
			w.record(lifecycle.SnapshotEvent{Kind: lifecycle.SnapshotAccepted, Attempt: w.request})
		}
		return
	}
	if c.Spec.Version == c.Status.CurrentVersion {
		if w.request != (contract.Attempt{}) {
			w.record(lifecycle.SnapshotEvent{Kind: lifecycle.SnapshotWithdrawn, Attempt: w.request})
			w.request = contract.Attempt{}
		}
		return
	}
	// A resolved target can change at the same generation. Conversely,
	// edits to the periodic schedule preserve the current proposal.
	proposal := contract.Attempt{
		ClusterUID: string(c.UID), From: c.Status.CurrentVersion, Target: c.Spec.Version,
		Transition: w.request.Transition, AttemptID: w.request.AttemptID,
		PoolUID: string(target.UID), TargetHash: hash,
	}
	if proposal != w.request {
		w.requestSeq++
		id := strconv.Itoa(w.requestSeq)
		proposal.Transition, proposal.AttemptID = "request-"+id, "start-"+id
		w.request = proposal
	}
	w.record(lifecycle.SnapshotEvent{Kind: lifecycle.SnapshotRequested, Attempt: w.request})
}

func (w *snapshotWorld) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	job, ok := obj.(*batchv1.Job)
	if !ok {
		return w.Client.Create(ctx, obj, opts...)
	}
	w.t.Helper()
	require.Equal(w.t, constants.BackupTypePreUpgrade, job.Labels[constants.LabelOpenBaoBackupType])
	require.EqualValues(w.t, 3, *job.Spec.BackoffLimit, "create %s", job.Name)
	require.NotContains(w.t, job.Annotations, "openbao.org/backup-key")
	// Read the durable binding before the Job can act. A later workload
	// observation cannot establish what this worker was asked to protect.
	c := w.cluster()
	require.True(w.t, metav1.IsControlledBy(job, c))
	p := c.Status.RollingPreparation()
	require.NotNil(w.t, p)
	require.Equal(w.t, job.Name, p.SnapshotJob)
	require.NotEmpty(w.t, p.Attempt)
	require.Equal(w.t, w.request.PoolUID, p.PoolUID)
	require.Equal(w.t, w.request.TargetHash, p.TargetHash)
	job.UID = types.UID(fmt.Sprintf("snapshot-%d", len(w.jobs)+1))
	if err := w.Client.Create(ctx, job, opts...); err != nil {
		return err
	}
	if w.scenario.accepted() {
		require.Equal(w.t, snapshotFailedID, p.Attempt)
		require.Equal(w.t, c.Spec.Upgrade.Requests.Retry, p.SnapshotRetry)
	} else {
		require.NotEqual(w.t, w.preparedAttempt, p.Attempt, "resubmission reused the withdrawn attempt")
	}
	w.preparedAttempt = p.Attempt
	w.lastJobStart = len(w.observations)
	w.jobs = append(w.jobs, client.ObjectKeyFromObject(job))
	w.origins[job.UID] = evidence.Job{
		Execution:  evidence.Execution{ClusterUID: string(c.UID), ID: job.Name, JobUID: string(job.UID)},
		PreUpgrade: true, ResetRequest: p.SnapshotRetry,
		From: p.FromVersion, Target: p.TargetVersion, PoolUID: p.PoolUID, TargetHash: p.TargetHash,
		Transition: w.request.Transition, AttemptID: w.request.AttemptID,
	}
	return nil
}

// Both clients write to the same store. Only the cached client has a Job
// view. It follows the store until the scenario delivers a stale copy.
type snapshotClient struct {
	*snapshotWorld
	jobView *simulation.View[*batchv1.Job]
}

func (c snapshotClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if jobs, ok := list.(*batchv1.JobList); ok {
		for i := range jobs.Items {
			c.observeJob(&jobs.Items[i])
		}
	}
	return nil
}

func (c snapshotClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object,
	opts ...client.GetOption,
) error {
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	switch v := obj.(type) {
	case *api.OpenBaoCluster:
		c.read = v.DeepCopy()
	case *appsv1.StatefulSet:
		c.voters = v.DeepCopy()
	case *corev1.Pod:
		c.pods[key] = metav1.ObjectMeta{UID: v.UID, ResourceVersion: v.ResourceVersion}
	case *batchv1.Job:
		c.observeJob(v)
	}
	return nil
}

// Cleanup reads the cache. Admission and lock release list live workers.
// The reader determines the authority of a result for both List and Get.
func (c snapshotClient) observeJob(j *batchv1.Job) {
	origin, ok := c.origins[j.UID]
	if !ok || c.finding.Attempt != 0 {
		return
	}
	kind := lifecycle.SnapshotResult
	if c.jobView != nil {
		if cached, ok := c.jobView.Read(); ok && cached.UID == j.UID {
			*j = *cached
		}
		kind = lifecycle.SnapshotNotice
	} else {
		c.record(lifecycle.SnapshotEvent{Kind: lifecycle.SnapshotJob, Job: origin})
	}
	terminal := kube.JobTerminalCondition(j)
	if terminal == "" {
		return
	}
	if kind == lifecycle.SnapshotResult && terminal == batchv1.JobComplete {
		c.selectCapture(j.Name, j.UID)
	}
	c.record(lifecycle.SnapshotEvent{Kind: kind, Receipt: evidence.Receipt{
		Execution: origin.Execution, Succeeded: terminal == batchv1.JobComplete, CaptureID: c.captures[j.UID].CaptureID,
	}})
}

// Read the original artifact metadata from the simulated backup store.
// A restart cannot turn the current data epoch into the capture epoch.
func (w *snapshotWorld) selectCapture(name string, uid types.UID) {
	capture, ok := w.captures[uid]
	if !ok || w.selected[name] == uid {
		return
	}
	if capture.Process != w.schedule.Process() {
		w.record(capture)
	}
	w.selected[name] = uid
}

func (w *snapshotWorld) sawResult(kind lifecycle.SnapshotKind, receipt evidence.Receipt) bool {
	return slices.ContainsFunc(w.observations, func(e lifecycle.SnapshotEvent) bool {
		return e.Kind == kind && e.Receipt == receipt
	})
}

// A completed preparation survives Job cleanup. Link the new status read
// to an observed success and its original binding before redelivery. A Job
// name, a cached notification or a capture alone cannot establish success.
func (w *snapshotWorld) observeReceipt(c *api.OpenBaoCluster) {
	p := c.Status.RollingPreparation()
	if p == nil || !p.SnapshotComplete || p.SnapshotUID == "" || w.selected[p.SnapshotJob] != "" {
		return
	}
	uid := types.UID(p.SnapshotUID)
	origin, ok := w.origins[uid]
	if !ok || string(c.UID) != origin.ClusterUID || origin.ID != p.SnapshotJob ||
		p.Attempt != w.preparedAttempt || origin.Transition != w.request.Transition ||
		origin.AttemptID != w.request.AttemptID || origin.PoolUID != p.PoolUID || origin.TargetHash != p.TargetHash ||
		origin.From != p.FromVersion || origin.Target != p.TargetVersion {
		return
	}
	receipt := evidence.Receipt{Execution: origin.Execution, Succeeded: true, CaptureID: w.captures[uid].CaptureID}
	if receipt.CaptureID == "" || !w.sawResult(lifecycle.SnapshotResult, receipt) {
		return
	}
	w.record(lifecycle.SnapshotEvent{Kind: lifecycle.SnapshotJob, Job: origin})
	w.selectCapture(p.SnapshotJob, uid)
	w.record(lifecycle.SnapshotEvent{Kind: lifecycle.SnapshotResult, Receipt: receipt})
}

func (w *snapshotWorld) checkReceiptControls() {
	w.t.Helper()
	for _, change := range []func(*api.RollingPreparation){
		func(p *api.RollingPreparation) { p.SnapshotUID = "different-job" },
		func(p *api.RollingPreparation) { p.SnapshotComplete = false },
		func(p *api.RollingPreparation) { p.Attempt = "different-attempt" },
		func(p *api.RollingPreparation) { p.TargetHash = "different-target" },
	} {
		c := w.cluster()
		change(c.Status.RollingPreparation())
		w.observeReceipt(c)
		require.Empty(w.t, w.selected)
	}
}

// A retry can first disrupt a voter by deleting it under OnDelete.
// The plan binds the still-failed attempt and pending decision to that UID.
// The manager acknowledges the retry only after it has repaired the voters.
func (w *snapshotWorld) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return w.Client.Delete(ctx, obj, opts...)
	}
	prefix := len(w.observations)
	w.recordSubmission(pod, opts...)
	require.True(w.t, w.scenario.accepted())
	require.Equal(w.t, w.key.Name+"-2", pod.Name)
	if w.finding.Verdict != history.Pass {
		return fmt.Errorf("unsafe voter delete: %+v", w.finding)
	}
	// A name-only delete of the very same object has no such protection.
	fork := *w
	fork.observations = slices.Clone(w.observations[:prefix])
	fork.recordSubmission(pod)
	require.Equal(w.t, history.Fail, fork.finding.Verdict)
	require.Equal(w.t, "ResetTargetsObservedPod", fork.finding.Rule)
	err := w.Client.Delete(ctx, obj, opts...)
	w.released = err == nil
	return err
}

func (w *snapshotWorld) Patch(ctx context.Context, obj client.Object, patch client.Patch,
	opts ...client.PatchOption,
) error {
	set, ok := obj.(*appsv1.StatefulSet)
	if !ok {
		return w.Client.Patch(ctx, obj, patch, opts...)
	}
	// A patch can carry changes absent from the object supplied to Patch.
	// Evaluate its effect on a copy before forwarding the real submission.
	live := w.set()
	probe := fake.NewClientBuilder().WithScheme(w.Scheme()).WithObjects(live).Build()
	submitted := set.DeepCopy()
	require.NoError(w.t, probe.Patch(ctx, submitted, patch, opts...))
	if rolling := submitted.Spec.UpdateStrategy.RollingUpdate; rolling == nil || ptr.Deref(rolling.Partition, 0) >= 3 {
		return w.Client.Patch(ctx, obj, patch, opts...)
	}
	w.recordSubmission(submitted)
	require.False(w.t, w.scenario.accepted())
	require.Equal(w.t, history.Pass, w.finding.Verdict, "%+v", w.finding)
	w.checkSubmissionControls(submitted)
	err := w.Client.Patch(ctx, obj, patch, opts...)
	require.EqualValues(w.t, 2, *set.Spec.UpdateStrategy.RollingUpdate.Partition)
	w.released = err == nil
	return err
}

// Each fork retains the successful receipt. A different preparation,
// an unresolved selection or an absent checkpoint must still block release.
func (w *snapshotWorld) checkSubmissionControls(submitted *appsv1.StatefulSet) {
	w.t.Helper()
	first := slices.IndexFunc(w.observations, func(e lifecycle.SnapshotEvent) bool {
		return e.Kind == lifecycle.SnapshotAccepted
	})
	require.Positive(w.t, first)
	const changedImage = "changed submitted image"
	for _, missing := range []string{"checkpoint", "receipt", "binding", changedImage} {
		fork := *w
		fork.observations = slices.Clone(w.observations[:first])
		fork.read = w.read.DeepCopy()
		proposed := submitted.DeepCopy()
		switch missing {
		case "checkpoint":
			fork.read.Status.Upgrade = nil
		case "receipt":
			fork.read.Status.Upgrade.PreUpgradeSnapshotJobName = "unknown"
		case "binding":
			fork.preparedAttempt = w.preparedAttempt + "-other"
		case changedImage:
			proposed.Spec.Template.Spec.Containers[0].Image = "unaccepted-image"
		}
		fork.recordSubmission(proposed)
		require.Equal(w.t, history.Fail, fork.finding.Verdict)
		require.Equal(w.t, len(fork.observations), fork.finding.Attempt)
		if missing == changedImage {
			require.Contains(w.t, fork.finding.Reason, "target hash differs")
		}
	}
}

// Record even invalid submissions before the caller checks their safety.
// Convert a publication to the proposal's alias only after verifying that
// the checkpoint covers the preparation observed at Job submission.
func (w *snapshotWorld) recordSubmission(obj client.Object, opts ...client.DeleteOption) {
	action := lifecycle.SnapshotEvent{Kind: lifecycle.SnapshotDisruption, SelectionRequired: true}
	pod, _ := obj.(*corev1.Pod)
	if pod != nil {
		observed := w.pods[client.ObjectKeyFromObject(pod)]
		action.PodUID = string(observed.UID)
		action.Delete.ObservedVersion = observed.ResourceVersion
		if conditions := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions; conditions != nil {
			action.Delete.RequiredUID = string(ptr.Deref(conditions.UID, ""))
			action.Delete.RequiredVersion = ptr.Deref(conditions.ResourceVersion, "")
		}
		w.recordResetPlan(pod.Name)
	}
	if c := w.read; c != nil && c.Status.Upgrade != nil && w.voters != nil {
		p := c.Status.Upgrade
		a := w.request
		a.ClusterUID, a.From, a.Target = string(c.UID), p.FromVersion, p.TargetVersion
		a.PoolUID = string(w.voters.UID)
		hash, err := portworkload.RollingTarget(w.voters)
		require.NoError(w.t, err)
		a.TargetHash = hash
		a.AttemptID = p.ExecutionID
		if pod == nil {
			a.AttemptID = ""
			pub, observed := (renderingRetryGuard{}).ObserveVoterUpgrade(c, w.voters)
			budget, bound := upgrade.RollingReadinessBudget(p.ExecutionID)
			if observed && bound && p.ExecutionID == upgrade.NewRollingPublicationID(c, w.voters, pub, w.preparedAttempt, budget) {
				a.AttemptID = w.request.AttemptID
			}
			w.record(lifecycle.SnapshotEvent{Kind: lifecycle.SnapshotAccepted, Attempt: a})
		} else if p.Failure != nil && c.Spec.Upgrade != nil && c.Spec.Upgrade.Requests != nil {
			decision := c.Spec.Upgrade.Requests.Retry
			if ack := c.Status.UpgradeRequests; ack == nil || ack.LastHandledRetry != decision {
				action.Retry = contract.Retry{DecisionID: decision, PreviousID: p.ExecutionID}
			}
		}
		action.Attempt = a
		if submitted, ok := obj.(*appsv1.StatefulSet); ok {
			action.Attempt.PoolUID = string(submitted.UID)
			action.Attempt.TargetHash, err = portworkload.RollingTarget(submitted)
			require.NoError(w.t, err)
		}
		action.CaptureID = w.captures[w.selected[p.PreUpgradeSnapshotJobName]].CaptureID
	}
	w.record(lifecycle.SnapshotEvent{Kind: lifecycle.SnapshotData,
		Data: recovery.Data{ClusterUID: w.request.ClusterUID, Epoch: 1}})
	w.record(action)
	w.finding = lifecycle.CheckSnapshot(w.observations)
}

// The observed plan and the pending request are independent inputs. A
// missing or stale plan supplies no reset permission for the Pod delete.
func (w *snapshotWorld) recordResetPlan(name string) {
	set := w.voters
	if set == nil || set.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
		return
	}
	var plan retryResetPlan
	err := json.Unmarshal([]byte(set.Annotations[constants.AnnotationVoterRetryReset]), &plan)
	if err != nil || plan.Complete || plan.Context.StatefulSet != set.UID ||
		plan.Context.Revision != set.Status.UpdateRevision {
		return
	}
	for _, p := range plan.Pods {
		if p.Name != name {
			continue
		}
		attempt := w.request
		attempt.ClusterUID = string(plan.Context.Cluster)
		w.record(lifecycle.SnapshotEvent{
			Kind: lifecycle.SnapshotResetPlan, Attempt: attempt, PodUID: string(p.UID),
			Retry: contract.Retry{DecisionID: plan.Context.Request, PreviousID: plan.Context.Attempt},
		})
		return
	}
}

// A Job name can contain a generated execution ID. Keep the actual names
// for all checks against Kubernetes. Assign a stable name on export, in
// observation order. Equal names remain equal even when a Job is recreated.
func (w *snapshotWorld) trace() lifecycle.SnapshotTrace {
	names := make(map[string]string)
	alias := func(id string) string {
		if id != "" && names[id] == "" {
			names[id] = "job-" + strconv.Itoa(len(names)+1)
		}
		return names[id]
	}
	events := slices.Clone(w.observations)
	for i := range events {
		events[i].Job.ID = alias(events[i].Job.ID)
		events[i].Receipt.ID = alias(events[i].Receipt.ID)
	}
	return lifecycle.SnapshotTrace{Version: lifecycle.SnapshotVersion, Events: events}
}

func TestSnapshotTraceKeepsJobIdentity(t *testing.T) {
	first := evidence.Execution{ID: "generated", JobUID: "original"}
	replacement := evidence.Execution{ID: first.ID, JobUID: "replacement"}
	other := evidence.Execution{ID: "other", JobUID: first.JobUID}
	w := snapshotWorld{observations: []lifecycle.SnapshotEvent{
		{Kind: lifecycle.SnapshotNotice, Receipt: evidence.Receipt{Execution: first}},
		{Kind: lifecycle.SnapshotJob, Job: evidence.Job{Execution: replacement}},
		{Kind: lifecycle.SnapshotJob, Job: evidence.Job{Execution: other}},
	}}
	events := w.trace().Events
	require.Equal(t, "job-1", events[0].Receipt.ID)
	require.Equal(t, events[0].Receipt.ID, events[1].Job.ID)
	require.NotEqual(t, events[0].Receipt.JobUID, events[1].Job.JobUID)
	require.NotEqual(t, events[0].Receipt.ID, events[2].Job.ID)
	require.Equal(t, events[0].Receipt.JobUID, events[2].Job.JobUID)
	require.Empty(t, events[2].Receipt.ID)
	require.Equal(t, first, w.observations[0].Receipt.Execution)
}

func (w *snapshotWorld) save() {
	w.t.Helper()
	dir := w.t.ArtifactDir()
	for name, value := range map[string]any{
		"observations": w.trace(),
		"schedule":     w.schedule.Trace(), "findings": []history.Finding{w.finding},
	} {
		data, err := json.MarshalIndent(value, "", "  ")
		require.NoError(w.t, err)
		require.NoError(w.t, os.WriteFile(filepath.Join(dir, name+".json"), append(data, '\n'), 0600))
	}
}

func (w *snapshotWorld) verify() {
	t := w.t
	t.Helper()
	require.Equal(t, 2, w.schedule.Process())
	job := w.expectedJob()
	require.Equal(t, job.Name, w.cluster().Status.Upgrade.PreUpgradeSnapshotJobName)
	if w.scenario == retryWorker {
		require.EqualValues(t, 1, w.cluster().Generation)
		require.Equal(t, types.UID("snapshot-1"), job.UID)
		require.EqualValues(t, 1, job.Status.Failed)
		require.EqualValues(t, 1, job.Status.Succeeded)
		require.Zero(t, w.failures)
	}
	require.Equal(t, "2.6.1", w.cluster().Status.CurrentVersion)
	require.Equal(t, snapshotDesiredVersion, w.cluster().Status.Upgrade.TargetVersion)
	if w.scenario.accepted() {
		require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, w.set().Spec.UpdateStrategy.Type)
		require.Equal(t, snapshotFailedID, w.cluster().Status.Upgrade.ExecutionID)
		require.Equal(t, "retry-b", w.observations[len(w.observations)-1].Retry.DecisionID)
	} else {
		require.True(t, w.published)
		require.EqualValues(t, 2, *w.set().Spec.UpdateStrategy.RollingUpdate.Partition)
	}
	require.Equal(t, history.Pass, w.finding.Verdict)
	require.Equal(t, len(w.observations), w.finding.Attempt)
	data, err := json.Marshal(w.trace())
	require.NoError(t, err)
	trace, err := lifecycle.DecodeSnapshot(data)
	require.NoError(t, err)
	replay := trace.Events
	require.Equal(t, w.finding, lifecycle.CheckSnapshot(replay))
	// A later success cannot make an earlier attempted disruption safe.
	action := replay[len(replay)-1]
	require.Equal(t, w.captures[job.UID].CaptureID, action.CaptureID)
	require.NotEmpty(t, action.CaptureID)
	require.Equal(t, w.request.TargetHash, action.Attempt.TargetHash)
	require.Equal(t, w.request.PoolUID, action.Attempt.PoolUID)
	if w.scenario == restartCaptured || w.scenario == restartPrepared {
		require.EqualValues(t, 2, w.cluster().Generation)
		require.Equal(t, 1, w.requestSeq)
		// Redelivery must re-establish artifact order. A successful result
		// in the new process cannot rely on its predecessor's data read.
		oldOnly := slices.DeleteFunc(slices.Clone(replay), func(e lifecycle.SnapshotEvent) bool {
			return e.Kind == lifecycle.SnapshotCaptured && e.Process == action.Process
		})
		missing := lifecycle.CheckSnapshot(oldOnly)
		require.Equal(t, history.Fail, missing.Verdict)
		require.Contains(t, missing.Reason, "missing capture order evidence")
	}
	if w.scenario == changedDefault {
		require.Equal(t, 2, w.requestSeq)
		require.EqualValues(t, 1, w.cluster().Generation)
	}
	isReceipt := func(e lifecycle.SnapshotEvent) bool {
		return e.Kind == lifecycle.SnapshotResult && e.Receipt.CaptureID == action.CaptureID
	}
	first := slices.IndexFunc(replay, isReceipt)
	require.Positive(t, first)
	premature := slices.DeleteFunc(slices.Clone(replay), isReceipt)
	at := len(premature)
	premature = append(premature, replay[first])
	failure := lifecycle.CheckSnapshot(premature)
	require.Equal(t, history.Fail, failure.Verdict)
	require.Equal(t, at, failure.Attempt)
	require.Equal(t, "RecoveryEvidenceCurrent", failure.Rule)
	require.Contains(t, failure.Reason, "no matching snapshot result")

	if w.scenario == delayedJob || w.scenario == changedDefault {
		// Require actual delivery. The earlier capture exists, but a notice
		// from the cache cannot establish the new transition's receipt.
		old := w.captures[w.job(0).UID].CaptureID
		require.Less(t, w.lastJobStart, first)
		notice := slices.IndexFunc(replay[w.lastJobStart:first], func(e lifecycle.SnapshotEvent) bool {
			return e.Kind == lifecycle.SnapshotNotice && e.Receipt.CaptureID == old
		})
		require.GreaterOrEqual(t, notice, 0, "old success never reached the new request")
		stale := slices.Clone(replay)
		stale[len(stale)-1].CaptureID = old
		require.Equal(t, history.Fail, lifecycle.CheckSnapshot(stale).Verdict)
	}
	// An API recording alone lacks the executor's artifact and data facts.
	for i, e := range replay {
		switch e.Kind {
		case lifecycle.SnapshotCaptured, lifecycle.SnapshotData:
			replay[i] = lifecycle.SnapshotEvent{Kind: lifecycle.SnapshotGap, Process: e.Process}
		default:
			replay[i].CaptureID = ""
			replay[i].Receipt.CaptureID = ""
		}
	}
	require.Equal(t, history.Inconclusive, lifecycle.CheckSnapshot(replay).Verdict)
}
