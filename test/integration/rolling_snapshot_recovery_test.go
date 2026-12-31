//go:build integration

package integration

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/service/backup"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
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
	cluster := newRollingSnapshotCluster(t, nil)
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

// An explicit retry checks the snapshot before resetting voters. This reaches
// the production receipt writer without OpenBao. Envtest supplies no Job
// controller, so the test writes terminal conditions through the status API.
// The receipt stores a Job name. The execution check covers this stale write.
// A later retry can reuse a snapshot for the same transition.
func TestRollingSnapshotReceiptConflict(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		failed      bool
		execution   string
		wantReceipt bool
	}{
		{name: "failed", failed: true, execution: "attempt-a"},
		{name: "superseded", execution: "attempt-b"},
		{name: "unchanged", execution: "attempt-a", wantReceipt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newRollingSnapshotCluster(t, &api.UpgradeRequestConfig{Retry: "retry-a"})
			controller := newControllerClient(t)
			sts, job := startRetrySnapshot(t, controller, cluster)
			wantState := batchv1.JobComplete
			if tc.failed {
				wantState = batchv1.JobFailed
				setRestoreJobTerminalStatus(job, 0, 1)
			} else {
				setRestoreJobTerminalStatus(job, 1, 0)
			}
			require.NoError(t, k8sClient.Status().Update(ctx, job))
			requireSnapshotOutcome(t, job, wantState)

			key := client.ObjectKeyFromObject(cluster)
			require.NoError(t, k8sClient.Get(ctx, key, cluster))
			require.NotNil(t, cluster.Status.Upgrade)
			require.Equal(t, "attempt-a", cluster.Status.Upgrade.ExecutionID)
			require.Empty(t, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
			requireSnapshotRetryUnconsumed(t, cluster, "retry-a")
			observed := cluster.DeepCopy()
			conflicted := false
			racing := interceptor.NewClient(controller, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, pod := obj.(*corev1.Pod); pod {
						t.Fatalf("attempted to delete %s before the retry target was published", obj.GetName())
					}
					return c.Delete(ctx, obj, opts...)
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch,
					opts ...client.SubResourcePatchOption,
				) error {
					write := func() error { return c.SubResource(sub).Patch(ctx, obj, patch, opts...) }
					// The manager can save preparation and Job observations first.
					// Race the receipt itself, regardless of earlier writes.
					next, ok := obj.(*api.OpenBaoCluster)
					const statusSubresource = "status"
					if conflicted || sub != statusSubresource || !ok || next.UID != cluster.UID || next.Status.Upgrade == nil ||
						next.Status.Upgrade.PreUpgradeSnapshotJobName != job.Name {
						return write()
					}
					updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
						require.NotEqual(t, api.ClusterPhaseRunning, s.Phase)
						s.Phase = api.ClusterPhaseRunning
						s.Upgrade.ExecutionID = tc.execution
					})
					err := write()
					require.True(t, apierrors.IsConflict(err), "stale receipt write returned %v", err)
					conflicted = true
					return err
				},
			})
			_, err := rollingSnapshotOperation(racing)(ctx, discardLogger(), observed)
			if tc.failed {
				reason, ok := operatorerrors.Reason(err)
				require.True(t, ok, "expected snapshot failure, got %v", err)
				require.Equal(t, upgrade.ReasonPreUpgradeBackupFailed, reason)
				require.False(t, conflicted)
			} else {
				require.True(t, conflicted)
				require.True(t, operatorerrors.IsTransient(err), "expected a retryable result, got %v", err)
			}
			require.NoError(t, k8sClient.Get(ctx, key, cluster))
			if conflicted {
				require.Equal(t, api.ClusterPhaseRunning, cluster.Status.Phase)
			}
			require.Equal(t, observed.UID, cluster.UID)
			require.Equal(t, observed.Generation, cluster.Generation)
			require.NotNil(t, cluster.Status.Upgrade)
			require.Equal(t, tc.execution, cluster.Status.Upgrade.ExecutionID)
			require.NotNil(t, cluster.Status.Upgrade.Failure)
			require.Equal(t, cluster.Spec.Replicas, cluster.Status.Upgrade.CurrentPartition)
			requireSnapshotRetryUnconsumed(t, cluster, "retry-a")
			retained := &batchv1.Job{}
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(job), retained))
			require.Equal(t, job.UID, retained.UID)
			current := &appsv1.StatefulSet{}
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(sts), current))
			require.Equal(t, sts.UID, current.UID)
			require.Equal(t, sts.Spec.Replicas, current.Spec.Replicas)
			// A retry may freeze automatic rollout with OnDelete once it
			// records the receipt. Otherwise the full partition must remain.
			if !tc.wantReceipt || current.Spec.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType {
				require.Equal(t, sts.Spec.UpdateStrategy, current.Spec.UpdateStrategy)
			}
			if tc.wantReceipt {
				// The unchanged attempt can record the receipt. The missing
				// publication still blocks voter disruption.
				require.Equal(t, job.Name, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
				require.NotNil(t, retained.Spec.TTLSecondsAfterFinished)
				return
			}
			require.Empty(t, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
			require.Nil(t, retained.Spec.TTLSecondsAfterFinished)
		})
	}
}

