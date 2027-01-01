package rolling

import (
	"context"
	"errors"
	"strings"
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
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/security"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/backup"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/workloadidentity"
)

type captureOperatorImageVerifier struct {
	imageRef string
	digest   string
	err      error
	called   bool
}

func (v *captureOperatorImageVerifier) Verify(_ context.Context, imageRef string, _ imageverify.VerifyConfig) (string, error) {
	v.called = true
	v.imageRef = imageRef
	return v.digest, v.err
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

// Snapshot Job tests that don't use a StatefulSet keep apps/v1 unregistered.
func newSnapshotJobScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	utilruntime.Must(batchv1.AddToScheme(scheme))
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(rbacv1.AddToScheme(scheme))
	utilruntime.Must(openbaov1alpha1.AddToScheme(scheme))
	return scheme
}

func newPreUpgradeSnapshotManager(cluster *openbaov1alpha1.OpenBaoCluster, objects ...client.Object) *Manager {
	scheme := newSchemeWithRBAC()

	allObjects := append([]client.Object{cluster}, objects...)
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
		WithObjects(allObjects...).
		WithInterceptorFuncs(interceptor.Funcs{Create: assignSnapshotUID}).
		WithReturnManagedFields().
		Build()

	return newManagerWithClientFactory(k8sClient, scheme, snapshotBackups(k8sClient), nil, security.NewImageVerifier(testLogger(), k8sClient, nil))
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

	scheme := newSnapshotJobScheme()

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
		WithObjects(cluster).
		WithReturnManagedFields().
		Build()
	manager := NewManager(k8sClient, scheme, snapshotBackups(k8sClient), security.NewImageVerifier(testLogger(), k8sClient, nil))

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

	scheme := newSnapshotJobScheme()

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&openbaov1alpha1.OpenBaoCluster{}).
		WithObjects(cluster).
		WithReturnManagedFields().
		Build()
	manager := NewManager(k8sClient, scheme, nil, security.NewImageVerifier(testLogger(), k8sClient, nil))

	reserveTestSnapshot(t, manager, cluster)
	_, complete, err := manager.prepareRollingSnapshot(context.Background(), testLogger(), cluster)
	assert.Error(t, err, "should return error when backup runtime is missing")
	assert.False(t, complete, "should return complete=false on create-path bootstrap error")
	assert.Contains(t, err.Error(), "backup runtime is not configured")
}

