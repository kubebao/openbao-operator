package rolling

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/security"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/backup"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

type captureOperatorImageVerifier struct {
	imageRef string
	digest   string
	called   bool
}

func (v *captureOperatorImageVerifier) Verify(_ context.Context, imageRef string, _ imageverify.VerifyConfig) (string, error) {
	v.called = true
	v.imageRef = imageRef
	return v.digest, nil
}

func newPreUpgradeSnapshotCluster() *openbaov1alpha1.OpenBaoCluster {
	return &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "test-ns",
			UID:       types.UID("test-cluster-uid"),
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
}

func managedRollingJob(
	job *batchv1.Job,
	cluster *openbaov1alpha1.OpenBaoCluster,
) *batchv1.Job {
	if cluster.UID == "" {
		cluster.UID = types.UID(cluster.Name + "-uid")
	}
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

func newPreUpgradeSnapshotJob(cluster *openbaov1alpha1.OpenBaoCluster, status batchv1.JobStatus) *batchv1.Job {
	return managedRollingJob(&batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pre-upgrade-backup-test-cluster-gen0",
			UID:       "snapshot-uid",
			Namespace: "test-ns",
			Labels: map[string]string{
				constants.LabelAppInstance:  "test-cluster",
				constants.LabelAppManagedBy: constants.LabelValueAppManagedByOpenBaoOperator,
				"openbao.org/cluster":       "test-cluster",
				"openbao.org/component":     "backup",
				"openbao.org/backup-type":   "pre-upgrade",
			},
		},
		Status: status,
	}, cluster)
}

func assignSnapshotUID(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
	if j, ok := obj.(*batchv1.Job); ok && j.UID == "" {
		j.UID = "snapshot"
	}
	return cl.Create(ctx, obj, opts...)
}

func newPreUpgradeSnapshotManager(cluster *openbaov1alpha1.OpenBaoCluster, objects ...client.Object) *Manager {
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	_ = batchv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = openbaov1alpha1.AddToScheme(scheme)

	allObjects := append([]client.Object{cluster}, objects...)
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
		WithObjects(allObjects...).
		WithInterceptorFuncs(interceptor.Funcs{Create: assignSnapshotUID}).
		WithReturnManagedFields().
		Build()

	return newManagerWithClientFactory(k8sClient, scheme, backup.NewUpgradeStrategyRuntime(k8sClient, scheme), nil, security.NewImageVerifier(testLogger(), k8sClient, nil))
}

// Prepare the fake API with an accepted upgrade before exercising the Job worker.
func reserveTestSnapshot(t *testing.T, m *Manager, c *openbaov1alpha1.OpenBaoCluster) {
	t.Helper()
	ctx := t.Context()
	current := &openbaov1alpha1.OpenBaoCluster{}
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(c), current))
	current.Generation = max(c.Generation, 1)
	current.Spec = c.Spec
	require.NoError(t, m.client.Update(ctx, current))
	current.Status = c.Status
	current.Status.OperationLock = heldUpgradeLock()
	require.NoError(t, m.client.Status().Update(ctx, current))
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(c), c))
	m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
	require.NoError(t, m.WithCandidate(publishedCandidate(t, snapshotVoters(c, 3))).acceptPreparation(ctx, c))
}

func TestHandlePreUpgradeSnapshot_NotEnabled(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version: "2.4.4",
			Upgrade: &openbaov1alpha1.UpgradeConfig{
				PreUpgradeSnapshot: false,
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			CurrentVersion: "2.4.3",
			Initialized:    true,
		},
	}

	scheme := runtime.NewScheme()
	_ = batchv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = openbaov1alpha1.AddToScheme(scheme)

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
		WithObjects(cluster).
		WithReturnManagedFields().
		Build()
	manager := NewManager(k8sClient, scheme, backup.NewUpgradeStrategyRuntime(k8sClient, scheme), portopenbao.ClientConfig{}, security.NewImageVerifier(testLogger(), k8sClient, nil), "")

	_, complete, err := manager.prepareRollingSnapshot(context.Background(), testLogger(), cluster)
	assert.NoError(t, err, "should return nil when preUpgradeSnapshot is disabled")
	assert.True(t, complete, "should return complete=true when disabled")
}

func TestHandlePreUpgradeSnapshot_NoBackupConfig(t *testing.T) {
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Spec.Backup = nil
	manager := newPreUpgradeSnapshotManager(cluster)
	reserveTestSnapshot(t, manager, cluster)
	_, complete, err := manager.prepareRollingSnapshot(t.Context(), testLogger(), cluster)
	require.ErrorContains(t, err, "backup configuration is required")
	require.False(t, complete)
}

func TestHandlePreUpgradeSnapshot_RequiresBackupRuntime(t *testing.T) {
	cluster := newPreUpgradeSnapshotCluster()

	scheme := runtime.NewScheme()
	_ = batchv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = openbaov1alpha1.AddToScheme(scheme)

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
		WithObjects(cluster).
		WithReturnManagedFields().
		Build()
	manager := NewManager(k8sClient, scheme, nil, portopenbao.ClientConfig{}, security.NewImageVerifier(testLogger(), k8sClient, nil), "")

	reserveTestSnapshot(t, manager, cluster)
	_, complete, err := manager.prepareRollingSnapshot(context.Background(), testLogger(), cluster)
	assert.Error(t, err, "should return error when backup runtime is missing")
	assert.False(t, complete, "should return complete=false on create-path bootstrap error")
	assert.Contains(t, err.Error(), "backup runtime is not configured")
}

func TestHandlePreUpgradeSnapshot_CreatesJob(t *testing.T) {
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

	scheme := runtime.NewScheme()
	_ = batchv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = openbaov1alpha1.AddToScheme(scheme)

	// Create secret for backup token (if needed)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-tls-ca",
			Namespace: "test-ns",
		},
		Data: map[string][]byte{
			"ca.crt": []byte("test-ca-cert"),
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
		WithObjects(cluster, secret).
		WithInterceptorFuncs(interceptor.Funcs{Create: assignSnapshotUID}).
		WithReturnManagedFields().
		Build()
	manager := NewManager(k8sClient, scheme, backup.NewUpgradeStrategyRuntime(k8sClient, scheme), portopenbao.ClientConfig{}, security.NewImageVerifier(testLogger(), k8sClient, nil), "")

	reserveTestSnapshot(t, manager, cluster)
	_, complete, err := manager.prepareRollingSnapshot(context.Background(), testLogger(), cluster)
	assert.NoError(t, err, "should create backup job successfully")
	assert.False(t, complete, "should return complete=false when job is created")

	// Verify job was created
	jobList := &batchv1.JobList{}
	err = k8sClient.List(context.Background(), jobList, client.InNamespace("test-ns"))
	require.NoError(t, err)
	assert.Len(t, jobList.Items, 1, "should have created one backup job")
	assert.Contains(t, jobList.Items[0].Name, "pre-upgrade-backup", "job name should contain pre-upgrade-backup")
}

func TestHandlePreUpgradeSnapshot_VerifiesDefaultBackupExecutorImageForHardenedCluster(t *testing.T) {
	t.Setenv(constants.EnvOperatorVersion, "0.1.0")

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "test-ns",
			UID:       types.UID("test-cluster-uid"),
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile:  openbaov1alpha1.ProfileHardened,
			Version:  "2.4.4",
			Replicas: 3,
			Upgrade: &openbaov1alpha1.UpgradeConfig{
				PreUpgradeSnapshot: true,
			},
			Backup: &openbaov1alpha1.BackupSchedule{
				JWTAuthRole: "backup",
				Target: openbaov1alpha1.BackupTarget{
					Endpoint: "http://test-endpoint",
					Bucket:   "test-bucket",
					S3:       &openbaov1alpha1.S3TargetConfig{RoleARN: ptr.To("nested-snapshot-role")},
				},
			},
			Network: &openbaov1alpha1.NetworkConfig{
				EgressRules: []networkingv1.NetworkPolicyEgressRule{testExplicitEgressRule()},
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			CurrentVersion: "2.4.3",
			Initialized:    true,
		},
	}

	scheme := runtime.NewScheme()
	_ = batchv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = openbaov1alpha1.AddToScheme(scheme)

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
		WithObjects(cluster).
		WithInterceptorFuncs(interceptor.Funcs{Create: assignSnapshotUID}).
		WithReturnManagedFields().
		Build()
	verifier := &captureOperatorImageVerifier{
		digest: constants.DefaultBackupImageRepository + "@sha256:2222222222222222222222222222222222222222222222222222222222222222",
	}
	manager := NewManager(k8sClient, scheme, backup.NewUpgradeStrategyRuntime(k8sClient, scheme), portopenbao.ClientConfig{}, verifier, "")

	reserveTestSnapshot(t, manager, cluster)
	_, complete, err := manager.prepareRollingSnapshot(context.Background(), testLogger(), cluster)
	require.NoError(t, err)
	require.False(t, complete)
	require.True(t, verifier.called)
	require.Equal(t, constants.DefaultBackupImageRepository+":0.1.0", verifier.imageRef)

	jobList := &batchv1.JobList{}
	err = k8sClient.List(context.Background(), jobList, client.InNamespace("test-ns"))
	require.NoError(t, err)
	require.Len(t, jobList.Items, 1)
	require.Len(t, jobList.Items[0].Spec.Template.Spec.Containers, 1)
	assert.Equal(t, verifier.digest, jobList.Items[0].Spec.Template.Spec.Containers[0].Image)
	assert.Contains(t, jobList.Items[0].Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{
		Name: constants.EnvAWSRoleARN, Value: "nested-snapshot-role",
	})
}

