package operations_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kubebao/openbao-operator/cli/internal/operations"
	"github.com/kubebao/openbao-operator/client/adapter"
	"github.com/kubebao/openbao-operator/client/collect"
	"github.com/kubebao/openbao-operator/client/evidence"
)

const restartMarker = "2026-11-11T10:00:01Z"

func restartText(s string) evidence.Text {
	return evidence.Text{State: evidence.ValueReported, Value: &s}
}

func restartCluster(t testing.TB, at time.Time, gen int64, native bool) evidence.Cluster {
	t.Helper()
	c := assessmentCluster(t, at, gen, false, false)
	c.UpgradeStrategy, c.AcceptedUpgradeStrategy = restartText("RollingUpdate"), restartText("RollingUpdate")
	if native {
		c.Reference.Identity.Group, c.Reference.APIVersion = "kubebao.org", "kubebao.org/v1alpha1"
	}
	return c
}

func restartPlan(t testing.TB, native bool) operations.RestartPlan {
	t.Helper()
	contract := adapter.OpenBaoV1Alpha1
	if native {
		contract = adapter.KubeBaoV1Alpha1
	}
	p, err := operations.PrepareRestart(restartCluster(t, assessmentTime, 1, native), contract, restartMarker)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func restartRelated(t testing.TB, c evidence.Cluster) collect.RelatedResult {
	t.Helper()
	r := assessmentRelated(t, c, false)
	s := &r.StatefulSets.Observations[0]
	s.UpdateStrategy = restartText("RollingUpdate")
	s.RollingPartition = assessmentInteger(0)
	s.CurrentRevision, s.UpdateRevision = restartText("bao-hash2"), restartText("bao-hash2")
	s.TemplateRestartAt = restartText(restartMarker)
	s.CurrentReplicas, s.UpdatedReplicas = assessmentInteger(1), assessmentInteger(1)
	p := &r.Pods.Observations[0]
	p.Metadata.RestartAt = restartText(restartMarker)
	p.Metadata.ControllerRevision = restartText("bao-hash2")
	p.Generation = assessmentInteger(1)
	p.Phase = restartText("Running")
	p.Conditions = evidence.Conditions{State: evidence.ValueReported, Values: []evidence.Condition{
		{
			Type:   "Ready",
			Status: evidence.ConditionTrue,
			Reason: evidence.Text{
				State: evidence.ValueUnknown,
			},
			ObservedGeneration: assessmentInteger(1),
			LastTransitionAt:   evidence.Timestamp{State: evidence.ValueUnknown},
		},
	}}
	return r
}

func restartObserved(t testing.TB, native bool) (operations.RestartPlan, evidence.Cluster, collect.RelatedResult) {
	t.Helper()
	p := restartPlan(t, native)
	c := restartCluster(t, assessmentTime.Add(2*time.Second), 2, native)
	c.Runtime = evidence.Runtime{State: evidence.ObjectReported, RestartAt: restartText(restartMarker)}
	return p, c, restartRelated(t, c)
}

func TestRestartPlanPreservesParentOnReplay(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		for _, state := range []evidence.ObjectState{evidence.ObjectAbsent, evidence.ObjectNull, evidence.ObjectReported} {
			c := restartCluster(t, assessmentTime, 1, native)
			c.Runtime.State = state
			contract := adapter.OpenBaoV1Alpha1
			if native {
				contract = adapter.KubeBaoV1Alpha1
			}
			p, err := operations.PrepareRestart(c, contract, restartMarker)
			if err != nil {
				t.Fatal(err)
			}
			var replay operations.RestartPlan
			if err = json.Unmarshal(mustJSON(t, p), &replay); err != nil || !reflect.DeepEqual(p, replay) {
				t.Fatal("plan replay changed", err)
			}
		}
	}
}

func mustJSON(t testing.TB, v any) []byte {
	t.Helper()
	b, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	return b
}