func TestHandlePreUpgradeSnapshot_CreatesJob(t *testing.T) {
	for _, tc := range []struct {
		platform, auth string
	}{
		{"kubernetes", "jwt"},
		{"openshift", "jwt"},
		{"kubernetes", "token"},
	} {
		t.Run(tc.platform+"/"+tc.auth, func(t *testing.T) {
			cluster := newPreUpgradeSnapshotCluster()
			cluster.Spec.Profile = openbaov1alpha1.ProfileDevelopment
			scheme := newSnapshotJobScheme()
			objects := []client.Object{cluster, testClusterCASecret(cluster)}
			if tc.auth == "token" {
				cluster.Spec.Backup.JWTAuthRole = ""
				cluster.Spec.Backup.TokenSecretRef = &corev1.LocalObjectReference{Name: "backup-token"}
				objects = append(objects, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "backup-token", Namespace: cluster.Namespace}})
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cluster).WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{Create: assignSnapshotUID}).WithReturnManagedFields().Build()
			config := portopenbao.ClientConfig{JWTAuthStrategy: "standard", RateLimitQPS: 3.25, RateLimitBurst: 7,
				CircuitBreakerFailureThreshold: 11, CircuitBreakerOpenDuration: 17 * time.Second}
			verifier := security.NewImageVerifier(testLogger(), c, nil)
			snapshots := backup.NewManager(c, scheme, config, verifier, tc.platform)
			manager := NewManager(c, scheme, snapshots, verifier)
			reserveTestSnapshot(t, manager, cluster)
			_, complete, err := manager.prepareRollingSnapshot(t.Context(), testLogger(), cluster)
			require.NoError(t, err)
			require.False(t, complete)

			jobs := &batchv1.JobList{}
			require.NoError(t, c.List(t.Context(), jobs, client.InNamespace(cluster.Namespace)))
			require.Len(t, jobs.Items, 1)
			job := &jobs.Items[0]
			assert.Contains(t, job.Name, "pre-upgrade-backup")
			assert.True(t, metav1.IsControlledBy(job, cluster))
			assert.Nil(t, job.Spec.TTLSecondsAfterFinished)
			pod := job.Spec.Template.Spec
			sc := pod.SecurityContext
			require.NotNil(t, sc)
			assert.Equal(t, ptr.To(true), sc.RunAsNonRoot)
			require.NotNil(t, sc.SeccompProfile)
			assert.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, sc.SeccompProfile.Type)
			var wantID *int64
			if tc.platform == "kubernetes" {
				wantID = ptr.To(int64(1000))
			}
			assert.Equal(t, wantID, sc.RunAsUser)
			assert.Equal(t, wantID, sc.RunAsGroup)
			assert.Equal(t, wantID, sc.FSGroup)

			require.Len(t, pod.Containers, 1)
			env := map[string]string{}
			for _, v := range pod.Containers[0].Env {
				require.NotContains(t, env, v.Name)
				env[v.Name] = v.Value
			}
			assert.Equal(t, tc.auth, env["BACKUP_AUTH_METHOD"])
			if tc.auth == "jwt" {
				assert.Equal(t, "backup", env["BACKUP_JWT_AUTH_ROLE"])
				assert.Equal(t, "standard", env["OPENBAO_JWT_AUTH_STRATEGY"])
			} else {
				assert.Equal(t, "backup-token", env["BACKUP_TOKEN_SECRET_NAME"])
				assert.NotContains(t, env, "OPENBAO_JWT_AUTH_STRATEGY")
				assert.NotContains(t, env, "BACKUP_JWT_AUTH_ROLE")
			}
			assert.Equal(t, "3.250000", env["OPENBAO_CLIENT_QPS"])
			assert.Equal(t, "7", env["OPENBAO_CLIENT_BURST"])
			assert.Equal(t, "11", env["OPENBAO_CLIENT_CB_FAILURE_THRESHOLD"])
			assert.Equal(t, "17s", env["OPENBAO_CLIENT_CB_OPEN_DURATION"])
		})
	}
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

	scheme := newSnapshotJobScheme()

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
	manager := NewManager(k8sClient, scheme, snapshotBackups(k8sClient), verifier)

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

func TestSnapshotVerificationFailurePolicy(t *testing.T) {
	t.Parallel()
	for _, policy := range []string{"Block", "Warn"} {
		t.Run(policy, func(t *testing.T) {
			cluster := newPreUpgradeSnapshotCluster()
			cluster.Spec.OperatorImageVerification = &openbaov1alpha1.ImageVerificationConfig{
				Enabled: true, FailurePolicy: policy, PublicKey: "test-key",
			}
			m := newPreUpgradeSnapshotManager(cluster)
			verifier := &captureOperatorImageVerifier{err: errors.New("unverified executor")}
			m.operatorImageVerifier = verifier
			reserveTestSnapshot(t, m, cluster)

			_, complete, err := m.prepareRollingSnapshot(t.Context(), testLogger(), cluster)
			require.False(t, complete)
			require.Equal(t, cluster.Spec.Backup.Image, verifier.imageRef)
			jobs := &batchv1.JobList{}
			require.NoError(t, m.client.List(t.Context(), jobs))
			if policy == "Block" {
				require.ErrorIs(t, err, verifier.err)
				reason, _ := operatorerrors.Reason(err)
				require.Equal(t, upgrade.ReasonPreUpgradeBackupFailed, reason)
				require.ErrorContains(t, err, constants.ReasonPreUpgradeBackupImageVerificationFailed)
				require.Empty(t, jobs.Items)
				return
			}
			require.NoError(t, err)
			require.Len(t, jobs.Items, 1)
			require.Equal(t, cluster.Spec.Backup.Image, jobs.Items[0].Spec.Template.Spec.Containers[0].Image)
		})
	}
}