func TestHandlePreUpgradeSnapshot_CreateAlreadyExists(t *testing.T) {
	scheme := newScheme()
	require.NoError(t, rbacv1.AddToScheme(scheme))
	for _, tc := range []struct {
		name    string
		missing bool
		foreign bool
	}{
		{name: "owned job"},
		{name: "missing at readback", missing: true},
		{name: "foreign job", foreign: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newPreUpgradeSnapshotCluster()
			cluster.Spec.Profile = openbaov1alpha1.ProfileDevelopment
			collided := false
			create := func(ctx context.Context, live client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				job, ok := obj.(*batchv1.Job)
				if !ok {
					return live.Create(ctx, obj, opts...)
				}
				collided = true
				if tc.foreign {
					job.OwnerReferences = nil
				}
				if !tc.missing {
					require.NoError(t, assignSnapshotUID(ctx, live, job, opts...))
				}
				return apierrors.NewAlreadyExists(batchv1.Resource("jobs"), job.Name)
			}
			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).
				WithStatusSubresource(cluster).WithReturnManagedFields().
				WithInterceptorFuncs(interceptor.Funcs{Create: create}).Build()
			m := NewManager(cli, scheme, backup.NewUpgradeStrategyRuntime(cli, scheme), portopenbao.ClientConfig{},
				security.NewImageVerifier(testLogger(), cli, nil), "")
			reserveTestSnapshot(t, m, cluster)
			_, ready, err := m.prepareRollingSnapshot(t.Context(), testLogger(), cluster)
			require.True(t, collided)
			require.False(t, ready)
			require.Empty(t, cluster.Status.RollingPreparation().SnapshotUID)
			if tc.missing || tc.foreign {
				require.ErrorContains(t, err, "collided with an untrusted existing Job")
				return
			}
			require.NoError(t, err)
			_, ready, err = m.prepareRollingSnapshot(t.Context(), testLogger(), cluster)
			require.NoError(t, err)
			require.False(t, ready)
			require.Equal(t, "snapshot", cluster.Status.RollingPreparation().SnapshotUID)
		})
	}
}

func TestHandlePreUpgradeSnapshot_RejectsForeignSucceededJob(t *testing.T) {
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Generation = 1
	foreignJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: snapshotJobPrefix(cluster) + "1", Namespace: cluster.Namespace},
		Status: batchv1.JobStatus{
			Succeeded: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
		},
	}
	manager := newPreUpgradeSnapshotManager(cluster, foreignJob.DeepCopy())
	_, _, err := manager.selectSnapshotJob(t.Context(), cluster)
	require.ErrorContains(t, err, "requires managed controller owner OpenBaoCluster")

	manager = newPreUpgradeSnapshotManager(cluster)
	reserveTestSnapshot(t, manager, cluster)
	foreignJob.Name = cluster.Status.RollingPreparation().SnapshotJob
	require.NoError(t, manager.client.Create(t.Context(), foreignJob))
	_, complete, err := manager.prepareRollingSnapshot(t.Context(), testLogger(), cluster)
	require.False(t, complete)
	require.ErrorContains(t, err, "requires managed controller owner OpenBaoCluster")
}

func TestHandlePreUpgradeSnapshot_CreatesJobWithOIDCDefaultRole(t *testing.T) {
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
			SelfInit: &openbaov1alpha1.SelfInitConfig{
				Enabled: true,
				OIDC: &openbaov1alpha1.SelfInitOIDCConfig{
					Enabled: true,
				},
			},
			Upgrade: &openbaov1alpha1.UpgradeConfig{
				PreUpgradeSnapshot: true,
			},
			Backup: &openbaov1alpha1.BackupSchedule{
				Image: "test-image:latest",
				// JWTAuthRole intentionally omitted; should default when OIDC is enabled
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

	scheme := runtime.NewScheme()
	_ = batchv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = openbaov1alpha1.AddToScheme(scheme)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-tls-ca",
			Namespace: "test-ns",
		},
		Data: map[string][]byte{
			"ca.crt": []byte("test-ca-cert"),
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
		WithObjects(cluster, secret).
		WithInterceptorFuncs(interceptor.Funcs{Create: assignSnapshotUID}).
		WithReturnManagedFields().
		Build()
	manager := NewManager(k8sClient, scheme, backup.NewUpgradeStrategyRuntime(k8sClient, scheme), portopenbao.ClientConfig{}, security.NewImageVerifier(testLogger(), k8sClient, nil), "")

	reserveTestSnapshot(t, manager, cluster)
	_, complete, err := manager.prepareRollingSnapshot(context.Background(), testLogger(), cluster)
	assert.NoError(t, err, "should create backup job successfully when OIDC is enabled")
	assert.False(t, complete, "should return complete=false when job is created")

	jobList := &batchv1.JobList{}
	err = k8sClient.List(context.Background(), jobList, client.InNamespace("test-ns"))
	require.NoError(t, err)
	assert.Len(t, jobList.Items, 1, "should have created one backup job")
	assert.Contains(t, jobList.Items[0].Name, "pre-upgrade-backup", "job name should contain pre-upgrade-backup")
}

func TestHandlePreUpgradeSnapshot_HardenedRequiresEgressRules(t *testing.T) {
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Spec.Profile = openbaov1alpha1.ProfileHardened
	cluster.Spec.Backup.Target.Endpoint = "https://example.com"
	cluster.Spec.Backup.Target.RoleARN = "arn:aws:iam::123456789012:role/test"
	manager := newPreUpgradeSnapshotManager(cluster)
	reserveTestSnapshot(t, manager, cluster)
	_, complete, err := manager.prepareRollingSnapshot(t.Context(), testLogger(), cluster)
	require.ErrorContains(t, err, "spec.network.egressRules")
	require.False(t, complete)
}

func TestRollingSnapshotAdoptsUnboundSuccessBeforeUse(t *testing.T) {
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Generation = 3
	cluster.Status.OperationLock = heldUpgradeLock()
	job := newPreUpgradeSnapshotJob(cluster, batchv1.JobStatus{
		Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
	})
	job.Name = snapshotJobPrefix(cluster) + "3"
	job.Spec.TTLSecondsAfterFinished = ptr.To(int32(60))
	m := newPreUpgradeSnapshotManager(cluster, job)

	// Only admission can adopt a Job started by an earlier controller.
	_, ready, err := m.reconcileRollingSnapshotJob(t.Context(), testLogger(), cluster, cluster.Status.RollingPreparation())
	assert.Error(t, err)
	assert.False(t, ready)
	require.NoError(t, m.reader.Get(t.Context(), client.ObjectKeyFromObject(job), job))
	assert.NotNil(t, job.Spec.TTLSecondsAfterFinished)

	reserveTestSnapshot(t, m, cluster)
	require.Equal(t, string(job.UID), cluster.Status.RollingPreparation().SnapshotUID)
	name, ready, err := m.prepareRollingSnapshot(t.Context(), testLogger(), cluster)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, job.Name, name)
	require.True(t, cluster.Status.RollingPreparation().SnapshotComplete)
	require.NoError(t, m.reader.Get(t.Context(), client.ObjectKeyFromObject(job), job))
	require.Nil(t, job.Spec.TTLSecondsAfterFinished)
}

func TestHandlePreUpgradeSnapshot_ExistingJobStatus(t *testing.T) {
	complete := batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}
	failed := batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}
	target := batchv1.JobCondition{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue}
	for _, tc := range []struct {
		name   string
		status batchv1.JobStatus
		ready  bool
	}{
		{name: "running", status: batchv1.JobStatus{Active: 1}},
		{name: "between retries", status: batchv1.JobStatus{Failed: 1}},
		{name: "finishing", status: batchv1.JobStatus{Succeeded: 1}},
		{name: "failure target", status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{target}}},
		{name: "still active", status: batchv1.JobStatus{Active: 1, Conditions: []batchv1.JobCondition{complete}}},
		{name: "terminating", status: batchv1.JobStatus{Terminating: ptr.To(int32(1)), Conditions: []batchv1.JobCondition{failed}}},
		{name: "conflicting conditions", status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{complete, failed}}},
		{name: "complete", status: batchv1.JobStatus{Succeeded: 1, Conditions: []batchv1.JobCondition{complete}}, ready: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newPreUpgradeSnapshotCluster()
			cluster.Generation = 1
			job := newPreUpgradeSnapshotJob(cluster, tc.status)
			job.Name = snapshotJobPrefix(cluster) + "1"
			manager := newPreUpgradeSnapshotManager(cluster, job)
			reserveTestSnapshot(t, manager, cluster)
			name, ready, err := manager.prepareRollingSnapshot(t.Context(), testLogger(), cluster)
			require.NoError(t, err)
			require.Equal(t, tc.ready, ready)
			if tc.ready {
				require.Equal(t, job.Name, name)
			} else {
				require.Empty(t, name)
			}
			p := cluster.Status.RollingPreparation()
			require.Equal(t, string(job.UID), p.SnapshotUID)
			require.Equal(t, tc.ready, p.SnapshotComplete)
		})
	}
}

func TestRollingSnapshotRejectsChangedWorkerOnRestart(t *testing.T) {
	ctx := t.Context()
	c := newPreUpgradeSnapshotCluster()
	first := newPreUpgradeSnapshotManager(c)
	reserveTestSnapshot(t, first, c)
	_, ready, err := first.prepareRollingSnapshot(ctx, testLogger(), c)
	require.NoError(t, err)
	require.False(t, ready)
	require.NoError(t, first.reader.Get(ctx, client.ObjectKeyFromObject(c), c))
	p := c.Status.RollingPreparation().DeepCopy()
	require.NotEmpty(t, p.SnapshotUID)

	// A restarted controller has only the persisted reservation. A missing
	// Job and a different successful Job at that name must both block release.
	m := newPreUpgradeSnapshotManager(c)
	m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
	check := func() {
		t.Helper()
		name, ready, err := m.prepareRollingSnapshot(ctx, testLogger(), c)
		require.ErrorContains(t, err, "missing or replaced")
		require.Empty(t, name)
		require.False(t, ready)
		require.ErrorContains(t, m.releaseIdleUpgradeLock(ctx, testLogger(), c), "missing or replaced")
		require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(c), c))
		require.Equal(t, p, c.Status.RollingPreparation())
		require.NotNil(t, c.Status.OperationLock)
	}
	check()
	job := newPreUpgradeSnapshotJob(c, batchv1.JobStatus{
		Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
	})
	job.Name, job.UID = p.SnapshotJob, "recreated-snapshot-job"
	job.Spec.TTLSecondsAfterFinished = ptr.To(int32(60))
	require.NoError(t, m.client.Create(ctx, job))
	check()
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(job), job))
	require.Equal(t, ptr.To(int32(60)), job.Spec.TTLSecondsAfterFinished)
}

