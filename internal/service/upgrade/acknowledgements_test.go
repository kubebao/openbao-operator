package upgrade

import (
	"testing"

	"github.com/stretchr/testify/require"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestRequestAcknowledgementsApplyTo(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name             string
		acknowledgements RequestAcknowledgements
		want             openbaov1alpha1.UpgradeRequestStatus
	}{
		{
			name: "empty",
			want: openbaov1alpha1.UpgradeRequestStatus{LastHandledRetry: "retry", LastHandledPromote: "promote", LastHandledRollback: "rollback"},
		},
		{
			name:             "blank",
			acknowledgements: RequestAcknowledgements{Retry: " \t", Promote: "\n", Rollback: " "},
			want:             openbaov1alpha1.UpgradeRequestStatus{LastHandledRetry: "retry", LastHandledPromote: "promote", LastHandledRollback: "rollback"},
		},
		{
			name:             "retry",
			acknowledgements: RequestAcknowledgements{Retry: " next "},
			want:             openbaov1alpha1.UpgradeRequestStatus{LastHandledRetry: "next", LastHandledPromote: "promote", LastHandledRollback: "rollback"},
		},
		{
			name:             "promote",
			acknowledgements: RequestAcknowledgements{Promote: " next "},
			want:             openbaov1alpha1.UpgradeRequestStatus{LastHandledRetry: "retry", LastHandledPromote: "next", LastHandledRollback: "rollback"},
		},
		{
			name:             "rollback",
			acknowledgements: RequestAcknowledgements{Rollback: " next "},
			want:             openbaov1alpha1.UpgradeRequestStatus{LastHandledRetry: "retry", LastHandledPromote: "promote", LastHandledRollback: "next"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			live := &openbaov1alpha1.OpenBaoCluster{}
			live.Status.UpgradeRequests = &openbaov1alpha1.UpgradeRequestStatus{
				LastHandledRetry: "retry", LastHandledPromote: "promote", LastHandledRollback: "rollback",
			}
			observed := live.DeepCopy()
			require.NoError(t, tt.acknowledgements.ApplyTo(observed.Status.UpgradeRequests, &live.Status))
			require.Equal(t, &tt.want, live.Status.UpgradeRequests)
			require.NoError(t, tt.acknowledgements.ApplyTo(observed.Status.UpgradeRequests, &live.Status))
			require.Equal(t, &tt.want, live.Status.UpgradeRequests)
		})
	}
}

func TestRequestAcknowledgementsRejectSupersededReceipts(t *testing.T) {
	t.Parallel()
	observed := &openbaov1alpha1.OpenBaoCluster{}
	observed.Status.UpgradeRequests = &openbaov1alpha1.UpgradeRequestStatus{LastHandledRollback: "previous"}
	handled := RequestAcknowledgements{Retry: "retry", Promote: "promote", Rollback: "rollback"}
	for _, tt := range []struct {
		name string
		live *openbaov1alpha1.UpgradeRequestStatus
	}{
		{"retry", &openbaov1alpha1.UpgradeRequestStatus{LastHandledRetry: "later", LastHandledRollback: "previous"}},
		{"promote", &openbaov1alpha1.UpgradeRequestStatus{LastHandledPromote: "later", LastHandledRollback: "previous"}},
		{"rollback", &openbaov1alpha1.UpgradeRequestStatus{LastHandledRollback: "later"}},
		{"removed", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			live := observed.DeepCopy()
			live.Status.UpgradeRequests = tt.live.DeepCopy()
			require.ErrorContains(t, handled.ApplyTo(observed.Status.UpgradeRequests, &live.Status), "acknowledgement")
			require.Equal(t, tt.live, live.Status.UpgradeRequests, "a conflict must leave all receipts unchanged")
		})
	}
}

func TestRequestAcknowledgementsMerge(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		first RequestAcknowledgements
		next  RequestAcknowledgements
		want  RequestAcknowledgements
	}{
		{name: "no requests"},
		{
			name:  "different managers",
			first: RequestAcknowledgements{Rollback: "rollback"},
			next:  RequestAcknowledgements{Retry: " retry ", Promote: "promote"},
			want:  RequestAcknowledgements{Retry: "retry", Promote: "promote", Rollback: "rollback"},
		},
		{
			name:  "blank does not clear",
			first: RequestAcknowledgements{Retry: "retry", Promote: "promote", Rollback: "rollback"},
			next:  RequestAcknowledgements{Retry: " ", Promote: "\t", Rollback: "\n"},
			want:  RequestAcknowledgements{Retry: "retry", Promote: "promote", Rollback: "rollback"},
		},
		{
			name:  "later handled token",
			first: RequestAcknowledgements{Retry: "earlier"},
			next:  RequestAcknowledgements{Retry: "later"},
			want:  RequestAcknowledgements{Retry: "later"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := tt.first
			got.Merge(tt.next)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestRequestAcknowledgementsEmptyLeavesNilStatus(t *testing.T) {
	t.Parallel()
	for _, acknowledgements := range []RequestAcknowledgements{{}, {Retry: " ", Promote: "\t", Rollback: "\n"}} {
		live := &openbaov1alpha1.OpenBaoCluster{}
		require.True(t, acknowledgements.IsEmpty())
		require.NoError(t, acknowledgements.ApplyTo(nil, &live.Status))
		require.Nil(t, live.Status.UpgradeRequests)
	}
	for _, acknowledgements := range []RequestAcknowledgements{{Retry: "retry"}, {Promote: "promote"}, {Rollback: "rollback"}} {
		live := &openbaov1alpha1.OpenBaoCluster{}
		require.False(t, acknowledgements.IsEmpty())
		require.NoError(t, acknowledgements.ApplyTo(nil, &live.Status))
		require.NotNil(t, live.Status.UpgradeRequests)
	}
}
