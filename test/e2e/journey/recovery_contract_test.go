package journey

import (
	"fmt"
	"strings"
	"testing"
	"time"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

type restoreFixture struct {
	artifact Artifact
	request  *api.OpenBaoRestore
	job      *batch.Job
	pods     []core.Pod
	target   *core.Pod
	reader   *core.Pod
}

func (f *restoreFixture) check() error {
	return f.artifact.CheckRestoreExecutor(f.request, f.job, f.pods, f.target)
}

// Model the persisted objects independently of the Job builder and the backup producer.
func successfulRestore() restoreFixture {
	at := metav1.NewTime(time.Unix(42, 0))
	digest := "sha256:" + strings.Repeat("b", 64)
	a := Artifact{successes: 1, completed: at.Time, attemptReceipt: attemptReceipt{Time: at.Time, ScheduledTime: at.Time}, ClusterUID: "cluster-id", JobUID: "upload-job", PodUID: "uploader", Key: "chosen.snap",
		Summary: api.BackupSnapshotSummary{Digest: digest, Size: 456, ClusterID: "native-id", Version: "2.7.4"},
		store:   objectStore{provider: "s3", endpoint: "http://store", bucket: "snapshots", s3Secret: "manual"}}
	r := &api.OpenBaoRestore{ObjectMeta: metav1.ObjectMeta{Name: "recover", Namespace: "tenant", UID: "request-id"}}
	r.Spec.Cluster = "source"
	r.Spec.Source = api.RestoreSource{Key: "chosen.snap",
		Target: api.BackupTarget{Provider: "s3", Endpoint: "http://store", Bucket: "snapshots"}}
	r.Spec.Source.Target.CredentialsSecretRef = &core.LocalObjectReference{Name: "manual"}
	r.Status = api.OpenBaoRestoreStatus{Phase: "Unknown", SnapshotKey: "chosen.snap",
		Execution: &api.RestoreExecutionStatus{OperationID: "request-id", TargetUID: "cluster-id", Stage: "Unknown",
			JobName: "restore-recover", JobUID: "job-id", TerminalResult: "Succeeded", TerminalObservedAt: &at},
		SubmissionClaim: &api.RestoreSubmissionClaim{PodUID: "executor-id", Digest: digest, Size: 456, ClaimedAt: at,
			TargetPodName: "source-0", TargetPodUID: "voter-id", TargetPodIP: "10.1.2.3", TargetContainerID: "containerd://original"}}
	job := &batch.Job{ObjectMeta: metav1.ObjectMeta{Name: "restore-recover", Namespace: "tenant", UID: "job-id",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(r, api.GroupVersion.WithKind("OpenBaoRestore"))},
		Labels:          map[string]string{"openbao.org/component": "restore", "openbao.org/cluster": "source"},
		Annotations:     map[string]string{"openbao.org/owner-uid": "request-id", "openbao.org/restore-execution-id": "request-id"}},
		Status: batch.JobStatus{Succeeded: 1, Conditions: []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}}}
	job.Spec.Template.Spec.Containers = []core.Container{{Name: "restore", Env: []core.EnvVar{
		{Name: "RESTORE_KEY", Value: "chosen.snap"}, {Name: "BACKUP_PROVIDER", Value: "s3"},
		{Name: "BACKUP_BUCKET", Value: "snapshots"}, {Name: "RESTORE_BUCKET", Value: "snapshots"},
		{Name: "BACKUP_ENDPOINT", Value: "http://store"}, {Name: "RESTORE_ENDPOINT", Value: "http://store"},
		{Name: "RESTORE_REQUEST_NAME", Value: "recover"}, {Name: "RESTORE_REQUEST_UID", Value: "request-id"},
		{Name: backupPathStyle, Value: fixturePathStyle}, {Name: "RESTORE_USE_PATH_STYLE", Value: fixturePathStyle},
	}}}
	mountFixtureCredentials(&job.Spec.Template.Spec, "storage", "manual")
	pod := core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "executor", Namespace: "tenant", UID: "executor-id",
		Labels:          map[string]string{"batch.kubernetes.io/controller-uid": "job-id", "batch.kubernetes.io/job-name": "restore-recover"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batch.SchemeGroupVersion.WithKind("Job"))}},
		Spec: *job.Spec.Template.Spec.DeepCopy(), Status: core.PodStatus{Phase: core.PodSucceeded,
			ContainerStatuses: []core.ContainerStatus{{Name: "restore", State: core.ContainerState{
				Terminated: &core.ContainerStateTerminated{StartedAt: at, FinishedAt: at, ExitCode: 0}}}}}}
	target := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "source-0", Namespace: "tenant", UID: "voter-id"},
		Status: core.PodStatus{Phase: core.PodRunning, PodIP: "10.1.2.3", ContainerStatuses: []core.ContainerStatus{
			{Name: "openbao", ContainerID: "containerd://original", State: core.ContainerState{Running: &core.ContainerStateRunning{}}}}}}
	return restoreFixture{artifact: a, request: r, job: job, pods: []core.Pod{pod}, target: target}
}

