package upgrade

import (
	"context"
	"fmt"
	"strings"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
)

const RequestRetryFieldPath = "spec.upgrade.requests.retry"

// RetryRequest returns the token even after acceptance so a resumed attempt
// can compare it with its checkpoint.
func RetryRequest(c *api.OpenBaoCluster) string {
	if c == nil || c.Spec.Upgrade == nil || c.Spec.Upgrade.Requests == nil {
		return ""
	}
	return strings.TrimSpace(c.Spec.Upgrade.Requests.Retry)
}

func lastRetry(status *api.UpgradeRequestStatus) string {
	if status == nil {
		return ""
	}
	return strings.TrimSpace(status.LastHandledRetry)
}

// PendingRetry returns a retry only once per recorded token.
func PendingRetry(c *api.OpenBaoCluster) string {
	token := RetryRequest(c)
	if token == "" || token == lastRetry(c.Status.UpgradeRequests) {
		return ""
	}
	return token
}

// RecordRetry only changes the receipt that the decision observed.
// Preserve legacy receipts when the controller retries a status patch.
func RecordRetry(observed *api.UpgradeRequestStatus, live *api.OpenBaoClusterStatus, token string) error {
	token = strings.TrimSpace(token)
	current := lastRetry(live.UpgradeRequests)
	if token == "" || current == token {
		return nil
	}
	if current != lastRetry(observed) {
		return fmt.Errorf("upgrade request acknowledgement changed during reconciliation")
	}
	if live.UpgradeRequests == nil {
		live.UpgradeRequests = &api.UpgradeRequestStatus{}
	}
	live.UpgradeRequests.LastHandledRetry = token
	return nil
}

// CommitIgnoredRetry records the observed token even when a later spec edit
// requests a new retry. A retry that starts work belongs in that checkpoint.
func CommitIgnoredRetry(ctx context.Context, mutate adminops.StatusMutator, c *api.OpenBaoCluster, observed *api.UpgradeRequestStatus, token string) error {
	if token == "" {
		return nil
	}
	if mutate == nil {
		return fmt.Errorf("recording a retry requires a status writer")
	}
	return mutate(ctx, c, func(live *api.OpenBaoCluster) error {
		return RecordRetry(observed, &live.Status, token)
	}, adminops.PatchUpgradeCheckpoint)
}
