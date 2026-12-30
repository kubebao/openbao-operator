package bluegreen

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/security"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/kubebao/openbao-operator/internal/service/backup"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
)

const legacySnapshotAttempt = "previous-attempt"

type failingGetClient struct {
	client.Client
	failNamespace string
	failName      string
	err           error
}

func (c *failingGetClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if key.Namespace == c.failNamespace && key.Name == c.failName {
		return c.err
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

type captureOperatorVerifier struct {
	onVerify func()
	imageRef string
	digest   string
	called   bool
}

func (v *captureOperatorVerifier) Verify(_ context.Context, imageRef string, _ imageverify.VerifyConfig) (string, error) {
	v.called = true
	v.imageRef = imageRef
	if v.onVerify != nil {
		v.onVerify()
	}
	return v.digest, nil
}

func TestBuildSnapshotJob_SourceVoters(t *testing.T) {
	scheme := newBlueGreenTestScheme(t)
	cli := fake.NewClientBuilder().WithScheme(scheme).Build()
	mgr := &Manager{backupRuntime: backup.NewUpgradeStrategyRuntime(cli, scheme)}
	cluster := newPhaseMachineCluster()
	cluster.Spec.Backup = &openbaov1alpha1.BackupSchedule{
		Image:  "example.com/backup:v1",
		Target: openbaov1alpha1.BackupTarget{Endpoint: "https://s3.example.com", Bucket: "bao"},
	}
	cluster.Status.BlueGreen = nil
	cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "promoted"})
	job, err := mgr.buildSnapshotJob(t.Context(), cluster, "snapshot", "")
	require.NoError(t, err)
	env := corev1.EnvVar{Name: constants.EnvStatefulSetName, Value: cluster.Name + "-promoted"}
	require.Contains(t, job.Spec.Template.Spec.Containers[0].Env, env)

	cluster.Status.BlueGreen = &openbaov1alpha1.BlueGreenStatus{
		Phase: openbaov1alpha1.PhaseCleanup, BlueRevision: "promoted", GreenRevision: "next",
	}
	cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "next"})
	job, err = mgr.buildSnapshotJob(t.Context(), cluster, "snapshot", "")
	require.NoError(t, err)
	require.Contains(t, job.Spec.Template.Spec.Containers[0].Env, env)
}

func TestBuildSnapshotJob_PodSecurityContext_Platform(t *testing.T) {
	testScheme := runtime.NewScheme()
	fakeClient := fake.NewClientBuilder().WithScheme(testScheme).Build()

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test",
			Namespace: "default",
			UID:       types.UID("test-uid"),
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 3,
			Backup: &openbaov1alpha1.BackupSchedule{
				Schedule: "0 0 * * *",
				Target: openbaov1alpha1.BackupTarget{
					Endpoint:     "https://s3.example.com",
					Bucket:       "bao",
					Region:       "us-east-1",
					UsePathStyle: true,
				},
			},
		},
	}

	const (
		jobName = "pre-upgrade-snapshot"
		phase   = "pre-upgrade"
		image   = "example.com/backup-executor@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)

	t.Run("openshift omits pinned IDs", func(t *testing.T) {
		mgr := &Manager{
			Platform:      constants.PlatformOpenShift,
			backupRuntime: backup.NewUpgradeStrategyRuntime(fakeClient, testScheme),
		}
		job, err := mgr.buildSnapshotJob(t.Context(), cluster, jobName, image)
		require.NoError(t, err)

		sc := job.Spec.Template.Spec.SecurityContext
		require.NotNil(t, sc)
		require.Equal(t, ptr.To(true), sc.RunAsNonRoot)
		require.NotNil(t, sc.SeccompProfile)
		require.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, sc.SeccompProfile.Type)

		require.Nil(t, sc.RunAsUser)
		require.Nil(t, sc.RunAsGroup)
		require.Nil(t, sc.FSGroup)

		require.Equal(t, ComponentUpgradeSnapshot, job.Labels[constants.LabelOpenBaoComponent])
		require.Equal(t, ComponentUpgradeSnapshot, job.Spec.Template.Labels[constants.LabelOpenBaoComponent])
		require.Equal(t, phase, job.Annotations[AnnotationSnapshotPhase])
	})

	t.Run("kubernetes pins IDs", func(t *testing.T) {
		mgr := &Manager{
			Platform:      constants.PlatformKubernetes,
			backupRuntime: backup.NewUpgradeStrategyRuntime(fakeClient, testScheme),
		}
		job, err := mgr.buildSnapshotJob(t.Context(), cluster, jobName, image)
		require.NoError(t, err)

		sc := job.Spec.Template.Spec.SecurityContext
		require.NotNil(t, sc)
		require.Equal(t, ptr.To(constants.UserBackup), sc.RunAsUser)
		require.Equal(t, ptr.To(constants.GroupBackup), sc.RunAsGroup)
		require.Equal(t, ptr.To(constants.GroupBackup), sc.FSGroup)
	})
}