const otherValue = "other-value"

func TestRestorePreparation(t *testing.T) {
	f := successfulRestore()
	held := f.request
	held.Generation = 2
	prepared := held.DeepCopy()
	prepared.Status.Phase = "Running"
	prepared.Status.Execution.Stage = "Prepared"
	prepared.Status.Execution.JobUID = ""
	prepared.Status.Execution.TerminalResult = ""
	prepared.Status.Execution.TerminalObservedAt = nil
	prepared.Status.SubmissionClaim = nil
	prepared.Status.Conditions = []metav1.Condition{{Type: "RestoreConfigurationReady", Status: metav1.ConditionTrue, Reason: "Ready", ObservedGeneration: 2}}
	for name, change := range map[string]func(*api.OpenBaoRestore){
		"missing readiness":         func(r *api.OpenBaoRestore) { r.Status.Conditions = nil },
		"stale readiness":           func(r *api.OpenBaoRestore) { r.Status.Conditions[0].ObservedGeneration-- },
		"not ready":                 func(r *api.OpenBaoRestore) { r.Status.Conditions[0].Reason = "Pending" },
		"other target":              func(r *api.OpenBaoRestore) { r.Status.Execution.TargetUID = "replaced" },
		"already created":           func(r *api.OpenBaoRestore) { r.Status.Execution.Stage = api.RestoreExecutionStageCreated },
		"premature claim":           func(r *api.OpenBaoRestore) { r.Status.SubmissionClaim = held.Status.SubmissionClaim },
		"premature terminal result": func(r *api.OpenBaoRestore) { r.Status.Execution.TerminalResult = "Succeeded" },
		"premature terminal time":   func(r *api.OpenBaoRestore) { r.Status.Execution.TerminalObservedAt = ptr.To(metav1.Now()) },
	} {
		t.Run(name, func(t *testing.T) {
			s := RestoreStart{Generation: 2, Target: f.artifact.ClusterUID}
			current := prepared.DeepCopy()
			change(current)
			require.Error(t, s.Observe(current))
		})
	}
	s := RestoreStart{Generation: 2, Target: f.artifact.ClusterUID}
	require.NoError(t, s.Observe(prepared))
	require.True(t, s.Prepared())
	running := prepared.DeepCopy()
	running.Status.Execution.Stage = "Created"
	running.Status.SubmissionClaim = held.Status.SubmissionClaim.DeepCopy()
	t.Run("claim before Job UID", func(t *testing.T) {
		observer := s
		require.ErrorContains(t, observer.Observe(running), "first restore claim")
	})
	running.Status.Execution.JobUID = held.Status.Execution.JobUID
	t.Run("claim first seen at Unknown", func(t *testing.T) {
		observer := s
		noClaim := running.DeepCopy()
		noClaim.Status.SubmissionClaim = nil
		require.NoError(t, observer.Observe(noClaim))
		require.ErrorContains(t, observer.Observe(held), "first restore claim")
	})
	require.NoError(t, s.Observe(running))
	require.NoError(t, s.Observe(held))
	running.Status.SubmissionClaim.PodUID = "replaced"
	require.Error(t, s.Observe(running))
	held.Status.Execution.JobUID = ""
	require.Error(t, s.Observe(held))
}

