package backup

import (
	"fmt"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestBackupMetrics_TableDriven(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		run    func(m *Metrics)
		assert func(t *testing.T, namespace, name string)
	}{
		{
			name: "set in progress true and false",
			run: func(m *Metrics) {
				m.SetInProgress(true)
				m.SetInProgress(false)
			},
			assert: func(t *testing.T, namespace, name string) {
				t.Helper()
				if got := testutil.ToFloat64(backupInProgress.WithLabelValues(namespace, name)); got != 0 {
					t.Fatalf("backupInProgress = %v, want 0", got)
				}
			},
		},
		{
			name: "retention counter",
			run: func(m *Metrics) {
				m.IncrementRetentionDeleted(3)
			},
			assert: func(t *testing.T, namespace, name string) {
				t.Helper()
				if got := testutil.ToFloat64(backupRetentionDeletedTotal.WithLabelValues(namespace, name)); got != 3 {
					t.Fatalf("backupRetentionDeletedTotal = %v, want 3", got)
				}
			},
		},
		{
			name: "clear removes label values",
			run: func(m *Metrics) {
				m.SetState(3)
				m.IncrementFailureTotal()
				m.SetConsecutiveFailures(2)
				m.Clear()
			},
			assert: func(t *testing.T, namespace, name string) {
				t.Helper()

				if got := testutil.ToFloat64(backupState.WithLabelValues(namespace, name)); got != 0 {
					t.Fatalf("backupState = %v, want 0", got)
				}
				if got := testutil.ToFloat64(backupFailureTotal.WithLabelValues(namespace, name)); got != 0 {
					t.Fatalf("backupFailureTotal = %v, want 0", got)
				}
				if got := testutil.ToFloat64(backupConsecutiveFailures.WithLabelValues(namespace, name)); got != 0 {
					t.Fatalf("backupConsecutiveFailures = %v, want 0", got)
				}
			},
		},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			namespace := "metrics-ns"
			name := fmt.Sprintf("cluster-%d", i)
			m := NewMetrics(namespace, name)
			// Reset any previous values for this series.
			m.Clear()

			tt.run(m)
			tt.assert(t, namespace, name)

			// Ensure no test leaks labels into the next one.
			m.Clear()
		})
	}
}

// Clear removes the series for this test cluster.
func (m *Metrics) Clear() {
	backupState.DeleteLabelValues(m.namespace, m.name)
	backupLastAttemptTimestamp.DeleteLabelValues(m.namespace, m.name)
	backupLastSuccessTimestamp.DeleteLabelValues(m.namespace, m.name)
	backupLastDurationSeconds.DeleteLabelValues(m.namespace, m.name)
	m.clearLastSize()
	backupSuccessTotal.DeleteLabelValues(m.namespace, m.name)
	backupFailureTotal.DeleteLabelValues(m.namespace, m.name)
	backupConsecutiveFailures.DeleteLabelValues(m.namespace, m.name)
	backupInProgress.DeleteLabelValues(m.namespace, m.name)
	backupRetentionDeletedTotal.DeleteLabelValues(m.namespace, m.name)
}