func TestEnsurePreUpgradeSnapshotJob_RequiresBackupAuthUnlessOIDC(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = openbaov1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = batchv1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
			UID:       types.UID("test-cluster-uid"),
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile: openbaov1alpha1.ProfileDevelopment,
			Backup: &openbaov1alpha1.BackupSchedule{
				Image: "test-image:latest",
				Target: openbaov1alpha1.BackupTarget{
					Endpoint: "http://test-endpoint",
					Bucket:   "test-bucket",
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	mgr := NewManager(fakeClient, scheme, nil, backup.NewUpgradeStrategyRuntime(fakeClient, scheme), portopenbao.ClientConfig{}, security.NewImageVerifier(testLogger(), fakeClient, nil), nil, "kubernetes")

	_, err := mgr.ensurePreUpgradeSnapshotJob(context.Background(), testLogger(), cluster, "pre-upgrade-snapshot")
	require.Error(t, err)
	require.Contains(t, err.Error(), "backup authentication is required")
}

func TestEnsurePreUpgradeSnapshotJob_AllowsOIDCDefaultRole(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = openbaov1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = batchv1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
			UID:       types.UID("test-cluster-uid"),
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile: openbaov1alpha1.ProfileDevelopment,
			SelfInit: &openbaov1alpha1.SelfInitConfig{
				Enabled: true,
				OIDC: &openbaov1alpha1.SelfInitOIDCConfig{
					Enabled: true,
				},
			},
			Backup: &openbaov1alpha1.BackupSchedule{
				Image: "test-image:latest",
				Target: openbaov1alpha1.BackupTarget{
					Endpoint: "http://test-endpoint",
					Bucket:   "test-bucket",
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	mgr := NewManager(fakeClient, scheme, nil, backup.NewUpgradeStrategyRuntime(fakeClient, scheme), portopenbao.ClientConfig{}, security.NewImageVerifier(testLogger(), fakeClient, nil), nil, "kubernetes")

	result, err := mgr.ensurePreUpgradeSnapshotJob(context.Background(), testLogger(), cluster, "pre-upgrade-snapshot")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Running)
}

func TestEnsurePreUpgradeSnapshotJob_VerifiesDefaultBackupExecutorImageForHardenedCluster(t *testing.T) {
	t.Setenv(constants.EnvOperatorVersion, "0.1.0")

	scheme := runtime.NewScheme()
	_ = openbaov1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = batchv1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
			UID:       types.UID("test-cluster-uid"),
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile: openbaov1alpha1.ProfileHardened,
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
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	operatorVerifier := &captureOperatorVerifier{
		digest: constants.DefaultBackupImageRepository + "@sha256:3333333333333333333333333333333333333333333333333333333333333333",
	}
	mgr := NewManager(
		fakeClient,
		scheme,
		nil,
		backup.NewUpgradeStrategyRuntime(fakeClient, scheme),
		portopenbao.ClientConfig{},
		security.NewImageVerifier(testLogger(), fakeClient, nil),
		operatorVerifier,
		"kubernetes",
	)

	result, err := mgr.ensurePreUpgradeSnapshotJob(context.Background(), testLogger(), cluster, "pre-upgrade-snapshot")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Running)
	require.True(t, operatorVerifier.called)
	require.Equal(t, constants.DefaultBackupImageRepository+":0.1.0", operatorVerifier.imageRef)

	job := &batchv1.Job{}
	err = fakeClient.Get(context.Background(), client.ObjectKey{Name: "pre-upgrade-snapshot", Namespace: cluster.Namespace}, job)
	require.NoError(t, err)
	require.Len(t, job.Spec.Template.Spec.Containers, 1)
	assert.Equal(t, operatorVerifier.digest, job.Spec.Template.Spec.Containers[0].Image)
	assert.Contains(t, job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{
		Name: constants.EnvAWSRoleARN, Value: "nested-snapshot-role",
	})
}

func TestHandlePhaseIdle_BlocksOnFailedSnapshot(t *testing.T) {
	// Setup scheme
	scheme := runtime.NewScheme()
	_ = openbaov1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = batchv1.AddToScheme(scheme)

	// Define cluster with Blue/Green strategy and PreUpgradeSnapshot enabled
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
			UID:       types.UID("test-cluster-uid"),
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.5.0",
			Replicas: 3,
			Image:    "openbao:2.5.0",
			Upgrade: &openbaov1alpha1.UpgradeConfig{
				Strategy: openbaov1alpha1.UpdateStrategyBlueGreen,
				BlueGreen: &openbaov1alpha1.BlueGreenConfig{
					PreUpgradeSnapshot: true,
				},
			},
			Backup: &openbaov1alpha1.BackupSchedule{
				JWTAuthRole: "test-role",
				Target: openbaov1alpha1.BackupTarget{
					Bucket: "test-bucket",
				},
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			CurrentVersion: "2.4.0",
			Initialized:    true,
			BlueGreen: &openbaov1alpha1.BlueGreenStatus{
				Phase:        openbaov1alpha1.PhaseIdle,
				BlueRevision: "rev-blue",
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	mgr := NewManager(fakeClient, scheme, nil, backup.NewUpgradeStrategyRuntime(fakeClient, scheme), portopenbao.ClientConfig{}, security.NewImageVerifier(testLogger(), fakeClient, nil), nil, "kubernetes")

	jobName := preUpgradeSnapshotJobName(cluster)

	failedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: cluster.Namespace,
			Labels: map[string]string{
				constants.LabelOpenBaoComponent: ComponentUpgradeSnapshot,
			},
		},
		Status: batchv1.JobStatus{
			Failed: 1,
			Conditions: []batchv1.JobCondition{
				{Type: batchv1.JobFailed, Status: corev1.ConditionTrue},
			},
		},
	}

	require.NoError(t, fakeClient.Create(t.Context(), managedBlueGreenJob(failedJob, cluster)))
	cluster.Status.BlueGreen.OperationID = legacySnapshotAttempt
	cluster.Status.BlueGreen.PreUpgradeSnapshotJobName = jobName
	outcome, err := mgr.handlePhaseIdle(t.Context(), testLogger(), cluster)
	require.ErrorContains(t, err, "pre-upgrade snapshot job failed")
	require.NotEqual(t, phaseOutcomeAdvance, outcome.kind)
}

func TestHandlePhaseIdle_RespectsTopLevelPreUpgradeSnapshot(t *testing.T) {
	t.Parallel()
	c := newPhaseMachineCluster()
	c.Spec.Upgrade.PreUpgradeSnapshot = true
	c.Spec.Upgrade.BlueGreen.PreUpgradeSnapshot = false
	bg := c.Status.BlueGreen
	core.ResetBlueGreenTransientState(bg)
	require.True(t, requiresSnapshot(c))
	bg.OperationID = legacySnapshotAttempt
	bg.PreUpgradeSnapshotJobName = snapshotJobName(c, "")
	job := managedBlueGreenJob(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: bg.PreUpgradeSnapshotJobName, Namespace: c.Namespace,
	}}, c)
	scheme := newBlueGreenTestScheme(t)
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(c, job).Build()
	mgr := NewManager(cli, scheme, nil, backup.NewUpgradeStrategyRuntime(cli, scheme),
		portopenbao.ClientConfig{}, security.NewImageVerifier(testLogger(), cli, nil), nil, "kubernetes")
	ctx := t.Context()
	outcome, err := mgr.handlePhaseIdle(ctx, logr.Discard(), c)
	require.NoError(t, err)
	require.Equal(t, phaseOutcomeRequeueAfter, outcome.kind)

	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cli.Status().Update(ctx, job))
	_, err = mgr.handlePhaseIdle(ctx, logr.Discard(), c)
	require.ErrorContains(t, err, "capture Blue replica count")
	require.Empty(t, bg.GreenRevision)

	blue := executionTestStatefulSet(c, bg.BlueRevision, c.Spec.Replicas, "openbao:2.4.4")
	require.NoError(t, cli.Create(ctx, blue))
	outcome, err = mgr.handlePhaseIdle(ctx, logr.Discard(), c)
	require.NoError(t, err)
	require.Equal(t, advance(openbaov1alpha1.PhaseDeployingGreen), outcome)
	require.Equal(t, legacySnapshotAttempt, bg.OperationID)
	require.Nil(t, bg.Commitment)
	require.Equal(t, c.Spec.Image, bg.GreenImage)
	require.NotEmpty(t, bg.GreenRevision)
}

