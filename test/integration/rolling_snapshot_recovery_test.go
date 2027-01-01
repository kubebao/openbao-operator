//go:build integration

package integration

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/backup"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

// Inspect the persisted Job conditions without using the operator's classifier.
// A failed Pod or a failure target alone does not establish a terminal result.
func requireSnapshotOutcome(t *testing.T, job *batchv1.Job, want ...batchv1.JobConditionType) {
	t.Helper()
	var got []batchv1.JobConditionType
	for _, c := range job.Status.Conditions {
		if c.Status == corev1.ConditionTrue && (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) {
			got = append(got, c.Type)
		}
	}
	require.Equal(t, want, got, "terminal conditions on Job %s", job.Name)
}

// Fresh starts check OpenBao health before selecting a Job. Seed the retained
// Job and exercise cleanup across real spec edits without starting a workload.
func TestRollingSnapshotWithdrawalConflict(t *testing.T) {
	cluster := newRollingSnapshotCluster(t)
	controller := newControllerClient(t)
	job, err := backup.BuildJob(cluster, backup.JobOptions{
		JobType: backup.JobTypePreUpgrade, FilenamePrefix: constants.BackupTypePreUpgrade,
		JobName: fmt.Sprintf("pre-upgrade-backup-%s-gen%d", cluster.Name, cluster.Generation),
	})
	require.NoError(t, err)
	job.Spec.TTLSecondsAfterFinished = nil
	require.NoError(t, opslifecycle.PrepareManagedJobOwner(job, cluster, k8sScheme))
	require.NoError(t, controller.Create(ctx, job))
	require.NotEmpty(t, job.UID)
	setRestoreJobTerminalStatus(job, 0, 1)
	require.NoError(t, k8sClient.Status().Update(ctx, job))
	requireSnapshotOutcome(t, job, batchv1.JobFailed)
	requireRollingUpgradeLock(t, controller, cluster)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))

	original := cluster.DeepCopy()
	cluster.Spec.Version = cluster.Status.CurrentVersion
	cluster.Spec.Image = "openbao/openbao:" + cluster.Spec.Version
	require.NoError(t, k8sClient.Update(ctx, cluster))
	require.Equal(t, original.Generation+1, cluster.Generation)
	require.NotNil(t, cluster.Status.OperationLock)
	require.Nil(t, cluster.Status.Upgrade)

	// A concurrent write between the cleanup list and patch must invalidate
	// that patch without blocking release of the withdrawn upgrade's lock.
	conflicted := false
	racing := interceptor.NewClient(controller, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch,
			opts ...client.PatchOption,
		) error {
			if _, ok := obj.(*batchv1.Job); !ok || obj.GetUID() != job.UID || conflicted {
				return c.Patch(ctx, obj, patch, opts...)
			}
			require.Equal(t, job.ResourceVersion, obj.GetResourceVersion())
			current := job.DeepCopy()
			current.Annotations["example.com/retained"] = testTrueString
			require.NoError(t, controller.Update(ctx, current))
			require.NotEqual(t, job.ResourceVersion, current.ResourceVersion)
			err := c.Patch(ctx, obj, patch, opts...)
			require.True(t, apierrors.IsConflict(err), "stale cleanup patch returned %v", err)
			conflicted = true
			return err
		},
	})
	result, err := rollingSnapshotOperation(racing)(ctx, discardLogger(), cluster)
	require.NoError(t, err)
	require.True(t, conflicted)
	require.Positive(t, result.RequeueAfter)
	key := client.ObjectKeyFromObject(cluster)
	require.NoError(t, k8sClient.Get(ctx, key, cluster))
	require.Nil(t, cluster.Status.OperationLock)
	require.Equal(t, original.Generation+1, cluster.Generation)
	retained := &batchv1.Job{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(job), retained))
	require.Equal(t, job.UID, retained.UID)
	require.Nil(t, retained.Spec.TTLSecondsAfterFinished)

	cluster.Spec.Version, cluster.Spec.Image = original.Spec.Version, original.Spec.Image
	require.NoError(t, k8sClient.Update(ctx, cluster))
	require.Equal(t, original.Generation+2, cluster.Generation)
	require.Equal(t, original.UID, cluster.UID)
	require.Equal(t, original.Spec.Version, cluster.Spec.Version)
	requireSnapshotRetryUnconsumed(t, cluster, "")
	// Resubmission changes the generation. Without a workload assessment the
	// manager must wait before starting a new snapshot, but can finish cleanup.
	unassessed := interceptor.NewClient(controller, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*batchv1.Job); ok {
				t.Fatalf("submitted Job %s without a workload assessment", obj.GetName())
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	result, err = rollingSnapshotOperation(unassessed)(ctx, discardLogger(), cluster)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.NoError(t, k8sClient.Get(ctx, key, cluster))
	requireSnapshotRetryUnconsumed(t, cluster, "")
	require.Nil(t, cluster.Status.OperationLock)
	require.Nil(t, cluster.Status.Upgrade)
	require.Equal(t, original.Status.CurrentVersion, cluster.Status.CurrentVersion)
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(job), retained))
	require.Equal(t, job.UID, retained.UID)
	requireSnapshotOutcome(t, retained, batchv1.JobFailed)
	require.Equal(t, testTrueString, retained.Annotations["example.com/retained"])
	require.NotNil(t, retained.Spec.TTLSecondsAfterFinished)
}

// A Job receipt never acknowledges the retry on its own. Check both persisted
// fields so a lost request cannot look like an acknowledged one.
func requireSnapshotRetryUnconsumed(t *testing.T, c *api.OpenBaoCluster, want string) {
	t.Helper()
	require.NotNil(t, c.Spec.Upgrade)
	require.Equal(t, want, ptr.Deref(c.Spec.Upgrade.Requests, api.UpgradeRequestConfig{}).Retry)
	require.Empty(t, ptr.Deref(c.Status.UpgradeRequests, api.UpgradeRequestStatus{}).LastHandledRetry)
}

func newRollingSnapshotCluster(t *testing.T) *api.OpenBaoCluster {
	t.Helper()
	cluster := newMinimalClusterObj(newTestNamespace(t), "rolling-snapshot")
	cluster.Spec.Upgrade = &api.UpgradeConfig{
		PreUpgradeSnapshot: true,
	}
	cluster.Spec.Backup = &api.BackupSchedule{
		Schedule: "0 0 * * *", JWTAuthRole: "backup", Image: "openbao-backup:dev",
		Target: api.BackupTarget{Endpoint: "https://minio.example", Bucket: testBackupBucket},
	}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	require.NotEmpty(t, cluster.UID)
	require.Positive(t, cluster.Generation)
	version := cluster.ResourceVersion
	generation := cluster.Generation
	cluster.Status.Initialized, cluster.Status.CurrentVersion = true, testPreviousOpenBaoVersion
	require.NoError(t, k8sClient.Status().Update(ctx, cluster))
	require.Equal(t, generation, cluster.Generation)
	require.NotEqual(t, version, cluster.ResourceVersion)
	return cluster
}

// A fresh runner exercises both the workflow and deferred Job cleanup.
// This fixture supplies no candidate from a workload assessment.
func rollingSnapshotOperation(c client.Client) app.Operation {
	return app.NewOperationFactory(app.RuntimeApplicationsConfig{Kubernetes: app.RuntimeKubernetesConfig{
		Client: c, APIReader: k8sClient, Scheme: k8sScheme,
	}})(nil).Upgrade
}
