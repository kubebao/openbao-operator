package bluegreen

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/backup"
)

func reservedSnapshotCluster() *openbaov1alpha1.OpenBaoCluster {
	c := newBlueGreenCluster()
	c.Spec.Upgrade.PreUpgradeSnapshot = true
	c.Spec.Backup = &openbaov1alpha1.BackupSchedule{
		Image: "example.com/backup:v1", JWTAuthRole: "backup",
		Target: openbaov1alpha1.BackupTarget{Endpoint: "https://s3.example.com", Bucket: "snapshot"},
	}
	bg := c.Status.BlueGreen
	bg.Phase, bg.OperationID = openbaov1alpha1.PhaseIdle, legacySnapshotAttempt
	bg.PreUpgradeSnapshotJobName = preUpgradeSnapshotJobName(c)
	return c
}

func TestEnsureJob_CreateAlreadyExists(t *testing.T) {
	scheme := newBlueGreenTestScheme(t)
	for _, tc := range []struct {
		name     string
		missing  bool
		complete bool
	}{
		{name: "running"},
		{name: "completed before readback", complete: true},
		{name: "missing at readback", missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := reservedSnapshotCluster()
			creates := 0
			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, live client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					job, ok := obj.(*batchv1.Job)
					if !ok {
						return live.Create(ctx, obj, opts...)
					}
					creates++
					require.Equal(t, cluster.Status.BlueGreen.PreUpgradeSnapshotJobName, job.Name)
					require.True(t, metav1.IsControlledBy(job, cluster))
					require.Equal(t, string(cluster.UID), job.Annotations[constants.AnnotationOpenBaoOwnerUID])
					if tc.complete {
						job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
					}
					if !tc.missing {
						require.NoError(t, live.Create(ctx, job, opts...))
					}
					return apierrors.NewAlreadyExists(batchv1.Resource("jobs"), job.Name)
				},
			}).Build()
			m := &Manager{client: cli, reader: cli, scheme: scheme, backupRuntime: backup.NewUpgradeStrategyRuntime(cli, scheme)}
			_, waiting, err := m.ensureBlueGreenPreUpgradeSnapshotComplete(t.Context(), testLogger(), cluster)
			require.True(t, waiting, "the submit pass never authorizes an upgrade")
			require.Equal(t, 1, creates)
			if tc.missing {
				require.ErrorContains(t, err, "collided with an untrusted existing Job")
				require.True(t, apierrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			running, err := m.reservedSnapshotRunning(t.Context(), cluster)
			require.NoError(t, err)
			require.Equal(t, !tc.complete, running)
			_, waiting, err = m.ensureBlueGreenPreUpgradeSnapshotComplete(t.Context(), testLogger(), cluster)
			require.NoError(t, err)
			require.Equal(t, !tc.complete, waiting)
			require.Equal(t, 1, creates)
		})
	}
}

func TestEnsureJobRejectsForeignSucceededJob(t *testing.T) {
	scheme := newBlueGreenTestScheme(t)
	for _, tc := range []struct {
		name         string
		afterRuntime bool
		onCreate     bool
	}{
		{name: "already present"},
		{name: "appears during runtime preparation", afterRuntime: true},
		{name: "appears during creation", onCreate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := reservedSnapshotCluster()
			foreign := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: cluster.Status.BlueGreen.PreUpgradeSnapshotJobName, Namespace: cluster.Namespace},
				Status: batchv1.JobStatus{
					Succeeded: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
				},
			}
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster)
			if !tc.afterRuntime && !tc.onCreate {
				builder.WithObjects(foreign)
			}
			cli := builder.WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, live client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					switch obj.(type) {
					case *corev1.ServiceAccount:
						if tc.afterRuntime {
							require.NoError(t, live.Create(ctx, foreign))
						}
					case *batchv1.Job:
						require.True(t, tc.onCreate, "a foreign Job must block creation")
						require.NoError(t, live.Create(ctx, foreign))
					}
					return live.Create(ctx, obj, opts...)
				},
			}).Build()
			m := &Manager{client: cli, reader: cli, scheme: scheme, backupRuntime: backup.NewUpgradeStrategyRuntime(cli, scheme)}
			_, waiting, err := m.ensureBlueGreenPreUpgradeSnapshotComplete(t.Context(), testLogger(), cluster)
			require.True(t, waiting)
			require.ErrorContains(t, err, "requires managed controller owner OpenBaoCluster")
			if tc.onCreate {
				require.ErrorContains(t, err, "collided with an untrusted existing Job")
			}
		})
	}
}