func TestRestoreExecutor(t *testing.T) {
	const priorUID = "prior-uid"
	const malformedValue = "malformed"
	f := successfulRestore()
	require.NoError(t, f.check())
	for name, change := range map[string]func(*restoreFixture){
		"missing request":    func(f *restoreFixture) { f.request = nil },
		"missing receipt":    func(f *restoreFixture) { f.request.Status.Execution = nil },
		"missing Job":        func(f *restoreFixture) { f.job = nil },
		"missing claim":      func(f *restoreFixture) { f.request.Status.SubmissionClaim = nil },
		"missing voter":      func(f *restoreFixture) { f.target = nil },
		"missing executor":   func(f *restoreFixture) { f.pods = nil },
		"missing claim time": func(f *restoreFixture) { f.request.Status.SubmissionClaim.ClaimedAt = metav1.Time{} },
		"other namespace":    func(f *restoreFixture) { f.job.Namespace = otherValue },
		"different cluster":  func(f *restoreFixture) { f.request.Status.Execution.TargetUID = "target-replacement" },
		"other operation": func(f *restoreFixture) {
			f.request.Status.Execution.OperationID = otherValue
			f.job.Annotations["openbao.org/restore-execution-id"] = otherValue
		},
		"no execution annotation": func(f *restoreFixture) { delete(f.job.Annotations, "openbao.org/restore-execution-id") },
		"wrong owner annotation":  func(f *restoreFixture) { f.job.Annotations["openbao.org/owner-uid"] = otherValue },
		"wrong component":         func(f *restoreFixture) { f.job.Labels["openbao.org/component"] = "backup" },
		"wrong cluster label":     func(f *restoreFixture) { f.job.Labels["openbao.org/cluster"] = otherValue },
		"missing controller":      func(f *restoreFixture) { f.job.OwnerReferences[0].Controller = nil },
		"wrong owner group":       func(f *restoreFixture) { f.job.OwnerReferences[0].APIVersion = "other.org/v1alpha1" },
		"wrong owner kind":        func(f *restoreFixture) { f.job.OwnerReferences[0].Kind = "OpenBaoCluster" },
		"wrong owner UID": func(f *restoreFixture) {
			// Both executor specs refer to the same foreign controller.
			f.job.OwnerReferences[0].UID = priorUID
			f.job.Spec.Template.Spec.Containers[0].Env[7].Value = priorUID
			f.pods[0].Spec.Containers[0].Env[7].Value = priorUID
		},
		"wrong Job name":      func(f *restoreFixture) { f.request.Status.Execution.JobName = otherValue },
		"replaced Job":        func(f *restoreFixture) { f.request.Status.Execution.JobUID = priorUID },
		"no terminal receipt": func(f *restoreFixture) { f.request.Status.Execution.TerminalObservedAt = nil },
		"wrong phase":         func(f *restoreFixture) { f.request.Status.Phase = "Running" },
		"wrong stage":         func(f *restoreFixture) { f.request.Status.Execution.Stage = "Created" },
		"failed receipt":      func(f *restoreFixture) { f.request.Status.Execution.TerminalResult = "Failed" },
		"success count alone": func(f *restoreFixture) { f.job.Status.Conditions = nil },
		"earlier failure":     func(f *restoreFixture) { f.job.Status.Failed++ },
		"uncounted failure": func(f *restoreFixture) {
			pending := &batch.UncountedTerminatedPods{}
			pending.Failed = append(pending.Failed, "prior")
			f.job.Status.UncountedTerminatedPods = pending
		},
		"extra success":          func(f *restoreFixture) { f.job.Status.Succeeded++ },
		"foreign executor":       func(f *restoreFixture) { f.pods[0].OwnerReferences[0].Name = otherValue },
		"wrong controller label": func(f *restoreFixture) { f.pods[0].Labels[batch.ControllerUidLabel] = otherValue },
		"missing Job label":      func(f *restoreFixture) { delete(f.pods[0].Labels, batch.JobNameLabel) },
		"other claimant":         func(f *restoreFixture) { f.request.Status.SubmissionClaim.PodUID = otherValue },
		"claimant is voter": func(f *restoreFixture) {
			f.pods[0].UID, f.request.Status.SubmissionClaim.PodUID = "voter-id", "voter-id"
		},
		"failed Pod":      func(f *restoreFixture) { f.pods[0].Status.Phase = core.PodFailed },
		"sidecar success": func(f *restoreFixture) { f.pods[0].Status.ContainerStatuses[0].Name = "metrics-sidecar" },
		"restarted":       func(f *restoreFixture) { f.pods[0].Status.ContainerStatuses[0].RestartCount++ },
		"not terminated":  func(f *restoreFixture) { f.pods[0].Status.ContainerStatuses[0].State.Terminated = nil },
		"unstarted": func(f *restoreFixture) {
			f.pods[0].Status.ContainerStatuses[0].State.Terminated.StartedAt = metav1.Time{}
		},
		"failed container": func(f *restoreFixture) { f.pods[0].Status.ContainerStatuses[0].State.Terminated.ExitCode = 1 },
		"previous attempt": func(f *restoreFixture) {
			f.pods[0].Status.ContainerStatuses[0].LastTerminationState.Terminated = &core.ContainerStateTerminated{ExitCode: 1}
		},
		"duplicate executor status": func(f *restoreFixture) {
			s := &f.pods[0].Status
			s.ContainerStatuses = append(s.ContainerStatuses, s.ContainerStatuses[0])
		},
		"status key":              func(f *restoreFixture) { f.request.Status.SnapshotKey = otherValue },
		"request credentials":     func(f *restoreFixture) { f.request.Spec.Source.Target.CredentialsSecretRef.Name = scheduledSecret },
		"restore Job credentials": func(f *restoreFixture) { f.job.Spec.Template.Spec.Volumes[0].Secret.SecretName = scheduledSecret },
		"restore Pod credentials": func(f *restoreFixture) { f.pods[0].Spec.Volumes[0].Secret.SecretName = scheduledSecret },
		"request key":             func(f *restoreFixture) { f.request.Spec.Source.Key = otherValue },
		"request store":           func(f *restoreFixture) { f.request.Spec.Source.Target.Bucket = otherValue },
		"same size other bytes":   func(f *restoreFixture) { f.request.Status.SubmissionClaim.Digest = "sha256:" + strings.Repeat("c", 64) },
		"wrong size":              func(f *restoreFixture) { f.request.Status.SubmissionClaim.Size++ },
		"malformed digest": func(f *restoreFixture) {
			f.artifact.Summary.Digest, f.request.Status.SubmissionClaim.Digest = malformedValue, malformedValue
		},
		"empty object":       func(f *restoreFixture) { f.artifact.Summary.Size, f.request.Status.SubmissionClaim.Size = 0, 0 },
		"expected digest":    func(f *restoreFixture) { f.request.Spec.Source.ExpectedDigest = "sha256:" + strings.Repeat("c", 64) },
		"expected size":      func(f *restoreFixture) { f.request.Spec.Source.ExpectedSize = 455 },
		"expected cluster":   func(f *restoreFixture) { f.request.Spec.Source.ExpectedClusterID = otherValue },
		"expected version":   func(f *restoreFixture) { f.request.Spec.Source.ExpectedVersion = "2.7.3" },
		"other member":       func(f *restoreFixture) { f.target.Name = "source-1" },
		"replacement member": func(f *restoreFixture) { f.target.UID = "new" },
		"other IP":           func(f *restoreFixture) { f.target.Status.PodIP = "10.1.2.4" },
		"invalid IP": func(f *restoreFixture) {
			f.target.Status.PodIP, f.request.Status.SubmissionClaim.TargetPodIP = malformedValue, malformedValue
		},
		"malformed container ID": func(f *restoreFixture) {
			f.target.Status.ContainerStatuses[0].ContainerID, f.request.Status.SubmissionClaim.TargetContainerID = malformedValue, malformedValue
		},
		"stopped target": func(f *restoreFixture) { f.target.Status.ContainerStatuses[0].State.Running = nil },
		"other process":  func(f *restoreFixture) { f.target.Status.ContainerStatuses[0].ContainerID = "containerd://new" },
		"sidecar target": func(f *restoreFixture) { f.target.Status.ContainerStatuses[0].Name = "config-sidecar" },
	} {
		t.Run(name, func(t *testing.T) {
			f := successfulRestore()
			change(&f)
			require.Error(t, f.check())
		})
	}
}

