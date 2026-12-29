//go:build integration

package integration

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	appopenbaocluster "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/statusapply"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/rolling"
)

func TestRollingCompletionHandoffAfterManagerRestart(t *testing.T) {
	namespace := newTestNamespace(t)
	cluster := createMinimalCluster(t, namespace, "bao")
	key := client.ObjectKeyFromObject(cluster)
	operator := newControllerClient(t)
	logger := logr.Discard()

	original := cluster.DeepCopy()
	cluster.Status.Initialized = true
	require.NoError(t, k8sClient.Status().Patch(ctx, cluster, client.MergeFrom(original)))
	seedLegacyVersion(t, operator, cluster, "2.4.3")
	original = cluster.DeepCopy()
	require.NoError(t, appopenbaocluster.PatchStatusOwnedFields(ctx, operator, operator, cluster))
	require.NoError(t, operator.Get(ctx, key, cluster))
	require.Equal(t, "2.4.3", cluster.Status.CurrentVersion, "an observer update must not prune a legacy baseline")

	mutateStatus := adminopsstatus.NewMutator(operator, operator)
	completedAt := metav1.Now()
	require.NoError(t, mutateStatus(ctx, cluster, func(current *openbaov1alpha1.OpenBaoCluster) error {
		current.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
			ExecutionID:   "completed-attempt",
			FromVersion:   "2.4.3",
			TargetVersion: cluster.Spec.Version,
			CompletedAt:   &completedAt,
		}
		return nil
	}, adminops.RespectOwnership))
	expected := cluster.Status.Upgrade.DeepCopy()
	require.NotNil(t, expected.CompletedAt)

	manager := rolling.NewManager(operator, k8sScheme, nil, portopenbao.ClientConfig{}, nil, "").
		WithAdminOpsStatusMutator(mutateStatus)
	require.NoError(t, operator.Get(ctx, key, cluster))
	result, err := manager.Reconcile(ctx, logger, cluster)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.NoError(t, operator.Get(ctx, key, cluster))
	require.Equal(t, expected, cluster.Status.Upgrade)
	require.Equal(t, cluster.Spec.Version, cluster.Status.CurrentVersion, "completion after restart does not require the health controller")
	require.NotNil(t, cluster.Status.Operations)
	require.NotNil(t, cluster.Status.Operations.Upgrade)
	report := cluster.Status.Operations.Upgrade.DeepCopy()
	require.Nil(t, report.Active)
	require.NotNil(t, report.Last)
	require.Equal(t, openbaov1alpha1.UpgradeSucceeded, report.Last.Outcome)
	require.Equal(t, expected.ExecutionID, report.Last.ExecutionID)
	require.Equal(t, expected.CompletedAt, report.Last.FinishedAt)
	// A Health write racing the transition must never restore the old version.
	require.NoError(t, appopenbaocluster.PatchStatusOwnedFields(ctx, operator, operator, original))
	require.NoError(t, operator.Get(ctx, key, cluster))
	require.Equal(t, expected, cluster.Status.Upgrade)
	require.Equal(t, cluster.Spec.Version, cluster.Status.CurrentVersion)

	_, err = manager.Reconcile(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, operator.Get(ctx, key, cluster))
	require.Nil(t, cluster.Status.Upgrade)
	require.Equal(t, cluster.Spec.Version, cluster.Status.CurrentVersion)

	require.Equal(t, report, cluster.Status.Operations.Upgrade, "retiring a checkpoint must preserve its result")
	// There is no StatefulSet in this test. A new execution would fail to start.
	_, err = manager.Reconcile(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, operator.Get(ctx, key, cluster))
	require.Nil(t, cluster.Status.Upgrade)
}

// Older releases applied currentVersion as part of the health field set.
func seedLegacyVersion(t *testing.T, operator client.Client, cluster *openbaov1alpha1.OpenBaoCluster, version string) {
	t.Helper()
	payload, err := statusapply.ToApplyConfiguration(&openbaov1alpha1.OpenBaoCluster{
		TypeMeta:   metav1.TypeMeta{APIVersion: openbaov1alpha1.GroupVersion.String(), Kind: "OpenBaoCluster"},
		ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: cluster.Namespace},
		Status:     openbaov1alpha1.OpenBaoClusterStatus{CurrentVersion: version},
	}, operator)
	require.NoError(t, err)
	require.NoError(t, operator.Status().Apply(ctx, payload, client.FieldOwner(constants.FieldOwnerStatus)))
	require.NoError(t, operator.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
}