func TestRestartPreparationRequiresKnownUnrestrictedStrategy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(*evidence.Cluster)
	}{
		{"paused", func(c *evidence.Cluster) {
			c.Paused = evidence.Boolean{State: evidence.ValueReported, Value: new(true)}
		}},
		{"hold", func(c *evidence.Cluster) { c.RestoreHold = restartText("request-1") }},
		{"stale", func(c *evidence.Cluster) {
			c.ObservedGeneration = assessmentInteger(0)
			c.ReadyReplicas = evidence.Integer{State: evidence.ValueUnknown}
		}},
		{"desired-bluegreen", func(c *evidence.Cluster) { c.UpgradeStrategy = restartText("BlueGreen") }},
		{"accepted-bluegreen", func(c *evidence.Cluster) { c.AcceptedUpgradeStrategy = restartText("BlueGreen") }},
		{"unknown-accepted", func(c *evidence.Cluster) { c.AcceptedUpgradeStrategy = evidence.Text{State: evidence.ValueUnknown} }},
		{"unknown-desired", func(c *evidence.Cluster) { c.UpgradeStrategy = evidence.Text{State: evidence.ValueUnknown} }},
		{"bluegreen-status", func(c *evidence.Cluster) {
			c.BlueGreen.State = evidence.ObjectReported
			c.BlueGreen.Phase = restartText("Idle")
		}},
		{"operation-lock", func(c *evidence.Cluster) {
			c.OperationLock.State = evidence.ObjectReported
			c.OperationLock.Operation = restartText("Upgrade")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := restartCluster(t, assessmentTime, 1, true)
			tc.change(&c)
			if _, e := operations.PrepareRestart(c, adapter.KubeBaoV1Alpha1, restartMarker); !errors.Is(e, operations.ErrRestartBlocked) {
				t.Fatal(e)
			}
		})
	}
	c := restartCluster(t, assessmentTime, 1, true)
	c.Maintenance.Enabled = evidence.Boolean{State: evidence.ValueReported, Value: new(true)}
	if _, e := operations.PrepareRestart(c, adapter.KubeBaoV1Alpha1, restartMarker); e != nil {
		t.Fatal("maintenance does not pause reconciliation", e)
	}
	c.Runtime = evidence.Runtime{State: evidence.ObjectReported, RestartAt: restartText(restartMarker)}
	if _, e := operations.PrepareRestart(c, adapter.KubeBaoV1Alpha1, restartMarker); !errors.Is(e, operations.ErrInvalidPlan) {
		t.Fatal("unchanged marker accepted")
	}
	c.Runtime.RestartAt = restartText("  " + restartMarker + "  ")
	if _, e := operations.PrepareRestart(c, adapter.KubeBaoV1Alpha1, restartMarker); !errors.Is(e, operations.ErrInvalidPlan) {
		t.Fatal("operator-equivalent whitespace-padded marker accepted")
	}
	for _, marker := range []string{"", " marker ", "2026-11-11T10:00:01Z\n", "CANARY"} {
		if _, e := operations.PrepareRestart(
			restartCluster(t, assessmentTime, 1, true),
			adapter.KubeBaoV1Alpha1,
			marker,
		); !errors.Is(
			e,
			operations.ErrInvalidPlan,
		) {
			t.Fatal("invalid marker accepted")
		}
	}
}

func TestRestartPlanJSONRejectsAmbiguousIntent(t *testing.T) {
	t.Parallel()
	raw := string(mustJSON(t, restartPlan(t, true)))
	for _, bad := range []string{
		strings.Replace(raw, `"restartAt":"`+restartMarker+`"`, `"restartAt":null`, 1),
		strings.Replace(raw, `"restartAt":"`+restartMarker+`"`, `"RestartAt":"`+restartMarker+`"`, 1),
		strings.Replace(raw, `"restartAt":"`+restartMarker+`"`, `"restartAt":"`+restartMarker+`","restartAt":"`+restartMarker+`"`, 1),
		strings.Replace(raw, `"runtimeState":"absent"`, `"runtimeState":"unknown"`, 1),
		raw + " {}", `{"restartAt":"` + restartMarker + `"}`,
	} {
		var p operations.RestartPlan
		if json.Unmarshal([]byte(bad), &p) == nil {
			t.Fatal("ambiguous plan accepted")
		}
	}
}

