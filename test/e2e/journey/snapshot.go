package journey

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// SnapshotAttempt follows one generation of a single cluster. Feed it
// consecutive events from the cluster watch, never interleaved snapshots
// from other resources. Bind the Job independently by UID at verification.
type SnapshotAttempt struct {
	ClusterUID, PoolUID   types.UID
	Generation            int64
	From, Target, JobName string
	Voters                int32

	Previous                     *SnapshotAttempt
	publicID, jobUID, checkpoint string
	reserved, complete, retired  bool
	result                       *api.UpgradeResult

	violation error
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
	if degraded := meta.FindStatusCondition(c.Status.Conditions, string(api.ConditionDegraded)); degraded != nil && strings.Contains(degraded.Message, "without openbao.org/backup-key") {
		return fmt.Errorf("scheduled backup manager processed a pre-upgrade Job")
	}
	if c.Generation < a.Generation && a.publicID == "" {
		// The retry watch is armed before the new request. An update in
		// that interval must still preserve the preceding cancellation.
		if a.Previous != nil {
			return a.Previous.ObserveCluster(c)
		}
		return nil
	}
	withdrawing := c.Generation == a.Generation+1 && c.Spec.Version == a.From
	if !withdrawing && (c.Generation != a.Generation || c.Spec.Version != a.Target) {
		return fmt.Errorf("unexpected upgrade target at generation %d", c.Generation)
	}
	s := &c.Status
	if active := s.ActiveUpgrade(); active != nil {
		if a.result != nil || !a.matches(active.UpgradeExecution) {
			return fmt.Errorf("unexpected active upgrade %q", active.ExecutionID)
		}
		a.publicID = active.ExecutionID
	}
	if err := a.observeHandoff(s); err != nil {
		return err
	}
	if err := a.observeResult(s, withdrawing); err != nil {
		return err
	}
	if a.result == nil && a.reserved && s.RollingPreparation() == nil && s.Upgrade == nil {
		return fmt.Errorf("lost snapshot reservation or checkpoint without a public outcome")
	}
	return nil
}

func (a *SnapshotAttempt) observeHandoff(s *api.OpenBaoClusterStatus) error {
	if p := s.RollingPreparation(); p != nil {
		if s.Upgrade != nil || a.checkpoint != "" {
			return fmt.Errorf("checkpoint did not consume an earlier snapshot receipt")
		}
		return a.observePreparation(p)
	}
	if raw := s.Upgrade; raw != nil {
		// The checkpoint can wrap the public attempt ID in a publication ID.
		if !a.complete || raw.PreUpgradeSnapshotJobName != a.JobName || raw.FromVersion != a.From || raw.TargetVersion != a.Target || raw.ExecutionID == "" {
			return fmt.Errorf("upgrade checkpoint %q does not transfer the confirmed snapshot %q", raw.PreUpgradeSnapshotJobName, a.JobName)
		}
		if a.retired || a.checkpoint != "" && a.checkpoint != raw.ExecutionID {
			return fmt.Errorf("replaced or revived snapshot checkpoint %q", raw.ExecutionID)
		}
		a.checkpoint = raw.ExecutionID
	} else if a.complete {
		if a.checkpoint == "" {
			return fmt.Errorf("lost confirmed reservation before checkpoint transfer")
		}
		a.retired = true
	}
	return nil
}

func (a *SnapshotAttempt) observeResult(s *api.OpenBaoClusterStatus, withdrawing bool) error {
	var last *api.UpgradeResult
	if s.Operations != nil && s.Operations.Upgrade != nil {
		last = s.Operations.Upgrade.Last
	}
	if last == nil || a.publicID == "" || last.ExecutionID != a.publicID {
		if a.Previous != nil && (a.Previous.result == nil || !reflect.DeepEqual(last, a.Previous.result)) {
			return fmt.Errorf("lost the preceding cancellation before the retry finished")
		}
		if a.result != nil {
			return fmt.Errorf("lost public result for %q", a.publicID)
		}
		return nil
	}
	if s.ActiveUpgrade() != nil || !a.matches(last.UpgradeExecution) {
		return fmt.Errorf("inconsistent result for %q", a.publicID)
	}
	switch last.Outcome {
	case api.UpgradeCancelled:
		if !withdrawing || a.complete || a.checkpoint != "" {
			return fmt.Errorf("unexpected cancellation of %q", a.publicID)
		}
	case api.UpgradeSucceeded:
		if a.checkpoint == "" || last.VoterReplicas != a.Voters || s.CurrentVersion != a.Target || last.FinishedAt.IsZero() {
			return fmt.Errorf("success without a finished rollout of %d voters at %s", a.Voters, a.Target)
		}
		// The controller can publish success while the completed checkpoint
		// and operation lock still await cleanup.
		if raw := s.Upgrade; raw != nil && !last.FinishedAt.Equal(raw.CompletedAt) {
			return fmt.Errorf("success does not match checkpoint completion")
		}
	default:
		return fmt.Errorf("unexpected outcome %q for %q", last.Outcome, a.publicID)
	}
	if a.result == nil {
		a.result = last.DeepCopy()
	} else if !reflect.DeepEqual(a.result, last) {
		return fmt.Errorf("public outcome changed for %q", a.publicID)
	}
	return nil
}

