package backup

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

const backupOperationLockHolder = constants.BackupLockHolder

var backupOperationLock = opslifecycle.OperationLock{
	Holder:    backupOperationLockHolder,
	Operation: api.ClusterOperationBackup,
}

var errBackupOperationChanged = errors.New("backup operation changed")

// These prefixes are part of the persisted lock format. Keep the Job name
// verbatim so a malformed message cannot match a different Job.
const (
	backupJobPrefix        = "backup job "
	backupSubmissionPrefix = "submitting backup job "
)

func backupJobLockMessage(jobName string) string {
	return backupJobPrefix + jobName
}

func backupSubmissionMessage(jobName string) string {
	return backupSubmissionPrefix + jobName
}

type backupReservationPhase uint8

const (
	backupUnbound backupReservationPhase = iota
	backupReserved
	backupSubmitting
)

type backupReservation struct {
	jobName string
	phase   backupReservationPhase
}

func heldBackupReservation(cluster *api.OpenBaoCluster) backupReservation {
	lock := cluster.Status.OperationLock
	if !backupOperationLock.IsHeldBy(lock) {
		return backupReservation{}
	}
	if state := cluster.Status.ControllerState; state != nil && state.Backup != nil {
		phase := backupReserved
		if state.Backup.Submitting {
			phase = backupSubmitting
		}
		return backupReservation{jobName: state.Backup.JobName, phase: phase}
	}

	// Only locks created before typed reservations use the description.
	message := lock.Message
	if name, ok := strings.CutPrefix(message, backupJobPrefix); ok {
		return backupReservation{jobName: name, phase: backupReserved}
	}
	if name, ok := strings.CutPrefix(message, backupSubmissionPrefix); ok {
		return backupReservation{jobName: name, phase: backupSubmitting}
	}
	// Preserve opaque legacy text for an exact comparison on release.
	return backupReservation{jobName: message}
}

func (r backupReservation) check(cluster *api.OpenBaoCluster) error {
	if retentionActive(cluster) || !backupOperationLock.IsHeldBy(cluster.Status.OperationLock) || heldBackupReservation(cluster) != r {
		return errBackupOperationChanged
	}
	return nil
}

func (m *Manager) reserveBackupJob(ctx context.Context, cluster *api.OpenBaoCluster, name string) error {
	expected := backupReservation{jobName: name, phase: backupReserved}
	return opslifecycle.AcquireWithReader(ctx, m.reader, m.client, cluster, backupOperationLock, opslifecycle.AcquireOptions{
		Message: backupJobLockMessage(name), Backup: &api.BackupOperationState{JobName: name},
		Check: func(live *api.OpenBaoCluster) error {
			if backupOperationLock.IsHeldBy(live.Status.OperationLock) {
				return expected.check(live)
			}
			return nil
		},
	})
}

func backupLockAuditFields(cluster *api.OpenBaoCluster) map[string]string {
	return map[string]string{
		"cluster_namespace": cluster.Namespace,
		"cluster_name":      cluster.Name,
		"operation":         string(backupOperationLock.Operation),
		"holder":            backupOperationLock.Holder,
	}
}

func (m *Manager) handleBackupReservationError(
	logger logr.Logger, cluster *api.OpenBaoCluster, err error,
) (recon.Result, error) {
	if !opslifecycle.IsLockHeld(err) {
		return recon.Result{}, fmt.Errorf("failed to acquire backup operation lock: %w", err)
	}
	fields := backupLockAuditFields(cluster)
	opslifecycle.AddHeldAuditFields(fields, err)
	logging.LogAuditEvent(logger, logging.EventOperationLockBlocked, fields)
	m.emitWarningEvent(cluster, ReasonOperationLockBlocked, "Backup blocked by operation lock: %v", err)
	logger.Info("Backup blocked by operation lock", "error", err.Error())
	return recon.Result{RequeueAfter: constants.RequeueStandard}, nil
}

func (m *Manager) releaseBackupLock(
	ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster, contextNote string,
) error {
	reservation := heldBackupReservation(cluster)
	observed := cluster.Status.OperationLock
	err := opslifecycle.ReleaseWithReaderIf(ctx, m.reader, m.client, cluster, backupOperationLock, func(live *api.OpenBaoCluster) error {
		// A scheduled retry reuses the Job name and phase. A new acquisition
		// or renewal invalidates the decision to release the observed lock.
		current := live.Status.OperationLock
		if !observed.SameReservation(current) || !observed.RenewedAt.Equal(current.RenewedAt) {
			return errBackupOperationChanged
		}
		return reservation.check(live)
	})
	if opslifecycle.IsLockHeld(err) {
		return nil
	}
	if err != nil {
		logger.Error(err, "Failed to release backup operation lock", "context", contextNote)
		return fmt.Errorf("failed to release backup operation lock %s: %w", contextNote, err)
	}
	logging.LogAuditEvent(logger, logging.EventOperationLockReleased, backupLockAuditFields(cluster))
	return nil
}

