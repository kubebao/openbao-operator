//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

// Intercept writes from the encoded patch. The object can be an
// empty response destination until the client returns.
func clusterStatusDelta(t *testing.T, patch client.Patch, obj client.Object) api.OpenBaoClusterStatus {
	t.Helper()
	data, err := patch.Data(obj)
	require.NoError(t, err)
	var delta api.OpenBaoCluster
	require.NoError(t, json.Unmarshal(data, &delta))
	return delta.Status
}

func editSubmissionAnnotation(key, value string) func(*testing.T, *api.OpenBaoCluster) {
	return func(t *testing.T, c *api.OpenBaoCluster) {
		t.Helper()
		before := c.DeepCopy()
		if value == "" {
			delete(c.Annotations, key)
		} else {
			c.Annotations[key] = value
		}
		require.NoError(t, k8sClient.Patch(ctx, c, client.MergeFrom(before)))
	}
}

func TestBackupSubmissionRechecksTarget(t *testing.T) {
	t.Parallel()
	restoreLock := &api.OperationLockStatus{Operation: api.ClusterOperationRestore, Holder: "openbaorestore/recovery"}
	nextBackup := &api.OperationLockStatus{
		Operation: api.ClusterOperationBackup, Holder: constants.ControllerNameOpenBaoCluster + "/backup",
		Message: "backup job newer-backup",
	}
	submitting := nextBackup.DeepCopy()
	submitting.Message = "submitting backup job newer-backup"
	// metav1.Time decodes API timestamps in time.Local at second precision.
	submitting.RenewedAt = ptr.To(metav1.NewTime(time.Now().Truncate(time.Second)))
	hold := func(t *testing.T, c *api.OpenBaoCluster) {
		t.Helper()
		before := c.DeepCopy()
		c.Annotations[constants.AnnotationRestoreHold] = "pending-restore"
		require.NoError(t, newControllerClient(t).Patch(ctx, c, client.MergeFrom(before)))
	}
	for _, tc := range []struct {
		name                            string
		conflict, unrelated, superseded bool
		nextToken                       string
		wantLock                        *api.OperationLockStatus
		change                          func(*testing.T, *api.OpenBaoCluster)
		retry                           func(*testing.T, func() backupSubmissionPass)
	}{
		{name: "healthy"},
		{name: "replaced after reservation", superseded: true, nextToken: "B",
			change: editSubmissionAnnotation(constants.AnnotationTriggerBackup, "B")},
		{name: "replaced on submission conflict", conflict: true, superseded: true, nextToken: "B",
			change: editSubmissionAnnotation(constants.AnnotationTriggerBackup, "B")},
		{name: "removed on submission conflict", conflict: true, superseded: true,
			change: editSubmissionAnnotation(constants.AnnotationTriggerBackup, "")},
		{name: "unrelated annotation on submission conflict", conflict: true, unrelated: true,
			change: editSubmissionAnnotation("example.com/other", "unrelated")},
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
				updateClusterStatus(t, c, func(s *api.OpenBaoClusterStatus) {
					s.OperationLock = nextBackup.DeepCopy()
					s.ControllerState.Backup = &api.BackupOperationState{JobName: "newer-backup"}
				})
			},
			retry: checkUnusedBackupReservation,
		},
		{
			name: "same holder starts a different submission on conflict", conflict: true, wantLock: submitting,
			change: func(t *testing.T, c *api.OpenBaoCluster) {
				t.Helper()
				updateClusterStatus(t, c, func(s *api.OpenBaoClusterStatus) {
					s.OperationLock = submitting.DeepCopy()
					s.ControllerState.Backup = &api.BackupOperationState{JobName: "newer-backup", Submitting: true}
				})
			},
			retry: func(t *testing.T, reconcile func() backupSubmissionPass) {
				t.Helper()
				var pass backupSubmissionPass
				for range 3 {
					pass = reconcile()
					require.NoError(t, pass.err)
					require.Positive(t, pass.requeueAfter)
					pass.requirePending(t)
					require.Empty(t, pass.creates.jobs)
					require.Equal(t, submitting, pass.cluster.Status.OperationLock)
				}
				updateClusterStatus(t, pass.cluster, func(s *api.OpenBaoClusterStatus) {
					s.OperationLock.RenewedAt = ptr.To(metav1.NewTime(time.Now().Add(-time.Hour)))
				})
				checkUnusedBackupReservation(t, reconcile)
			},
		},
		{name: "restore takeover", wantLock: restoreLock, change: func(t *testing.T, c *api.OpenBaoCluster) {
			t.Helper()
			updateClusterStatus(t, c, func(s *api.OpenBaoClusterStatus) {
				s.OperationLock = restoreLock.DeepCopy()
				s.ControllerState.Backup = nil
			})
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
				state := clusterStatusDelta(t, patch, c).ControllerState
				if state == nil || state.Backup == nil {
					return persist()
				}
				if tc.conflict {
					if !state.Backup.Submitting {
						return persist()
					}
					changed = true
					tc.change(t, read())
					err := persist()
					require.True(t, apierrors.IsConflict(err), "expected a stale submission patch, got %v", err)
					return err
				}
				require.NotEmpty(t, state.Backup.JobName)
				require.False(t, state.Backup.Submitting)
				if err := persist(); err != nil {
					return err
				}
				changed = true
				tc.change(t, read())
				return nil
			}
			var creates backupSubmissionCreates
			recorder := events.NewFakeRecorder(30)
			controller := interceptor.NewClient(newControllerClient(t), interceptor.Funcs{
				SubResourcePatch: patchLock, Create: creates.record,
			})
			// Start each pass with a fresh manager and inspect persisted state.
			reconcile := func() backupSubmissionPass {
				t.Helper()
				result, err := newIntegrationBackupManagerWithClient(t, controller, recorder).Reconcile(ctx, discardLogger(), read())
				live := read()
				require.NotNil(t, live.Status.Backup)
				var jobs batchv1.JobList
				require.NoError(t, k8sClient.List(ctx, &jobs, client.InNamespace(cluster.Namespace)))
				var children api.OpenBaoRestoreList
				require.NoError(t, k8sClient.List(ctx, &children, client.InNamespace(cluster.Namespace)))
				return backupSubmissionPass{
					cluster: live, jobs: jobs.Items, children: children.Items,
					creates: creates, requeueAfter: result.RequeueAfter, err: err,
				}
			}
			first := reconcile()
			require.NoError(t, first.err)
			if tc.change != nil {
				require.True(t, changed)
			}
			if tc.superseded {
				require.Zero(t, first.creates)
				require.Empty(t, first.jobs)
				require.Empty(t, first.children)
				require.Nil(t, first.cluster.Status.OperationLock)
				if state := first.cluster.Status.ControllerState; state != nil {
					require.Nil(t, state.Backup)
				}
				require.Nil(t, first.cluster.Status.Backup.LastAttemptTime)
				require.Nil(t, first.cluster.Status.Backup.RestoreTest)
				require.Empty(t, first.cluster.Status.Backup.LastHandledManualTrigger)
				require.Equal(t, tc.nextToken, first.cluster.Annotations[constants.AnnotationTriggerBackup])
				requireBackupReceiptEvents(t, recorder)
				require.Positive(t, first.requeueAfter)
				if tc.nextToken != "" {
					checkReplacementSubmission(t, reconcile(), tc.nextToken)
				}
				return
			}
			if tc.change == nil || tc.unrelated {
				require.Len(t, first.jobs, 1)
				require.Equal(t, []string{first.jobs[0].Name}, first.creates.jobs)
				require.Len(t, first.children, 1)
				require.Equal(t, "request", first.cluster.Status.Backup.LastHandledManualTrigger)
				require.NotContains(t, first.cluster.Annotations, constants.AnnotationTriggerBackup)
				return
			}
			first.requireBlocked(t, tc.wantLock)
			if tc.wantLock != nil {
				require.Equal(t, constants.RequeueShort, first.requeueAfter)
			} else {
				require.Equal(t, constants.RequeueStandard, first.requeueAfter)
			}
			if tc.retry != nil {
				tc.retry(t, reconcile)
			}
			if first.cluster.Spec.Paused {
				first.cluster.Spec.Paused = false
				require.NoError(t, k8sClient.Update(ctx, first.cluster))
				resumed := reconcile()
				require.NoError(t, resumed.err)
				require.Len(t, resumed.jobs, 1)
				require.Equal(t, "request", resumed.cluster.Status.Backup.LastHandledManualTrigger)
			}
		})
	}
}

