package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type rollingUpgradeLog struct {
	Message               string    `json:"msg"`
	Controller            string    `json:"controller"`
	Namespace             string    `json:"namespace"`
	Name                  string    `json:"name"`
	Pod                   string    `json:"pod"`
	ReleasedAt            time.Time `json:"releasedAt"`
	ObservationStartedAt  time.Time `json:"observationStartedAt"`
	ConfirmedAt           time.Time `json:"confirmedAt"`
	CheckpointRequestedAt time.Time `json:"checkpointRequestedAt"`
	PublishedAt           time.Time `json:"publishedAt"`
	ClearedAt             time.Time `json:"clearedAt"`
}

type rollingUpgradeInterval struct {
	start time.Time
	end   time.Time
}

func collectRollingUpgradeTimings(dir string, sample *sampleDocument, result scenarioExecutionResult) {
	if result.OpenBaoClusterName == "" || sample.Status != sampleStatusPass {
		return
	}
	path := filepath.Join(dir, sampleArtifactName(*sample, "operator-controller-logs.txt"))
	logs, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: opening rolling upgrade log artifact failed: %v\n", err)
		return
	}
	defer func() { _ = logs.Close() }()
	if err := recordRollingUpgradeTimings(logs, sample, result.Namespace, result.OpenBaoClusterName); err != nil {
		fmt.Fprintf(os.Stderr, "warning: collecting rolling upgrade timings failed: %v\n", err)
	}
}

func recordRollingUpgradeTimings(logs io.Reader, sample *sampleDocument, namespace, cluster string) error {
	var requestedAt time.Time
	readyTimes := make(map[string]time.Time)
	for _, phase := range sample.Phases {
		if phase.Name == "upgrade_requested" {
			requestedAt = phase.At
		}
		if pod, ok := strings.CutPrefix(phase.Name, "pod_"); ok {
			if pod, ok := strings.CutSuffix(pod, "_ready"); ok {
				readyTimes[pod] = phase.At
			}
		}
	}
	if requestedAt.IsZero() || namespace == "" || cluster == "" {
		return nil
	}

	records, err := readRollingUpgradeLogs(logs, namespace, cluster)
	if err != nil {
		return err
	}
	recordPodReplacementTime(sample, readyTimes, records, requestedAt)
	recordRaftConfirmationTime(sample, records, requestedAt)
	recordUpgradeStatusTiming(sample, records, requestedAt)
	sort.SliceStable(sample.Phases, func(i, j int) bool { return sample.Phases[i].At.Before(sample.Phases[j].At) })
	return nil
}

func readRollingUpgradeLogs(logs io.Reader, namespace, cluster string) ([]rollingUpgradeLog, error) {
	var records []rollingUpgradeLog
	scanner := bufio.NewScanner(logs)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		start := bytes.IndexByte(line, '{')
		if start < 0 {
			continue
		}
		var record rollingUpgradeLog
		if json.Unmarshal(line[start:], &record) == nil && record.Namespace == namespace && record.Name == cluster &&
			(record.Controller == "openbaocluster-adminops" || record.Controller == "openbaocluster-status") {
			records = append(records, record)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan controller log artifact: %w", err)
	}
	return records, nil
}

func recordPodReplacementTime(
	sample *sampleDocument,
	readyTimes map[string]time.Time,
	records []rollingUpgradeLog,
	requestedAt time.Time,
) {
	released := make(map[string]time.Time)
	for _, record := range records {
		if record.Message == "Released rolling upgrade Pod" && !record.ReleasedAt.Before(requestedAt) {
			released[record.Pod] = earliestTime(released[record.Pod], record.ReleasedAt)
		}
	}
	if len(readyTimes) == 0 || len(readyTimes) != len(released) {
		return
	}
	var duration time.Duration
	for pod, readyAt := range readyTimes {
		releasedAt := released[pod]
		if releasedAt.IsZero() || readyAt.Before(releasedAt) {
			return
		}
		duration += readyAt.Sub(releasedAt)
	}
	sample.Measurements[metricUpgradePodReplacementSeconds] = duration.Seconds()
}

func recordRaftConfirmationTime(sample *sampleDocument, records []rollingUpgradeLog, requestedAt time.Time) {
	firstConfirmations := make(map[time.Time]time.Time)
	for _, record := range records {
		if record.Message == "Raft voter rollout confirmed" && !record.ObservationStartedAt.Before(requestedAt) &&
			record.ConfirmedAt.After(record.ObservationStartedAt) {
			start := record.ObservationStartedAt
			firstConfirmations[start] = earliestTime(firstConfirmations[start], record.ConfirmedAt)
		}
	}
	if len(firstConfirmations) == 0 {
		return
	}
	confirmations := make([]rollingUpgradeInterval, 0, len(firstConfirmations))
	for start, end := range firstConfirmations {
		confirmations = append(confirmations, rollingUpgradeInterval{start: start, end: end})
	}
	// Repeated checks can overlap. Count each part of a confirmation window once.
	sort.Slice(confirmations, func(i, j int) bool { return confirmations[i].start.Before(confirmations[j].start) })
	var duration time.Duration
	var end time.Time
	for _, window := range confirmations {
		if window.end.After(end) {
			duration += window.end.Sub(maxTime(window.start, end))
			end = window.end
		}
	}
	sample.Measurements[metricUpgradeRaftConfirmationSeconds] = duration.Seconds()
}

func recordUpgradeStatusTiming(sample *sampleDocument, records []rollingUpgradeLog, requestedAt time.Time) {
	var checkpointAt, publishedAt, clearedAt time.Time
	for _, record := range records {
		switch record.Message {
		case "Recorded rolling upgrade completion checkpoint":
			if !record.CheckpointRequestedAt.Before(requestedAt) {
				checkpointAt = earliestTime(checkpointAt, record.CheckpointRequestedAt)
			}
		case "Published completed rolling upgrade version":
			if !record.PublishedAt.Before(requestedAt) {
				publishedAt = earliestTime(publishedAt, record.PublishedAt)
			}
		case "Upgrade completed successfully":
			if !record.ClearedAt.Before(requestedAt) {
				clearedAt = earliestTime(clearedAt, record.ClearedAt)
			}
		}
	}
	if checkpointAt.IsZero() || publishedAt.Before(checkpointAt) {
		return
	}
	sample.Phases = append(sample.Phases,
		phaseEvent{Name: "upgrade_completion_checkpoint_requested", At: checkpointAt, Source: "operator_log"},
		phaseEvent{Name: "upgrade_target_version_published", At: publishedAt, Source: "operator_log"})
	sample.Measurements[metricUpgradeStatusPublicationSeconds] = publishedAt.Sub(checkpointAt).Seconds()
	if !clearedAt.Before(publishedAt) {
		sample.Phases = append(sample.Phases, phaseEvent{
			Name: "upgrade_progress_cleared", At: clearedAt, Source: "operator_log",
		})
		sample.Measurements[metricUpgradeProgressClearSeconds] = clearedAt.Sub(publishedAt).Seconds()
	}
}

func earliestTime(previous, candidate time.Time) time.Time {
	if previous.IsZero() || candidate.Before(previous) {
		return candidate
	}
	return previous
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
