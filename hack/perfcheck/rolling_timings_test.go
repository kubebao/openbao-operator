package main

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRecordRollingUpgradeTimings(t *testing.T) {
	requestedAt := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	sample := sampleDocument{
		Phases: []phaseEvent{
			{Name: "upgrade_requested", At: requestedAt},
			{Name: "pod_bao-1_ready", At: requestedAt.Add(8 * time.Second)},
			{Name: "pod_bao-0_ready", At: requestedAt.Add(13 * time.Second)},
			{Name: "upgrade_completed", At: requestedAt.Add(22 * time.Second)},
		},
		Measurements: map[string]float64{metricUpgradeTotalSeconds: 22},
	}
	const kubectlPrefix = "[pod/controller/manager] "
	const adminLog = kubectlPrefix + `{"controller":"openbaocluster-adminops","namespace":"fixture","name":"bao",`
	const otherLog = kubectlPrefix + `{"controller":"openbaocluster-adminops","namespace":"fixture","name":"other",`
	const statusLog = kubectlPrefix + `{"controller":"openbaocluster-status","namespace":"fixture","name":"bao",`
	const workloadLog = kubectlPrefix + `{"controller":"openbaocluster-workload","namespace":"fixture","name":"bao",`
	logs := strings.Join([]string{
		adminLog + `"msg":"Released rolling upgrade Pod",` +
			`"pod":"bao-1","releasedAt":"2026-11-30T14:59:59Z"}`,
		adminLog + `"msg":"Released rolling upgrade Pod",` +
			`"pod":"bao-1","releasedAt":"2026-11-30T15:00:04Z"}`,
		adminLog + `"msg":"Released rolling upgrade Pod",` +
			`"pod":"bao-0","releasedAt":"2026-11-30T15:00:10Z"}`,
		otherLog + `"msg":"Released rolling upgrade Pod",` +
			`"pod":"other-0","releasedAt":"2026-11-30T15:00:01Z"}`,
		adminLog + `"msg":"Raft voter rollout confirmed",` +
			`"observationStartedAt":"2026-11-30T15:00:01Z","confirmedAt":"2026-11-30T15:00:04Z"}`,
		adminLog + `"msg":"Raft voter rollout confirmed",` +
			`"observationStartedAt":"2026-11-30T15:00:01Z","confirmedAt":"2026-11-30T15:00:09Z"}`,
		adminLog + `"msg":"Raft voter rollout confirmed",` +
			`"observationStartedAt":"2026-11-30T15:00:03Z","confirmedAt":"2026-11-30T15:00:05Z"}`,
		adminLog + `"msg":"Raft voter rollout confirmed",` +
			`"observationStartedAt":"2026-11-30T15:00:13Z","confirmedAt":"2026-11-30T15:00:15Z"}`,
		workloadLog + `"msg":"Raft voter rollout confirmed",` +
			`"observationStartedAt":"2026-11-30T15:00:02Z","confirmedAt":"2026-11-30T15:00:14Z"}`,
		adminLog + `"msg":"Recorded rolling upgrade completion checkpoint",` +
			`"checkpointRequestedAt":"2026-11-30T15:00:15Z"}`,
		statusLog + `"msg":"Published completed rolling upgrade version",` +
			`"publishedAt":"2026-11-30T15:00:15.25Z"}`,
		adminLog + `"msg":"Upgrade completed successfully",` +
			`"clearedAt":"2026-11-30T15:00:20.5Z"}`,
	}, "\n")
	require.NoError(t, recordRollingUpgradeTimings(strings.NewReader(logs), &sample, "fixture", "bao"))
	require.Equal(t, map[string]float64{
		metricUpgradeTotalSeconds:             22,
		metricUpgradePodReplacementSeconds:    7,
		metricUpgradeRaftConfirmationSeconds:  6,
		metricUpgradeStatusPublicationSeconds: 0.25,
		metricUpgradeProgressClearSeconds:     5.25,
	}, sample.Measurements)
	require.Equal(t, []phaseEvent{
		{Name: "upgrade_completion_checkpoint_requested", At: requestedAt.Add(15 * time.Second), Source: "operator_log"},
		{Name: "upgrade_target_version_published", At: requestedAt.Add(15250 * time.Millisecond), Source: "operator_log"},
		{Name: "upgrade_progress_cleared", At: requestedAt.Add(20500 * time.Millisecond), Source: "operator_log"},
	}, sample.Phases[3:6])
}

func TestRecordRollingUpgradeTimingsOmitsMissingMeasurements(t *testing.T) {
	requestedAt := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	sample := sampleDocument{
		Phases: []phaseEvent{
			{Name: "upgrade_requested", At: requestedAt},
			{Name: "pod_bao-0_ready", At: requestedAt.Add(8 * time.Second)},
		},
		Measurements: map[string]float64{metricUpgradeTotalSeconds: 22},
	}
	logs := `{"controller":"openbaocluster-adminops","namespace":"fixture","name":"bao",` +
		`"msg":"Upgrade completed successfully","ts":"2026-11-30T15:00:22Z"}`
	require.NoError(t, recordRollingUpgradeTimings(strings.NewReader(logs), &sample, "fixture", "bao"))
	require.Equal(t, map[string]float64{metricUpgradeTotalSeconds: 22}, sample.Measurements)
	require.Len(t, sample.Phases, 2)
}