// An owned Job can resolve either phase if the name matches exactly.
func (r backupReservation) phaseFor(jobName string) backupReservationPhase {
	if r.jobName != jobName {
		return backupUnbound
	}
	return r.phase
}

// Recording a receipt or starting retention requires a reservation.
// A submission in progress must first be resolved by observing the owned Job.
func backupJobReserved(cluster *api.OpenBaoCluster, jobName string) bool {
	return heldBackupReservation(cluster).phaseFor(jobName) == backupReserved
}

var errBackupSubmissionBlocked = errors.New("backup submission is no longer authorized")

type uncertainBackupSubmissionError struct {
	cause error
}

func (e *uncertainBackupSubmissionError) Error() string { return e.cause.Error() }
func (e *uncertainBackupSubmissionError) Unwrap() error { return e.cause }

func backupCreateError(err error) error {
	if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) ||
		apierrors.IsUnauthorized(err) || apierrors.IsNotFound(err) || apierrors.IsTooManyRequests(err) {
		return err
	}
	return &uncertainBackupSubmissionError{cause: err}
}

func backupSubmissionUncertain(err error) bool {
	var uncertain *uncertainBackupSubmissionError
	return errors.As(err, &uncertain)
}

// markBackupSubmission changes a reservation into submission intent. The
// optimistic patch checks the target and reservation together on each retry.
func (m *Manager) markBackupSubmission(ctx context.Context, cluster *api.OpenBaoCluster, name, target, manualTrigger string) error {
	expected := backupReservation{jobName: name, phase: backupReserved}
	return opslifecycle.AcquireWithReader(ctx, m.reader, m.client, cluster, backupOperationLock, opslifecycle.AcquireOptions{
		Message: backupSubmissionMessage(name), Backup: &api.BackupOperationState{JobName: name, Submitting: true},
		Check: func(live *api.OpenBaoCluster) error {
			if err := expected.check(live); err != nil {
				return err
			}
			if live.DeletionTimestamp != nil || live.Spec.Paused || live.Annotations[constants.AnnotationRestoreHold] != "" {
				return errBackupSubmissionBlocked
			}
			// A reservation does not commit a manual request. Check the token
			// encoded in the prepared Job on every retry of the intent write.
			if manualTrigger != "" && manualTriggerToken(live) != manualTrigger {
				return errBackupSubmissionBlocked
			}
			// A status change can invalidate the serving identity at the same generation.
			if live.Generation != cluster.Generation || !portworkload.ServingPoolKnown(live) || portworkload.StableVoterStatefulSetName(live) != target {
				return errBackupObservationStale
			}
			return nil
		},
	})
}

// backupSubmissionGrace exceeds the API server's default request timeout. A
// Create request that lost its reply has been handled or dropped by then.
const backupSubmissionGrace = 2 * time.Minute

// submissionWait returns how long an absent Job can still appear. After that,
// the lock is released and the next pass decides again. The request or the
// overdue schedule is still pending, so the worst outcome is an extra backup.
func (r backupReservation) submissionWait(cluster *api.OpenBaoCluster, now time.Time) time.Duration {
	submitted := cluster.Status.OperationLock.RenewedAt
	if r.phase != backupSubmitting || submitted == nil {
		return 0
	}
	return submitted.Add(backupSubmissionGrace).Sub(now)
}

// markBackupJobObserved renews a submitting reservation and clears Submitting.
// Only the matching Job's receipt can acknowledge the manual request.
func (m *Manager) markBackupJobObserved(ctx context.Context, cluster *api.OpenBaoCluster, name string) error {
	reservation := heldBackupReservation(cluster)
	switch reservation.phaseFor(name) {
	case backupReserved:
		return nil
	case backupSubmitting:
		return opslifecycle.AcquireWithReader(ctx, m.reader, m.client, cluster, backupOperationLock, opslifecycle.AcquireOptions{
			Message: backupJobLockMessage(name), Backup: &api.BackupOperationState{JobName: name}, Check: reservation.check,
		})
	default:
		return fmt.Errorf("backup Job %s/%s does not match the held operation", cluster.Namespace, name)
	}
}