func TestVersionSnapshotRetryBudgetSurvivesRestart(t *testing.T) {
	ctx := t.Context()
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Generation = 7
	m := newPreUpgradeSnapshotManager(cluster)
	reserveTestSnapshot(t, m, cluster)
	_, complete, err := m.prepareRollingSnapshot(ctx, testLogger(), cluster)
	require.NoError(t, err)
	require.False(t, complete)
	job, err := m.preparedSnapshot(ctx, cluster, cluster.Status.RollingPreparation())
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, ptr.To(int32(upgrade.DefaultMaxPreUpgradeBackupRetries)), job.Spec.BackoffLimit)
	require.Nil(t, job.Spec.TTLSecondsAfterFinished)
	job.ResourceVersion = ""
	job.UID = "snapshot"
	job.Status.Failed = 1
	m = newPreUpgradeSnapshotManager(cluster, job)
	m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
	_, complete, err = m.prepareRollingSnapshot(ctx, testLogger(), cluster)
	require.NoError(t, err)
	require.False(t, complete, "a Pod failure does not settle a retrying Job")
	current, err := m.preparedSnapshot(ctx, cluster, cluster.Status.RollingPreparation())
	require.NoError(t, err)
	require.NotNil(t, current)
	require.Equal(t, job.UID, current.UID)
	current.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	require.NoError(t, m.client.Status().Update(ctx, current))
	for range 2 {
		_, complete, err = m.prepareRollingSnapshot(ctx, testLogger(), cluster)
		require.ErrorContains(t, err, job.Name)
		require.False(t, complete)
		retained, err := m.preparedSnapshot(ctx, cluster, cluster.Status.RollingPreparation())
		require.NoError(t, err)
		require.NotNil(t, retained)
		require.Equal(t, job.UID, retained.UID)
	}
	// An explicit retry and the replacement reservation precede any attempt
	// to change the old Job's cleanup timer.
	current.Spec.TTLSecondsAfterFinished = ptr.To(int32(60))
	require.NoError(t, m.client.Update(ctx, current))
	cluster.Generation++
	cluster.Spec.Upgrade.Requests = &openbaov1alpha1.UpgradeRequestConfig{Retry: "storage-repaired"}
	reserveTestSnapshot(t, m, cluster)
	_, complete, err = m.prepareRollingSnapshot(ctx, testLogger(), cluster)
	require.NoError(t, err)
	require.False(t, complete)
	next, err := m.preparedSnapshot(ctx, cluster, cluster.Status.RollingPreparation())
	require.NoError(t, err)
	require.NotNil(t, next)
	require.NotEqual(t, job.Name, next.Name)
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(current), current))
	require.Equal(t, ptr.To(int32(60)), current.Spec.TTLSecondsAfterFinished)
}

func servingSnapshotVoters(cluster *openbaov1alpha1.OpenBaoCluster) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: rollingTestPool(cluster),
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(cluster.Spec.Replicas)},
		Status:     appsv1.StatefulSetStatus{Replicas: cluster.Spec.Replicas, CurrentReplicas: cluster.Spec.Replicas, ReadyReplicas: cluster.Spec.Replicas, CurrentRevision: "serving", UpdateRevision: "serving"},
	}

}

func readySnapshotManager(cluster *openbaov1alpha1.OpenBaoCluster, objects ...client.Object) *Manager {
	objects = append(objects, testClusterCASecret(cluster))
	for i := range int(cluster.Spec.Replicas) {
		objects = append(objects, readyRollingTestPod(cluster, i, i == 0))
	}
	m := newPreUpgradeSnapshotManager(cluster, objects...)
	m.clientFactory = rollingTestClientFactory()
	m.WithVoterRolloutGuard(renderingRetryGuard{}).WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))

	return m
}

func TestRollingUpgradeRequiresAnAssessedWorkload(t *testing.T) {
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Generation = 7
	m := readySnapshotManager(cluster, servingSnapshotVoters(cluster))
	ctx := t.Context()
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	result, err := m.Reconcile(ctx, testLogger(), cluster)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	jobs := &batchv1.JobList{}
	require.NoError(t, m.reader.List(ctx, jobs))
	require.Empty(t, jobs.Items, "no assessment authorizes a snapshot")
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Nil(t, cluster.Status.OperationLock)
	require.Nil(t, cluster.Status.Upgrade)
}

func TestPreUpgradeSnapshotBlocksUpgradeInitialization(t *testing.T) {
	for _, tc := range []struct {
		name        string
		state       batchv1.JobConditionType
		unprepared  bool
		legacyImage bool
	}{
		{name: "running"},
		{name: "same version image change", legacyImage: true, state: batchv1.JobComplete},
		{name: "same version snapshot still running during a hold", legacyImage: true, unprepared: true},
		{name: "stale image during a storage hold", legacyImage: true, unprepared: true, state: batchv1.JobComplete},
		{name: "failed", state: batchv1.JobFailed},
		{name: "complete", state: batchv1.JobComplete},
		{name: "workload blocked", state: batchv1.JobComplete, unprepared: true},
		{name: "running snapshot retains reservation during storage hold", unprepared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newPreUpgradeSnapshotCluster()
			cluster.Generation = 7
			if tc.legacyImage {
				cluster.Status.CurrentVersion = cluster.Spec.Version
			}
			if tc.unprepared {
				cluster.Status.OperationLock = heldUpgradeLock()
			}
			sts := servingSnapshotVoters(cluster)
			if tc.legacyImage && tc.unprepared && tc.state != "" {
				sts.Annotations = map[string]string{constants.AnnotationVoterDigestSource: "old", constants.AnnotationClusterGeneration: "6"}
			}
			status := batchv1.JobStatus{Active: 1}
			if tc.state != "" {
				status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: tc.state, Status: corev1.ConditionTrue}}}
			}
			job := newPreUpgradeSnapshotJob(cluster, status)
			job.Name = snapshotJobPrefix(cluster) + "7"
			m := readySnapshotManager(cluster, sts, job)
			var publishes int
			next := portworkload.UpgradeCandidate{Voters: sts, TargetHash: "target"}
			if !tc.unprepared {
				next.Publish = func(_ context.Context, _ logr.Logger, current *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
					require.NotNil(t, current.Status.OperationLock)
					require.Nil(t, current.Status.Upgrade)
					publishes++
					return recon.Result{RequeueAfter: time.Second}, nil
				}
			}
			require.NoError(t, m.reader.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
			result, err := m.WithCandidate(&next).Reconcile(t.Context(), testLogger(), cluster)
			if tc.state == batchv1.JobFailed {
				require.ErrorContains(t, err, "failed for generation")
			} else {
				require.NoError(t, err)
				require.Positive(t, result.RequeueAfter)
			}
			require.Nil(t, cluster.Status.Upgrade, "wait for publication before opening a checkpoint")
			require.NoError(t, m.reader.Get(t.Context(), client.ObjectKeyFromObject(job), job))
			require.Nil(t, job.Spec.TTLSecondsAfterFinished, "keep the snapshot until publication is acknowledged")
			require.Equal(t, tc.state == batchv1.JobComplete && !tc.unprepared, publishes == 1)
			if tc.unprepared {
				require.Equal(t, tc.state == "", cluster.Status.OperationLock != nil, "hold the reservation only while the current snapshot runs")
			}
		})
	}
}

func testExplicitEgressRule() networkingv1.NetworkPolicyEgressRule {
	port := intstr.FromInt32(443)
	return networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{
			{
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"kubernetes.io/metadata.name": "objectstore",
					},
				},
			},
		},
		Ports: []networkingv1.NetworkPolicyPort{
			{
				Protocol: ptr.To(corev1.ProtocolTCP),
				Port:     &port,
			},
		},
	}
}

// Include the independent collection pass for tests that exercise Job retirement.
func (m *Manager) snapshotRunner() upgrade.Runner {
	return upgrade.Runner{
		Strategy: upgrade.NewStrategyTransitionManager(nil),
		Rolling:  m.Reconcile, CollectSnapshots: m.ScheduleSnapshotCleanup, Mutate: m.adminOpsMutator,
	}
}

func TestSupersededPrefixSnapshotsRegainCleanup(t *testing.T) {
	ctx := t.Context()
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Generation = 6
	cluster.Spec.Version = cluster.Status.CurrentVersion
	job := func(suffix string) *batchv1.Job {
		j := newPreUpgradeSnapshotJob(cluster, batchv1.JobStatus{})
		j.Name = "pre-upgrade-backup-test-cluster-gen" + suffix
		return j
	}
	running, failed, finished := job("1"), job("2"), job("3")
	failed.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	finished.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	foreign, other, configured := job("4"), job("02"), job("5")
	foreign.OwnerReferences[0].UID = "previous-cluster"
	// A legacy Job can wait for scheduling with a TTL but no deadline.
	configured.Spec.TTLSecondsAfterFinished = ptr.To(int32(12))
	current, newer := job("6"), job("7")
	m := newPreUpgradeSnapshotManager(cluster, running, failed, finished, foreign, other, configured, current, newer)
	for range 2 {
		_, err := m.snapshotRunner().Reconcile(ctx, testLogger(), cluster)
		require.NoError(t, err)
	}
	for _, j := range []*batchv1.Job{running, failed, finished, current, newer, foreign, other, configured} {
		live := &batchv1.Job{}
		require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(j), live))
		want := j.Spec.TTLSecondsAfterFinished
		if j == running || j == failed || j == finished {
			want = ptr.To(int32(3600))
		}
		require.Equal(t, want, live.Spec.TTLSecondsAfterFinished, j.Name)
		if j == running || j == configured {
			require.Equal(t, ptr.To(int64(1)), live.Spec.ActiveDeadlineSeconds, j.Name)
		} else {
			require.Nil(t, live.Spec.ActiveDeadlineSeconds, j.Name)
		}
	}
}

