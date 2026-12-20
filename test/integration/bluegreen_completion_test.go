//go:build integration

package integration

import (
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/statusops"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func TestBlueGreenCompletionHandoffAfterManagerRestart(t *testing.T) {
	cluster := newMinimalClusterObj(newTestNamespace(t), "promoted")
	cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{
		Strategy: openbaov1alpha1.UpdateStrategyBlueGreen, Image: "openbao-upgrade:dev", JWTAuthRole: "upgrade",
	}
	cluster.Spec.Backup = &openbaov1alpha1.BackupSchedule{
		Schedule: "0 0 1 1 *", Image: "backup:dev", JWTAuthRole: "backup",
		Target: openbaov1alpha1.BackupTarget{Endpoint: "https://storage.example", Bucket: "snapshots"},
		RestoreTest: &openbaov1alpha1.RestoreTest{
			EverySuccessfulBackups: 1, Namespace: cluster.Namespace, ServiceAccountName: "reader",
			ClusterTemplate: *newFreshRestoreRequest(cluster.Namespace, "template").Spec.ClusterTemplate,
		},
	}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	operator := newControllerClient(t)
	logger := logr.Discard()
	key := client.ObjectKeyFromObject(cluster)
	read := func() *openbaov1alpha1.OpenBaoCluster {
		t.Helper()
		current := &openbaov1alpha1.OpenBaoCluster{}
		require.NoError(t, operator.Get(ctx, key, current))
		return current
	}
	// Rebuild the application on every pass and control when Status runs.
	reconcile := func() time.Duration {
		t.Helper()
		current := read()
		manager := app.NewAdminOpsApplication(app.AdminOpsDependencies{
			Client: operator, APIReader: operator, Scheme: k8sScheme,
		})
		result, err := manager.Reconcile(ctx, logger, current.DeepCopy(), current, nil)
		require.NoError(t, err)
		return result.RequeueAfter
	}

	original := cluster.DeepCopy()
	cluster.Status.Initialized = true
	require.NoError(t, app.PatchWorkloadOwnedFields(ctx, operator, operator, logger, original, cluster, "fixture"))
	cluster.Status.CurrentVersion = testPreviousOpenBaoVersion
	require.NoError(t, app.PatchStatusOwnedFields(ctx, operator, operator, cluster))
	target := cluster.Spec.Version
	revision := upgrade.OpenBaoClusterRevision(target, cluster.Spec.Image, cluster.Spec.Replicas)
	// Cleanup promoted Green. The read pool is no longer requested, so the
	// next pass can finish restoring readers and release the upgrade lock.
	mutate := adminopsstatus.NewMutator(operator, operator)
	require.NoError(t, mutate(ctx, cluster, func(c *openbaov1alpha1.OpenBaoCluster) error {
		c.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
		// A restore test is due, but no compatible snapshot is available.
		// Backup writes the waiting condition on every pass.
		c.Status.Backup = &openbaov1alpha1.BackupStatus{SuccessfulBackups: 1}
		c.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
			Phase: openbaov1alpha1.PhaseRestoringReadReplicas, OperationID: "promoted-attempt",
			BlueRevision: revision, BlueImage: c.Spec.Image, BlueReplicas: c.Spec.Replicas,
			GreenVersion: target, GreenImage: c.Spec.Image, GreenReplicas: c.Spec.Replicas,
		}
		return nil
	}, adminops.RespectOwnership))
	require.Positive(t, reconcile())

	// Simulate missed delivery to Status, followed by a change that makes
	// the requested revision differ from the one that actually completed.
	for pass := range 2 {
		require.Positive(t, reconcile())
		current := read()
		require.Equal(t, testPreviousOpenBaoVersion, current.Status.CurrentVersion)
		require.Nil(t, current.Status.OperationLock)
		bg := current.Status.BlueGreen
		require.Equal(t, openbaov1alpha1.PhaseIdle, bg.Phase)
		require.Equal(t, revision, bg.BlueRevision)
		require.Empty(t, bg.GreenRevision)
		require.Empty(t, bg.OperationID)
		require.Equal(t, target, bg.GreenVersion)
		if pass == 0 {
			current.Spec.Image = "mirror.example/openbao:" + target
			require.NoError(t, k8sClient.Update(ctx, current))
		}
	}

	current := read()
	statusops.ReconcileCurrentVersion(logger, current, &statusops.StatusState{}, "")
	require.NoError(t, app.PatchStatusOwnedFields(ctx, operator, operator, current))
	require.Equal(t, target, read().Status.CurrentVersion)
	require.Positive(t, reconcile())
	current = read()
	require.Empty(t, current.Status.BlueGreen.GreenVersion)
	require.Equal(t, revision, current.Status.BlueGreen.BlueRevision)
	require.Nil(t, current.Status.OperationLock)
	require.Nil(t, current.Status.Backup.RestoreTest)

	// Backup can now refresh AdminOps status without restoring GreenVersion.
	require.Positive(t, reconcile())
	current = read()
	require.NotNil(t, current.Status.Backup.RestoreTest)
	require.Len(t, current.Status.Backup.RestoreTest.Conditions, 1)
	require.Equal(t, "NoCompatibleSnapshot", current.Status.Backup.RestoreTest.Conditions[0].Reason)
	require.Empty(t, current.Status.BlueGreen.GreenVersion)
}