func TestHandlePhaseIdle_FailsWhenSnapshotStatusLookupFails(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = openbaov1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = batchv1.AddToScheme(scheme)

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Version:  "2.5.0",
			Replicas: 3,
			Image:    "openbao:2.5.0",
			Upgrade: &openbaov1alpha1.UpgradeConfig{
				Strategy:           openbaov1alpha1.UpdateStrategyBlueGreen,
				PreUpgradeSnapshot: true,
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{
			CurrentVersion: "2.4.0",
			Initialized:    true,
			BlueGreen: &openbaov1alpha1.BlueGreenStatus{
				Phase:        openbaov1alpha1.PhaseIdle,
				BlueRevision: "rev-blue",
			},
		},
	}

	jobName := preUpgradeSnapshotJobName(cluster)
	cluster.Status.BlueGreen.OperationID = legacySnapshotAttempt
	cluster.Status.BlueGreen.PreUpgradeSnapshotJobName = jobName

	baseClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	mgr := NewManager(
		&failingGetClient{
			Client:        baseClient,
			failNamespace: cluster.Namespace,
			failName:      jobName,
			err:           errors.New("boom"),
		},
		scheme,
		nil,
		nil,
		portopenbao.ClientConfig{},
		nil,
		nil,
		"kubernetes",
	)

	outcome, err := mgr.handlePhaseIdle(context.Background(), testLogger(), cluster)
	require.Error(t, err)
	require.ErrorContains(t, err, "failed to check pre-upgrade snapshot job status")
	require.Equal(t, phaseOutcome{}, outcome)
	require.Empty(t, cluster.Status.BlueGreen.GreenRevision)
}