// A Job receipt never acknowledges the retry on its own. Check both persisted
// fields so a lost request cannot look like an acknowledged one.
func requireSnapshotRetryUnconsumed(t *testing.T, c *api.OpenBaoCluster, want string) {
	t.Helper()
	require.NotNil(t, c.Spec.Upgrade)
	require.Equal(t, want, ptr.Deref(c.Spec.Upgrade.Requests, api.UpgradeRequestConfig{}).Retry)
	require.Empty(t, ptr.Deref(c.Status.UpgradeRequests, api.UpgradeRequestStatus{}).LastHandledRetry)
}

func startRetrySnapshot(
	t *testing.T, controller client.Client, cluster *api.OpenBaoCluster,
) (*appsv1.StatefulSet, *batchv1.Job) {
	t.Helper()
	sts := newScaleAdmissionStatefulSet(cluster.Namespace, cluster.Name, map[string]string{"app": cluster.Name})
	sts.OwnerReferences = []metav1.OwnerReference{
		*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster")),
	}
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
		Type:          appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(cluster.Spec.Replicas)},
	}
	require.NoError(t, controller.Create(ctx, sts))
	result, err := rollingSnapshotOperation(controller)(ctx, discardLogger(), cluster)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	var jobs batchv1.JobList
	require.NoError(t, k8sClient.List(ctx, &jobs, client.InNamespace(cluster.Namespace)))
	require.Len(t, jobs.Items, 1)
	job := &jobs.Items[0]
	require.NotEmpty(t, job.UID)
	require.True(t, metav1.IsControlledBy(job, cluster))
	require.Nil(t, job.Spec.TTLSecondsAfterFinished)
	requireSnapshotOutcome(t, job)
	return sts, job
}

func newRollingSnapshotCluster(t *testing.T, requests *api.UpgradeRequestConfig) *api.OpenBaoCluster {
	t.Helper()
	cluster := newMinimalClusterObj(newTestNamespace(t), "rolling-snapshot")
	cluster.Spec.Upgrade = &api.UpgradeConfig{
		PreUpgradeSnapshot: true, JWTAuthRole: "upgrade", Image: "upgrade:test", Requests: requests,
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
	if requests != nil {
		cluster.Status.Upgrade = &api.UpgradeProgress{
			ExecutionID: "attempt-a", FromVersion: cluster.Status.CurrentVersion, TargetVersion: cluster.Spec.Version,
			CurrentPartition: cluster.Spec.Replicas, Failure: &api.ControllerErrorStatus{Reason: upgrade.ReasonPodNotReady},
		}
	}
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