func TestRestartAssessmentRequiresRolloutEvidence(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		p, c, r := restartObserved(t, native)
		a, e := operations.AssessRestart(p, c, r, assessmentPolicy())
		if e != nil || a.State != operations.AssessmentObserved || a.OperatorObserved.Value == nil || !*a.OperatorObserved.Value {
			t.Fatalf("healthy rollout %+v %v", a, e)
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*evidence.Cluster, *collect.RelatedResult)
	}{
		{"denied", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.Pods.Collection.Outcome = evidence.CollectionDenied
		}},
		{"partial", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.StatefulSets.Collection.Outcome = evidence.CollectionPartial
		}},
		{"filtered", func(_ *evidence.Cluster, r *collect.RelatedResult) { r.Pods.Collection.Scope.Selector = "other=true" }},
		{"stale", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.Pods.Observations[0].Metadata.Reference.CollectedAt.Value = new(assessmentTime.Add(-time.Hour))
		}},
		{"target-replaced", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.Verification.After.Identity.UID = "replacement"
			r.Verification.State = evidence.VerificationReplaced
		}},
		{"pod-owner", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.Pods.Observations[0].Metadata.Owners.Values[0].UID = "foreign"
		}},
		{"pod-marker", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.Pods.Observations[0].Metadata.RestartAt = restartText("old")
		}},
		{"template-marker", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.StatefulSets.Observations[0].TemplateRestartAt = restartText("old")
		}},
		{"pod-revision", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.Pods.Observations[0].Metadata.ControllerRevision = restartText("old")
		}},
		{"set-revision", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.StatefulSets.Observations[0].CurrentRevision = restartText("old")
		}},
		{"partition", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.StatefulSets.Observations[0].RollingPartition = assessmentInteger(1)
		}},
		{"on-delete", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.StatefulSets.Observations[0].UpdateStrategy = restartText("OnDelete")
		}},
		{"set-unready", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.StatefulSets.Observations[0].ReadyReplicas = assessmentInteger(0)
		}},
		{"pod-unready", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.Pods.Observations[0].Conditions.Values[0].Status = evidence.ConditionFalse
		}},
		{"pod-generation", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.Pods.Observations[0].Conditions.Values[0].ObservedGeneration = assessmentInteger(0)
		}},
		{"pod-deleting", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.Pods.Observations[0].Metadata.DeletionTimestamp = evidence.Timestamp{
				State: evidence.ValueReported,
				Value: new(assessmentTime),
			}
		}},
		{"missing-pod", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.Pods.Observations = []evidence.Pod{}
			r.Pods.Collection.Items = 0
		}},
		{"min-ready-unavailable", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.StatefulSets.Observations[0].MinReadySeconds = assessmentInteger(10)
			r.StatefulSets.Observations[0].AvailableReplicas = assessmentInteger(0)
		}},
		{"duplicate-pod", func(_ *evidence.Cluster, r *collect.RelatedResult) {
			r.Pods.Observations = append(r.Pods.Observations, r.Pods.Observations[0])
			r.Pods.Collection.Items++
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c, r := restartObserved(t, true)
			tc.change(&c, &r)
			a, e := operations.AssessRestart(p, c, r, assessmentPolicy())
			if e == nil && a.State == operations.AssessmentObserved {
				t.Fatalf("unsafe observed %+v", a)
			}
		})
	}
}

func TestRestartThreeVoterPartitionProgression(t *testing.T) {
	t.Parallel()
	plan, cluster, _ := restartObserved(t, true)
	cluster.DesiredReplicas = assessmentInteger(3)
	related := restartRelated(t, cluster)
	set := &related.StatefulSets.Observations[0]
	set.DesiredReplicas, set.ReadyReplicas = assessmentInteger(3), assessmentInteger(3)
	for ordinal := 1; ordinal < 3; ordinal++ {
		pod := related.Pods.Observations[0]
		pod.Metadata.Reference.Identity.Name = "bao-" + strconv.Itoa(ordinal)
		pod.Metadata.Reference.Identity.UID = "voter-" + strconv.Itoa(ordinal)
		related.Pods.Observations = append(related.Pods.Observations, pod)
		related.Pods.Collection.Items++
	}
	// Lowering the partition to zero permits the final Pod update. It does
	// not itself establish that the last Pod or the revision has converged.
	for _, step := range []struct{ partition, oldPods int64 }{{3, 3}, {2, 2}, {2, 2}, {1, 1}, {0, 1}, {0, 0}} {
		set.RollingPartition = assessmentInteger(step.partition)
		set.Generation = assessmentInteger(5 - step.partition)
		set.ObservedGeneration = set.Generation
		set.CurrentRevision = restartText("bao-hash1")
		set.CurrentReplicas, set.UpdatedReplicas = assessmentInteger(step.oldPods), assessmentInteger(3-step.oldPods)
		if step.oldPods == 0 {
			set.CurrentRevision, set.CurrentReplicas = set.UpdateRevision, set.DesiredReplicas
		}
		for i := range related.Pods.Observations {
			pod := &related.Pods.Observations[i]
			if int64(i) < step.oldPods {
				pod.Metadata.RestartAt, pod.Metadata.ControllerRevision = restartText("old"), set.CurrentRevision
			} else {
				pod.Metadata.RestartAt, pod.Metadata.ControllerRevision = set.TemplateRestartAt, set.UpdateRevision
			}
		}
		got, err := operations.AssessRestart(plan, cluster, related, assessmentPolicy())
		if err != nil || got.Configured.Value == nil || !*got.Configured.Value {
			t.Fatalf("step %+v: configured marker lost: %+v %v", step, got, err)
		}
		if step.oldPods == 0 {
			if got.State != operations.AssessmentObserved || got.OperatorObserved.Value == nil || !*got.OperatorObserved.Value ||
				len(got.Reasons) != 0 {
				t.Fatalf("complete rollout: %+v", got)
			}
			continue
		}
		want := []operations.AssessmentReason{
			operations.ReasonRestartMarker, operations.ReasonRolloutRevision, operations.ReasonRolloutReadiness,
		}
		if step.partition > 0 {
			want = append(want, operations.ReasonRestartPartition)
		}
		slices.Sort(want)
		if got.State != operations.AssessmentPending || got.OperatorObserved.Value == nil || *got.OperatorObserved.Value ||
			!slices.Equal(got.Reasons, want) {
			t.Errorf("step %+v: expected pending rollout with independent reasons, got %+v", step, got)
		}
	}
}