func TestRestoreExecutorAttempts(t *testing.T) {
	f := successfulRestore()
	prior := f.pods[0].DeepCopy()
	prior.Name, prior.UID, prior.Status.Phase = "prior", otherValue, core.PodFailed
	prior.Status.ContainerStatuses[0].State.Terminated.ExitCode = 1
	prior.Labels = nil
	f.pods = []core.Pod{*prior, f.pods[0]}
	require.Error(t, f.check())
	f.pods[0], f.pods[1] = f.pods[1], f.pods[0]
	require.Error(t, f.check())
	f.pods[1].OwnerReferences[0].UID = "separate-job"
	require.NoError(t, f.check())
}

func TestRestoreExecutorStorage(t *testing.T) {
	for _, provider := range []string{"s3", "azure"} {
		t.Run(provider, func(t *testing.T) {
			f := successfulRestore()
			source := &f.request.Spec.Source
			if provider != "s3" {
				f.artifact.store = objectStore{provider: provider, bucket: "chosen", endpoint: "http://store", account: "account"}
				source.Target.Provider, source.Target.Bucket = provider, "legacy"
				source.Target.Azure = &api.AzureTargetConfig{StorageAccount: "account", Container: "chosen"}
				azureFixtureEnv(&f.job.Spec.Template.Spec.Containers[0], "account", "chosen")
				f.pods[0].Spec = *f.job.Spec.Template.Spec.DeepCopy()
			}
			require.NoError(t, f.check())
			source.ExpectedClusterID, source.ExpectedVersion = "native-id", "2.7.4"
			source.ExpectedDigest, source.ExpectedSize = "sha256:"+strings.Repeat("b", 64), 456
			require.NoError(t, f.check())
			for _, spec := range []*core.PodSpec{&f.job.Spec.Template.Spec, &f.pods[0].Spec} {
				env := spec.Containers[0].Env
				for i, v := range env {
					env[i].Value = "legacy"
					require.ErrorContains(t, f.check(), v.Name)
					env[i] = v
				}
			}
		})
	}
}

// Use a voter and a reader to distinguish controller ordering from ordinal order.
func restoreInventory(c *api.OpenBaoCluster, voters int32) ([]apps.StatefulSet, []core.Pod) {
	c.Spec.Replicas = voters
	c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	sets := make([]apps.StatefulSet, 0, 2)
	pods := make([]core.Pod, 0, voters+1)
	for _, pool := range []struct {
		name, role string
		count      int32
	}{{c.Name, "voter", voters}, {c.Name + "-read", "reader", 1}} {
		id := pool.role + "-id"
		set := apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: pool.name, Namespace: c.Namespace, UID: types.UID(id + "-set"),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(c, api.GroupVersion.WithKind("OpenBaoCluster"))}}}
		set.Spec.Replicas = ptr.To(pool.count)
		sets = append(sets, set)
		for n := int32(0); n < pool.count; n++ {
			uid := id
			if n != 0 {
				uid += fmt.Sprint(n)
			}
			pod := core.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", pool.name, n), UID: types.UID(uid), Namespace: c.Namespace,
				Labels:          map[string]string{"openbao.org/cluster": c.Name, "openbao.org/workload-pool": pool.role},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&set, apps.SchemeGroupVersion.WithKind("StatefulSet"))}},
				Status: core.PodStatus{Phase: core.PodRunning, Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}}}
			pods = append(pods, pod)
		}
	}
	return sets, pods
}

