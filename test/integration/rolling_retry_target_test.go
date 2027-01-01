//go:build integration

package integration

import (
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/rolling"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

func TestRetryBindsTheObservedPublication(t *testing.T) {
	for _, tc := range []string{"mixed", "recreated", "tampered", "paused", "legacy"} {
		t.Run(tc, func(t *testing.T) {
			f := newVoterScaleDownFixture(t, 3)
			c := f.cluster
			c.Spec.Version = scaleDownTargetVersion
			c.Spec.Image = "openbao/openbao:" + c.Spec.Version
			require.NoError(t, k8sClient.Update(ctx, c))
			set := f.reconcile(t)
			simulateVoterRollout(t, f.operator, f.original, set, 2, c.Spec.Version)
			c.Spec.Replicas = 1
			c.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{Requests: &openbaov1alpha1.UpgradeRequestConfig{Retry: "retry-now"}}
			require.NoError(t, k8sClient.Update(ctx, c))
			updateClusterStatus(t, c, func(s *openbaov1alpha1.OpenBaoClusterStatus) {
				s.Upgrade.Failure = &openbaov1alpha1.ControllerErrorStatus{Reason: upgrade.ReasonPodNotReady}
				if tc == "recreated" {
					s.Upgrade.Inputs.VoterUID = "previous"
				}
				if tc == "legacy" {
					s.Upgrade.Inputs = nil
				}
			})
			key := client.ObjectKeyFromObject(c)
			require.NoError(t, k8sClient.Get(ctx, key, c))
			var next portworkload.UpgradeCandidate
			_, err := app.NewInfraReconciler(f.deps).WithCandidate(&next).Reconcile(ctx, logr.Discard(), c)
			if tc == "recreated" {
				require.ErrorContains(t, err, "authorized voter pool")
				require.Nil(t, next.PublishVoters)
				return
			}
			require.NoError(t, err)
			if tc == "tampered" {
				set.Spec.Template.Spec.Containers[0].Image = "openbao/openbao:wrong"
				require.NoError(t, f.operator.Update(ctx, set))
			}
			if tc == "paused" {
				paused := c.DeepCopy()
				paused.Spec.Paused = true
				require.NoError(t, k8sClient.Update(ctx, paused))
			}
			rollout := workload.NewManager(f.operator, k8sScheme, "").WithRaftMembershipReader(f.raft)
			manager := rolling.NewManager(f.operator, k8sScheme, nil, nil).WithAdminOpsStatusMutator(adminopsstatus.NewMutator(f.operator, f.operator)).WithRolloutManager(rollout).WithCandidate(&next)
			_, err = manager.Reconcile(ctx, logr.Discard(), c)
			require.NoError(t, k8sClient.Get(ctx, key, c))
			require.NoError(t, k8sClient.Get(ctx, key, set))
			require.EqualValues(t, 3, *set.Spec.Replicas)
			require.Empty(t, f.raft.steps)
			if tc != "mixed" {
				require.Error(t, err)
				require.NotNil(t, c.Status.Upgrade.Failure)
				require.NotEmpty(t, upgrade.PendingRetry(c))
				return
			}
			require.NoError(t, err)
			require.Nil(t, c.Status.Upgrade.Failure)
			require.Empty(t, upgrade.PendingRetry(c))
			require.EqualValues(t, 3, c.Status.Upgrade.Inputs.Replicas)
			require.NotEqual(t, "fixture", c.Status.Upgrade.ExecutionID)
			id := c.Status.Upgrade.ExecutionID
			_, err = manager.Reconcile(ctx, logr.Discard(), c)
			require.NoError(t, err)
			require.NoError(t, k8sClient.Get(ctx, key, c))
			require.Equal(t, id, c.Status.Upgrade.ExecutionID)
			require.NoError(t, k8sClient.Get(ctx, key, set))
			require.Empty(t, set.Annotations[constants.AnnotationVoterReplacement], "a single Raft sample cannot authorize replacement")
		})
	}
}