func TestRestartPartitionCannotEstablishConvergence(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		plan, cluster, related := restartObserved(t, native)
		// All Pods and revisions are current, but the controller can keep the
		// same partition indefinitely. Each assessment remains read-only.
		related.StatefulSets.Observations[0].RollingPartition = assessmentInteger(1)
		for _, delay := range []time.Duration{0, time.Minute, 2 * time.Minute} {
			policy := assessmentPolicy()
			policy.ReferenceTime = policy.ReferenceTime.Add(delay)
			got, err := operations.AssessRestart(plan, cluster, related, policy)
			if err != nil || got.State != operations.AssessmentPending || got.OperatorObserved.Value == nil ||
				*got.OperatorObserved.Value || !slices.Equal(got.Reasons, []operations.AssessmentReason{"restart_partition_pending"}) {
				t.Fatalf("positive partition with current Pods: %+v %v", got, err)
			}
		}
	}
}

func TestRestartPartitionRequiresReportedRollingUpdate(t *testing.T) {
	t.Parallel()
	positive := assessmentInteger(2)
	rolling := restartText("RollingUpdate")
	unknownStrategy := evidence.Text{State: evidence.ValueUnknown}
	invalidStrategy := evidence.Text{State: evidence.ValueInvalid}
	invalidPartition := evidence.Integer{State: evidence.ValueInvalid}
	for _, tc := range []struct {
		name      string
		strategy  evidence.Text
		partition evidence.Integer
		state     operations.AssessmentState
		reason    operations.AssessmentReason
	}{
		{"on-delete", restartText("OnDelete"), positive, operations.AssessmentBlocked, operations.ReasonRestartStrategy},
		{"unknown-strategy", unknownStrategy, positive, operations.AssessmentInsufficient, operations.ReasonMissingField},
		{"invalid-strategy", invalidStrategy, positive, operations.AssessmentInsufficient, operations.ReasonInvalidField},
		{"invalid-partition", rolling, invalidPartition, operations.AssessmentInsufficient, operations.ReasonInvalidField},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, cluster, related := restartObserved(t, true)
			set := &related.StatefulSets.Observations[0]
			set.UpdateStrategy, set.RollingPartition = tc.strategy, tc.partition
			got, err := operations.AssessRestart(plan, cluster, related, assessmentPolicy())
			if err != nil || got.State != tc.state || got.OperatorObserved.State != evidence.ValueUnknown ||
				!slices.Equal(got.Reasons, []operations.AssessmentReason{tc.reason}) {
				t.Fatalf("unexpected strategy decision: %+v %v", got, err)
			}
		})
	}
	plan, cluster, related := restartObserved(t, true)
	related.StatefulSets.Observations[0].RollingPartition = assessmentInteger(-1)
	if _, err := operations.AssessRestart(plan, cluster, related, assessmentPolicy()); !errors.Is(err, operations.ErrInvalidAssessment) {
		t.Fatalf("malformed normalized partition: %v", err)
	}
}