func TestSupersededSnapshotCleanupDoesNotHoldUpgradeLock(t *testing.T) {
	for _, failure := range []string{"list", "patch"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			cluster := newPreUpgradeSnapshotCluster()
			cluster.Generation = 3
			cluster.Spec.Version = cluster.Status.CurrentVersion
			cluster.Status.OperationLock = heldUpgradeLock()
			old := newPreUpgradeSnapshotJob(cluster, batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}})
			old.Name = snapshotJobPrefix(cluster) + "1"
			other := old.DeepCopy()
			other.Name = snapshotJobPrefix(cluster) + "2"
			m := newPreUpgradeSnapshotManager(cluster, old, other)
			live, ok := m.client.(client.WithWatch)
			require.True(t, ok)
			var blocked bool
			m.client = interceptor.NewClient(live, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, jobs := list.(*batchv1.JobList); jobs && failure == "list" {
						blocked = true
						return apierrors.NewServiceUnavailable("Job cache unavailable")
					}
					return c.List(ctx, list, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if obj.GetName() == old.Name && failure == "patch" {
						blocked = true
						return apierrors.NewServiceUnavailable("old Job update unavailable")
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			})

			result, err := m.snapshotRunner().Reconcile(ctx, testLogger(), cluster)
			require.True(t, blocked)
			require.NoError(t, err)
			require.Equal(t, constants.RequeueShort, result.RequeueAfter, "observe the lock release before the longer collection retry")
			result, err = m.snapshotRunner().Reconcile(ctx, testLogger(), cluster)
			require.NoError(t, err)
			require.Equal(t, time.Minute, result.RequeueAfter)
			require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
			require.Nil(t, cluster.Status.OperationLock)
			if failure == "patch" {
				require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(other), other))
				require.NotNil(t, other.Spec.TTLSecondsAfterFinished)
			}

			m.client = live
			result, err = m.snapshotRunner().Reconcile(ctx, testLogger(), cluster)
			require.NoError(t, err)
			require.Zero(t, result.RequeueAfter)
			require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(old), old))
			require.NotNil(t, old.Spec.TTLSecondsAfterFinished)
		})
	}
}

func TestPrefixSnapshotSurvivesReconciliation(t *testing.T) {
	const succeeded = "succeeded"
	for _, outcome := range []string{"created", "failed", "legacy", succeeded} {
		t.Run(outcome, func(t *testing.T) {
			ctx := t.Context()
			cluster := newPreUpgradeSnapshotCluster()
			cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
			m := newPreUpgradeSnapshotManager(cluster)
			reserveTestSnapshot(t, m, cluster)
			_, complete, err := m.prepareRollingSnapshot(ctx, testLogger(), cluster)
			require.NoError(t, err)
			require.False(t, complete)
			key := client.ObjectKey{Namespace: cluster.Namespace, Name: m.backupJobName(cluster)}
			job := &batchv1.Job{}
			require.NoError(t, m.client.Get(ctx, key, job))
			if outcome == "created" {
				require.Nil(t, job.Spec.TTLSecondsAfterFinished, "keep the Job until the controller saves its result")
				return
			}

			// Start a fresh controller with only the Job and cluster from the API.
			require.Equal(t, string(job.UID), cluster.Status.RollingPreparation().SnapshotUID)
			job.ResourceVersion = ""
			job.Spec.TTLSecondsAfterFinished = nil
			old := metav1.NewTime(time.Now().Add(-2 * time.Hour))
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: old}}
			job.Status.Failed = 1
			if outcome == "legacy" {
				job.Spec.TTLSecondsAfterFinished = ptr.To(int32(3600))
			}
			if outcome == succeeded {
				job.Status = batchv1.JobStatus{Succeeded: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}, CompletionTime: &old}
			}
			m = newPreUpgradeSnapshotManager(cluster, job)
			m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
			for range 3 {
				_, complete, err = m.prepareRollingSnapshot(ctx, testLogger(), cluster)
				if outcome == succeeded {
					require.NoError(t, err)
					require.True(t, complete)
				} else {
					require.ErrorContains(t, err, key.Name)
					require.False(t, complete)
				}
				current := &batchv1.Job{}
				require.NoError(t, m.client.Get(ctx, key, current))
				require.Equal(t, job.UID, current.UID)
				require.Nil(t, current.Spec.TTLSecondsAfterFinished, "observing success does not persist the checkpoint")
			}
			if outcome == succeeded {
				return
			}
			cluster.Generation++
			cluster.Spec.Upgrade.Requests = &openbaov1alpha1.UpgradeRequestConfig{Retry: "storage-repaired"}
			reserveTestSnapshot(t, m, cluster)
			_, complete, err = m.prepareRollingSnapshot(ctx, testLogger(), cluster)
			require.NoError(t, err)
			require.False(t, complete)
			key.Name = m.backupJobName(cluster)
			require.NoError(t, m.client.Get(ctx, key, &batchv1.Job{}))
		})
	}
}

func snapshotVoters(cluster *openbaov1alpha1.OpenBaoCluster, partition int32) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Name: cluster.Name, Namespace: cluster.Namespace, UID: "voters",
		Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID), constants.AnnotationClusterGeneration: "2"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))},
	}, Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(3)), UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
		Type: appsv1.RollingUpdateStatefulSetStrategyType, RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: &partition},
	}}}
}

func TestLateSnapshotAdoptsGenerationJob(t *testing.T) {
	t.Parallel()
	ctx, logger := t.Context(), testLogger()
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Generation = 2
	cluster.Status.OperationLock = heldUpgradeLock()
	cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
		ExecutionID: "previous-generation", FromVersion: cluster.Status.CurrentVersion,
		TargetVersion: cluster.Spec.Version, CurrentPartition: 3, Inputs: ptr.To(portworkload.RollingInputsFor(cluster).RollingUpgradeInputs),
	}
	cluster.Spec.Version = revisedUpgradeTarget
	old := newPreUpgradeSnapshotJob(cluster, batchv1.JobStatus{})
	old.Name = "pre-upgrade-backup-test-cluster-gen2"
	old.UID = "snapshot-first"
	old.Labels = snapshotLabels(cluster)
	m := newPreUpgradeSnapshotManager(withoutUpgradeStatus(cluster), snapshotVoters(cluster, 3), old)
	m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
	seedUpgradeStatus(t, m.client, cluster)
	for _, count := range []int32{0, 1} {
		job := &batchv1.Job{}
		require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(old), job))
		job.Status.Active = count
		require.NoError(t, m.client.Status().Update(ctx, job))
		name, ready, err := m.prepareRollingSnapshot(ctx, logger, cluster)
		require.NoError(t, err)
		require.False(t, ready)
		require.Empty(t, name)
		require.NoError(t, m.ScheduleSnapshotCleanup(ctx, cluster))
		jobs := &batchv1.JobList{}
		require.NoError(t, m.client.List(ctx, jobs))
		require.Len(t, jobs.Items, 1)
		require.Equal(t, old.UID, jobs.Items[0].UID)
		require.Nil(t, jobs.Items[0].Spec.ActiveDeadlineSeconds)
	}
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(old), old))
	old.Status = batchv1.JobStatus{Succeeded: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
	require.NoError(t, m.client.Status().Update(ctx, old))
	name, ready, err := m.prepareRollingSnapshot(ctx, logger, cluster)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, old.Name, name)
	require.NoError(t, m.recordResumedSnapshot(ctx, cluster, name))
	require.NoError(t, m.ScheduleSnapshotCleanup(ctx, cluster))
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(old), old))
	require.NotNil(t, old.Spec.TTLSecondsAfterFinished)
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	cluster.Status.CurrentVersion = cluster.Status.Upgrade.TargetVersion
	cluster.Status.Upgrade = nil
	require.NoError(t, m.client.Status().Update(ctx, cluster))

	// The second snapshot must survive deletion of the first Job.
	reserveTestSnapshot(t, m, cluster)
	name, ready, err = m.prepareRollingSnapshot(ctx, logger, cluster)
	require.NoError(t, err)
	require.False(t, ready)
	require.Empty(t, name)
	jobs := &batchv1.JobList{}
	require.NoError(t, m.client.List(ctx, jobs))
	require.Len(t, jobs.Items, 2)
	require.NoError(t, m.client.Delete(ctx, old))
	name, ready, err = m.prepareRollingSnapshot(ctx, logger, cluster)
	require.NoError(t, err)
	require.False(t, ready)
	require.Empty(t, name)
	require.NoError(t, m.client.List(ctx, jobs))
	require.Len(t, jobs.Items, 1)
	second := &jobs.Items[0]
	require.NotEqual(t, old.Name, second.Name)
	second.Status = old.Status
	require.NoError(t, m.client.Status().Update(ctx, second))
	name, ready, err = m.prepareRollingSnapshot(ctx, logger, cluster)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, second.Name, name)
}

func TestLateSnapshotLegacyReceipt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Generation = 2
	job := newPreUpgradeSnapshotJob(cluster, batchv1.JobStatus{Succeeded: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}})
	job.Name = "pre-upgrade-backup-test-cluster-gen2"
	cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
		FromVersion: cluster.Status.CurrentVersion, TargetVersion: cluster.Spec.Version, CurrentPartition: 2,
		PreUpgradeSnapshotJobName: job.Name,
	}
	m := newPreUpgradeSnapshotManager(cluster, job)
	for range 2 {
		name, ready, err := m.prepareRollingSnapshot(ctx, testLogger(), cluster)
		require.NoError(t, err)
		require.True(t, ready)
		require.Equal(t, job.Name, name)
		require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(job), job))
		require.Equal(t, m.backupJobName(cluster), job.Annotations[constants.AnnotationSnapshotTransition])
	}
	job.Annotations[constants.AnnotationSnapshotTransition] = "another-transition"
	require.NoError(t, m.client.Update(ctx, job))
	_, conflictReady, conflictErr := m.prepareRollingSnapshot(ctx, testLogger(), cluster)
	require.ErrorContains(t, conflictErr, "different transition")
	require.False(t, conflictReady)

	require.NoError(t, m.client.Delete(ctx, job))
	name, ready, err := m.prepareRollingSnapshot(ctx, testLogger(), cluster)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, job.Name, name, "the receipt outlives the Job")
}