func TestBlueGreenCompletionRejectsSupersededAttempt(t *testing.T) {
	cluster := createMinimalCluster(t, newTestNamespace(t), "superseded")
	operator := newControllerClient(t)
	mutate := adminopsstatus.NewMutator(operator, operator)
	require.NoError(t, mutate(ctx, cluster, func(current *openbaov1alpha1.OpenBaoCluster) error {
		current.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
		current.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
			Phase: openbaov1alpha1.PhaseCleanup, OperationID: "earlier", BlueRevision: "blue", GreenRevision: "green",
			GreenVersion: current.Spec.Version,
		}
		return nil
	}, adminops.RespectOwnership))
	original := cluster.DeepCopy()
	completed := original.DeepCopy()
	completed.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
		Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "green", GreenVersion: cluster.Spec.Version,
	}

	require.NoError(t, mutate(ctx, cluster, func(current *openbaov1alpha1.OpenBaoCluster) error {
		current.Status.BlueGreen.OperationID = "later"
		return nil
	}, adminops.RespectOwnership))
	patch := func(desired *openbaov1alpha1.OpenBaoCluster) error {
		return app.PatchAdminOpsOwnedFieldsWithReader(ctx, operator, operator, logr.Discard(),
			original, desired, upgrade.RequestAcknowledgements{}, "adminops-requeue")
	}
	require.Error(t, patch(completed))
	// An unrelated write from the same observation must preserve the newer attempt.
	unrelated := original.DeepCopy()
	unrelated.Status.AdminOps = &openbaov1alpha1.AdminOpsControllerStatus{}
	require.NoError(t, patch(unrelated))
	current := &openbaov1alpha1.OpenBaoCluster{}
	require.NoError(t, operator.Get(ctx, client.ObjectKeyFromObject(cluster), current))
	require.Equal(t, "later", current.Status.BlueGreen.OperationID)
	require.Equal(t, openbaov1alpha1.PhaseCleanup, current.Status.BlueGreen.Phase)
}

func TestBlueGreenSpellingStatusConflict(t *testing.T) {
	for _, change := range []string{"image", "version", "unrelated annotation"} {
		t.Run(change, func(t *testing.T) {
			cluster := newMinimalClusterObj(newTestNamespace(t), "spelling")
			previous := cluster.Spec.Version
			target := "v" + previous
			cluster.Spec.Version = target
			cluster.Spec.Upgrade = &openbaov1alpha1.UpgradeConfig{
				Strategy: openbaov1alpha1.UpdateStrategyBlueGreen, Image: "openbao-upgrade:dev", JWTAuthRole: "upgrade",
			}
			require.NoError(t, k8sClient.Create(ctx, cluster))
			operator := newControllerClient(t)
			read := func() *openbaov1alpha1.OpenBaoCluster {
				t.Helper()
				current := &openbaov1alpha1.OpenBaoCluster{}
				require.NoError(t, operator.Get(ctx, client.ObjectKeyFromObject(cluster), current))
				return current
			}

			original := cluster.DeepCopy()
			cluster.Status.Initialized = true
			require.NoError(t, app.PatchWorkloadOwnedFields(
				ctx, operator, operator, logr.Discard(), original, cluster, "fixture"))
			cluster.Status.CurrentVersion = previous
			require.NoError(t, app.PatchStatusOwnedFields(ctx, operator, operator, cluster))
			mutate := adminopsstatus.NewMutator(operator, operator)
			require.NoError(t, mutate(ctx, cluster, func(c *openbaov1alpha1.OpenBaoCluster) error {
				c.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyBlueGreen
				c.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
					Phase: openbaov1alpha1.PhaseIdle, BlueRevision: "promoted", BlueControllerRevision: "running",
					GreenVersion: target, GreenImage: c.Spec.Image,
				}
				return nil
			}, adminops.RespectOwnership))

			// Status selected the verified spelling. Change the object
			// after that decision but before the API server applies it.
			observation := read()
			statusops.ReconcileCurrentVersion(logr.Discard(), observation, &statusops.StatusState{}, previous)
			require.Equal(t, target, observation.Status.CurrentVersion)
			current := read()
			switch change {
			case "image":
				current.Spec.Image = "mirror.example/openbao:" + previous
			case "version":
				current.Spec.Version = "2.5.0"
			default:
				if current.Annotations == nil {
					current.Annotations = make(map[string]string)
				}
				current.Annotations["example.org/test"] = "unrelated"
			}
			require.NoError(t, k8sClient.Update(ctx, current))
			err := app.PatchStatusOwnedFields(ctx, operator, operator, observation)
			live := read()
			if change == "unrelated annotation" {
				require.NoError(t, err)
				require.Equal(t, target, live.Status.CurrentVersion)
				require.Equal(t, "unrelated", live.Annotations["example.org/test"])
				return
			}
			require.Equal(t, previous, live.Status.CurrentVersion)
			require.ErrorContains(t, err, "generation changed")
			statusops.ReconcileCurrentVersion(logr.Discard(), live, &statusops.StatusState{}, previous)
			require.Equal(t, previous, live.Status.CurrentVersion)
		})
	}
}