func TestHandlePreUpgradeSnapshot_CreateAlreadyExists(t *testing.T) {
	scheme := newSchemeWithRBAC()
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
			m := NewManager(cli, scheme, snapshotBackups(cli),
				security.NewImageVerifier(testLogger(), cli, nil))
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

func TestRollingSnapshotRequiresEnabledSelfInitForDefaultJWT(t *testing.T) {
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Spec.Backup.JWTAuthRole = ""
	cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{OIDC: &openbaov1alpha1.SelfInitOIDCConfig{Enabled: true}}
	m := newPreUpgradeSnapshotManager(cluster)
	reserveTestSnapshot(t, m, cluster)
	_, _, err := m.prepareRollingSnapshot(t.Context(), testLogger(), cluster)
	require.ErrorContains(t, err, "backup authentication is required")
}

func TestRollingSnapshotBackupAuth(t *testing.T) {
	for _, tc := range []struct {
		name, role, wantRole   string
		bootstrap, removeToken bool
	}{
		{name: "configured JWT", role: "backup", wantRole: "backup"},
		{name: "default JWT", bootstrap: true, wantRole: "openbao-operator-backup"},
		{name: "fallback removed after creation", role: "backup", wantRole: "backup", removeToken: true},
		{name: "missing static token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := newPreUpgradeSnapshotCluster()
			cluster.Spec.Profile = openbaov1alpha1.ProfileDevelopment
			cluster.Spec.SelfInit = &openbaov1alpha1.SelfInitConfig{
				Enabled: tc.bootstrap, OIDC: &openbaov1alpha1.SelfInitOIDCConfig{Enabled: true},
			}
			token := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "fallback", Namespace: cluster.Namespace}}
			cluster.Spec.Backup.JWTAuthRole = tc.role
			cluster.Spec.Backup.TokenSecretRef = &corev1.LocalObjectReference{Name: token.Name}
			m := newPreUpgradeSnapshotManager(cluster, testClusterCASecret(cluster))
			if tc.removeToken {
				require.NoError(t, m.client.Create(ctx, token))
			}
			reserveTestSnapshot(t, m, cluster)
			readiness, err := workloadidentity.EvaluateBackupReadiness(ctx, m.client, cluster)
			require.NoError(t, err)
			_, ready, err := m.prepareRollingSnapshot(ctx, testLogger(), cluster)
			require.False(t, ready)
			var jobs batchv1.JobList
			require.NoError(t, m.reader.List(ctx, &jobs, client.InNamespace(cluster.Namespace)))
			if tc.wantRole == "" {
				require.Equal(t, constants.ReasonTokenSecretMissing, readiness.Reason)
				require.ErrorContains(t, err, "backup token Secret test-ns/fallback not found")
				require.Empty(t, jobs.Items)
				return
			}
			require.Equal(t, metav1.ConditionTrue, readiness.Status)
			require.NoError(t, err)
			require.Len(t, jobs.Items, 1)
			job := &jobs.Items[0]
			require.NotEmpty(t, job.UID)
			require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
			p := cluster.Status.RollingPreparation()
			require.Equal(t, job.Name, p.SnapshotJob)
			require.Equal(t, string(job.UID), p.SnapshotUID)
			require.False(t, p.SnapshotComplete)
			pod := job.Spec.Template.Spec
			require.Contains(t, pod.Containers[0].Env, corev1.EnvVar{Name: "BACKUP_JWT_AUTH_ROLE", Value: tc.wantRole})
			for _, volume := range pod.Volumes {
				if volume.Secret != nil {
					require.NotEqual(t, token.Name, volume.Secret.SecretName)
				}
			}

			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			require.NoError(t, m.client.Status().Update(ctx, job))
			if tc.removeToken {
				require.NoError(t, m.client.Delete(ctx, token))
			}
			name, ready, err := m.prepareRollingSnapshot(ctx, testLogger(), cluster)
			require.NoError(t, err)
			require.True(t, ready)
			require.Equal(t, job.Name, name)
			require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
			p = cluster.Status.RollingPreparation()
			require.True(t, p.SnapshotComplete)
			require.Equal(t, string(job.UID), p.SnapshotUID)
		})
	}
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
		Spec:       appsv1.StatefulSetSpec{ServiceName: cluster.Name, Replicas: ptr.To(cluster.Spec.Replicas), UpdateStrategy: appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}},
		Status:     appsv1.StatefulSetStatus{Replicas: cluster.Spec.Replicas, UpdatedReplicas: cluster.Spec.Replicas, CurrentReplicas: cluster.Spec.Replicas, ReadyReplicas: cluster.Spec.Replicas, CurrentRevision: "serving", UpdateRevision: "serving"},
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
		name       string
		state      batchv1.JobConditionType
		unprepared bool
	}{
		{name: "running"},
		{name: "failed", state: batchv1.JobFailed},
		{name: "complete", state: batchv1.JobComplete},
		{name: "workload blocked", state: batchv1.JobComplete, unprepared: true},
		{name: "running snapshot retains reservation during storage hold", unprepared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newPreUpgradeSnapshotCluster()
			cluster.Generation = 7
			if tc.unprepared {
				cluster.Status.OperationLock = heldUpgradeLock()
			}
			sts := servingSnapshotVoters(cluster)
			status := batchv1.JobStatus{Active: 1}
			if tc.state != "" {
				status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: tc.state, Status: corev1.ConditionTrue}}}
			}
			job := newPreUpgradeSnapshotJob(cluster, status)
			job.Name = snapshotJobPrefix(cluster) + "7"
			m := readySnapshotManager(cluster, sts, job)
			var publishes int
			next := *publishedCandidate(t, sts)
			next.PublishVoters = nil
			if !tc.unprepared {
				next.PublishVoters = func(_ context.Context, _ logr.Logger, current *openbaov1alpha1.OpenBaoCluster, _ func() error) (recon.Result, error) {
					require.NotNil(t, current.Status.OperationLock)
					require.NotNil(t, current.Status.Upgrade)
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
			require.Equal(t, tc.state == batchv1.JobComplete && !tc.unprepared, cluster.Status.Upgrade != nil)
			require.NoError(t, m.reader.Get(t.Context(), client.ObjectKeyFromObject(job), job))
			if cluster.Status.Upgrade == nil {
				require.Nil(t, job.Spec.TTLSecondsAfterFinished)
			}
			require.Zero(t, publishes, "persist authorization before publication")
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

func TestSupersededSnapshotsRegainCleanup(t *testing.T) {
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
		_, err := m.Reconcile(ctx, testLogger(), cluster)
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

			result, err := m.Reconcile(ctx, testLogger(), cluster)
			require.True(t, blocked)
			require.NoError(t, err)
			require.Equal(t, constants.RequeueShort, result.RequeueAfter, "observe the lock release before the longer collection retry")
			result, err = m.Reconcile(ctx, testLogger(), cluster)
			require.NoError(t, err)
			require.Equal(t, time.Minute, result.RequeueAfter)
			require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
			require.Nil(t, cluster.Status.OperationLock)
			if failure == "patch" {
				require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(other), other))
				require.NotNil(t, other.Spec.TTLSecondsAfterFinished)
			}

			m.client = live
			result, err = m.Reconcile(ctx, testLogger(), cluster)
			require.NoError(t, err)
			require.Zero(t, result.RequeueAfter)
			require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(old), old))
			require.NotNil(t, old.Spec.TTLSecondsAfterFinished)
		})
	}
}