func recoveryPopulation(t *testing.T) (*RestartPods, []core.Pod) {
	t.Helper()
	c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "source", UID: "cluster-id"}}
	sets, pods := restoreInventory(c, 1)
	population, err := captureRestartPods(c, sets, pods)
	require.NoError(t, err)
	return population, pods
}

func TestRestoreOriginalPopulation(t *testing.T) {
	c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "source", UID: "cluster-id"}}
	sets, pods := restoreInventory(c, 3)
	step := &BackupStep{Execution: &Execution{contract: contract{id: S3Restore}, attempts: map[Action]int{}}}
	_, err := step.ObserveOriginal(c, sets[:1], pods)
	require.Error(t, err, "missing reader StatefulSet")
	_, err = step.ObserveOriginal(c, sets, pods[:3])
	require.Error(t, err, "missing reader Pod")
	first, err := step.ObserveOriginal(c, sets, pods)
	require.NoError(t, err)
	step.attempts[SubmitRestore] = 1
	pods[0].UID, pods[2].UID = pods[2].UID, pods[0].UID
	_, err = step.ObserveOriginal(c, sets, pods)
	require.Error(t, err, "same voter UIDs at different ordinals")
	pods[0].UID, pods[2].UID = pods[2].UID, pods[0].UID
	sets[1].UID = "new-set"
	pods[3].OwnerReferences[0].UID = sets[1].UID
	_, err = step.ObserveOriginal(c, sets, pods)
	require.Error(t, err, "changed reader pool with a matching owner reference")
	sets, pods = restoreInventory(c, 3)
	pods[3].UID = "new-reader"
	_, err = step.ObserveOriginal(c, sets, pods)
	require.Error(t, err, "changed reader UID")
	sets, pods = restoreInventory(c, 3)
	again, err := step.ObserveOriginal(c, sets, pods)
	require.NoError(t, err)
	require.Same(t, first, again)
	c.Generation++
	_, err = step.ObserveOriginal(c, sets, pods)
	require.Error(t, err, "changed generation")
}

func TestS3RestoreVoterSelector(t *testing.T) {
	c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "source", UID: "cluster-id"}}
	sets, pods := restoreInventory(c, 3)
	extra := core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "extra", UID: "extra", Labels: map[string]string{"openbao.org/cluster": "source"}}}
	pods = append(pods, extra)
	// Three voters, one reader and an unrelated Pod. Only the first three
	// may match, even if a different selection has the same size.
	for mask := 0; mask < 32; mask++ {
		for i := range pods {
			delete(pods[i].Labels, "openbao.org/workload-pool")
			if mask&(1<<i) != 0 {
				pods[i].Labels["openbao.org/workload-pool"] = "voter"
			}
		}
		step := &BackupStep{Execution: &Execution{contract: contract{id: S3Restore}}}
		_, err := step.ObserveOriginal(c, sets, pods)
		require.Equal(t, mask == 7, err == nil, "voter mask %05b: %v", mask, err)
	}
	pods[4].DeletionTimestamp = ptr.To(metav1.Now())
	pods[3].Labels["openbao.org/workload-pool"] = "reader"
	check := func() error {
		step := &BackupStep{Execution: &Execution{contract: contract{id: S3Restore}}}
		_, err := step.ObserveOriginal(c, sets, pods)
		return err
	}
	require.Error(t, check(), "a terminating extra voter still matches the selector")
	pods[4].DeletionTimestamp = nil
	pods[4].Labels["openbao.org/cluster"] = "unrelated-cluster"
	require.NoError(t, check(), "ignore a voter from another cluster")
	delete(pods[1].Labels, "openbao.org/cluster")
	require.Error(t, check(), "a pool label alone is insufficient")
	sets, pods = restoreInventory(c, 1)
	require.Error(t, check(), "the S3 case needs three voters")
	sets, pods = restoreInventory(c, 3)
	c.Spec.ReadReplicas = nil
	require.Error(t, check(), "the S3 case needs a reader")
}

func retiring(pod core.Pod) *core.Pod {
	pod.Annotations = map[string]string{"openbao.org/maintenance": "true"}
	pod.DeletionTimestamp = ptr.To(metav1.Now())
	return &pod
}