func checkReplacementSubmission(t *testing.T, pass backupSubmissionPass, token string) {
	t.Helper()
	require.NoError(t, pass.err)
	require.Len(t, pass.jobs, 1)
	job := pass.jobs[0]
	require.NotEmpty(t, job.UID)
	require.Equal(t, []string{job.Name}, pass.creates.jobs)
	var receipt struct {
		ManualTrigger string `json:"manualTrigger"`
	}
	require.NoError(t, json.Unmarshal([]byte(job.Annotations["kubebao.org/backup-attempt"]), &receipt))
	require.Equal(t, token, receipt.ManualTrigger)
	require.Equal(t, token, pass.cluster.Status.Backup.LastHandledManualTrigger)
	require.NotContains(t, pass.cluster.Annotations, constants.AnnotationTriggerBackup)
}

// Count attempts, including rejected duplicates that would leave the lists unchanged.
type backupSubmissionCreates struct {
	jobs                     []string
	restoreDryRuns, restores int
}

func (c *backupSubmissionCreates) record(
	call context.Context, w client.WithWatch, obj client.Object, opts ...client.CreateOption,
) error {
	switch obj.(type) {
	case *batchv1.Job:
		c.jobs = append(c.jobs, obj.GetName())
	case *api.OpenBaoRestore:
		if len((&client.CreateOptions{}).ApplyOptions(opts).DryRun) > 0 {
			c.restoreDryRuns++
		} else {
			c.restores++
		}
	}
	return w.Create(call, obj, opts...)
}

