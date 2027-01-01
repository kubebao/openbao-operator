package rolling

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func TestRetryRequestPending_TableDriven(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cluster *openbaov1alpha1.OpenBaoCluster
		want    bool
	}{
		{
			name:    "nil cluster",
			cluster: nil,
			want:    false,
		},
		{
			name: "missing upgrade request config",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{},
			},
			want: false,
		},
		{
			name: "empty request value",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Upgrade: &openbaov1alpha1.UpgradeConfig{
						Requests: &openbaov1alpha1.UpgradeRequestConfig{
							Retry: "",
						},
					},
				},
			},
			want: false,
		},
		{
			name: "whitespace request value",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Upgrade: &openbaov1alpha1.UpgradeConfig{
						Requests: &openbaov1alpha1.UpgradeRequestConfig{
							Retry: "   ",
						},
					},
				},
			},
			want: false,
		},
		{
			name: "already handled request value",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Upgrade: &openbaov1alpha1.UpgradeConfig{
						Requests: &openbaov1alpha1.UpgradeRequestConfig{
							Retry: "retry-1",
						},
					},
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					UpgradeRequests: &openbaov1alpha1.UpgradeRequestStatus{
						LastHandledRetry: "retry-1",
					},
				},
			},
			want: false,
		},
		{
			name: "new request value",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Upgrade: &openbaov1alpha1.UpgradeConfig{
						Requests: &openbaov1alpha1.UpgradeRequestConfig{
							Retry: "retry-2",
						},
					},
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					UpgradeRequests: &openbaov1alpha1.UpgradeRequestStatus{
						LastHandledRetry: "retry-1",
					},
				},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := upgrade.PendingRetry(tt.cluster) != ""; got != tt.want {
				t.Fatalf("pending retry=%v, want %v", got, tt.want)
			}
		})
	}
}

func TestClearUpgradeFailureForRetry_TableDriven(t *testing.T) {
	t.Parallel()

	now := metav1.NewTime(time.Now())
	startedAt := metav1.NewTime(time.Now().Add(-10 * time.Minute))

	tests := []struct {
		name    string
		cluster *openbaov1alpha1.OpenBaoCluster
		assert  func(t *testing.T, cluster *openbaov1alpha1.OpenBaoCluster)
	}{
		{
			name:    "nil cluster is no-op",
			cluster: nil,
			assert: func(t *testing.T, cluster *openbaov1alpha1.OpenBaoCluster) {
				t.Helper()
				if cluster != nil {
					t.Fatalf("cluster=%v, want nil", cluster)
				}
			},
		},
		{
			name: "nil upgrade status is no-op",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Status: openbaov1alpha1.OpenBaoClusterStatus{Upgrade: nil},
			},
			assert: func(t *testing.T, cluster *openbaov1alpha1.OpenBaoCluster) {
				t.Helper()
				if cluster.Status.Upgrade != nil {
					t.Fatalf("Upgrade=%v, want nil", cluster.Status.Upgrade)
				}
			},
		},
		{
			name: "clears failure fields but keeps structural progress",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					Upgrade: &openbaov1alpha1.UpgradeProgress{
						TargetVersion:    "2.5.0",
						FromVersion:      "2.4.0",
						CurrentPartition: 2,
						CompletedPods:    []int32{2},
						StartedAt:        &startedAt,
						Failure: &openbaov1alpha1.ControllerErrorStatus{
							Reason:  upgrade.ReasonStepDownTimeout,
							Message: "leader step down timed out",
							At:      &now,
						},
						LastStepDownTime: &now,
					},
				},
			},
			assert: func(t *testing.T, cluster *openbaov1alpha1.OpenBaoCluster) {
				t.Helper()
				if cluster.Status.Upgrade == nil {
					t.Fatalf("Upgrade=nil, want non-nil")
				}
				if cluster.Status.Upgrade.LastStepDownTime != nil {
					t.Fatalf("LastStepDownTime=%v, want nil", cluster.Status.Upgrade.LastStepDownTime)
				}
				if cluster.Status.Upgrade.Failure != nil {
					t.Fatalf("Failure=%#v, want nil", cluster.Status.Upgrade.Failure)
				}
				if cluster.Status.Upgrade.StartedAt == nil {
					t.Fatalf("StartedAt=nil, want refreshed timestamp")
				}
				if !cluster.Status.Upgrade.StartedAt.After(startedAt.Time) {
					t.Fatalf("StartedAt=%v, want time after %v", cluster.Status.Upgrade.StartedAt, startedAt)
				}
				if cluster.Status.Upgrade.TargetVersion != testTargetVersion {
					t.Fatalf("TargetVersion=%q, want %q", cluster.Status.Upgrade.TargetVersion, testTargetVersion)
				}
				if cluster.Status.Upgrade.CurrentPartition != 2 {
					t.Fatalf("CurrentPartition=%d, want 2", cluster.Status.Upgrade.CurrentPartition)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			clearUpgradeFailureForRetry(tt.cluster)
			tt.assert(t, tt.cluster)
		})
	}
}

func TestRetryPatchClearsFailureAndRecordsReceiptTogether(t *testing.T) {
	t.Parallel()

	cluster := retryExecutionCluster()
	now := metav1.Now()
	cluster.Status.Upgrade.LastStepDownTime = &now
	cluster.Status.UpgradeRequests = &openbaov1alpha1.UpgradeRequestStatus{LastHandledPromote: "keep"}
	base := fake.NewClientBuilder().WithScheme(newSchemeWithRBAC()).
		WithStatusSubresource(cluster).WithObjects(withoutUpgradeStatus(cluster)).Build()
	seedUpgradeStatus(t, base, cluster)
	var patches []string
	c := interceptor.NewClient(base, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			require.Equal(t, "status", sub)
			require.Equal(t, types.MergePatchType, patch.Type())
			data, err := patch.Data(obj)
			require.NoError(t, err)
			patches = append(patches, string(data))
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	m := &Manager{adminOpsMutator: testAdminOpsMutator(c)}
	previousVersion := cluster.ResourceVersion
	require.NoError(t, m.commitProgress(t.Context(), cluster, func(live *openbaov1alpha1.OpenBaoCluster) error {
		return acceptRetry(cluster, live, "retry-2", "new-attempt", attemptInputs(cluster, 3))
	}))
	require.Len(t, patches, 1)
	require.Contains(t, patches[0], `"resourceVersion":"`+previousVersion+`"`)
	require.Contains(t, patches[0], `"failure":null`)
	require.Contains(t, patches[0], `"lastStepDownTime":null`)
	require.Contains(t, patches[0], `"executionID":"`+cluster.Status.Upgrade.ExecutionID+`"`)
	require.Contains(t, patches[0], `"lastHandledRetry":"retry-2"`)
	require.NotContains(t, patches[0], "lastHandledPromote")
}
