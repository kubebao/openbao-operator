package kube

import (
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
)

// JobSucceeded reports whether a Job has completed successfully.
func JobSucceeded(job *batchv1.Job) bool {
	if job == nil {
		return false
	}

	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobComplete && c.Status == corev1.ConditionTrue {
			return true
		}
	}

	return job.Status.Succeeded > 0
}

// JobFailed reports whether a Job has completed unsuccessfully.
func JobFailed(job *batchv1.Job) bool {
	if job == nil {
		return false
	}

	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return true
		}
	}

	// Fallback: if the Job has failures and no active pods, treat as failed.
	// This matches the terminal failed state for Jobs where conditions might not
	// be set or are not yet observed.
	return job.Status.Failed > 0 && job.Status.Active == 0 && job.Status.Succeeded == 0
}

// JobTerminalCondition returns the unambiguous terminal result after all Pods stop.
// Counters and interim conditions alone cannot establish that the executor stopped.
func JobTerminalCondition(job *batchv1.Job) batchv1.JobConditionType {
	if job == nil || job.Status.Active != 0 || (job.Status.Terminating != nil && *job.Status.Terminating != 0) {
		return ""
	}
	var outcome batchv1.JobConditionType
	for _, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue || (condition.Type != batchv1.JobComplete && condition.Type != batchv1.JobFailed) {
			continue
		}
		if outcome != "" && outcome != condition.Type {
			return ""
		}
		outcome = condition.Type
	}
	return outcome
}
