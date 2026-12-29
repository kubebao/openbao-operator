package upgrade

import (
	"strings"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

const (
	RequestRetryFieldPath    = "spec.upgrade.requests.retry"
	RequestPromoteFieldPath  = "spec.upgrade.requests.promote"
	RequestRollbackFieldPath = "spec.upgrade.requests.rollback"
)

// Requests returns the configured tokens, including those already handled.
// A retry replay must still compare the original token after acknowledgement.
func Requests(cluster *openbaov1alpha1.OpenBaoCluster) openbaov1alpha1.UpgradeRequestConfig {
	if cluster == nil || cluster.Spec.Upgrade == nil || cluster.Spec.Upgrade.Requests == nil {
		return openbaov1alpha1.UpgradeRequestConfig{}
	}
	requests := cluster.Spec.Upgrade.Requests
	return openbaov1alpha1.UpgradeRequestConfig{
		Retry:    strings.TrimSpace(requests.Retry),
		Promote:  strings.TrimSpace(requests.Promote),
		Rollback: strings.TrimSpace(requests.Rollback),
	}
}

// PendingRequests returns each unhandled token. When a workflow records a
// receipt, it must use the value it handled, even after a later spec edit.
func PendingRequests(cluster *openbaov1alpha1.OpenBaoCluster) openbaov1alpha1.UpgradeRequestConfig {
	pending := Requests(cluster)
	if cluster == nil || cluster.Status.UpgradeRequests == nil {
		return pending
	}
	handled := receipts(cluster.Status.UpgradeRequests)
	if pending.Retry == handled.Retry {
		pending.Retry = ""
	}
	if pending.Promote == handled.Promote {
		pending.Promote = ""
	}
	if pending.Rollback == handled.Rollback {
		pending.Rollback = ""
	}
	return pending
}

func receipts(status *openbaov1alpha1.UpgradeRequestStatus) RequestAcknowledgements {
	if status == nil {
		return RequestAcknowledgements{}
	}
	return RequestAcknowledgements{
		Retry:    strings.TrimSpace(status.LastHandledRetry),
		Promote:  strings.TrimSpace(status.LastHandledPromote),
		Rollback: strings.TrimSpace(status.LastHandledRollback),
	}
}

func MarkRetryRequestHandled(status *openbaov1alpha1.OpenBaoClusterStatus, value string) {
	if status == nil {
		return
	}
	ensureUpgradeRequestStatus(status).LastHandledRetry = strings.TrimSpace(value)
}

func MarkPromoteRequestHandled(status *openbaov1alpha1.OpenBaoClusterStatus, value string) {
	if status == nil {
		return
	}
	ensureUpgradeRequestStatus(status).LastHandledPromote = strings.TrimSpace(value)
}

func MarkRollbackRequestHandled(status *openbaov1alpha1.OpenBaoClusterStatus, value string) {
	if status == nil {
		return
	}
	ensureUpgradeRequestStatus(status).LastHandledRollback = strings.TrimSpace(value)
}

func ensureUpgradeRequestStatus(status *openbaov1alpha1.OpenBaoClusterStatus) *openbaov1alpha1.UpgradeRequestStatus {
	if status.UpgradeRequests == nil {
		status.UpgradeRequests = &openbaov1alpha1.UpgradeRequestStatus{}
	}
	return status.UpgradeRequests
}
