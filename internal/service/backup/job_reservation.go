package backup

import (
	"strings"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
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

// Release compares nonempty messages verbatim, including opaque legacy values.
func heldBackupLockMessage(lock *api.OperationLockStatus) string {
	if !backupOperationLock.IsHeldBy(lock) {
		return ""
	}
	return lock.Message
}

func heldBackupReservation(lock *api.OperationLockStatus) backupReservation {
	message := heldBackupLockMessage(lock)
	if name, ok := strings.CutPrefix(message, backupJobPrefix); ok {
		return backupReservation{jobName: name, phase: backupReserved}
	}
	if name, ok := strings.CutPrefix(message, backupSubmissionPrefix); ok {
		return backupReservation{jobName: name, phase: backupSubmitting}
	}
	return backupReservation{}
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
func backupJobReserved(lock *api.OperationLockStatus, jobName string) bool {
	return heldBackupReservation(lock).phaseFor(jobName) == backupReserved
}