func testLogger() logr.Logger {
	return logr.Discard() // Simplistic logger
}

func TestPreUpgradeSnapshotJobName(t *testing.T) {
	tests := []struct {
		name       string
		cluster    *openbaov1alpha1.OpenBaoCluster
		wantChange func(c *openbaov1alpha1.OpenBaoCluster)
	}{
		{
			name: "stable for same inputs",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "snapshot-cluster"},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Version:  "2.4.4",
					Image:    "example.com/openbao:2.4.4",
					Replicas: 3,
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					CurrentVersion: "2.4.3",
					BlueGreen: &openbaov1alpha1.BlueGreenStatus{
						BlueRevision: "blue",
					},
				},
			},
		},
		{
			name: "changes when target version changes",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "snapshot-cluster"},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Version:  "2.4.4",
					Image:    "example.com/openbao:2.4.4",
					Replicas: 3,
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					CurrentVersion: "2.4.3",
					BlueGreen: &openbaov1alpha1.BlueGreenStatus{
						BlueRevision: "blue",
					},
				},
			},
			wantChange: func(c *openbaov1alpha1.OpenBaoCluster) { c.Spec.Version = "2.4.5" },
		},
		{
			name: "stays within DNS label limit for long cluster names",
			cluster: &openbaov1alpha1.OpenBaoCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "this-is-a-very-long-cluster-name-that-must-be-trimmed-to-fit"},
				Spec: openbaov1alpha1.OpenBaoClusterSpec{
					Version:  "2.4.4",
					Image:    "example.com/openbao:2.4.4",
					Replicas: 3,
				},
				Status: openbaov1alpha1.OpenBaoClusterStatus{
					CurrentVersion: "2.4.3",
					BlueGreen: &openbaov1alpha1.BlueGreenStatus{
						BlueRevision: "blue",
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first := preUpgradeSnapshotJobName(tt.cluster)
			if first == "" {
				t.Fatalf("expected non-empty job name")
			}
			second := preUpgradeSnapshotJobName(tt.cluster)
			if first != second {
				t.Fatalf("expected stable job name, got %q then %q", first, second)
			}
			if len(first) > 63 {
				t.Fatalf("expected job name <= 63 chars, got %d: %q", len(first), first)
			}

			if tt.wantChange != nil {
				changed := tt.cluster.DeepCopy()
				tt.wantChange(changed)
				third := preUpgradeSnapshotJobName(changed)
				if third == first {
					t.Fatalf("expected job name to change after input change, got %q", third)
				}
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

func TestSnapshotBelongsToOneBlueGreenAttempt(t *testing.T) {
	t.Parallel()
	c := newPhaseMachineCluster()
	bg := c.Status.BlueGreen
	bg.Phase, bg.GreenRevision, bg.OperationID = openbaov1alpha1.PhaseIdle, "", ""
	c.Spec.Upgrade.PreUpgradeSnapshot = true
	c.Spec.Upgrade.BlueGreen.AutoPromote = false
	scheme := newBlueGreenTestScheme(t)
	blue := executionTestStatefulSet(c, bg.BlueRevision, c.Spec.Replicas, "openbao:2.4.4")
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(blue).Build()
	m := &Manager{client: cli, reader: cli, scheme: scheme}
	// No backup configuration yet. Persist intent before touching prerequisites.
	outcome, err := m.handlePhaseIdle(t.Context(), testLogger(), c)
	require.NoError(t, err)
	require.Equal(t, phaseOutcomeRequeueAfter, outcome.kind)
	require.NotEmpty(t, bg.OperationID)
	name := bg.PreUpgradeSnapshotJobName
	require.NotEmpty(t, name)
	require.True(t, bg.ManualPromotionRequired)

	// A new leader cannot skip the accepted snapshot after a Git change.
	c = c.DeepCopy()
	c.Spec.Upgrade.PreUpgradeSnapshot = false
	c.Spec.Upgrade.BlueGreen.AutoPromote = true
	_, waiting, err := m.ensureBlueGreenPreUpgradeSnapshotComplete(t.Context(), testLogger(), c)
	require.True(t, waiting)
	require.ErrorContains(t, err, "backup configuration required")
	require.Equal(t, name, c.Status.BlueGreen.PreUpgradeSnapshotJobName)
	require.True(t, c.Status.BlueGreen.ManualPromotionRequired)
	core.ResetBlueGreenTransientState(c.Status.BlueGreen)
	require.Equal(t, name, c.Status.BlueGreen.PreUpgradeSnapshotJobName)
	c.Spec.Upgrade.PreUpgradeSnapshot = true
	_, err = m.handlePhaseIdle(t.Context(), testLogger(), c)
	require.NoError(t, err)
	require.NotEmpty(t, c.Status.BlueGreen.PreUpgradeSnapshotJobName)
	require.NotEqual(t, name, c.Status.BlueGreen.PreUpgradeSnapshotJobName)
}

func TestSnapshotBeforeBlueGreenRelease(t *testing.T) {
	t.Parallel()
	c := newPhaseMachineCluster()
	c.UID = "snapshot-owner"
	bg := c.Status.BlueGreen
	bg.Phase, bg.OperationID, bg.GreenRevision = openbaov1alpha1.PhaseIdle, "attempt", ""
	bg.PreUpgradeSnapshotJobName = preUpgradeSnapshotJobName(c)
	job := managedBlueGreenJob(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: bg.PreUpgradeSnapshotJobName, Namespace: c.Namespace}}, c)
	cli := fake.NewClientBuilder().WithScheme(newBlueGreenTestScheme(t)).WithStatusSubresource(c).WithObjects(c, job).Build()
	m := &Manager{client: cli, reader: cli}
	ctx := t.Context()
	withdrawn := c.DeepCopy()
	withdrawn.Spec.Version = withdrawn.Status.CurrentVersion
	handled, result, err := m.handleNoUpgradeNeeded(ctx, testLogger(), withdrawn)
	require.NoError(t, err)
	require.True(t, handled)
	require.Positive(t, result.RequeueAfter)
	require.Equal(t, "attempt", withdrawn.Status.BlueGreen.OperationID)
	different := c.DeepCopy()
	different.Spec.Version = "9.9.9"
	handled, result, err = m.handleNoUpgradeNeeded(ctx, testLogger(), different)
	require.NoError(t, err)
	require.True(t, handled, "target validation must not release a running snapshot")
	require.Positive(t, result.RequeueAfter)
	_, waiting, err := m.ensureBlueGreenPreUpgradeSnapshotComplete(ctx, testLogger(), different)
	require.NoError(t, err)
	require.True(t, waiting)
	require.Equal(t, "attempt", different.Status.BlueGreen.OperationID)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, cli.Status().Update(ctx, job))
	_, waiting, err = m.ensureBlueGreenPreUpgradeSnapshotComplete(ctx, testLogger(), c.DeepCopy())
	require.NoError(t, err)
	require.False(t, waiting)
	_, waiting, err = m.ensureBlueGreenPreUpgradeSnapshotComplete(ctx, testLogger(), different)
	require.NoError(t, err)
	require.True(t, waiting)
	require.Empty(t, different.Status.BlueGreen.OperationID)
	bg.PreUpgradeSnapshotJobName = snapshotJobName(c, "")
	_, waiting, err = m.ensureBlueGreenPreUpgradeSnapshotComplete(ctx, testLogger(), c)
	require.ErrorContains(t, err, "cannot verify")
	require.True(t, waiting)
}