type backupSubmissionPass struct {
	cluster      *api.OpenBaoCluster
	jobs         []batchv1.Job
	children     []api.OpenBaoRestore
	creates      backupSubmissionCreates
	requeueAfter time.Duration
	err          error
}

func (p backupSubmissionPass) requirePending(t *testing.T) {
	t.Helper()
	require.Empty(t, p.jobs)
	require.Empty(t, p.cluster.Status.Backup.LastHandledManualTrigger)
	require.Equal(t, "request", p.cluster.Annotations[constants.AnnotationTriggerBackup])
}

func (p backupSubmissionPass) requireBlocked(t *testing.T, lock *api.OperationLockStatus) {
	t.Helper()
	p.requirePending(t)
	require.Equal(t, lock, p.cluster.Status.OperationLock)
	require.Zero(t, p.creates)
	require.Empty(t, p.children)
	require.Nil(t, p.cluster.Status.Backup.RestoreTest)
}

func checkUnusedBackupReservation(t *testing.T, reconcile func() backupSubmissionPass) {
	t.Helper()
	// Releasing the unused reservation lets the due restore test start first.
	released := reconcile()
	require.NoError(t, released.err)
	require.Nil(t, released.cluster.Status.OperationLock)
	released.requirePending(t)
	require.Equal(t, backupSubmissionCreates{restoreDryRuns: 1, restores: 1}, released.creates)
	require.Len(t, released.children, 1)
	childUID := released.children[0].UID

	// The next pass handles the manual request. One more pass must only observe it.
	for range 2 {
		pass := reconcile()
		require.NoError(t, pass.err)
		require.Len(t, pass.children, 1)
		require.Equal(t, childUID, pass.children[0].UID)
		require.Len(t, pass.jobs, 1)
		name := pass.jobs[0].Name
		require.NotEqual(t, "newer-backup", name)
		require.Equal(t, backupSubmissionCreates{jobs: []string{name}, restoreDryRuns: 1, restores: 1}, pass.creates)
		require.NotNil(t, pass.cluster.Status.OperationLock)
		require.Equal(t, api.ClusterOperationBackup, pass.cluster.Status.OperationLock.Operation)
		require.Equal(t, constants.ControllerNameOpenBaoCluster+"/backup", pass.cluster.Status.OperationLock.Holder)
		require.Equal(t, "backup job "+name, pass.cluster.Status.OperationLock.Message)
		require.Equal(t, &api.BackupOperationState{JobName: name}, pass.cluster.Status.ControllerState.Backup)
		require.Equal(t, "request", pass.cluster.Status.Backup.LastHandledManualTrigger)
		require.NotContains(t, pass.cluster.Annotations, constants.AnnotationTriggerBackup)
	}
}