func TestRestartPartitionPreservesIndependentRestrictions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		state            operations.AssessmentState
		reason           operations.AssessmentReason
		partitionChecked bool
	}{
		{"guard", operations.AssessmentBlocked, operations.ReasonRestartBlocked, false},
		{"replaced", operations.AssessmentInsufficient, operations.ReasonTargetUnverified, false},
		{"stale", operations.AssessmentInsufficient, operations.ReasonStaleEvidence, false},
		{"unconfirmed-owner", operations.AssessmentInsufficient, operations.ReasonAssociation, false},
		{"generation", operations.AssessmentInsufficient, operations.ReasonGeneration, true},
		{"partial-list", operations.AssessmentInsufficient, operations.ReasonReadIncomplete, true},
		{"template", operations.AssessmentPending, operations.ReasonRestartMarker, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, cluster, related := restartObserved(t, true)
			policy := assessmentPolicy()
			set := &related.StatefulSets.Observations[0]
			set.RollingPartition = assessmentInteger(1)
			switch tc.name {
			case "guard":
				cluster.OperationLock.State = evidence.ObjectReported
			case "replaced":
				related.Verification.After.Identity.UID = "replacement"
				related.Verification.State = evidence.VerificationReplaced
			case "stale":
				policy.ReferenceTime = policy.ReferenceTime.Add(time.Hour)
			case "unconfirmed-owner":
				set.Metadata.Owners.Values[0].UID = "other-cluster"
			case "generation":
				set.ObservedGeneration = assessmentInteger(1)
			case "partial-list":
				related.Pods.Collection.Outcome = evidence.CollectionPartial
			case "template":
				set.TemplateRestartAt = restartText("old")
			}
			got, err := operations.AssessRestart(plan, cluster, related, policy)
			if err != nil || got.State != tc.state || !slices.Contains(got.Reasons, tc.reason) ||
				slices.Contains(got.Reasons, operations.ReasonRestartPartition) != tc.partitionChecked {
				t.Fatalf("partition changed independent restriction: %+v %v", got, err)
			}
		})
	}
}

func TestRestartZeroReadPoolNeedsNoPodsOrInventedCounters(t *testing.T) {
	t.Parallel()
	p, c, _ := restartObserved(t, true)
	c.ReadReplicas.Configuration = evidence.ObjectReported
	c.ReadReplicas.Desired = assessmentInteger(0)
	// Verification binds the exact resource version/generation of the updated public topology.
	r := restartRelated(t, c)
	zero := r.StatefulSets.Observations[0]
	zero.Metadata.Reference.Identity.Name = "bao-read"
	zero.Metadata.Reference.Identity.UID = "read-set"
	zero.SelectorPool, zero.TemplatePool = restartText("read-replica"), restartText("read-replica")
	zero.DesiredReplicas = assessmentInteger(0)
	zero.ReadyReplicas, zero.CurrentReplicas, zero.UpdatedReplicas = evidence.Integer{
		State: evidence.ValueUnknown,
	}, evidence.Integer{
		State: evidence.ValueUnknown,
	}, evidence.Integer{
		State: evidence.ValueUnknown,
	}
	r.StatefulSets.Observations = append(r.StatefulSets.Observations, zero)
	r.StatefulSets.Collection.Items++
	a, e := operations.AssessRestart(p, c, r, assessmentPolicy())
	if e != nil || a.State != operations.AssessmentObserved {
		t.Fatalf("zero pool %+v %v", a, e)
	}
	r.StatefulSets.Observations[1].RollingPartition = assessmentInteger(1)
	a, e = operations.AssessRestart(p, c, r, assessmentPolicy())
	if e != nil || a.State != operations.AssessmentPending ||
		!slices.Equal(a.Reasons, []operations.AssessmentReason{operations.ReasonRestartPartition}) {
		t.Fatalf("partitioned empty read pool %+v %v", a, e)
	}
	r.StatefulSets.Observations[1].RollingPartition = assessmentInteger(0)
	zeroPod := r.Pods.Observations[0]
	zeroPod.Metadata.Owners.Values = append([]evidence.OwnerReference{}, zeroPod.Metadata.Owners.Values...)
	zeroPod.Metadata.Reference.Identity.Name = "bao-read-0"
	zeroPod.Metadata.Reference.Identity.UID = "read-pod"
	zeroPod.Metadata.Pool = restartText("read-replica")
	zeroPod.Metadata.Owners.Values[0].Name = "bao-read"
	zeroPod.Metadata.Owners.Values[0].UID = "read-set"
	r.Pods.Observations = append(r.Pods.Observations, zeroPod)
	r.Pods.Collection.Items++
	a, e = operations.AssessRestart(p, c, r, assessmentPolicy())
	if e == nil && a.State == operations.AssessmentObserved {
		t.Fatal("surplus read Pod accepted")
	}
}
