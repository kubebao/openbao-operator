package backup

import (
	"context"
	"encoding/json"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/security"
	"github.com/kubebao/openbao-operator/internal/app/openbaocluster/adminopsstatus"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

var testScheme = func() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = openbaov1alpha1.AddToScheme(scheme)
	return scheme
}()

const (
	testBackupJobName         = "backup-test-cluster-20250101-120000"
	testBackupJWTAuthRole     = "backup-role"
	testPendingUpgradeVersion = "2.5.0"
)

func newTestClient(t *testing.T, objs ...client.Object) client.WithWatch {
	t.Helper()
	builder := fake.NewClientBuilder().
		WithScheme(testScheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{})
	if len(objs) > 0 {
		builder = builder.WithObjects(objs...)
	}
	return builder.Build()
}

func newTestClusterWithBackup(name, namespace string) *openbaov1alpha1.OpenBaoCluster {
	return &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID(name + "-uid"),
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.4.4",
			Image:    "openbao/openbao:2.4.4",
			Replicas: 3,
			Backup: &openbaov1alpha1.BackupSchedule{
				Image:    "openbao-backup:0.1.0",
				Schedule: "0 3 * * *",
				Target: openbaov1alpha1.BackupTarget{
					Endpoint:     "https://s3.amazonaws.com",
					Bucket:       "test-bucket",
					PathPrefix:   "backups",
					UsePathStyle: false,
				},
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			Backup: &openbaov1alpha1.BackupStatus{},
		},
	}
}

func newTerminalSiblingCluster() *openbaov1alpha1.OpenBaoCluster {
	cluster := newTestClusterWithBackup("terminal-sibling", "default")
	cluster.Spec.Backup.JWTAuthRole = testBackupJWTAuthRole
	cluster.Status.Initialized = true
	cluster.Status.CurrentVersion = cluster.Spec.Version
	return cluster
}

func reconcileTerminalBackup(t *testing.T, c client.Client, cluster *openbaov1alpha1.OpenBaoCluster) time.Duration {
	t.Helper()
	result, err := newBackupManager(c).Reconcile(t.Context(), logr.Discard(), cluster.DeepCopy())
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
	return result.RequeueAfter
}

func reserveTestBackup(cluster *openbaov1alpha1.OpenBaoCluster, name string) {
	cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
		Operation: openbaov1alpha1.ClusterOperationBackup, Holder: backupOperationLockHolder, Message: backupJobLockMessage(name),
	}
}

func newBackupJobManager(c client.Client, recorder ...events.EventRecorder) *Manager {
	verifier := security.NewImageVerifier(logr.Discard(), c, nil)
	manager := NewManager(c, testScheme, portopenbao.ClientConfig{}, verifier, "", recorder...)
	return withTestAdminOpsStatusPersistence(manager, c)
}

func resetBackupTestState(namespace, name string) {
	NewMetrics(namespace, name).Clear()
	backupJobMetricsSeen = sync.Map{}
}

const (
	testKeepAnnotationKey   = "openbao.org/keep"
	testKeepAnnotationValue = "preserved"
)

func newBackupManager(k8sClient client.Client) *Manager {
	return withTestAdminOpsStatusPersistence(&Manager{
		client: k8sClient,
		reader: k8sClient,
		scheme: testScheme,
	}, k8sClient)
}

func withTestAdminOpsStatusPersistence(manager *Manager, k8sClient client.Client) *Manager {
	return manager.WithReader(k8sClient).WithAdminOpsStatusMutator(adminopsstatus.NewMutator(k8sClient, k8sClient))
}

func newBackupJobForCluster(cluster *openbaov1alpha1.OpenBaoCluster, name string, createdAt time.Time) *batchv1.Job {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         cluster.Namespace,
			UID:               types.UID(name),
			CreationTimestamp: metav1.NewTime(createdAt),
			Labels:            backupLabels(cluster),
		},
	}
	job.Labels[constants.LabelOpenBaoBackupType] = string(JobTypeScheduled)
	job.Spec.Template.Labels = maps.Clone(job.Labels)
	return managedBackupJobForCluster(job, cluster)
}

func backupExecutorPodLabels(job *batchv1.Job) map[string]string {
	labels := maps.Clone(job.Spec.Template.Labels)
	labels[batchv1.JobNameLabel] = job.Name
	return labels
}

func managedBackupJobForCluster(
	job *batchv1.Job,
	cluster *openbaov1alpha1.OpenBaoCluster,
) *batchv1.Job {
	controller := true
	job.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: openbaov1alpha1.GroupVersion.String(),
		Kind:       "OpenBaoCluster",
		Name:       cluster.Name,
		UID:        cluster.UID,
		Controller: &controller,
	}}
	if job.Annotations == nil {
		job.Annotations = map[string]string{}
	}
	job.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
	return job
}

func ptrToTime(value time.Time) *metav1.Time {
	metaTime := metav1.NewTime(value)
	return &metaTime
}

func testBackupAttempt(now time.Time) backupAttemptReceipt {
	return backupAttemptReceipt{Time: now, ScheduledTime: now, NextScheduled: now.Add(24 * time.Hour)}
}

type backupCreateRecorder struct {
	client.Client
	submitted []client.ObjectKey
}

func (c *backupCreateRecorder) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*batchv1.Job); ok {
		c.submitted = append(c.submitted, client.ObjectKeyFromObject(obj))
	}
	return c.Client.Create(ctx, obj, opts...)
}

func recordBackupAudits(t *testing.T) (logr.Logger, map[string]int) {
	t.Helper()
	count := map[string]int{}
	log := funcr.NewJSON(func(line string) {
		var fields map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &fields))
		if event, ok := fields["event_type"].(string); ok {
			count[event]++
		}
	}, funcr.Options{})
	return log, count
}
