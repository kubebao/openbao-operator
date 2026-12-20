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
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/statusops"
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
	cluster.Status.CurrentVersion = "2.4.3"
	require.NoError(t, appopenbaocluster.PatchStatusOwnedFields(ctx, operator, operator, cluster))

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
	require.Equal(t, "2.4.3", cluster.Status.CurrentVersion)

	statusops.ReconcileCurrentVersion(logger, cluster, &statusops.StatusState{RollingUpgradeInProgress: true}, "")
	require.NoError(t, appopenbaocluster.PatchStatusOwnedFields(ctx, operator, operator, cluster))
	require.NoError(t, operator.Get(ctx, key, cluster))
	require.Equal(t, expected, cluster.Status.Upgrade)
	require.Equal(t, cluster.Spec.Version, cluster.Status.CurrentVersion)

	_, err = manager.Reconcile(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, operator.Get(ctx, key, cluster))
	require.Nil(t, cluster.Status.Upgrade)
	require.Equal(t, cluster.Spec.Version, cluster.Status.CurrentVersion)

	// There is no StatefulSet in this test. A new execution would fail to start.
	_, err = manager.Reconcile(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, operator.Get(ctx, key, cluster))
	require.Nil(t, cluster.Status.Upgrade)
}
