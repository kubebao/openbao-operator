package rolling

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/kubebao/openbao-operator/internal/adapter/security"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

func expectEventContains(t *testing.T, recorder *events.FakeRecorder, parts ...string) {
	t.Helper()

	select {
	case event := <-recorder.Events:
		for _, part := range parts {
			if !strings.Contains(event, part) {
				t.Fatalf("event %q does not contain %q", event, part)
			}
		}
	case <-time.After(time.Second):
		t.Fatal("expected event, got none")
	}
}

func TestHandlePreUpgradeSnapshot_EmitsSnapshotEvents(t *testing.T) {
	t.Parallel()

	t.Run("job created", func(t *testing.T) {
		t.Parallel()

		scheme := newSchemeWithRBAC()
		cluster := &openbaov1alpha1.OpenBaoCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "test-ns",
				UID:       types.UID("test-cluster-uid"),
			},
			Spec: openbaov1alpha1.OpenBaoClusterSpec{
				Profile:  openbaov1alpha1.ProfileDevelopment,
				Version:  "2.4.4",
				Replicas: 3,
				Upgrade: &openbaov1alpha1.UpgradeConfig{
					PreUpgradeSnapshot: true,
				},
				Backup: &openbaov1alpha1.BackupSchedule{
					Image:       "test-image:latest",
					JWTAuthRole: "backup",
					Target: openbaov1alpha1.BackupTarget{
						Endpoint: "http://test-endpoint",
						Bucket:   "test-bucket",
					},
				},
			},
			Status: openbaov1alpha1.OpenBaoClusterStatus{
				CurrentVersion: "2.4.3",
				Initialized:    true,
			},
		}

		recorder := events.NewFakeRecorder(10)
		k8sClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(cluster).
			WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
			WithInterceptorFuncs(interceptor.Funcs{Create: assignSnapshotUID}).
			WithReturnManagedFields().
			Build()
		manager := NewManager(
			k8sClient,
			scheme,
			snapshotBackups(k8sClient),
			security.NewImageVerifier(logr.Discard(), k8sClient, nil),
			recorder,
		)

		reserveTestSnapshot(t, manager, cluster)
		_, complete, err := manager.prepareRollingSnapshot(context.Background(), logr.Discard(), cluster)
		if err != nil {
			t.Fatalf("prepareRollingSnapshot() error = %v", err)
		}
		if complete {
			t.Fatal("complete = true, want false")
		}

		expectEventContains(t, recorder, "Normal", upgrade.ReasonPreUpgradeSnapshotJobCreated)
	})

	t.Run("job completed", func(t *testing.T) {
		t.Parallel()

		scheme := newSchemeWithRBAC()
		cluster := &openbaov1alpha1.OpenBaoCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "test-cluster",
				Namespace:  "test-ns",
				UID:        types.UID("test-cluster-uid"),
				Generation: 1,
			},
			Spec: openbaov1alpha1.OpenBaoClusterSpec{
				Version:  "2.4.4",
				Replicas: 3,
				Upgrade: &openbaov1alpha1.UpgradeConfig{
					PreUpgradeSnapshot: true,
				},
				Backup: &openbaov1alpha1.BackupSchedule{
					Image:       "test-image:latest",
					JWTAuthRole: "backup",
					Target: openbaov1alpha1.BackupTarget{
						Endpoint: "http://test-endpoint",
						Bucket:   "test-bucket",
					},
				},
			},
			Status: openbaov1alpha1.OpenBaoClusterStatus{
				CurrentVersion: "2.4.3",
				Initialized:    true,
			},
		}
		jobName := (&Manager{}).backupJobName(cluster)
		job := managedRollingJob(&batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:      jobName,
				UID:       "snapshot-uid",
				Namespace: cluster.Namespace,
				Labels: map[string]string{
					constants.LabelAppInstance:       cluster.Name,
					constants.LabelAppManagedBy:      constants.LabelValueAppManagedByOpenBaoOperator,
					constants.LabelOpenBaoCluster:    cluster.Name,
					constants.LabelOpenBaoComponent:  constants.ComponentBackup,
					constants.LabelOpenBaoBackupType: constants.BackupTypePreUpgrade,
				},
			},
			Status: batchv1.JobStatus{
				Succeeded:  1,
				Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
			},
		}, cluster)

		recorder := events.NewFakeRecorder(10)
		k8sClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(cluster, job).
			WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
			WithReturnManagedFields().
			Build()
		manager := NewManager(
			k8sClient,
			scheme,
			snapshotBackups(k8sClient),
			security.NewImageVerifier(logr.Discard(), k8sClient, nil),
			recorder,
		)

		reserveTestSnapshot(t, manager, cluster)
		_, complete, err := manager.prepareRollingSnapshot(t.Context(), logr.Discard(), cluster)
		if err != nil {
			t.Fatalf("prepareRollingSnapshot() error = %v", err)
		}
		if !complete {
			t.Fatal("complete = false, want true")
		}

		expectEventContains(t, recorder, "Normal", upgrade.ReasonPreUpgradeSnapshotCompleted)
	})
}