func TestCompletedLegacySnapshotCannotAuthorizeQueuedVersion(t *testing.T) {
	t.Parallel()
	ctx, logger := t.Context(), testLogger()
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Generation = 2
	completed := metav1.Now()
	old := newPreUpgradeSnapshotJob(cluster, batchv1.JobStatus{Succeeded: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}})
	old.Name = snapshotJobPrefix(cluster) + "2"
	old.Labels = snapshotLabels(cluster)
	old.UID = "completed-first"
	cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
		ExecutionID: "previous-generation", FromVersion: cluster.Status.CurrentVersion,
		TargetVersion: cluster.Spec.Version, CompletedAt: &completed,
		PreUpgradeSnapshotJobName: old.Name,
	}
	cluster.Status.CurrentVersion = cluster.Spec.Version
	cluster.Spec.Version = revisedUpgradeTarget
	m := newPreUpgradeSnapshotManager(withoutUpgradeStatus(cluster), old)
	m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
	seedUpgradeStatus(t, m.client, cluster)
	live, ok := m.client.(client.WithWatch)
	require.True(t, ok)
	m.client = interceptor.NewClient(live, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetName() == old.Name {
				return apierrors.NewConflict(batchv1.Resource("jobs"), old.Name, nil)
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	_, err := m.Reconcile(ctx, logger, cluster)
	require.True(t, apierrors.IsConflict(err), "expected Job conflict, got %v", err)
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.NotNil(t, cluster.Status.Upgrade)
	require.Equal(t, old.Name, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
	m.client = live
	_, err = m.Reconcile(ctx, logger, cluster)
	require.NoError(t, err)
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Nil(t, cluster.Status.Upgrade)
	// The unexpired first Job still has the name used by a fresh request.
	next := resumedSnapshotPrefix(cluster, nil) + "2"
	reserveTestSnapshot(t, m, cluster)
	name, ready, err := m.prepareRollingSnapshot(ctx, logger, cluster)
	require.NoError(t, err)
	require.False(t, ready, "a queued upgrade needs a distinct recovery point")
	require.Empty(t, name)
	job := &batchv1.Job{}
	require.NoError(t, m.client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: next}, job))
	require.NotEqual(t, old.Name, job.Name)
	job.Status = old.Status
	require.NoError(t, m.client.Status().Update(ctx, job))
	name, ready, err = m.prepareRollingSnapshot(ctx, logger, cluster)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, job.Name, name)
}

func TestQueuedVersionNeedsItsOwnSnapshot(t *testing.T) {
	ctx, logger := t.Context(), testLogger()
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Generation = 2
	cluster.Status.OperationLock = heldUpgradeLock()
	cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
		ExecutionID: "accepted-a", FromVersion: cluster.Status.CurrentVersion,
		TargetVersion: cluster.Spec.Version, CurrentPartition: 3, Inputs: ptr.To(portworkload.RollingInputsFor(cluster).RollingUpgradeInputs),
	}
	// After A starts without a snapshot, one edit queues B and enables snapshots.
	cluster.Spec.Version = revisedUpgradeTarget
	sts := snapshotVoters(cluster, 3)
	m := newPreUpgradeSnapshotManager(withoutUpgradeStatus(cluster), sts)
	m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
	seedUpgradeStatus(t, m.client, cluster)
	finish := func(target *openbaov1alpha1.OpenBaoCluster) string {
		t.Helper()
		if target.Status.Upgrade == nil {
			require.NoError(t, m.WithCandidate(publishedCandidate(t, sts)).acceptPreparation(ctx, target))
		}
		_, ready, err := m.prepareRollingSnapshot(ctx, logger, target)
		require.NoError(t, err)
		require.False(t, ready, "a previous transition cannot authorize the next release")
		key := client.ObjectKey{Namespace: cluster.Namespace, Name: m.backupJobName(target)}
		job := &batchv1.Job{}
		require.NoError(t, m.client.Get(ctx, key, job))
		require.Nil(t, job.Spec.TTLSecondsAfterFinished)
		job.Status = batchv1.JobStatus{Succeeded: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
		require.NoError(t, m.client.Status().Update(ctx, job))
		name, ready, err := m.prepareRollingSnapshot(ctx, logger, target)
		require.NoError(t, err)
		require.True(t, ready)
		require.Equal(t, job.Name, name)
		return name
	}
	first := finish(cluster)
	wrong := cluster.DeepCopy()
	wrong.Status.SetRollingPreparation(nil)
	wrong.Status.Upgrade.FromVersion = "2.4.0"
	wrong.Status.Upgrade.PreUpgradeSnapshotJobName = first
	_, ready, err := m.prepareRollingSnapshot(ctx, logger, wrong)
	require.ErrorContains(t, err, "invalid pre-upgrade snapshot")
	require.False(t, ready)
	require.NoError(t, m.recordResumedSnapshot(ctx, cluster, first))
	require.NoError(t, m.ScheduleSnapshotCleanup(ctx, cluster))

	// A completes. Both the new target and its generation are unchanged.
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	cluster.Status.CurrentVersion = cluster.Status.Upgrade.TargetVersion
	cluster.Status.Upgrade = nil
	require.NoError(t, m.client.Status().Update(ctx, cluster))
	second := finish(cluster)
	require.NotEqual(t, first, second)
	previous := &batchv1.Job{}
	require.NoError(t, m.client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: first}, previous))
	require.NotNil(t, previous.Spec.TTLSecondsAfterFinished)
}

func TestRollingSnapshotCheckpointOnResume(t *testing.T) {
	for _, name := range []string{"prefix", "version"} {
		t.Run(name, func(t *testing.T) {
			cluster := newPreUpgradeSnapshotCluster()
			if name == "prefix" {
				cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
			}
			checkSnapshotCheckpoint(t, cluster)
		})
	}
}

func checkSnapshotCheckpoint(t *testing.T, cluster *openbaov1alpha1.OpenBaoCluster) {
	t.Helper()
	ctx := t.Context()
	cluster.Generation = 2
	cluster.Status.OperationLock = heldUpgradeLock()
	cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
		ExecutionID: "original", TargetVersion: cluster.Spec.Version, FromVersion: cluster.Status.CurrentVersion, CurrentPartition: 3,
	}
	if cluster.Spec.Version != "v"+cluster.Status.CurrentVersion {
		cluster.Status.Upgrade.Inputs = ptr.To(attemptInputs(cluster, 3))
	}
	job := newPreUpgradeSnapshotJob(cluster, batchv1.JobStatus{Succeeded: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}})
	job.Name = (&Manager{}).backupJobName(cluster)
	m := newPreUpgradeSnapshotManager(withoutUpgradeStatus(cluster), job, snapshotVoters(cluster, 3))
	m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
	seedUpgradeStatus(t, m.client, cluster)
	name, ready, err := m.prepareRollingSnapshot(ctx, testLogger(), cluster)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, job.Name, name)

	// A stale observation cannot store the receipt for a different execution
	// or arm the TTL before the winning controller saves its result.
	stale := cluster.DeepCopy()
	stale.Status.Upgrade.ExecutionID = "previous"
	require.Error(t, m.recordResumedSnapshot(ctx, stale, name))
	require.NoError(t, m.ScheduleSnapshotCleanup(ctx, stale))
	key := client.ObjectKeyFromObject(job)
	require.NoError(t, m.client.Get(ctx, key, job))
	require.Nil(t, job.Spec.TTLSecondsAfterFinished)
	require.ErrorContains(t, confirmSnapshotCheckpoint(&cluster.Status, name), "matching OpenBaoCluster CRD")

	// A restart can observe a different publication after the Job completes.
	// The receipt belongs to the accepted template on the original pool.
	voters := snapshotVoters(cluster, 3)
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(voters), voters))
	accepted := voters.Spec.Template.DeepCopy()
	voters.Spec.Template.Labels = map[string]string{"test": "different"}
	require.NoError(t, m.client.Update(ctx, voters))
	require.ErrorIs(t, m.recordResumedSnapshot(ctx, cluster, name), errPartitionRetry)
	require.Empty(t, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
	require.NotNil(t, cluster.Status.RollingPreparation())
	voters.Spec.Template = *accepted
	require.NoError(t, m.client.Update(ctx, voters))

	// A receipt alone cannot authorize continuation if the API drops the
	// accepted inputs while storing it.
	if cluster.Status.Upgrade.Inputs != nil {
		m.WithAdminOpsStatusMutator(func(_ context.Context, obj *openbaov1alpha1.OpenBaoCluster,
			mutate func(*openbaov1alpha1.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
			require.NoError(t, mutate(obj))
			obj.Status.Upgrade.Inputs = nil
			return nil
		})
		require.ErrorContains(t, m.recordResumedSnapshot(ctx, cluster.DeepCopy(), name), "attempt changed")
		m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
	}

	require.NoError(t, m.recordResumedSnapshot(ctx, cluster, name))
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Equal(t, job.Name, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
	require.NoError(t, m.ScheduleSnapshotCleanup(ctx, cluster))
	require.NoError(t, m.client.Get(ctx, key, job))
	require.Equal(t, ptr.To(int32(3600)), job.Spec.TTLSecondsAfterFinished)

	// Retrying the same rollout after a spec edit still uses the original
	// recovery point, even when the successful Job has expired.
	cluster.Generation++
	clearUpgradeFailureForRetry(cluster)
	cluster.Status.Upgrade.ExecutionID = "retry"
	m = newPreUpgradeSnapshotManager(cluster)
	name, ready, err = m.prepareRollingSnapshot(ctx, testLogger(), cluster)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, job.Name, name)
	require.NoError(t, m.recordResumedSnapshot(ctx, cluster, name))
	jobs := &batchv1.JobList{}
	require.NoError(t, m.client.List(ctx, jobs))
	require.Empty(t, jobs.Items)

	cluster.Status.Upgrade.PreUpgradeSnapshotJobName = snapshotJobPrefix(cluster) + "4"
	_, ready, err = m.prepareRollingSnapshot(ctx, testLogger(), cluster)
	require.ErrorContains(t, err, "invalid pre-upgrade snapshot")
	require.False(t, ready)

	// Retargeting retires the checkpoint. A new request must still wait.
	cluster.Status.Upgrade = nil
	reserveTestSnapshot(t, m, cluster)
	_, ready, err = m.prepareRollingSnapshot(ctx, testLogger(), cluster)
	require.NoError(t, err)
	require.False(t, ready)
	require.NoError(t, m.client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: snapshotJobPrefix(cluster) + "3"}, job))
	require.Nil(t, job.Spec.TTLSecondsAfterFinished)
}

func retrySnapshotVoters(cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet) []client.Object {
	objects := make([]client.Object, 1, 4)
	objects[0] = sts
	for ordinal := range 3 {
		pod := readyRollingTestPod(cluster, ordinal, ordinal == 2)
		pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.CurrentRevision
		pod.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: constants.GetOpenBaoImage(cluster.Status.CurrentVersion)}}
		objects = append(objects, pod)
	}
	adoptRetryResetObjects(cluster, sts, objects[1:]...)
	return objects
}

