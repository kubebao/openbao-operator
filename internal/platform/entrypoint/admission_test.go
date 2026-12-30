package entrypoint

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/kubebao/openbao-operator/internal/platform/admission"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestAdmissionStartupReady(t *testing.T) {
	reader, _ := admissionPolicyClient(t)
	const unsafeMessage = "UNSAFE MODE: admission policy enforcement disabled; skipping dependency checks"
	for _, tc := range []struct {
		component                    string
		mode, wantComponent, warning string
	}{
		{constants.ComponentController, "fail", "controller", ""},
		{constants.ComponentProvisioner, "warn", "provisioner", ""},
		{constants.ComponentController, "warn", "controller", unsafeMessage},
		{constants.ComponentProvisioner, "fail", "provisioner", unsafeMessage + " and allowing provisioning without guardrails"},
	} {
		t.Run(tc.wantComponent+"/"+tc.mode, func(t *testing.T) {
			unsafe := tc.warning != ""
			t.Setenv("OPENBAO_UNSAFE_ADMISSION_DISABLED", strconv.FormatBool(unsafe))
			var startupReader client.Reader = reader
			unavailable := &readinessErrorReader{}
			event := "AdmissionDependenciesReady"
			if unsafe {
				startupReader = unavailable
				event = "AdmissionUnsafeModeEnabled"
			}
			log, records := setupAdmissionStartupTest(t, false)
			tracker, err := InitializeAdmissionTracker(t.Context(), startupReader, log, tc.component, tc.mode, 0)
			require.NoError(t, err)
			status := tracker.Current()
			require.NotNil(t, status)
			require.True(t, status.OverallReady)
			require.Equal(t, unsafe, status.UnsafeMode)
			require.NotZero(t, status.CheckedAt)
			if unsafe {
				require.Zero(t, unavailable.calls)
				require.Contains(t, records.messages, tc.warning)
			} else {
				require.Len(t, status.Dependencies, len(admission.DefaultDependencies()))
			}
			require.Empty(t, records.errors)
			records.requireAudit(t, tc.wantComponent, tc.mode, event, "")
			requireAdmissionReadiness(t, true)
		})
	}
}

func TestAdmissionStartupUnready(t *testing.T) {
	t.Setenv("OPENBAO_UNSAFE_ADMISSION_DISABLED", "")
	deps := admission.DefaultDependencies()
	issues := make([]string, len(deps))
	for i, dep := range deps {
		issues[i] = dep.Name + ": failed to read ValidatingAdmissionPolicyBinding: API unavailable"
	}
	summary := "Admission policies are not ready: " + strings.Join(issues, " | ")
	for _, mode := range []string{"fail", "warn"} {
		t.Run(mode, func(t *testing.T) {
			reader := &readinessErrorReader{}
			log, records := setupAdmissionStartupTest(t, true)
			tracker, err := InitializeAdmissionTracker(t.Context(), reader, log, constants.ComponentController, mode, 0)
			requireAdmissionReadiness(t, false)
			require.Equal(t, len(deps), reader.calls)
			if mode == "fail" {
				require.Nil(t, tracker)
				require.EqualError(t, errors.Unwrap(err), "admission policy dependencies not ready")
				require.ErrorContains(t, err, summary)
				records.requireAudit(t, "controller", mode, "AdmissionStartupBlocked", summary)
				return
			}
			require.NoError(t, err)
			require.Positive(t, time.Until(reader.deadline))
			require.LessOrEqual(t, time.Until(reader.deadline), 10*time.Second)
			status := tracker.Current()
			require.NotNil(t, status)
			require.False(t, status.OverallReady)
			require.NotZero(t, status.CheckedAt)
			require.Len(t, status.Dependencies, len(deps))
			require.Equal(t, summary, status.SummaryMessage())
			require.Empty(t, records.errors)
			records.requireAudit(t, "controller", mode, "AdmissionDependenciesNotReady", summary)
		})
	}
}

func TestAdmissionStartupCheckError(t *testing.T) {
	reader, _ := admissionPolicyClient(t)
	const cause = "admission contract installation identities must be valid Kubernetes names"
	const summary = "Admission policies are not ready"
	t.Setenv("POD_NAMESPACE", "invalid namespace")

	log, records := setupAdmissionStartupTest(t, true)
	tracker, err := InitializeAdmissionTracker(t.Context(), reader, log, constants.ComponentProvisioner, "fail", time.Minute)
	require.Nil(t, tracker)
	require.EqualError(t, errors.Unwrap(err), cause)
	records.requireAudit(t, "provisioner", "fail", "AdmissionStartupBlocked", summary)
	requireAdmissionReadiness(t, false)

	log, records = setupAdmissionStartupTest(t, true)
	tracker, err = InitializeAdmissionTracker(t.Context(), reader, log, constants.ComponentProvisioner, "warn", time.Minute)
	require.NoError(t, err)
	assert.Equal(t, &admission.Status{}, tracker.Current())
	require.Equal(t, []string{cause}, records.errors)
	records.requireAudit(t, "provisioner", "warn", "AdmissionDependenciesNotReady", summary)
	requireAdmissionReadiness(t, false)

	t.Setenv("POD_NAMESPACE", "")
	status, err := tracker.EnsureFresh(t.Context())
	require.NoError(t, err)
	require.NotNil(t, status)
	require.True(t, status.OverallReady, "the first caller after repair must retry the failed check")
	require.NotZero(t, status.CheckedAt)
	requireAdmissionReadiness(t, true)
}

type admissionStartupRecords struct {
	audits           []map[string]any
	messages, errors []string
}

func setupAdmissionStartupTest(t *testing.T, initialReady bool) (logr.Logger, *admissionStartupRecords) {
	t.Helper()
	previous := admission.AdmissionDependenciesReady()
	t.Cleanup(func() { admission.SetAdmissionDependenciesReady(previous) })
	admission.SetAdmissionDependenciesReady(initialReady)
	requireAdmissionReadiness(t, initialReady)
	records := &admissionStartupRecords{}
	log := funcr.NewJSON(func(line string) {
		var fields map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &fields))
		if fields["msg"] == "Operator audit event" {
			records.audits = append(records.audits, fields)
		}
		if message, ok := fields["msg"].(string); ok {
			records.messages = append(records.messages, message)
		}
		if cause, ok := fields["error"].(string); ok {
			records.errors = append(records.errors, cause)
		}
	}, funcr.Options{})
	return log, records
}

func (r *admissionStartupRecords) requireAudit(t *testing.T, component, mode, event, summary string) {
	t.Helper()
	require.Len(t, r.audits, 1)
	fields := r.audits[0]
	require.Equal(t, "true", fields["audit"])
	require.Equal(t, event, fields["event_type"])
	require.Equal(t, component, fields["audit_component"])
	require.Equal(t, mode, fields["audit_admission_enforcement"])
	if summary == "" {
		require.NotContains(t, fields, "audit_summary")
	} else {
		require.Equal(t, summary, fields["audit_summary"])
	}
}

func requireAdmissionReadiness(t *testing.T, ready bool) {
	t.Helper()
	require.Equal(t, ready, admission.AdmissionDependenciesReady())
	families, err := metrics.Registry.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() == "openbao_admission_dependencies_ready" {
			require.Len(t, family.Metric, 1)
			require.NotNil(t, family.Metric[0].Gauge)
			require.Equal(t, map[bool]float64{false: 0, true: 1}[ready], family.Metric[0].Gauge.GetValue())
			return
		}
	}
	t.Fatal("openbao_admission_dependencies_ready is not registered")
}
