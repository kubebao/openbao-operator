package upgrade

import (
	"strings"
	"testing"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/testutil/proptest"
	"pgregory.net/rapid"
)

func TestUpgradeRequestHelperProperties(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		retry := requestValueGenerator().Draw(rt, "retry")
		last := requestValueGenerator().Draw(rt, "previous")
		promoted := requestValueGenerator().Draw(rt, "historical_promotion")
		rolledBack := requestValueGenerator().Draw(rt, "historical_rollback")
		cluster := &openbaov1alpha1.OpenBaoCluster{}
		cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{Requests: &openbaov1alpha1.UpgradeRequestConfig{Retry: retry}}
		cluster.Status.UpgradeRequests = &openbaov1alpha1.UpgradeRequestStatus{LastHandledRetry: last, LastHandledPromote: promoted, LastHandledRollback: rolledBack}
		assertRequestHelper(rt, RetryRequest(cluster), PendingRetry(cluster), retry, last)
		before := cluster.Status.DeepCopy()
		if err := RecordRetry(before.UpgradeRequests, &cluster.Status, retry); err != nil {
			rt.Fatal(err)
		}
		if PendingRetry(cluster) != "" || RetryRequest(cluster) != strings.TrimSpace(retry) {
			rt.Fatal("the recorded request must remain visible and stop being pending")
		}
		got := cluster.Status.UpgradeRequests
		if got.LastHandledPromote != promoted || got.LastHandledRollback != rolledBack {
			rt.Fatal("recording a retry changed history")
		}
		if err := RecordRetry(before.UpgradeRequests, &cluster.Status, retry); err != nil {
			rt.Fatal("replaying the same receipt failed", err)
		}
	})
}

func assertRequestHelper(t *rapid.T, gotValue, gotPending, rawRequest, rawHandled string) {
	t.Helper()

	wantValue := strings.TrimSpace(rawRequest)
	wantPending := wantValue
	if wantValue == strings.TrimSpace(rawHandled) {
		wantPending = ""
	}
	if gotValue != wantValue {
		t.Fatalf("request value = %q, want %q", gotValue, wantValue)
	}
	if gotPending != wantPending {
		t.Fatalf("pending request = %q, want %q for rawRequest=%q rawHandled=%q",
			gotPending, wantPending, rawRequest, rawHandled)
	}
}

func requestValueGenerator() *rapid.Generator[string] {
	return rapid.Custom(func(t *rapid.T) string {
		prefix := whitespaceGenerator().Draw(t, "prefix")
		value := proptest.OptionalIdentifier().Draw(t, "value")
		suffix := whitespaceGenerator().Draw(t, "suffix")
		return prefix + value + suffix
	})
}

func whitespaceGenerator() *rapid.Generator[string] {
	return rapid.SampledFrom([]string{"", " ", "\t", "\n", " \t"})
}