func TestPrefixRetrySnapshotBeforeVoterReset(t *testing.T) {
	for _, tc := range []struct {
		name               string
		partition          int32
		enableAfterRestart bool
		planWritten        bool
		legacyHold         bool
	}{
		{name: "unreleased", partition: 3},
		{name: "legacy hold without partition history", partition: 2, legacyHold: true},
		{name: "released before the failed checkpoint", partition: 2},
		{name: "enabled after retry preparation", partition: 3, enableAfterRestart: true},
		{name: "enabled after planning before deletion", partition: 3, enableAfterRestart: true, planWritten: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := newPreUpgradeSnapshotCluster()
			cluster.Generation = 2
			cluster.Spec.Upgrade.PreUpgradeSnapshot = !tc.enableAfterRestart
			cluster.Spec.Profile = openbaov1alpha1.ProfileDevelopment
			cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
			cluster.Spec.Upgrade.Requests = &openbaov1alpha1.UpgradeRequestConfig{Retry: "retry-1"}
			cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
				ExecutionID: "original", TargetVersion: cluster.Spec.Version, FromVersion: cluster.Status.CurrentVersion,
				CurrentPartition: 3, Failure: &openbaov1alpha1.ControllerErrorStatus{Reason: upgrade.ReasonStepDownTimeout},
			}
			sts := snapshotVoters(cluster, tc.partition)
			if tc.legacyHold {
				// An older controller discarded the lowered partition before
				// it reset any voter or saved a plan.
				sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
				sts.Annotations[constants.AnnotationVoterRetryHold] = voterRetryHoldValue
			}
			sts.Generation = 1 // The StatefulSet controller has not caught up yet.
			image := constants.GetOpenBaoImage(cluster.Spec.Version)
			sts.Annotations[constants.AnnotationResolvedMainImage] = image
			sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: image}}
			sts.Status.CurrentRevision, sts.Status.UpdateRevision = "original", "new"
			// A lowered partition authorizes a replacement even if all
			// Pods are still on the original revision.
			voters := retrySnapshotVoters(cluster, sts)
			m := newPreUpgradeSnapshotManager(withoutUpgradeStatus(cluster), voters...)
			m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
			seedUpgradeStatus(t, m.client, cluster)
			reload := func() {
				t.Helper()
				require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
				require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
				require.NotNil(t, cluster.Status.Upgrade.Failure)
				require.NotEmpty(t, upgrade.PendingRequests(cluster).Retry)
			}
			if tc.enableAfterRestart {
				// Stop the first retry before the StatefulSet controller observes
				// the target. No voter has been replaced or selected for reset.
				_, err := m.Reconcile(ctx, testLogger(), cluster)
				require.ErrorContains(t, err, "rendered retry target")
				reload()
				require.Empty(t, sts.Annotations[constants.AnnotationVoterRetryReset])
				require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(voters[1]), &corev1.Pod{}))
				require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
				sts.Status.ObservedGeneration = sts.Generation
				require.NoError(t, m.client.Status().Update(ctx, sts))
				if tc.planWritten {
					_, err = m.Reconcile(ctx, testLogger(), cluster)
					require.ErrorContains(t, err, "Raft voter rollout guard")
					reload()
					require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterRetryReset])
				}
				cluster.Generation++
				cluster.Spec.Upgrade.PreUpgradeSnapshot = true
				require.NoError(t, m.client.Update(ctx, cluster))
				sts.Annotations[constants.AnnotationClusterGeneration] = "3"
				require.NoError(t, m.client.Update(ctx, sts))
				reload()
			}
			before := sts.Spec.UpdateStrategy.DeepCopy()
			reset := sts.Annotations[constants.AnnotationVoterRetryReset]
			jobKey := client.ObjectKey{Namespace: cluster.Namespace, Name: m.backupJobName(cluster)}
			job := &batchv1.Job{}
			if tc.partition == 3 {
				for range 2 {
					outcome, err := m.Reconcile(ctx, testLogger(), cluster)
					reload()
					require.NoError(t, err)
					require.Equal(t, *before, sts.Spec.UpdateStrategy)
					require.Equal(t, reset, sts.Annotations[constants.AnnotationVoterRetryReset])
					require.Equal(t, constants.RequeueShort, outcome.RequeueAfter)
					require.Empty(t, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
					require.NoError(t, m.client.Get(ctx, jobKey, job))
				}
				job.Status = batchv1.JobStatus{Succeeded: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
				require.NoError(t, m.client.Status().Update(ctx, job))

				// A completed Job is insufficient until its receipt persists.
				m.WithAdminOpsStatusMutator(func(_ context.Context, obj *openbaov1alpha1.OpenBaoCluster,
					mutate func(*openbaov1alpha1.OpenBaoCluster) error, _ adminops.OwnershipPolicy) error {
					return mutate(obj.DeepCopy()) // Simulate a CRD that drops the receipt.
				})
				_, err := m.Reconcile(ctx, testLogger(), cluster)
				require.ErrorContains(t, err, "rolling preparation was not persisted")
				reload()
				require.False(t, cluster.Status.RollingPreparation().SnapshotComplete)
				require.Equal(t, *before, sts.Spec.UpdateStrategy)

				// Preserve the receipt but drop the transfer into active progress.
				persist := testAdminOpsMutator(m.client)
				m.WithAdminOpsStatusMutator(func(ctx context.Context, obj *openbaov1alpha1.OpenBaoCluster,
					mutate func(*openbaov1alpha1.OpenBaoCluster) error, policy adminops.OwnershipPolicy) error {
					if obj.Status.RollingPreparation().SnapshotComplete {
						return mutate(obj.DeepCopy())
					}
					return persist(ctx, obj, mutate, policy)
				})
				_, err = m.Reconcile(ctx, testLogger(), cluster)
				require.ErrorContains(t, err, "snapshot checkpoint was not persisted")
				reload()
				require.Empty(t, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
				require.Equal(t, *before, sts.Spec.UpdateStrategy)
				require.NoError(t, m.client.Get(ctx, jobKey, job))
				require.Nil(t, job.Spec.TTLSecondsAfterFinished)
				m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
			}
			_, err := m.Reconcile(ctx, testLogger(), cluster)
			reload()
			require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
			require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterRetryHold])
			if tc.legacyHold {
				require.NotContains(t, sts.Annotations, constants.AnnotationVoterRetryPartition)
			} else {
				require.NotEmpty(t, sts.Annotations[constants.AnnotationVoterRetryPartition])
			}
			if tc.enableAfterRestart {
				require.ErrorContains(t, err, "Raft voter rollout guard")
			} else {
				require.ErrorContains(t, err, "rendered retry target")
				require.Empty(t, sts.Annotations[constants.AnnotationVoterRetryReset])
				sts.Status.ObservedGeneration = sts.Generation
				require.NoError(t, m.client.Status().Update(ctx, sts))
			}
			if tc.partition == 3 {
				require.Equal(t, jobKey.Name, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
				require.NoError(t, m.client.Delete(ctx, job))
			} else {
				require.Empty(t, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
			}
			// Reaching the Raft check proves the retry can resume, even
			// when the successful snapshot Job has expired.
			_, err = m.Reconcile(ctx, testLogger(), cluster)
			require.ErrorContains(t, err, "Raft voter rollout guard")
			require.True(t, apierrors.IsNotFound(m.client.Get(ctx, jobKey, job)))
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(voters[1]), &corev1.Pod{}))
			if tc.partition < 3 && !tc.legacyHold {
				// Evidence from an earlier execution or another StatefulSet
				// cannot waive a snapshot for a new attempt.
				stale := cluster.Status.Upgrade.DeepCopy()
				stale.ExecutionID = "another-attempt"
				_, err = portworkload.VoterRetryStartedBeforeRelease(stale, sts)
				require.Error(t, err)
				replaced := sts.DeepCopy()
				replaced.UID = "replacement-voter-set"
				_, err = portworkload.VoterRetryStartedBeforeRelease(cluster.Status.Upgrade, replaced)
				require.Error(t, err)

				// OnDelete alone does not identify a retry in progress.
				reload()
				delete(sts.Annotations, constants.AnnotationVoterRetryHold)
				require.NoError(t, m.client.Update(ctx, sts))
				_, ready, err := m.prepareRollingSnapshot(ctx, testLogger(), cluster)
				require.ErrorIs(t, err, errPartitionRetry)
				require.False(t, ready)
			}
		})
	}
}

func TestPrefixRetrySnapshotOnEqualRevisions(t *testing.T) {
	ctx := t.Context()
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Generation = 2
	cluster.Spec.Profile = openbaov1alpha1.ProfileDevelopment
	cluster.Spec.Version = cluster.Status.CurrentVersion
	cluster.Spec.Upgrade.PreUpgradeSnapshot = false
	cluster.Spec.Upgrade.Requests = &openbaov1alpha1.UpgradeRequestConfig{Retry: "repair-voter"}
	cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
		ExecutionID: "attempt", TargetVersion: cluster.Spec.Version, CurrentPartition: 3,
		Failure: &openbaov1alpha1.ControllerErrorStatus{Reason: upgrade.ReasonPodNotReady},
	}
	sts := snapshotVoters(cluster, 3)
	image := constants.GetOpenBaoImage(cluster.Spec.Version)
	sts.Annotations[constants.AnnotationResolvedMainImage] = image
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: image}}
	sts.Status.CurrentRevision, sts.Status.UpdateRevision = "shared", "shared"
	objects := retrySnapshotVoters(cluster, sts)
	unready := objects[1].(*corev1.Pod)
	unready.Status.Conditions[0].Status = corev1.ConditionFalse
	cluster.Status.OperationLock = heldUpgradeLock()
	m := newPreUpgradeSnapshotManager(cluster, objects...)
	m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	require.NoError(t, m.holdVotersForRetry(ctx, cluster, sts))

	// A correction can restore the original template before any reset.
	held, err := m.snapshotSource(ctx, cluster)
	require.NoError(t, err)
	assert.NotNil(t, held, "the hold alone cannot prove a replacement")
	require.ErrorContains(t, m.resetRolloutPodsForRetry(ctx, testLogger(), cluster), "Raft voter rollout guard")
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	plan, found, err := readRetryResetPlan(sts)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []retryResetPod{{Name: unready.Name, UID: unready.UID}}, plan.Pods)

	cluster.Spec.Upgrade.PreUpgradeSnapshot = true
	require.NoError(t, m.client.Update(ctx, cluster))
	err = m.prepareFailedUpgradeRetry(ctx, testLogger(), cluster, upgrade.Requests(cluster).Retry)
	require.ErrorIs(t, err, errSnapshotPending)
	jobKey := client.ObjectKey{Namespace: cluster.Namespace, Name: m.backupJobName(cluster)}
	require.NoError(t, m.client.Get(ctx, jobKey, &batchv1.Job{}))

	// A replacement on the same revision still invalidates a late snapshot.
	require.NoError(t, m.client.Delete(ctx, unready))
	replacement := unready.DeepCopy()
	replacement.UID, replacement.ResourceVersion = "replaced-voter", ""
	require.NoError(t, m.client.Create(ctx, replacement))
	held, err = m.snapshotSource(ctx, cluster)
	require.NoError(t, err)
	require.Nil(t, held)
	require.ErrorContains(t, m.recordResumedSnapshot(ctx, cluster, jobKey.Name), "attempt changed")
	require.Empty(t, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
}