func TestSerialReplacement(t *testing.T) {
	for _, name := range []string{"serial", "no maintenance", "two deleting", "next while unready", "wrong owner", "missed deletion", "third UID", "lost readiness", "old UID at release"} {
		t.Run(name, func(t *testing.T) {
			population, pods := recoveryPopulation(t)
			for i := range pods {
				old := retiring(pods[i])
				if name == "no maintenance" {
					old.Annotations = nil
					require.Error(t, population.Observe(old, false))
					return
				}
				require.NoError(t, population.Observe(old, false))
				require.False(t, population.Ready(), "a deleting Pod can still have Ready=True")
				if name == "two deleting" {
					require.Error(t, population.Observe(retiring(pods[1]), false))
					return
				}
				next := pods[i].DeepCopy()
				next.UID += ".new"
				if name == "missed deletion" {
					require.Error(t, population.Observe(next, false))
					return
				}
				require.NoError(t, population.Observe(old, true))
				if name == "wrong owner" {
					next.OwnerReferences[0].UID = "new-pool"
					require.Error(t, population.Observe(next, false))
					return
				}
				next.Status.Conditions[0].Status = core.ConditionFalse
				require.NoError(t, population.Observe(next, false))
				if name == "next while unready" {
					require.Error(t, population.Observe(retiring(pods[1]), false))
					return
				}
				next.Status.Conditions[0].Status = core.ConditionTrue
				require.NoError(t, population.Observe(next, false))
				if name == "third UID" {
					next.UID += ".again"
					require.Error(t, population.Observe(next, false))
					return
				}
				if name == "lost readiness" {
					next.Status.Conditions = nil
					require.NoError(t, population.Observe(next, false))
					require.Error(t, population.Observe(retiring(pods[1]), false))
					return
				}
				if name != "old UID at release" {
					pods[i] = *next
				}
			}
			require.True(t, population.Ready())
			require.Error(t, population.CheckReady(pods[:1]))
			err := population.CheckReady(pods)
			require.Equal(t, name == "serial", err == nil, "%v", err)
		})
	}
}

func TestRestartWaitsForHealthyPeers(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		replacement, recovers bool
	}{
		{"unavailable original", false, false}, {"recovered original", false, true},
		{"unavailable replacement", true, false}, {"recovered replacement", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			population, pods := recoveryPopulation(t)
			peer := pods[0].DeepCopy()
			if tc.replacement {
				require.NoError(t, population.Observe(retiring(pods[0]), true))
				peer.UID = "replaced-peer"
				require.NoError(t, population.Observe(peer, false))
			}
			peer.Status.Conditions[0].Status = core.ConditionFalse
			require.NoError(t, population.Observe(peer, false), "waiting is valid while a peer is unavailable")
			if tc.recovers {
				peer.Status.Conditions[0].Status = core.ConditionTrue
				require.NoError(t, population.Observe(peer, false))
			}
			err := population.Observe(retiring(pods[1]), false)
			require.Equal(t, tc.recovers, err == nil, "%v", err)
		})
	}
}

func TestRestartReadyAtRelease(t *testing.T) {
	population, pods := recoveryPopulation(t)
	for i := range pods {
		require.NoError(t, population.Observe(retiring(pods[i]), true))
		pods[i].UID += ".replacement"
		require.NoError(t, population.Observe(&pods[i], false))
	}
	require.True(t, population.Ready())
	pods[0].Status.Conditions = nil
	require.Error(t, population.CheckReady(pods))
	require.False(t, population.Ready())
	require.False(t, population.verified)
}

func restoreWithPopulation(t *testing.T) (restoreFixture, *api.OpenBaoCluster, *BackupStep) {
	t.Helper()
	f := successfulRestore()
	request := f.request
	request.Generation = 3
	request.Status.Conditions = []metav1.Condition{
		{Type: "RestoreComplete", Status: metav1.ConditionUnknown, ObservedGeneration: 3},
		{Type: "RecoveryReleased", Status: metav1.ConditionFalse, ObservedGeneration: 3},
	}
	c := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: request.Spec.Cluster, Namespace: request.Namespace, UID: f.artifact.ClusterUID,
		Annotations: map[string]string{"openbao.org/restore-hold": string(request.UID)}}}
	c.Status.OperationLock = &api.OperationLockStatus{Operation: "Restore", Holder: "openbaorestore/recover", RequestUID: request.UID, AcquiredAt: ptr.To(metav1.Now())}
	c.Spec.Backup = &api.BackupSchedule{Target: request.Spec.Source.Target}
	c.Status.Backup = &api.BackupStatus{SuccessfulBackups: 1, LastBackupTime: &metav1.Time{Time: f.artifact.completed}, LastAttemptTime: &metav1.Time{Time: f.artifact.Time}, LastAttemptScheduledTime: &metav1.Time{Time: f.artifact.ScheduledTime}, LastBackupName: f.artifact.Key, LastBackupSize: 456, LatestSnapshot: &f.artifact.Summary}
	sets, pods := restoreInventory(c, 1)
	pods[0].Status = f.target.Status
	pods[1].Status = *f.target.Status.DeepCopy()
	pods[1].Status.PodIP = "10.1.2.4"
	pods[1].Status.ContainerStatuses[0].ContainerID = "containerd://reader"
	f.target, f.reader = &pods[0], &pods[1]
	step := &BackupStep{Execution: &Execution{attempts: map[Action]int{}}, input: f.artifact}
	_, err := step.ObserveOriginal(c, sets, pods)
	require.NoError(t, err)
	step.attempts[SubmitRestore] = 1
	return f, c, step
}

