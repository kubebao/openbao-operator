package journey

import (
	"fmt"
	"slices"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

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

// RetriedSnapshot requires a second executor, not a scheduled backup or
// the JWT client that repairs the policy using the same Pod labels.
func RetriedSnapshot(job *batch.Job, pods []core.Pod) bool {
	ran := make(map[types.UID]bool)
	failure := false
	for i := range pods {
		p := &pods[i]
		owner := metav1.GetControllerOfNoCopy(p)
		if p.UID == "" || p.Namespace != job.Namespace || owner == nil || owner.APIVersion != "batch/v1" || owner.Kind != "Job" || owner.Name != job.Name || owner.UID != job.UID || job.UID == "" {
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

// SnapshotAttempt follows one generation of a single cluster. Feed it
// consecutive events from the cluster watch, never interleaved snapshots
// from other resources. Bind the Job independently by UID at verification.
type SnapshotAttempt struct {
	ClusterUID, PoolUID   types.UID
	Generation            int64
	From, Target, JobName string
	Voters                int32

	publicID, jobUID      string
	complete, transferred bool
	outcome               api.UpgradeOutcome
	violation             error
}

func (a *SnapshotAttempt) ObserveCluster(c *api.OpenBaoCluster) error {
	if a.violation == nil {
		a.violation = a.observe(c)
	}
	return a.violation
}

func (a *SnapshotAttempt) observe(c *api.OpenBaoCluster) error {
	if c.UID == "" || c.UID != a.ClusterUID || c.DeletionTimestamp != nil {
		return fmt.Errorf("snapshot cluster disappeared or changed identity")
	}
	if c.Generation < a.Generation && a.publicID == "" {
		return nil
	}
	withdrawing := c.Generation == a.Generation+1 && c.Spec.Version == a.From
	if !withdrawing && (c.Generation != a.Generation || c.Spec.Version != a.Target) {
		return fmt.Errorf("unexpected upgrade target at generation %d", c.Generation)
	}
	s := &c.Status
	if active := s.ActiveUpgrade(); active != nil {
		if a.outcome != "" || !a.matches(active.UpgradeExecution) {
			return fmt.Errorf("unexpected active upgrade %q", active.ExecutionID)
		}
		a.publicID = active.ExecutionID
	}
	if p := s.RollingPreparation(); p != nil {
		if s.Upgrade != nil {
			return fmt.Errorf("checkpoint did not consume an earlier snapshot receipt")
		}
		if err := a.observePreparation(p); err != nil {
			return err
		}
	}
	if raw := s.Upgrade; raw != nil {
		// The checkpoint can wrap the public attempt ID in a publication ID.
		if !a.complete || raw.PreUpgradeSnapshotJobName != a.JobName || raw.FromVersion != a.From || raw.TargetVersion != a.Target || raw.ExecutionID == "" {
			return fmt.Errorf("upgrade checkpoint %q does not transfer the confirmed snapshot %q", raw.PreUpgradeSnapshotJobName, a.JobName)
		}
		a.transferred = true
	}
	return a.observeResult(s, withdrawing)
}

func (a *SnapshotAttempt) observeResult(s *api.OpenBaoClusterStatus, withdrawing bool) error {
	var last *api.UpgradeResult
	if s.Operations != nil && s.Operations.Upgrade != nil {
		last = s.Operations.Upgrade.Last
	}
	if last == nil || a.publicID == "" || last.ExecutionID != a.publicID {
		if a.outcome != "" {
			return fmt.Errorf("lost public result for %q", a.publicID)
		}
		return nil
	}
	if !a.matches(last.UpgradeExecution) || (a.outcome != "" && last.Outcome != a.outcome) {
		return fmt.Errorf("inconsistent result for %q", a.publicID)
	}
	switch last.Outcome {
	case api.UpgradeCancelled:
		if !withdrawing || a.complete || a.transferred {
			return fmt.Errorf("unexpected cancellation of %q", a.publicID)
		}
	case api.UpgradeSucceeded:
		if !a.transferred || last.VoterReplicas != a.Voters {
			return fmt.Errorf("success without the expected checkpoint or voters")
		}
	default:
		return fmt.Errorf("unexpected outcome %q for %q", last.Outcome, a.publicID)
	}
	a.outcome = last.Outcome
	return nil
}

func (a *SnapshotAttempt) matches(e api.UpgradeExecution) bool {
	return e.ExecutionID != "" && (a.publicID == "" || e.ExecutionID == a.publicID) && e.Strategy == api.UpdateStrategyRollingUpdate && e.FromVersion == a.From && e.TargetVersion == a.Target
}

func (a *SnapshotAttempt) observePreparation(p *api.RollingPreparation) error {
	if p.Attempt == "" || p.Attempt != a.publicID || p.PoolUID != string(a.PoolUID) || p.FromVersion != a.From || p.TargetVersion != a.Target || p.TargetHash == "" {
		return fmt.Errorf("preparation does not match the accepted upgrade and serving voters")
	}
	if p.SnapshotJob != "" && p.SnapshotJob != a.JobName {
		return fmt.Errorf("unexpected reserved Job %q", p.SnapshotJob)
	}
	if p.SnapshotUID != "" {
		if p.SnapshotJob != a.JobName || (a.jobUID != "" && a.jobUID != p.SnapshotUID) {
			return fmt.Errorf("snapshot reservation changed Job identity")
		}
		a.jobUID = p.SnapshotUID
	}
	if p.SnapshotComplete && (p.SnapshotUID == "" || p.SnapshotStopping) {
		return fmt.Errorf("snapshot completion without a usable Job receipt")
	}
	if a.complete && !p.SnapshotComplete {
		return fmt.Errorf("snapshot receipt regressed")
	}
	a.complete = p.SnapshotComplete
	return nil
}

// CheckSnapshotRecovery compares the persisted reservations with the actual
// Jobs, including the attempt that was withdrawn without publishing.
func CheckSnapshotRecovery(first, retry *SnapshotAttempt, failed, successful types.UID) error {
	for _, a := range []*SnapshotAttempt{first, retry} {
		if a == nil {
			return fmt.Errorf("incomplete snapshot history")
		}
		if a.violation != nil {
			return a.violation
		}
	}
	if first.ClusterUID != retry.ClusterUID || first.PoolUID != retry.PoolUID || first.Generation+2 != retry.Generation ||
		first.From != retry.From || first.Target != retry.Target || first.Voters != retry.Voters || first.JobName == retry.JobName {
		return fmt.Errorf("retry does not continue the original request on the serving voters")
	}
	if failed == "" || string(failed) != first.jobUID || first.outcome != api.UpgradeCancelled {
		return fmt.Errorf("missing cancellation of the failed snapshot attempt")
	}
	if successful == "" || successful == failed || string(successful) != retry.jobUID || first.publicID == retry.publicID || retry.outcome != api.UpgradeSucceeded {
		return fmt.Errorf("missing success of the distinct recovered attempt")
	}
	return nil
}

// SnapshotEvidence preserves the observations so finalization can
// recheck them even after the installation is gone.
type SnapshotEvidence struct {
	Retrying, Failed, AfterRepair, Released, Successful *batch.Job
	Executors                                           []core.Pod
	Before, Protected, Replaced                         []types.UID
}

func (e *SnapshotEvidence) Verify(first, retry *SnapshotAttempt) error {
	if first == nil || retry == nil || e.Failed == nil || e.Successful == nil {
		return fmt.Errorf("incomplete snapshot evidence")
	}
	if err := CheckSnapshotRecovery(first, retry, e.Failed.UID, e.Successful.UID); err != nil {
		return err
	}
	for _, check := range []struct {
		job      *batch.Job
		want     SnapshotState
		released bool
	}{
		{e.Retrying, SnapshotRetrying, false},
		{e.Failed, SnapshotFailed, false},
		{e.AfterRepair, SnapshotFailed, false},
		{e.Released, SnapshotFailed, true},
	} {
		if err := checkSnapshotJob(check.job, first, check.want); err != nil {
			return err
		}
		if (check.job.Spec.TTLSecondsAfterFinished != nil) != check.released {
			return fmt.Errorf("failed snapshot retention changed on the wrong side of withdrawal")
		}
	}
	if !RetriedSnapshot(e.Failed, e.Executors) {
		return fmt.Errorf("no distinct executor retry on the failed Job")
	}
	if err := checkSnapshotJob(e.Successful, retry, SnapshotSucceeded); err != nil {
		return err
	}
	if _, present := e.Successful.Annotations["openbao.org/backup-key"]; present {
		return fmt.Errorf("pre-upgrade snapshot has a scheduled backup key")
	}
	return e.verifyVoters(first.Voters)
}

func checkSnapshotJob(job *batch.Job, a *SnapshotAttempt, want SnapshotState) error {
	if job == nil || job.Name != a.JobName || string(job.UID) != a.jobUID || job.Labels["openbao.org/backup-type"] != "pre-upgrade" {
		return fmt.Errorf("missing %s evidence for %q", want, a.JobName)
	}
	got, err := SnapshotJobState(job.Status)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("snapshot %s is %s, expected %s", job.Name, got, want)
	}
	return nil
}

func (e *SnapshotEvidence) verifyVoters(count int32) error {
	if count < 1 || len(e.Before) != int(count) || !slices.Equal(e.Before, e.Protected) || len(e.Replaced) != int(count) {
		return fmt.Errorf("missing original voters at the successful snapshot boundary or final voter set")
	}
	seen := map[types.UID]bool{}
	for _, set := range [][]types.UID{e.Before, e.Replaced} {
		for _, uid := range set {
			if uid == "" || seen[uid] {
				return fmt.Errorf("empty or reused voter identity %q", uid)
			}
			seen[uid] = true
		}
	}
	return nil
}