const replacementSnapshotVoterUID = "replacement-voter-uid"

type retrySnapshotCase struct {
	name          string
	replan        bool
	versionChange bool
	interrupted   bool
	reverted      bool
	invalidate    func(*retryResetPlan)
}

func TestPrefixRetrySnapshotAfterAnotherCorrection(t *testing.T) {
	for _, tc := range []retrySnapshotCase{
		{name: "replacement on the first correction"},
		{name: "replacement survives replanning", replan: true},
		{name: "version upgrade replanned after replacement", versionChange: true, replan: true},
		{name: "version upgrade replanned during recreation", versionChange: true, replan: true, interrupted: true},
		{name: "correction during recreation", interrupted: true},
		{name: "replan during recreation", interrupted: true, replan: true},
		{name: "restored template before another correction", interrupted: true, reverted: true},
		{name: "restored template observed before replanning", interrupted: true, replan: true, reverted: true},
		{name: "unselected voter", invalidate: func(p *retryResetPlan) { p.Pods = p.Pods[1:] }},
		{name: "original UID", invalidate: func(p *retryResetPlan) { p.Pods[0].UID = replacementSnapshotVoterUID }},
		{name: "another cluster", invalidate: func(p *retryResetPlan) { p.Context.Cluster = "different-cluster" }},
		{name: "another StatefulSet", invalidate: func(p *retryResetPlan) { p.Context.StatefulSet = "different-statefulset" }},
		{name: "another attempt", invalidate: func(p *retryResetPlan) { p.Context.Attempt = "different-attempt" }},
		{name: "missing plan revision", invalidate: func(p *retryResetPlan) { p.Context.Revision = "" }},
		{name: "invalid checkpoint", invalidate: func(p *retryResetPlan) { p.Pods[0].UID = "" }},
	} {
		t.Run(tc.name, tc.exerciseRetry)
	}
}

func (tc retrySnapshotCase) exerciseRetry(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Generation = 2
	cluster.Spec.Upgrade.PreUpgradeSnapshot = false
	if !tc.versionChange {
		cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
	}
	if tc.reverted {
		// A probe correction can restore the original template without changing the image.
		cluster.Spec.Version = cluster.Status.CurrentVersion
	}
	cluster.Spec.Upgrade.Requests = &openbaov1alpha1.UpgradeRequestConfig{Retry: "correct-probe"}
	cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
		ExecutionID: "attempt", TargetVersion: cluster.Spec.Version, CurrentPartition: 3,
		Failure: &openbaov1alpha1.ControllerErrorStatus{Reason: upgrade.ReasonStepDownTimeout},
	}
	sts := snapshotVoters(cluster, 3)
	image := constants.GetOpenBaoImage(cluster.Spec.Version)
	sts.Annotations[constants.AnnotationResolvedMainImage] = image
	sts.Spec.Template.Spec.Containers = []corev1.Container{{Name: constants.ContainerBao, Image: image}}
	sts.Status.CurrentRevision, sts.Status.UpdateRevision = "old", "first-correction"
	objects := retrySnapshotVoters(cluster, sts)
	m := newPreUpgradeSnapshotManager(cluster, objects...)
	retry := func() {
		t.Helper()
		require.ErrorContains(t, m.resetRolloutPodsForRetry(ctx, testLogger(), cluster), "Raft voter rollout guard")
		require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
	}
	retry()
	plan, found, err := readRetryResetPlan(sts)
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, plan.Pods, 3)
	held, err := m.snapshotSource(ctx, cluster)
	require.NoError(t, err)
	require.NotNil(t, held, "a plan alone cannot confirm a replacement")

	tc.replaceVoter(t, m, cluster, sts, plan)
	if tc.invalidate != nil {
		tc.invalidate(&plan)
		data, err := json.Marshal(plan)
		require.NoError(t, err)
		sts.Annotations[constants.AnnotationVoterRetryReset] = string(data)
		require.NoError(t, m.client.Update(ctx, sts))
	}
	if tc.interrupted && tc.replan {
		retry()
		saved, ok, err := readRetryResetPlan(sts)
		require.NoError(t, err)
		require.True(t, ok)
		require.True(t, saved.PriorReplacement)
	}
	sts.Status.UpdateRevision = "second-correction"
	require.NoError(t, m.client.Status().Update(ctx, sts))
	if tc.replan {
		retry()
	}
	cluster.Spec.Upgrade.PreUpgradeSnapshot = true
	for range 2 {
		name, ready, err := m.prepareRollingSnapshot(ctx, testLogger(), cluster)
		require.Empty(t, name)
		if tc.invalidate != nil {
			require.ErrorIs(t, err, errPartitionRetry)
			require.False(t, ready)
			break
		}
		require.NoError(t, err)
		require.True(t, ready, "a retry must not start a snapshot after replacing a voter")
		retry()
	}
	jobs := &batchv1.JobList{}
	require.NoError(t, m.client.List(ctx, jobs))
	require.Empty(t, jobs.Items)
	require.Empty(t, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
}

func (tc retrySnapshotCase) replaceVoter(t *testing.T, m *Manager, cluster *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, plan retryResetPlan) {
	t.Helper()
	ctx := t.Context()
	// Replace one Pod, then publish another correction before the
	// retry can reset the remaining voters.
	pod := &corev1.Pod{}
	require.NoError(t, m.client.Get(ctx, client.ObjectKey{Namespace: sts.Namespace, Name: plan.Pods[0].Name}, pod))
	if tc.interrupted && tc.replan {
		pod.Finalizers = []string{"test.kubebao.org/hold"}
		require.NoError(t, m.client.Update(ctx, pod))
	}
	require.NoError(t, m.client.Delete(ctx, pod))
	if tc.interrupted {
		// Workload publishes a new template while Kubernetes is recreating
		// the voter. A replan must retain the original UID across that gap.
		sts.Status.UpdateRevision = "intermediate"
		if tc.reverted {
			sts.Status.UpdateRevision = sts.Status.CurrentRevision
		}
		require.NoError(t, m.client.Status().Update(ctx, sts))
		if tc.replan {
			require.ErrorContains(t, m.resetRolloutPodsForRetry(ctx, testLogger(), cluster), "waiting for voter identity")
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(pod), pod))
			require.NotNil(t, pod.DeletionTimestamp)
			pod.Finalizers = nil
			require.NoError(t, m.client.Update(ctx, pod))
			pod.DeletionTimestamp = nil
			require.ErrorContains(t, m.resetRolloutPodsForRetry(ctx, testLogger(), cluster), "waiting for voter recreation")
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(sts), sts))
			saved, ok, err := readRetryResetPlan(sts)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, plan, saved)
		}
	}
	pod.UID, pod.ResourceVersion = replacementSnapshotVoterUID, ""
	pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
	pod.Spec.Containers[0].Image = constants.GetOpenBaoImage(cluster.Spec.Version)
	require.NoError(t, m.client.Create(ctx, pod))

}

// Model a restart between saving the successful Job UID and promoting its receipt.
func seedCompletedSnapshot(t *testing.T, c *openbaov1alpha1.OpenBaoCluster, sts *appsv1.StatefulSet, name string) {
	t.Helper()
	target, err := portworkload.RollingTarget(sts)
	require.NoError(t, err)
	c.Status.OperationLock = heldUpgradeLock()
	c.Status.SetRollingPreparation(&openbaov1alpha1.RollingPreparation{
		Attempt: snapshotAttempt(c), FromVersion: c.Status.Upgrade.FromVersion, TargetVersion: c.Status.Upgrade.TargetVersion,
		PoolUID: string(sts.UID), TargetHash: target, SnapshotJob: name, SnapshotUID: "observed", SnapshotComplete: true,
	})
}