func TestRestoreTargetRequiresVoter(t *testing.T) {
	f, c, step := restoreWithPopulation(t)
	target := f.reader
	claim := f.request.Status.SubmissionClaim
	claim.TargetPodName, claim.TargetPodUID = target.Name, target.UID
	claim.TargetPodIP, claim.TargetContainerID = target.Status.PodIP, target.Status.ContainerStatuses[0].ContainerID
	require.NoError(t, f.artifact.CheckRestoreExecutor(f.request, f.job, f.pods, target))
	_, err := step.Hold(f.request, c, f.job, f.pods)
	require.ErrorContains(t, err, "original voter", "a reader participates in restart but cannot receive a snapshot")
}

func TestRestoreBindsOriginalProcess(t *testing.T) {
	f, c, step := restoreWithPopulation(t)
	// Mutate the nested status in the original LIST. The same Pod can have
	// a different OpenBao process on a later read.
	claim := f.request.Status.SubmissionClaim
	f.target.Status.ContainerStatuses[0].ContainerID = "containerd://other"
	sets, pods := restoreInventory(c, 1)
	pods[0] = *f.target
	_, err := step.ObserveOriginal(c, sets, pods)
	require.NoError(t, err)
	current := append(f.pods, pods...)
	claim.TargetContainerID = "containerd://other"
	require.NoError(t, f.check(), "a late read alone would accept the wrong process")
	_, err = step.Hold(f.request, c, f.job, current)
	require.ErrorContains(t, err, "original openbao container")
	claim.TargetContainerID = "containerd://original"
	_, err = step.Hold(f.request, c, f.job, current)
	require.NoError(t, err, "the original claim must still match")
}

func heldRecovery(t *testing.T) (*Recovery, *api.OpenBaoRestore, *api.OpenBaoCluster) {
	t.Helper()
	f, c, step := restoreWithPopulation(t)
	request := f.request
	r, err := step.Hold(request, c, f.job, f.pods)
	require.NoError(t, err)
	return r, request, c
}

func TestReservationThroughControllerReplacement(t *testing.T) {
	_, request, held := heldRecovery(t)
	prepared := held.DeepCopy()
	prepared.Annotations = nil
	for name, change := range map[string]func(*api.OpenBaoCluster){
		"before hold":     nil,
		"unlocked":        func(c *api.OpenBaoCluster) { c.Status.OperationLock = nil },
		"different owner": func(c *api.OpenBaoCluster) { c.Status.OperationLock.RequestUID = "another-restore" },
		"reacquired": func(c *api.OpenBaoCluster) {
			c.Status.OperationLock.AcquiredAt = ptr.To(metav1.NewTime(time.Unix(42, 0)))
		},
		"wrong hold": func(c *api.OpenBaoCluster) { c.Annotations["openbao.org/restore-hold"] = "another-restore" },
	} {
		t.Run(name, func(t *testing.T) {
			start := RestoreStart{Target: held.UID}
			require.NoError(t, start.ObserveReservation(prepared, request))
			current := held.DeepCopy()
			if change != nil {
				change(current)
				require.Error(t, start.ObserveReservation(current, request))
				return
			}
			require.NoError(t, start.ObserveReservation(prepared, request))
			require.NoError(t, start.ObserveReservation(held, request))
			require.NoError(t, start.ObserveReservation(held.DeepCopy(), request))
			require.Error(t, start.ObserveReservation(prepared, request), "a new hold cannot repair an observed gap")
		})
	}
}

