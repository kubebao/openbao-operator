package rolling

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
)

func TestRollingPreparationProtectsPublication(t *testing.T) {
	for _, tc := range []struct {
		name     string
		complete bool
	}{
		{"relax while running", false},
		{"receipt after job cleanup", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newPreUpgradeSnapshotCluster()
			c.Generation = 7
			sts := servingSnapshotVoters(c)
			sts.UID = "installed"
			job := newPreUpgradeSnapshotJob(c, batchv1.JobStatus{Active: 1})
			job.UID = "original"
			job.Name = snapshotJobPrefix(c) + "7"
			if tc.complete {
				job.Status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
			}
			mgr := readySnapshotManager(c, sts, job)
			next := publishedCandidate(sts)
			publishes := 0
			next.Publish = func(context.Context, logr.Logger, *api.OpenBaoCluster) (recon.Result, error) {
				publishes++
				return recon.Result{RequeueAfter: time.Second}, nil
			}
			ctx := t.Context()
			read := func() {
				require.NoError(t, mgr.reader.Get(ctx, client.ObjectKeyFromObject(c), c))
			}
			reconcile := func() {
				read()
				_, err := mgr.WithCandidate(next).Reconcile(ctx, testLogger(), c)
				require.NoError(t, err)
				read()
				require.Nil(t, c.Status.Upgrade, "no activation until the publication is confirmed")
			}
			reconcile()
			if tc.complete {
				require.Equal(t, 1, publishes)
				require.NoError(t, mgr.client.Delete(ctx, job))
			} else {
				require.Zero(t, publishes)
				c.Generation++
				c.Spec.Upgrade.PreUpgradeSnapshot = false
				require.NoError(t, mgr.client.Update(ctx, c))
			}
			reconcile()
			if tc.complete {
				require.Equal(t, 2, publishes, "a recorded snapshot survives Job cleanup")
			} else {
				require.Zero(t, publishes, "a relaxed request cannot remove the accepted protection")
			}
		})
	}
}

func TestRollingPreparationWithdrawal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		newTarget bool
		replaced  bool
	}{
		{name: "withdrawn"},
		{name: "superseded", newTarget: true},
		{name: "replaced snapshot blocks release", replaced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newPreUpgradeSnapshotCluster()
			c.Generation = 7
			sts := servingSnapshotVoters(c)
			sts.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(c, api.GroupVersion.WithKind("OpenBaoCluster"))}
			job := newPreUpgradeSnapshotJob(c, batchv1.JobStatus{Active: 1})
			job.Name = snapshotJobPrefix(c) + "7"
			m := readySnapshotManager(c, sts, job)
			ctx := t.Context()
			read := func() { require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(c), c)) }
			read()
			_, err := m.WithCandidate(publishedCandidate(sts)).Reconcile(ctx, testLogger(), c)
			require.NoError(t, err)
			read()
			before := c.Status.RollingPreparation().DeepCopy()
			require.NotNil(t, before)
			require.NotNil(t, c.Status.OperationLock)
			c.Spec.Upgrade.PreUpgradeSnapshot = false
			c.Spec.Version = c.Status.CurrentVersion
			if tc.newTarget {
				c.Spec.Version = "2.4.5"
				m = m.WithCandidate(publishedCandidate(sts))
			}
			c.Generation++
			require.NoError(t, m.client.Update(ctx, c))
			if tc.replaced {
				require.NoError(t, m.client.Delete(ctx, job))
				job.UID = "replacement-snapshot"
				job.ResourceVersion = ""
				require.NoError(t, m.client.Create(ctx, job))
			}
			_, err = m.Reconcile(ctx, testLogger(), c)
			if tc.replaced {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			read()
			require.Nil(t, c.Status.Upgrade)
			require.NotNil(t, c.Status.OperationLock, "an unfinished backup still owns this reservation")
			before.SnapshotStopping = !tc.replaced
			require.Equal(t, before, c.Status.RollingPreparation())
			require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(job), job))
			if tc.replaced {
				require.Nil(t, job.Spec.ActiveDeadlineSeconds, "do not cancel an unrelated Job")
				return
			}
			require.NotNil(t, job.Spec.ActiveDeadlineSeconds)
			require.EqualValues(t, 1, *job.Spec.ActiveDeadlineSeconds)
			job.Status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
			require.NoError(t, m.client.Status().Update(ctx, job))
			_, err = m.Reconcile(ctx, testLogger(), c)
			require.NoError(t, err)
			read()
			require.Nil(t, c.Status.OperationLock)
			require.Nil(t, c.Status.RollingPreparation())
			require.Nil(t, c.Status.Upgrade, "settling an old recovery point cannot start another upgrade")
		})
	}
}
