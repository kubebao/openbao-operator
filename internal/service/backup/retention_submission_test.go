package backup

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func TestRetentionSubmissionRechecksSourceLock(t *testing.T) {
	for _, message := range []string{"backup job newer-backup", "submitting backup job source-backup", "backup job source-backup "} {
		t.Run(message, func(t *testing.T) {
			m, c, cluster, _ := reserveRetentionFixture(t)
			run := cluster.Status.Backup.Retention.Active
			current := cluster.DeepCopy()
			current.Status.OperationLock.Message = message
			require.NoError(t, c.Status().Update(t.Context(), current))

			// A stale observation still names the original reservation.
			_, err := m.reconcileRetention(t.Context(), logr.Discard(), cluster, time.Now())
			require.ErrorContains(t, err, "retention submission authority changed")
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
			require.Nil(t, cluster.Status.Backup.Retention.Active.SubmittedAt)
			requireRetentionSkipped(t, c, cluster, run, "SubmissionCanceled")
			require.NotNil(t, cluster.Status.OperationLock)
			require.Equal(t, message, cluster.Status.OperationLock.Message)
		})
	}
}

func TestRetentionSubmissionRechecksDeadlineAfterConflict(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cluster, source := newRetentionSource(t)
		var run *api.BackupRetentionRun
		conflicted := false
		c := fake.NewClientBuilder().WithScheme(testScheme).WithStatusSubresource(&api.OpenBaoCluster{}).
			WithObjects(cluster, source).WithInterceptorFuncs(interceptor.Funcs{
			SubResourceApply: func(ctx context.Context, c client.Client, sub string,
				obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption,
			) error {
				if run != nil && !conflicted {
					conflicted = true
					// Advance the test clock between the first submission attempt and the retry.
					<-time.After(time.Until(run.DeadlineAt.Time))
					return apierrors.NewConflict(api.GroupVersion.WithResource("openbaoclusters").GroupResource(),
						cluster.Name, errors.New("concurrent update"))
				}
				return c.SubResource(sub).Apply(ctx, obj, opts...)
			},
		}).Build()
		m := newBackupManager(c)
		require.NoError(t, m.reserveRetention(t.Context(), cluster, source, time.Now()))
		run = cluster.Status.Backup.Retention.Active
		_, err := m.reconcileRetention(t.Context(), logr.Discard(), cluster, time.Now())
		require.True(t, conflicted)
		require.ErrorContains(t, err, "retention submission authority changed")
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
		require.Nil(t, cluster.Status.Backup.Retention.Active.SubmittedAt)
		requireRetentionSkipped(t, c, cluster, run, "SubmissionCanceled")
		require.Nil(t, cluster.Status.OperationLock)
	})
}

func TestRetentionSubmissionReleasesSkippedSource(t *testing.T) {
	for _, reason := range []string{"SourceJobMissing", "SourceJobChanged", "UnsupportedExecutor"} {
		t.Run(reason, func(t *testing.T) {
			cluster, source := newRetentionSource(t)
			c := newTestClient(t, cluster)
			m := newBackupManager(c)
			require.NoError(t, m.reserveRetention(t.Context(), cluster, source, time.Now()))
			run := cluster.Status.Backup.Retention.Active
			switch reason {
			case "SourceJobChanged":
				source.UID += "-recreated"
				require.NoError(t, c.Create(t.Context(), source))
			case "UnsupportedExecutor":
				source.Spec.Template.Spec.Containers[0].Name = "unknown"
				require.NoError(t, c.Create(t.Context(), source))
			}
			requireRetentionSkipped(t, c, cluster, run, reason)
			require.Nil(t, cluster.Status.OperationLock)
		})
	}
}

func requireRetentionSkipped(t *testing.T, c client.Client, cluster *api.OpenBaoCluster, run *api.BackupRetentionRun, reason string) {
	t.Helper()
	_, err := newBackupManager(c).reconcileRetention(t.Context(), logr.Discard(), cluster, time.Now())
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	retention := cluster.Status.Backup.Retention
	require.Nil(t, retention.Active)
	require.NotNil(t, retention.Last)
	require.Equal(t, api.BackupRetentionSkipped, retention.Last.Outcome)
	require.Equal(t, reason, retention.Last.Reason)
	require.Equal(t, run.SourceJobUID, retention.Last.SourceJobUID)
	require.Equal(t, run.Key, cluster.Status.Backup.LastBackupName)
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: run.Name}
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), key, &batchv1.Job{})))
}
