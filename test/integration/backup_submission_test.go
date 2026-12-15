//go:build integration

package integration

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func TestBackupSubmissionRechecksTarget(t *testing.T) {
	restoreLock := &api.OperationLockStatus{Operation: api.ClusterOperationRestore, Holder: "openbaorestore/recovery"}
	nextBackup := &api.OperationLockStatus{
		Operation: api.ClusterOperationBackup, Holder: constants.ControllerNameOpenBaoCluster + "/backup",
		Message: "backup job newer-backup",
	}
	hold := func(t *testing.T, c *api.OpenBaoCluster) {
		t.Helper()
		before := c.DeepCopy()
		c.Annotations[constants.AnnotationRestoreHold] = "pending-restore"
		require.NoError(t, newControllerClient(t).Patch(ctx, c, client.MergeFrom(before)))
	}
	for _, tc := range []struct {
		name     string
		conflict bool
		wantLock *api.OperationLockStatus
		change   func(*testing.T, *api.OpenBaoCluster)
	}{
		{name: "healthy"},
		{name: "deleting", change: func(t *testing.T, c *api.OpenBaoCluster) {
			t.Helper()
			require.NoError(t, k8sClient.Delete(ctx, c))
		}},
		{name: "paused", change: func(t *testing.T, c *api.OpenBaoCluster) {
			t.Helper()
			before := c.DeepCopy()
			c.Spec.Paused = true
			require.NoError(t, k8sClient.Patch(ctx, c, client.MergeFrom(before)))
		}},
		{name: "restore hold on submission conflict", conflict: true, change: hold},
		{
			name: "another Job reserved by the same holder on conflict", conflict: true, wantLock: nextBackup,
			change: func(t *testing.T, c *api.OpenBaoCluster) {
				t.Helper()
				updateClusterStatus(t, c, func(s *api.OpenBaoClusterStatus) { s.OperationLock = nextBackup.DeepCopy() })
			},
		},
		{name: "restore takeover", wantLock: restoreLock, change: func(t *testing.T, c *api.OpenBaoCluster) {
			t.Helper()
			updateClusterStatus(t, c, func(s *api.OpenBaoClusterStatus) { s.OperationLock = restoreLock.DeepCopy() })
			hold(t, c)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newMinimalClusterObj(newTestNamespace(t), "submission")
			waitForOpenBaoRestoreAdmissionPolicies(t, cluster.Namespace)
			setRestoreDestinationApproval(t, cluster.Namespace, "true")
			cluster.Finalizers = []string{api.OpenBaoClusterFinalizer}
			cluster.Annotations = map[string]string{constants.AnnotationTriggerBackup: "request"}
			cluster.Spec.Backup = &api.BackupSchedule{
				Schedule: "0 0 * * *", JWTAuthRole: "backup", Image: "openbao-backup:dev",
				Target: api.BackupTarget{Endpoint: "https://minio.example", Bucket: testBackupBucket},
				RestoreTest: &api.RestoreTest{
					EverySuccessfulBackups: 1, Namespace: cluster.Namespace,
					CredentialsSecretRef: &corev1.LocalObjectReference{Name: "storage-reader"},
					ClusterTemplate:      *newFreshRestoreRequest(cluster.Namespace, "template").Spec.ClusterTemplate,
				},
			}
			require.NoError(t, k8sClient.Create(ctx, cluster))
			updateClusterStatus(t, cluster, func(s *api.OpenBaoClusterStatus) {
				s.Initialized = true
				s.Phase = api.ClusterPhaseRunning
				s.CurrentVersion = cluster.Spec.Version
				// Make a restore test due in the same pass as the manual backup.
				stamp := metav1.Now()
				s.Backup = &api.BackupStatus{
					SuccessfulBackups: 1, LastBackupName: "snapshot", LastBackupTime: &stamp,
					LatestSnapshot: &api.BackupSnapshotSummary{
						ClusterID: "source", Version: "2.7.0", Size: 123, Digest: "sha256:" + strings.Repeat("b", 64),
					},
				}
			})
			read := func() *api.OpenBaoCluster {
				t.Helper()
				var live api.OpenBaoCluster
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(cluster), &live))
				return &live
			}
			changed := false
			// Change the live target after reservation or between the read and
			// write of the submission marker. The API server enforces the conflict.
			patchLock := func(call context.Context, w client.Client, sub string, obj client.Object,
				patch client.Patch, opts ...client.SubResourcePatchOption,
			) error {
				persist := func() error { return w.SubResource(sub).Patch(call, obj, patch, opts...) }
				c, ok := obj.(*api.OpenBaoCluster)
				if !ok || sub != "status" || changed || tc.change == nil {
					return persist()
				}
				lock := c.Status.OperationLock
				if lock == nil || lock.Operation != api.ClusterOperationBackup {
					return persist()
				}
				if tc.conflict {
					if !strings.HasPrefix(lock.Message, "submitting backup job ") {
						return persist()
					}
					changed = true
					tc.change(t, read())
					err := persist()
					require.True(t, apierrors.IsConflict(err), "expected a stale submission patch, got %v", err)
					return err
				}
				require.True(t, strings.HasPrefix(lock.Message, "backup job "))
				if err := persist(); err != nil {
					return err
				}
				changed = true
				tc.change(t, read())
				return nil
			}
			controller := interceptor.NewClient(newControllerClient(t), interceptor.Funcs{SubResourcePatch: patchLock})
			result, err := newIntegrationBackupManagerWithClient(t, controller).Reconcile(ctx, discardLogger(), read())
			require.NoError(t, err)
			live := read()
			var jobs batchv1.JobList
			require.NoError(t, k8sClient.List(ctx, &jobs, client.InNamespace(cluster.Namespace)))
			var children api.OpenBaoRestoreList
			require.NoError(t, k8sClient.List(ctx, &children, client.InNamespace(cluster.Namespace)))
			require.NotNil(t, live.Status.Backup)
			if tc.change == nil {
				require.Len(t, jobs.Items, 1)
				require.Len(t, children.Items, 1)
				require.Equal(t, "request", live.Status.Backup.LastHandledManualTrigger)
				require.Empty(t, live.Annotations[constants.AnnotationTriggerBackup])
				return
			}
			require.True(t, changed)
			require.Empty(t, jobs.Items, "the blocked request must not submit a backup Job")
			require.Empty(t, live.Status.Backup.LastHandledManualTrigger)
			require.Equal(t, "request", live.Annotations[constants.AnnotationTriggerBackup])
			require.Equal(t, tc.wantLock, live.Status.OperationLock)
			require.Empty(t, children.Items)
			require.Nil(t, live.Status.Backup.RestoreTest)
			if tc.wantLock != nil {
				require.Equal(t, constants.RequeueShort, result.RequeueAfter)
			} else {
				require.Equal(t, constants.RequeueStandard, result.RequeueAfter)
			}
			if live.Spec.Paused {
				live.Spec.Paused = false
				require.NoError(t, k8sClient.Update(ctx, live))
				_, err = newIntegrationBackupManager(t).Reconcile(ctx, discardLogger(), read())
				require.NoError(t, err)
				require.NoError(t, k8sClient.List(ctx, &jobs, client.InNamespace(cluster.Namespace)))
				require.Len(t, jobs.Items, 1)
				require.Equal(t, "request", read().Status.Backup.LastHandledManualTrigger)
			}
		})
	}
}
