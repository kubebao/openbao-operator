package cli

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func availableCluster(generation int, available string, acknowledged int) map[string]any {
	cluster := (&restartFixture{group: "openbao.org", generation: generation}).cluster()
	status := cluster["status"].(map[string]any)
	status["readyReplicas"] = 3
	cluster["spec"].(map[string]any)["replicas"] = 3
	condition := status["conditions"].([]any)[0].(map[string]any)
	condition["status"], condition["observedGeneration"] = available, acknowledged
	condition["message"] = "PRIVATE_CANARY"
	return cluster
}

func backupCluster(latest, tested, outcome string) map[string]any {
	cluster := availableCluster(18, "True", 18)
	cluster["spec"].(map[string]any)["backup"] = map[string]any{}
	last := map[string]any{"finishedAt": "2026-03-01T10:00:00Z"}
	if tested != "" {
		last["digest"] = tested
	}
	if outcome != "" {
		last["outcome"] = outcome
	}
	backup := map[string]any{"restoreTest": map[string]any{"last": last, "active": map[string]any{}}}
	if latest != "" {
		backup["latestSnapshot"] = map[string]any{"digest": latest}
	}
	cluster["status"].(map[string]any)["backup"] = backup
	return cluster
}

func runClusterCheck(t *testing.T, want int, script []any, requirement string, flags ...string) checkReport {
	t.Helper()
	var reads atomic.Int32
	api := statusServer(t, "context-namespace", func(w http.ResponseWriter, _ *http.Request) {
		index := int(reads.Add(1)) - 1
		if index >= len(script) {
			t.Error("cluster check repeated a terminal read")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if code, ok := script[index].(int); ok {
			http.Error(w, "PRIVATE_CANARY", code)
			return
		}
		restartJSON(t, w, script[index])
	})
	cfg := statusConfig(t, api.URL)
	args := []string{"check", "prod", "--require", requirement, "--kubeconfig", cfg, "--api-group", "openbao.org", "-o", "json"}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	var out, stderr bytes.Buffer
	got := hosted(ctx, "kubectl-kubebao", append(args, flags...), &out, &stderr)
	raw := out.String()
	if got != want || int(reads.Load()) != len(script) || strings.Count(raw, "\n") != 1 || strings.Contains(raw, cfg) ||
		strings.Contains(raw+stderr.String(), "PRIVATE_CANARY") || strings.Contains(raw+stderr.String(), "\x1b") {
		t.Fatalf("exit %d, reads %d: %s %s", got, reads.Load(), &stderr, &out)
	}
	r := decodeReport[checkReport](t, raw, "cluster check", want)
	if r.Target.APIGroup != "openbao.org" || string(r.Requirement) != requirement || r.Attempts != len(script) {
		t.Fatalf("lost check scope: %s", raw)
	}
	return r
}

func TestAvailabilityUsesBothAcknowledgements(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status              string
		observed, condition int
		want                int
		reason              string
	}{
		{"True", 18, 18, 0, "available"},
		{"False", 18, 18, 2, "unavailable"},
		{"True", 17, 18, 3, "cluster_generation_unconfirmed"},
		{"True", 18, 17, 3, "available_generation_unconfirmed"},
		{"False", 18, 17, 3, "available_generation_unconfirmed"},
		{"Unknown", 18, 18, 3, "available_unknown"},
	} {
		cluster := availableCluster(18, tc.status, tc.condition)
		cluster["status"].(map[string]any)["observedGeneration"] = tc.observed
		r := runClusterCheck(t, tc.want, []any{cluster}, "available")
		if r.Reason != tc.reason || r.Selected.Generation == nil || *r.Selected.Generation != 18 || r.Selected.UID != "cluster" ||
			r.Observation == nil || r.WaitResult != "" || tc.want == 3 && len(r.MissingEvidence) == 0 {
			t.Fatalf("unexpected availability check: %+v", r)
		}
	}
}