func TestRestoreHoldContinuity(t *testing.T) {
	for name, change := range map[string]func(*api.OpenBaoRestore){
		"replacement":           func(r *api.OpenBaoRestore) { r.UID = "reuse" },
		"other claim":           func(r *api.OpenBaoRestore) { r.Status.SubmissionClaim.PodUID = "replayed" },
		"other job":             func(r *api.OpenBaoRestore) { r.Status.Execution.JobUID = "new-job" },
		"outcome changed":       func(r *api.OpenBaoRestore) { r.Status.Conditions[0].Status = metav1.ConditionTrue },
		"stale release":         func(r *api.OpenBaoRestore) { r.Status.Conditions[1].ObservedGeneration-- },
		"premature disposition": func(r *api.OpenBaoRestore) { r.Status.AdministratorDisposition = "Resume" },
		"early restart":         func(r *api.OpenBaoRestore) { r.Status.Restart = &api.RestoreRestartStatus{} },
	} {
		t.Run(name, func(t *testing.T) {
			r, request, _ := heldRecovery(t)
			change(request)
			require.Error(t, r.ObserveRequest(request))
		})
	}
	for name, change := range map[string]func(*api.OpenBaoCluster){
		"lost target":         func(c *api.OpenBaoCluster) { c.UID += ".new" },
		"target spec changed": func(c *api.OpenBaoCluster) { c.Generation++ },
		"no hold":             func(c *api.OpenBaoCluster) { c.Annotations = nil },
		"no lock":             func(c *api.OpenBaoCluster) { c.Status.OperationLock = nil },
		"another request":     func(c *api.OpenBaoCluster) { c.Status.OperationLock.RequestUID = "" },
		"another holder":      func(c *api.OpenBaoCluster) { c.Status.OperationLock.Holder = "some-other-controller" },
		"another operation":   func(c *api.OpenBaoCluster) { c.Status.OperationLock.Operation = "Backup" },
		"lock reacquired": func(c *api.OpenBaoCluster) {
			c.Status.OperationLock.AcquiredAt = ptr.To(metav1.NewTime(time.Unix(1, 0)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, c := heldRecovery(t)
			change(c)
			require.Error(t, r.ObserveCluster(c))
		})
	}
}

func TestExistingTargetResume(t *testing.T) {
	r, request, c := heldRecovery(t)
	r.ResumeSent()
	request.Annotations = map[string]string{"openbao.org/restore-acknowledge": "request-id/Resume"}
	require.NoError(t, r.ObserveRequest(request))
	request.Status.Restart = &api.RestoreRestartStatus{Pods: []api.RestoreRestartPod{
		{Name: "source-0", UID: "voter-id", StatefulSetUID: "voter-id-set"},
		{Name: "source-read-0", UID: "reader-id", StatefulSetUID: "reader-id-set"},
	}}
	pending := *r
	intent := request.DeepCopy()
	t.Run("missing intent", func(t *testing.T) {
		observed := pending
		complete := intent.DeepCopy()
		complete.Status.Restart.CompletedAt = ptr.To(metav1.Now())
		require.ErrorContains(t, observed.ObserveRequest(complete), "missing restart intent")
	})
	wrong := request.DeepCopy()
	wrong.Status.Restart.Pods[1] = wrong.Status.Restart.Pods[0]
	require.Error(t, r.ObserveRequest(wrong))
	require.NoError(t, r.ObserveRequest(request))
	require.True(t, r.RestartRecorded())
	request.Annotations = nil
	require.NoError(t, r.ObserveRequest(request), "durable intent survives acknowledgement removal")
	early := c.DeepCopy()
	early.Annotations = nil
	require.Error(t, r.ObserveCluster(early))
	request.Status.Restart.CompletedAt = ptr.To(metav1.Now())
	resumed := request.DeepCopy()
	resumed.Status.AdministratorDisposition = "Resume"
	resumed.Status.CompletionTime = ptr.To(metav1.Now())
	resumed.Status.Conditions[1].Status = metav1.ConditionTrue
	resumed.Status.Conditions[1].Reason = "Resumed"
	t.Run("premature disposition", func(t *testing.T) {
		sameWrite := *r
		require.Error(t, sameWrite.ObserveRequest(resumed))
	})
	require.NoError(t, r.ObserveRequest(request))
	require.True(t, r.RestartComplete())
	require.NoError(t, r.ObserveCluster(c))
	require.True(t, r.StillHeld())
	t.Run("missing hold removal", func(t *testing.T) {
		observed := *r
		unlocked := c.DeepCopy()
		unlocked.Annotations = nil
		unlocked.Status.OperationLock = nil
		require.ErrorContains(t, observed.ObserveCluster(unlocked), "missing hold removal")
	})
	t.Run("delayed consumer", func(t *testing.T) {
		// The consumer starts after convergence. Each stream still contains all
		// events. Deliver the entire request history before the cluster history.
		observed := pending
		cleared := c.DeepCopy()
		cleared.Annotations = nil
		unlocked := cleared.DeepCopy()
		unlocked.Status.OperationLock = nil
		for _, event := range []*api.OpenBaoRestore{intent, request, resumed} {
			require.NoError(t, observed.ObserveRequest(event))
		}
		require.False(t, observed.Released())
		require.NoError(t, observed.ObserveCluster(cleared))
		require.NoError(t, observed.ObserveCluster(unlocked))
		require.NoError(t, observed.CheckReleaseOrder())
		require.True(t, observed.Released())
	})
	t.Run("lock after Resume", func(t *testing.T) {
		observed := *r
		require.NoError(t, observed.ObserveRequest(resumed))
		require.NoError(t, observed.ObserveCluster(c))
		require.Error(t, observed.CheckReleaseOrder())
		released := c.DeepCopy()
		released.Annotations = nil
		require.NoError(t, observed.ObserveCluster(released))
		require.Error(t, observed.CheckReleaseOrder())
		released.Status.OperationLock = nil
		require.NoError(t, observed.ObserveCluster(released))
		require.NoError(t, observed.CheckReleaseOrder())
	})
	c.Annotations = nil
	require.NoError(t, r.ObserveCluster(c))
	require.False(t, r.Released())
	lock := c.Status.OperationLock
	c.Status.OperationLock = nil
	require.NoError(t, r.ObserveCluster(c))
	require.False(t, r.Released())
	require.NoError(t, r.ObserveRequest(resumed))
	require.True(t, r.Released())
	c.Status.OperationLock = lock
	require.Error(t, r.ObserveCluster(c))
}