func (a *SnapshotAttempt) matches(e api.UpgradeExecution) bool {
	return e.ExecutionID != "" && (a.publicID == "" || e.ExecutionID == a.publicID) && e.Strategy == api.UpdateStrategyRollingUpdate && e.FromVersion == a.From && e.TargetVersion == a.Target
}

func (a *SnapshotAttempt) observePreparation(p *api.RollingPreparation) error {
	if p.Attempt == "" || p.Attempt != a.publicID || p.PoolUID != string(a.PoolUID) || p.FromVersion != a.From || p.TargetVersion != a.Target || p.TargetHash == "" {
		return fmt.Errorf("preparation does not match the accepted upgrade and serving voters")
	}
	if a.jobUID != "" && a.jobUID != p.SnapshotUID {
		return fmt.Errorf("snapshot reservation lost or changed its bound Job")
	}
	if p.SnapshotJob != "" && p.SnapshotJob != a.JobName {
		return fmt.Errorf("unexpected reserved Job %q", p.SnapshotJob)
	}
	// This fixture always starts with an absent Job. A pre-existing Job
	// can legitimately be adopted by the operator but cannot prove a retry.
	if p.SnapshotJob == a.JobName && p.SnapshotUID == "" {
		a.reserved = true
	}
	if p.SnapshotUID != "" {
		if !a.reserved {
			return fmt.Errorf("snapshot Job was already bound at reservation")
		}
		if p.SnapshotJob != a.JobName {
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
	if retry.Previous != first || first.ClusterUID != retry.ClusterUID || first.PoolUID != retry.PoolUID || first.Generation+2 != retry.Generation ||
		first.From != retry.From || first.Target != retry.Target || first.Voters != retry.Voters || first.JobName == retry.JobName {
		return fmt.Errorf("retry does not continue the original request on the serving voters")
	}
	if failed == "" || string(failed) != first.jobUID || first.result == nil || first.result.Outcome != api.UpgradeCancelled {
		return fmt.Errorf("missing cancellation of the failed snapshot attempt")
	}
	if successful == "" || successful == failed || string(successful) != retry.jobUID || first.publicID == retry.publicID || retry.result == nil || retry.result.Outcome != api.UpgradeSucceeded {
		return fmt.Errorf("missing success of the distinct recovered attempt")
	}
	return nil
}

// SnapshotEvidence preserves the observations so finalization can
// recheck them even after the installation is gone.
type SnapshotEvidence struct {
	Owner, Withdrawn, Final                             *api.OpenBaoCluster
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
	if e.Owner == nil || e.Owner.UID != first.ClusterUID {
		return fmt.Errorf("missing original snapshot owner")
	}
	if err := first.CheckSettled(e.Withdrawn, first.Generation+1, first.From); err != nil {
		return err
	}
	if err := retry.CheckSettled(e.Final, retry.Generation, retry.Target); err != nil {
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
		if err := checkSnapshotJob(check.job, e.Owner, first, check.want); err != nil {
			return err
		}
		if (check.job.Spec.TTLSecondsAfterFinished != nil) != check.released {
			return fmt.Errorf("failed snapshot retention changed on the wrong side of withdrawal")
		}
	}
	if !RetriedSnapshot(e.Failed, e.Executors) {
		return fmt.Errorf("no distinct executor retry on the failed Job")
	}
	if err := checkSnapshotJob(e.Successful, e.Owner, retry, SnapshotSucceeded); err != nil {
		return err
	}
	if _, present := e.Successful.Annotations["openbao.org/backup-key"]; present {
		return fmt.Errorf("pre-upgrade snapshot has a scheduled backup key")
	}
	return e.verifyVoters(first.Voters)
}

// CheckSettled is evaluated after cleanup. The public outcome can be
// recorded before the controller retires its checkpoint and lock.
func (a *SnapshotAttempt) CheckSettled(c *api.OpenBaoCluster, generation int64, version string) error {
	if c == nil || c.UID != a.ClusterUID || c.DeletionTimestamp != nil || c.Generation != generation || c.Spec.Version != version || c.Status.CurrentVersion != version ||
		c.Status.ObservedGeneration != generation || c.Status.Phase != api.ClusterPhaseRunning || c.Status.OperationLock != nil ||
		c.Status.Upgrade != nil || c.Status.RollingPreparation() != nil || c.Status.ActiveUpgrade() != nil {
		return fmt.Errorf("request %d has not settled at %s", generation, version)
	}
	if a.result == nil || c.Status.Operations == nil || c.Status.Operations.Upgrade == nil || !reflect.DeepEqual(a.result, c.Status.Operations.Upgrade.Last) {
		return fmt.Errorf("settled cluster lost outcome %q", a.publicID)
	}
	return nil
}

func checkSnapshotJob(job *batch.Job, owner *api.OpenBaoCluster, a *SnapshotAttempt, want SnapshotState) error {
	if err := CheckJobOwner(job, owner); err != nil {
		return err
	}
	if job.DeletionTimestamp != nil || job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 3 {
		return fmt.Errorf("snapshot Job %s is retiring or has the wrong retry budget", job.Name)
	}
	if job.Name != a.JobName || string(job.UID) != a.jobUID || job.Labels["openbao.org/backup-type"] != "pre-upgrade" {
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