func TestLatestBackupCheckUsesTheCompletedTestAndFullDigest(t *testing.T) {
	t.Parallel()
	prefix := "sha256:" + strings.Repeat("a", 63)
	same, other := prefix+"a", prefix+"b"
	for _, tc := range []struct {
		latest, tested, outcome, reason, comparison string
		want                                        int
	}{
		{same, same, "Passed", "latest_backup_tested", "same", 0},
		{same, other, "Passed", "snapshot_mismatch", "different", 2},
		{same, same, "Failed", "restore_test_failed", "same", 2},
		{same, prefix, "Passed", "tested_digest_unconfirmed", "unknown", 3},
		{same, "", "Failed", "tested_digest_unconfirmed", "unknown", 3},
		{"", same, "Passed", "latest_digest_unconfirmed", "unknown", 3},
		{same, same, "", "restore_test_outcome_unconfirmed", "same", 3},
	} {
		r := runClusterCheck(t, tc.want, []any{backupCluster(tc.latest, tc.tested, tc.outcome)}, "latest-backup-tested")
		if r.Reason != tc.reason || string(r.SnapshotComparison) != tc.comparison || r.Selected.SnapshotDigest != tc.latest ||
			r.Observation == nil || r.Observation.Backup == nil || r.Observation.Backup.RestoreTest == nil ||
			r.Observation.Backup.RestoreTest.Active == nil || !*r.Observation.Backup.RestoreTest.Active ||
			tc.outcome == "Failed" && len(r.Findings) == 0 {
			t.Fatalf("latest backup assertion lost the completed result or active reservation: %+v", r)
		}
	}
}

func TestClusterWaitPinsAndStops(t *testing.T) {
	t.Parallel()
	first := availableCluster(18, "False", 18)
	replaced := availableCluster(18, "True", 18)
	replaced["metadata"].(map[string]any)["uid"] = "replacement"
	latest, other := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	for _, tc := range []struct {
		require, reason string
		first, second   any
		code            int
	}{
		{"available", "available", first, availableCluster(18, "True", 18), 0},
		{"available", "available", availableCluster(18, "True", 17), availableCluster(18, "True", 18), 0},
		{"available", "generation_changed", first, availableCluster(19, "True", 19), 3},
		{"available", "resource_replaced", first, replaced, 3},
		{"available", "resource_deleted", first, http.StatusNotFound, 3},
		{"available", "openbaoclusters_denied", first, http.StatusForbidden, 3},
		{
			"latest-backup-tested", "snapshot_digest_changed",
			backupCluster(latest, other, "Passed"), backupCluster(other, other, "Passed"), 3,
		},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			t.Parallel()
			r := runClusterCheck(t, tc.code, []any{tc.first, tc.second}, tc.require, "--wait", "--poll-interval", "100ms")
			if r.Reason != tc.reason || r.Selected.Generation == nil || *r.Selected.Generation != 18 ||
				r.Selected.UID != "cluster" || r.Target.UID != "cluster" || (r.WaitResult == "satisfied") != (tc.code == 0) ||
				(tc.require == "latest-backup-tested" && r.Selected.SnapshotDigest != latest) {
				t.Fatalf("wait adopted a new target or lost the original: %+v", r)
			}
		})
	}
}

func TestCheckDeadlineAndCancellation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		state  string
		exit   int
		reason string
	}{{"False", 2, "unavailable"}, {"Unknown", 3, "available_unknown"}} {
		t.Run(tc.state, func(t *testing.T) {
			t.Parallel()
			r := runClusterCheck(t, tc.exit, []any{availableCluster(18, tc.state, 18)}, "available",
				"--wait", "--wait-timeout", "350ms", "--poll-interval", "1s")
			if r.WaitResult != "timeout" || r.Reason != tc.reason {
				t.Fatalf("deadline changed the last confirmed state: %+v", r)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls int
	opts := checkOptions{wait: true, interval: time.Second}
	r := opts.evaluate(ctx, nil, func(context.Context) checkReport {
		calls++
		cancel()
		return checkReport{retryable: true}
	})
	if r.WaitResult != "interrupted" || r.ExitCode != 3 || r.Reason != "interrupted" || calls != 1 {
		t.Fatalf("cancelled wait polled again or claimed success: %+v", r)
	}
}
