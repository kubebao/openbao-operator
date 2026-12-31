package journey

import (
	"fmt"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// CheckJobOwner requires both the operator's annotation and the actual
// Kubernetes controller. A matching Job name alone is not ownership.
func CheckJobOwner(
	job *batch.Job,
	owner *api.OpenBaoCluster,
) error {
	if job == nil || owner == nil || owner.UID == "" {
		return fmt.Errorf("job and owner with UID are required")
	}
	if job.Namespace != owner.Namespace {
		return fmt.Errorf("job and owner have different namespaces")
	}
	if got := job.Annotations["openbao.org/owner-uid"]; got != string(owner.UID) {
		return fmt.Errorf("job %s/%s owner UID annotation = %q, want %q", job.Namespace, job.Name, got, owner.UID)
	}
	controllerRef := metav1.GetControllerOfNoCopy(job)
	if controllerRef == nil {
		return fmt.Errorf("job %s/%s has no controller owner reference", job.Namespace, job.Name)
	}
	if controllerRef.APIVersion != api.GroupVersion.String() ||
		controllerRef.Kind != "OpenBaoCluster" ||
		controllerRef.Name != owner.Name ||
		controllerRef.UID != owner.UID {
		return fmt.Errorf(
			"job %s/%s controller owner = %s %s/%s with UID %q, want OpenBaoCluster %s/%s with UID %q",
			job.Namespace,
			job.Name,
			controllerRef.Kind,
			owner.Namespace,
			controllerRef.Name,
			controllerRef.UID,
			owner.Namespace,
			owner.Name,
			owner.UID,
		)
	}
	return nil
}

// SnapshotState distinguishes a retry opportunity from a decision that
// Kubernetes is still draining. Failed Pods alone do not decide the Job.
type SnapshotState string

const (
	SnapshotWaiting   SnapshotState = "waiting"
	SnapshotRetrying  SnapshotState = "retrying"
	SnapshotFailed    SnapshotState = "failed"
	SnapshotSucceeded SnapshotState = "succeeded"
)

func SnapshotJobState(status batch.JobStatus) (SnapshotState, error) {
	set := map[batch.JobConditionType]bool{}
	for _, condition := range status.Conditions {
		if condition.Status == core.ConditionTrue {
			set[condition.Type] = true
		}
	}
	failed := set[batch.JobFailed] || set[batch.JobFailureTarget]
	succeeded := set[batch.JobComplete] || set[batch.JobSuccessCriteriaMet]
	switch {
	case failed && succeeded:
		return "", fmt.Errorf("snapshot Job reports both failure and success")
	case !failed && !succeeded && status.Failed > 0 && status.Succeeded == 0:
		return SnapshotRetrying, nil
	case status.Active != 0 || (status.Terminating != nil && *status.Terminating != 0):
		return SnapshotWaiting, nil
	case set[batch.JobFailed]:
		return SnapshotFailed, nil
	case set[batch.JobComplete]:
		return SnapshotSucceeded, nil
	default:
		return SnapshotWaiting, nil
	}
}

func executorOwnedBy(pod *core.Pod, job *batch.Job) bool {
	ref := metav1.GetControllerOfNoCopy(pod)
	return pod.UID != "" && pod.Namespace == job.Namespace && job.UID != "" && ref != nil &&
		ref.APIVersion == "batch/v1" && ref.Kind == "Job" && ref.Name == job.Name && ref.UID == job.UID
}

// Only the rolling snapshot case can succeed after a failed execution.
func singleSuccess(job *batch.Job) bool {
	s := job.Status
	state, err := SnapshotJobState(s)
	return err == nil && state == SnapshotSucceeded && s.Succeeded == 1 && s.Failed == 0 && countedExecutors(s)
}

func countedExecutors(s batch.JobStatus) bool {
	pending := s.UncountedTerminatedPods
	return pending == nil || len(pending.Succeeded)+len(pending.Failed) == 0
}

// The backup and restore Jobs in these journeys permit a single execution.
// Count every controlled Pod before checking its labels, phase or exit.
func finishedExecutor(job *batch.Job, pods []core.Pod, container string, exit int32) (*core.Pod, *core.ContainerStateTerminated, error) {
	var pod *core.Pod
	for i := range pods {
		if !metav1.IsControlledBy(&pods[i], job) {
			continue
		}
		if pod != nil {
			return nil, nil, fmt.Errorf("multiple executor Pods for Job %s", job.Name)
		}
		pod = &pods[i]
	}
	phase := core.PodSucceeded
	if exit != 0 {
		phase = core.PodFailed
	}
	if pod == nil || pod.Name == "" || !executorOwnedBy(pod, job) || pod.Status.Phase != phase ||
		pod.Labels[batch.ControllerUidLabel] != string(job.UID) || pod.Labels[batch.JobNameLabel] != job.Name {
		return nil, nil, fmt.Errorf("missing %s executor Pod for Job %s", phase, job.Name)
	}
	status := singleContainerStatus(pod, container)
	if status == nil || status.RestartCount != 0 || status.LastTerminationState.Terminated != nil ||
		status.State.Running != nil || status.State.Waiting != nil || status.State.Terminated == nil ||
		status.State.Terminated.ExitCode != exit || status.State.Terminated.StartedAt.IsZero() {
		return nil, nil, fmt.Errorf("expected a single %s exit %d on Pod %s", container, exit, pod.Name)
	}
	return pod, status.State.Terminated, nil
}

func singleContainerStatus(pod *core.Pod, name string) *core.ContainerStatus {
	var found *core.ContainerStatus
	for i := range pod.Status.ContainerStatuses {
		if s := &pod.Status.ContainerStatuses[i]; s.Name == name {
			if found != nil {
				return nil
			}
			found = s
		}
	}
	return found
}

// RetriedSnapshot requires a second executor, not a scheduled backup or
// the JWT client that repairs the policy using the same Pod labels.
func RetriedSnapshot(job *batch.Job, pods []core.Pod) bool {
	ran := make(map[types.UID]bool)
	failure := false
	for i := range pods {
		p := &pods[i]
		if !executorOwnedBy(p, job) {
			continue
		}
		for _, c := range p.Status.ContainerStatuses {
			if c.Name != "backup" {
				continue
			}
			if end := c.State.Terminated; end != nil && !end.StartedAt.IsZero() {
				ran[p.UID] = true
				failure = failure || (p.Status.Phase == core.PodFailed && end.ExitCode != 0)
			} else if c.State.Running != nil {
				ran[p.UID] = true
			}
		}
	}
	return failure && len(ran) > 1
}
