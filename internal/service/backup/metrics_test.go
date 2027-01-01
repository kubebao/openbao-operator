package backup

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
