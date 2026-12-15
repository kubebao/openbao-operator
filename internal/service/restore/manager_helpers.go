package restore

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

func restoreOperationLock(restore *openbaov1alpha1.OpenBaoRestore) opslifecycle.OperationLock {
	return opslifecycle.OperationLock{
		Holder:    fmt.Sprintf("%s/%s", constants.ControllerNameOpenBaoRestore, restore.Name),
		Operation: openbaov1alpha1.ClusterOperationRestore,
	}
}

func restoreLockMessage(restore *openbaov1alpha1.OpenBaoRestore) string {
	// A successor can renew the same holder in the same second. Include the
	// request UID so the two reservations still have distinct lock records.
	return fmt.Sprintf("restore %s/%s (UID %s)", restore.Namespace, restore.Name, restore.UID)
}

func restoreWaitingForOperationLockStatusMessage(err error) string {
	if held, ok := opslifecycle.AsHeldError(err); ok {
		return fmt.Sprintf(
			"Waiting for cluster operation lock held by operation=%s holder=%s. Restore will retry automatically; use overrideOperationLock with force=true only for disaster recovery.",
			held.Operation,
			held.Holder,
		)
	}

	return "Waiting for cluster operation lock. Restore will retry automatically."
}

func restoreJobRunningStatusMessage(jobName string) string {
	return fmt.Sprintf("Waiting for terminal conditions and executor termination for restore Job %s.", jobName)
}

func restoreApplicationMessage(restore *openbaov1alpha1.OpenBaoRestore, job *batchv1.Job) string {
	message := "Snapshot application is uncertain."
	switch restore.Status.Execution.TerminalResult {
	case openbaov1alpha1.RestoreExecutionResultSucceeded:
		message = "OpenBao accepted the snapshot request. Application is unconfirmed."
	case openbaov1alpha1.RestoreExecutionResultFailed:
		message = restoreJobFailedStatusMessage(job, message)
	}
	if restore.Spec.TargetLifecycle == openbaov1alpha1.RestoreTargetLifecycleDisposable {
		return message + " Check the disposable target's application and cleanup status."
	}
	return message + " Inspect the target and follow the runbook to acknowledge administrator recovery with Resume or Abandon."
}

func restoreJobFailedStatusMessage(job *batchv1.Job, failureHint string) string {
	message := "Restore Job failed."
	if job != nil {
		detail := ""
		for _, cond := range job.Status.Conditions {
			if cond.Type == batchv1.JobFailed && cond.Status == corev1.ConditionTrue && cond.Message != "" {
				detail = ": " + cond.Message
				break
			}
		}
		message = fmt.Sprintf("Restore Job %s failed%s. Check kubectl logs job/%s -n %s.",
			job.Name, detail, job.Name, job.Namespace)
	}

	if failureHint == "" {
		return message
	}

	return message + " " + failureHint
}

// restoreJobName returns the name for the restore job.
func restoreJobName(restore *openbaov1alpha1.OpenBaoRestore) string {
	base := strings.ToLower(strings.ReplaceAll(RestoreJobNamePrefix+restore.Name, "_", "-"))
	if len(base) <= 63 {
		return base
	}

	sum := sha256.Sum256([]byte(restore.Name))
	suffix := hex.EncodeToString(sum[:])[:10]
	maxBaseLen := 63 - 1 - len(suffix)
	base = strings.TrimRight(base[:maxBaseLen], "-")
	return fmt.Sprintf("%s-%s", base, suffix)
}
