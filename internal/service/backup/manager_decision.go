package backup

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

type backupDecisionKind uint8

const (
	backupDecisionIdle backupDecisionKind = iota
	backupDecisionBlocked
	backupDecisionCreate
	backupDecisionObserve
	backupDecisionFinalize
)

type backupBlockerKind uint8

const (
	backupNotBlocked backupBlockerKind = iota
	backupBlockedByRestore
	backupBlockedByPrecondition
)

type backupObservation struct {
	configured          bool
	ownsLock            bool
	due                 bool
	manualTriggerToken  string
	now                 time.Time
	scheduledTime       time.Time
	initialNextSchedule time.Time
	nextSchedule        time.Time
	jobs                backupJobObservation
	blocker             backupBlockerKind
	precondition        *backupPreconditionError
}

type backupDecision struct {
	kind        backupDecisionKind
	observation backupObservation
}

func decideBackup(observation backupObservation) backupDecision {
	var kind backupDecisionKind

	switch {
	case observation.ownsLock && observation.jobs.operationActive:
		kind = backupDecisionObserve
	case observation.ownsLock:
		kind = backupDecisionFinalize
	case !observation.configured:
		kind = backupDecisionIdle
	case observation.jobs.activeJob != nil:
		kind = backupDecisionObserve
	case observation.jobs.pendingTerminal != nil:
		kind = backupDecisionFinalize
	case observation.blocker != backupNotBlocked:
		kind = backupDecisionBlocked
	case observation.due:
		kind = backupDecisionCreate
	case observation.jobs.mostRecentTerminal != nil:
		kind = backupDecisionFinalize
	default:
		kind = backupDecisionIdle
	}

	return backupDecision{kind: kind, observation: observation}
}

func (m *Manager) observeBackup(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	now time.Time,
) (backupObservation, error) {
	observation := backupObservation{
		configured:         cluster.Spec.Backup != nil,
		ownsLock:           backupOperationLock.IsHeldBy(cluster.Status.OperationLock),
		manualTriggerToken: manualTriggerToken(cluster),
		now:                now,
	}

	if !observation.configured && !observation.ownsLock {
		return observation, nil
	}
	jobs, err := m.observeBackupJobs(ctx, cluster)
	if err != nil {
		return backupObservation{}, fmt.Errorf("failed to observe backup Jobs: %w", err)
	}
	observation.jobs = jobs
	if observation.ownsLock || jobs.activeJob != nil || jobs.pendingTerminal != nil {
		return observation, nil
	}

	schedule, err := ParseSchedule(cluster.Spec.Backup.Schedule)
	if err != nil {
		return backupObservation{}, fmt.Errorf("failed to parse backup schedule: %w", err)
	}

	observation.initialNextSchedule = schedule.Next(now)
	if observation.initialNextSchedule.IsZero() {
		return backupObservation{}, fmt.Errorf("backup schedule %q has no future occurrence", cluster.Spec.Backup.Schedule)
	}
	if cluster.Status.Backup != nil && cluster.Status.Backup.NextScheduledBackup != nil {
		// Kubernetes decodes stored times in the process location. Evaluate the
		// deadline in the same time zone as the initial schedule.
		persisted := cluster.Status.Backup.NextScheduledBackup.UTC()
		// Keep a valid overdue occurrence across restarts, but do not let an old
		// deadline hide an earlier occurrence or an updated cron expression.
		if schedule.Next(persisted.Add(-time.Second)).Equal(persisted) &&
			!persisted.After(observation.initialNextSchedule) {
			observation.initialNextSchedule = persisted
		}
	}

	observation.scheduledTime = observation.initialNextSchedule
	if observation.manualTriggerToken != "" {
		observation.scheduledTime = now
	}
	observation.due = observation.manualTriggerToken != "" || !now.Before(observation.scheduledTime)
	observation.nextSchedule = schedule.Next(observation.scheduledTime)
	if !observation.nextSchedule.After(now) {
		observation.nextSchedule = schedule.Next(now)
	}

	restoreInProgress, err := m.hasInProgressRestore(ctx, logger, cluster)
	if err != nil {
		return backupObservation{}, err
	}
	if restoreInProgress {
		observation.blocker = backupBlockedByRestore
		return observation, nil
	}

	if err := m.checkPreconditions(ctx, logger, cluster); err != nil {
		var preconditionErr *backupPreconditionError
		if !errors.As(err, &preconditionErr) {
			return backupObservation{}, err
		}
		observation.blocker = backupBlockedByPrecondition
		observation.precondition = preconditionErr
	}

	return observation, nil
}
