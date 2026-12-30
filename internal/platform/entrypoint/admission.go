package entrypoint

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubebao/openbao-operator/internal/platform/admission"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/logging"
)

// InitializeAdmissionTracker checks admission dependencies before the manager starts.
// Fail mode waits for readiness. Warn mode records a single observation and continues.
func InitializeAdmissionTracker(
	ctx context.Context, reader client.Reader, logger logr.Logger,
	component, enforcement string, startupTimeout time.Duration,
) (*admission.Tracker, error) {
	deps, prefixes := admission.DefaultDependencies(), admission.DefaultNamePrefixes()
	tracker := admission.NewTracker(reader, deps, prefixes, 30*time.Second)
	fields := map[string]string{
		"component":             component,
		"admission_enforcement": enforcement,
	}
	if admission.UnsafeAdmissionDisabled() {
		message := "UNSAFE MODE: admission policy enforcement disabled; skipping dependency checks"
		if component == constants.ComponentProvisioner {
			message += " and allowing provisioning without guardrails"
		}
		logger.Info(message)
		logging.LogAuditEvent(logger, logging.EventAdmissionUnsafeModeEnabled, fields)
		tracker.MarkReadyForUnsafeMode()
		return tracker, nil
	}

	var status admission.Status
	var err error
	if enforcement == AdmissionEnforcementFail {
		logger.Info("Waiting for admission policy dependencies", "timeout", startupTimeout)
		status, err = admission.WaitForDependencies(ctx, reader, deps, prefixes, startupTimeout, 2*time.Second)
		if !status.OverallReady {
			if err == nil {
				err = fmt.Errorf("admission policy dependencies not ready")
			}
			// No tracker is returned to publish readiness on this path.
			admission.SetAdmissionDependenciesReady(false)
			summary := status.SummaryMessage()
			fields["summary"] = summary
			logging.LogAuditEvent(logger, logging.EventAdmissionStartupBlocked, fields)
			logger.Error(err, "Admission policy dependencies not ready; refusing to start", "summary", summary)
			return nil, fmt.Errorf("admission policy dependencies not ready (%s): %w", summary, err)
		}
	} else {
		checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		status, err = admission.CheckDependencies(checkCtx, reader, deps, prefixes)
		if err != nil {
			logger.Error(err, "Failed to evaluate admission policy dependencies; treating admission as not ready")
			// With no observation, leave CheckedAt zero so EnsureFresh retries immediately.
			status = admission.Status{}
		}
	}

	tracker.Set(status)
	if status.OverallReady {
		logger.Info("Admission policy dependencies ready")
		logging.LogAuditEvent(logger, logging.EventAdmissionDependenciesReady, fields)
	} else {
		summary := status.SummaryMessage()
		fields["summary"] = summary
		logger.Info("Admission policy dependencies not ready", "summary", summary)
		logging.LogAuditEvent(logger, logging.EventAdmissionDependenciesNotReady, fields)
	}
	return tracker, nil
}