func TestPrefixRetryRechecksLiveVotersBeforeRecordingSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name        string
		change      func(*appsv1.StatefulSet, *corev1.Pod)
		released    bool
		terminating bool
	}{
		{name: "stale hold", change: func(sts *appsv1.StatefulSet, _ *corev1.Pod) {
			sts.Annotations[constants.AnnotationVoterRetryPartition] = "released/other-attempt"
		}},
		{name: "unobserved strategy", change: func(sts *appsv1.StatefulSet, _ *corev1.Pod) { sts.Generation++ }},
		{name: "unrecognized revision", change: func(_ *appsv1.StatefulSet, pod *corev1.Pod) {
			pod.Labels[appsv1.StatefulSetRevisionLabel] = "unknown-revision"
		}},
		{name: "missing revision", change: func(_ *appsv1.StatefulSet, pod *corev1.Pod) { delete(pod.Labels, appsv1.StatefulSetRevisionLabel) }},
		{name: "foreign voter", change: func(_ *appsv1.StatefulSet, pod *corev1.Pod) { pod.OwnerReferences[0].UID = "former-voter-set" }},
		{name: "replacement", released: true, change: func(sts *appsv1.StatefulSet, pod *corev1.Pod) {
			pod.Labels[appsv1.StatefulSetRevisionLabel] = sts.Status.UpdateRevision
		}},
		{name: "missing voter"},
		{name: "terminating voter", terminating: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := newPreUpgradeSnapshotCluster()
			cluster.Spec.Upgrade.PreUpgradeSnapshot = true
			cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
			cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
				TargetVersion: cluster.Spec.Version, CurrentPartition: 3,
				Failure: &openbaov1alpha1.ControllerErrorStatus{Reason: upgrade.ReasonStepDownTimeout},
			}
			sts := snapshotVoters(cluster, 3)
			portworkload.RecordVoterRetryPartition(cluster, sts.DeepCopy(), sts)
			sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
			sts.Annotations[constants.AnnotationVoterRetryHold] = voterRetryHoldValue
			sts.Status.CurrentRevision, sts.Status.UpdateRevision = "old", "new"
			objects := retrySnapshotVoters(cluster, sts)
			m := newPreUpgradeSnapshotManager(cluster, objects...)
			m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
			held, err := m.snapshotSource(ctx, cluster)
			require.NoError(t, err)
			require.NotNil(t, held)

			observed := cluster.DeepCopy()
			seedCompletedSnapshot(t, observed, sts, m.backupJobName(cluster))
			// A snapshot can finish after the voter state changes.
			pod := &corev1.Pod{}
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(objects[3]), pod))
			if tc.terminating {
				pod.Finalizers = []string{"test.kubebao.org/hold"}
				require.NoError(t, m.client.Update(ctx, pod))
			}
			if tc.change == nil {
				require.NoError(t, m.client.Delete(ctx, pod))
			} else {
				tc.change(sts, pod)
				require.NoError(t, m.client.Update(ctx, sts))
				require.NoError(t, m.client.Update(ctx, pod))
			}
			err = m.recordResumedSnapshot(ctx, observed, observed.Status.RollingPreparation().SnapshotJob)
			if tc.released {
				require.ErrorContains(t, err, "attempt changed")
			} else {
				require.ErrorIs(t, err, errPartitionRetry)
			}
			require.Empty(t, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
			name, ready, err := m.prepareRollingSnapshot(ctx, testLogger(), cluster)
			if tc.released {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, errPartitionRetry)
			}
			require.Equal(t, tc.released, ready)
			require.Empty(t, name)
			jobs := &batchv1.JobList{}
			require.NoError(t, m.client.List(ctx, jobs))
			require.Empty(t, jobs.Items)
		})
	}
}

func TestLegacySnapshotKeepsStepDownProvenance(t *testing.T) {
	ctx := t.Context()
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Generation = 2
	cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
	start := metav1.NewTime(time.Now().Truncate(time.Second).Add(-time.Minute))
	cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
		FromVersion: cluster.Status.CurrentVersion, TargetVersion: cluster.Spec.Version,
		StartedAt: &start, CurrentPartition: 3,
	}
	pod := portworkload.StableVoterPodName(cluster, 2)
	step := runningStepDown(cluster, pod)
	step.CreationTimestamp = metav1.NewTime(start.Add(time.Second))
	step.Status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
	sts := snapshotVoters(cluster, 3)
	seedCompletedSnapshot(t, cluster, sts, (&Manager{}).backupJobName(cluster))
	m := newPreUpgradeSnapshotManager(withoutUpgradeStatus(cluster), step, sts)
	m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
	seedUpgradeStatus(t, m.client, cluster)
	name := m.backupJobName(cluster)
	require.NoError(t, m.recordResumedSnapshot(ctx, cluster, name))
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
	require.Equal(t, name, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
	job, settled, err := m.observeStepDown(ctx, cluster, pod, nil)
	require.NoError(t, err)
	require.True(t, settled)
	require.Equal(t, step.UID, job.UID)
	require.True(t, start.Equal(cluster.Status.Upgrade.StartedAt))
}

func TestSnapshotBackfillReadinessDeadline(t *testing.T) {
	for _, tc := range []struct {
		name             string
		checkpoint, live int32
		completed        []int32
		refresh          bool
	}{
		{name: "receipt pruned before first release", checkpoint: 3, live: 3, refresh: true},
		{name: "first voter released before checkpoint", checkpoint: 3, live: 2},
		{name: "progress recorded", checkpoint: 2, live: 3},
		{name: "completed voter", checkpoint: 3, live: 3, completed: []int32{2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := newPreUpgradeSnapshotCluster()
			cluster.Generation = 2
			cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
			old := metav1.NewTime(time.Now().Add(-24 * time.Hour).Truncate(time.Second))
			cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
				ExecutionID: "original", TargetVersion: cluster.Spec.Version, FromVersion: cluster.Status.CurrentVersion,
				CurrentPartition: tc.checkpoint, StartedAt: old.DeepCopy(), CompletedPods: tc.completed,
			}
			sts := snapshotVoters(cluster, tc.live)
			if tc.refresh {
				seedCompletedSnapshot(t, cluster, sts, snapshotJobPrefix(cluster)+"2")
			}
			m := newPreUpgradeSnapshotManager(withoutUpgradeStatus(cluster), sts)
			m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
			seedUpgradeStatus(t, m.client, cluster)
			name := snapshotJobPrefix(cluster) + "2"
			// A temporary loss of quorum cannot consume the first voter's
			// readiness budget while confirmation is still pending.
			waiting := cluster.DeepCopy()
			require.ErrorContains(t, m.validateUpgrade(ctx, testLogger(), waiting), "quorum-ready replicas")
			require.Equal(t, tc.refresh, waiting.Status.Upgrade.Failure == nil)
			require.True(t, old.Equal(waiting.Status.Upgrade.StartedAt))
			if tc.refresh {
				require.NoError(t, m.recordResumedSnapshot(ctx, cluster, name))
			} else {
				// Opting in during replacement cannot create a pre-upgrade
				// recovery point, even when a Job succeeded concurrently.
				receipt, ready, err := m.prepareRollingSnapshot(ctx, testLogger(), cluster)
				require.NoError(t, err)
				require.True(t, ready)
				require.Empty(t, receipt)
				var jobs batchv1.JobList
				require.NoError(t, m.client.List(ctx, &jobs))
				require.Empty(t, jobs.Items)
				require.Error(t, m.recordResumedSnapshot(ctx, cluster, name))
				name = ""
			}
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
			progress := cluster.Status.Upgrade
			require.Equal(t, name, progress.PreUpgradeSnapshotJobName)
			require.Equal(t, "original", progress.ExecutionID)
			require.Equal(t, tc.checkpoint, progress.CurrentPartition)
			require.Equal(t, tc.completed, progress.CompletedPods)
			if tc.refresh {
				require.NoError(t, failUpgradeIfStartedTimeout(cluster, podRevisionTimeout(sts.Name+"-2", cluster)))
			} else {
				require.True(t, old.Equal(progress.StartedAt))
			}
			// A persisted receipt cannot extend the deadline on later reconciles.
			progress.StartedAt = old.DeepCopy()
			require.NoError(t, m.recordResumedSnapshot(ctx, cluster, name))
			require.True(t, old.Equal(cluster.Status.Upgrade.StartedAt))
			require.ErrorContains(t, m.validateUpgrade(ctx, testLogger(), cluster), "quorum-ready replicas")
			require.NotNil(t, cluster.Status.Upgrade.Failure)
		})
	}
}

func TestLegacySnapshotRestartsReadinessWithoutStepDown(t *testing.T) {
	for _, voters := range []int32{1, 3} {
		t.Run(fmt.Sprintf("%d voters", voters), func(t *testing.T) {
			ctx := t.Context()
			cluster := newPreUpgradeSnapshotCluster()
			cluster.Generation = 2
			cluster.Spec.Replicas = voters
			cluster.Spec.Version = "v" + cluster.Status.CurrentVersion
			old := metav1.NewTime(time.Now().Truncate(time.Second).Add(-24 * time.Hour))
			cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
				FromVersion: cluster.Status.CurrentVersion, TargetVersion: cluster.Spec.Version,
				StartedAt: old.DeepCopy(), CurrentPartition: voters,
			}
			sts := snapshotVoters(cluster, voters)
			sts.Spec.Replicas = ptr.To(voters)
			seedCompletedSnapshot(t, cluster, sts, (&Manager{}).backupJobName(cluster))
			m := newPreUpgradeSnapshotManager(withoutUpgradeStatus(cluster), sts)
			m.WithAdminOpsStatusMutator(testAdminOpsMutator(m.client))
			seedUpgradeStatus(t, m.client, cluster)
			pod := portworkload.StableVoterPodName(cluster, voters-1)
			name := m.backupJobName(cluster)
			live, ok := m.client.(client.WithWatch)
			require.True(t, ok)
			m.WithReader(interceptor.NewClient(live, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, job := obj.(*batchv1.Job); job {
						require.Equal(t, rollingStepDownJobName(cluster, pod), key.Name)
						return apierrors.NewServiceUnavailable("step-down lookup unavailable")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}))
			if voters > 1 {
				require.ErrorContains(t, m.recordResumedSnapshot(ctx, cluster, name), "step-down lookup unavailable")
				require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
				require.Empty(t, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
				require.True(t, old.Equal(cluster.Status.Upgrade.StartedAt))
				m.WithReader(live)
			}
			require.NoError(t, m.recordResumedSnapshot(ctx, cluster, name))
			require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
			require.Equal(t, name, cluster.Status.Upgrade.PreUpgradeSnapshotJobName)
			require.Empty(t, cluster.Status.Upgrade.ExecutionID)
			// A missing update revision means wait for the first voter, not a timeout.
			step, err := m.nextUpgradeVoter(ctx, cluster, sts)
			require.NoError(t, err)
			require.Equal(t, portworkload.WaitForVoter, step.Action)
			require.Nil(t, step.Pod)
		})
	}
}

func TestNoVersionSnapshotAfterFirstRelease(t *testing.T) {
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Generation = 2
	cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
		ExecutionID: "in-progress", TargetVersion: cluster.Spec.Version, FromVersion: cluster.Status.CurrentVersion, CurrentPartition: 3,
	}
	m := newPreUpgradeSnapshotManager(cluster, snapshotVoters(cluster, 2))
	name, ready, err := m.prepareRollingSnapshot(t.Context(), testLogger(), cluster)
	require.NoError(t, err)
	require.True(t, ready)
	require.Empty(t, name)
	job, _, err := m.selectSnapshotJob(t.Context(), cluster)
	require.NoError(t, err)
	require.Nil(t, job, "a partially upgraded pool cannot produce a pre-upgrade snapshot")
}
