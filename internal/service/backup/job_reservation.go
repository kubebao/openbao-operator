package backup

import (
	"context"
	"strings"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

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