func TestSnapshotSurvivesReconciliation(t *testing.T) {
	const succeeded = "succeeded"
	for _, outcome := range []string{"created", "failed", "legacy", succeeded} {
		t.Run(outcome, func(t *testing.T) {
			ctx := t.Context()
			cluster := newPreUpgradeSnapshotCluster()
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

func TestSnapshotJobNameRequiresMatchingLegacyGeneration(t *testing.T) {
	t.Parallel()
	cluster := newPreUpgradeSnapshotCluster()
	cluster.Generation = 2
	cluster.Status.Upgrade = &openbaov1alpha1.UpgradeProgress{
		FromVersion: cluster.Status.CurrentVersion, TargetVersion: cluster.Spec.Version,
	}
	m := newPreUpgradeSnapshotManager(cluster)
	scoped := resumedSnapshotPrefix(cluster, cluster.Status.Upgrade) + "2"
	for _, tc := range []struct{ id, want string }{
		{"vp1.2.120", "pre-upgrade-backup-test-cluster-gen2"},
		{"vp1.1.120", scoped},
		{"vp1.2.0", scoped},
		{"vp1.2.9223372036854775807", scoped},
	} {
		cluster.Status.Upgrade.ExecutionID = tc.id + ".attempt." + strings.Repeat("a", 64)
		_, name, err := m.selectSnapshotJob(t.Context(), cluster)
		require.NoError(t, err)
		require.Equal(t, tc.want, name, tc.id)
	}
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
	cluster.Spec.Version = "2.4.5"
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
	require.NoError(t, m.client.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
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