func TestSnapshotCreationRechecksPauseAfterImageVerification(t *testing.T) {
	t.Setenv(constants.EnvOperatorVersion, "0.1.0")
	ctx := t.Context()
	cluster := newPhaseMachineCluster()
	cluster.Spec.Profile = openbaov1alpha1.ProfileHardened
	cluster.Spec.Upgrade.PreUpgradeSnapshot = true
	cluster.Spec.Backup = &openbaov1alpha1.BackupSchedule{
		JWTAuthRole: "backup",
		Target:      openbaov1alpha1.BackupTarget{Endpoint: "https://s3.example.org", Bucket: "snapshot-test", S3: &openbaov1alpha1.S3TargetConfig{RoleARN: ptr.To("snapshot-role")}},
	}
	cluster.Spec.Network = &openbaov1alpha1.NetworkConfig{EgressRules: []networkingv1.NetworkPolicyEgressRule{testExplicitEgressRule()}}
	cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{Operation: openbaov1alpha1.ClusterOperationUpgrade, Holder: core.UpgradeOperationLockHolder}
	bg := cluster.Status.BlueGreen
	core.ResetBlueGreenTransientState(bg)
	bg.OperationID = boundAttempt
	bg.Commitment = &openbaov1alpha1.BlueGreenCommitment{SnapshotRequired: true, BlueUID: "source", TargetHash: "accepted", MaxJobFailures: 5}
	bg.PreUpgradeSnapshotJobName = preUpgradeSnapshotJobName(cluster)
	scheme := newBlueGreenTestScheme(t)
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).WithStatusSubresource(cluster).WithReturnManagedFields().Build()
	verifier := &captureOperatorVerifier{
		digest: constants.DefaultBackupImageRepository + "@sha256:3333333333333333333333333333333333333333333333333333333333333333",
		onVerify: func() {
			live := &openbaov1alpha1.OpenBaoCluster{}
			require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(cluster), live))
			live.Spec.Paused = true
			live.Generation++
			require.NoError(t, cli.Update(ctx, live))
		},
	}
	m := &Manager{client: cli, reader: cli, scheme: scheme, backupRuntime: backup.NewUpgradeStrategyRuntime(cli, scheme), operatorImageVerifier: verifier}
	_, err := m.ensurePreUpgradeSnapshotJob(ctx, testLogger(), cluster, bg.PreUpgradeSnapshotJobName)
	require.True(t, verifier.called, "snapshot failed before verification: %v", err)
	require.ErrorContains(t, err, "request changed")
	jobs := &batchv1.JobList{}
	require.NoError(t, cli.List(ctx, jobs))
	require.Empty(t, jobs.Items)

	// A later pass may create exactly the reserved Job after reconciliation resumes.
	verifier.onVerify = nil
	resumed := &openbaov1alpha1.OpenBaoCluster{}
	require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(cluster), resumed))
	resumed.Spec.Paused = false
	resumed.Generation++
	require.NoError(t, cli.Update(ctx, resumed))
	result, err := m.ensurePreUpgradeSnapshotJob(ctx, testLogger(), resumed, bg.PreUpgradeSnapshotJobName)
	require.NoError(t, err)
	require.True(t, result.Running)
	require.NoError(t, cli.List(ctx, jobs))
	require.Len(t, jobs.Items, 1)
	require.Equal(t, bg.PreUpgradeSnapshotJobName, jobs.Items[0].Name)
}
