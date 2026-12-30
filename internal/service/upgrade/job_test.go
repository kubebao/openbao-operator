package upgrade

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	portauth "github.com/kubebao/openbao-operator/internal/port/auth"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
)

type captureImageVerifier struct {
	imageRef string
	digest   string
	called   bool
}

func (v *captureImageVerifier) Verify(_ context.Context, imageRef string, _ imageverify.VerifyConfig) (string, error) {
	v.called = true
	v.imageRef = imageRef
	return v.digest, nil
}

func TestBuildUpgradeExecutorJob_SecurityContext(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
			UID:       "test-cluster-uid",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 3,
			Upgrade: &openbaov1alpha1.UpgradeConfig{
				Image:       "test-image",
				JWTAuthRole: "test-role",
			},
		},
	}

	tests := []struct {
		name     string
		platform string
		wantUser *int64
		wantGrp  *int64
		wantFS   *int64
	}{
		{
			name:     "kubernetes platform pins IDs",
			platform: constants.PlatformKubernetes,
			wantUser: ptr.To(constants.UserBackup), // Backup and Upgrade use same IDs
			wantGrp:  ptr.To(constants.GroupBackup),
			wantFS:   ptr.To(constants.GroupBackup),
		},
		{
			name:     "openshift platform omits IDs",
			platform: constants.PlatformOpenShift,
			wantUser: nil,
			wantGrp:  nil,
			wantFS:   nil,
		},
		{
			name:     "empty platform defaults to pinning IDs",
			platform: "",
			wantUser: ptr.To(constants.UserBackup),
			wantGrp:  ptr.To(constants.GroupBackup),
			wantFS:   ptr.To(constants.GroupBackup),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jobs := ExecutorJobs{Platform: tt.platform}
			job, err := jobs.build(t.Context(), logr.Discard(), cluster, "test-job", "test-cluster-1")
			if err != nil {
				t.Fatalf("jobs.build() error = %v", err)
			}

			sc := job.Spec.Template.Spec.SecurityContext
			if sc == nil {
				t.Fatal("SecurityContext is nil")
			}

			if !ptrInt64Equal(sc.RunAsUser, tt.wantUser) {
				t.Errorf("RunAsUser = %v, want %v", ptrInt64Value(sc.RunAsUser), ptrInt64Value(tt.wantUser))
			}
			if !ptrInt64Equal(sc.RunAsGroup, tt.wantGrp) {
				t.Errorf("RunAsGroup = %v, want %v", ptrInt64Value(sc.RunAsGroup), ptrInt64Value(tt.wantGrp))
			}
			if !ptrInt64Equal(sc.FSGroup, tt.wantFS) {
				t.Errorf("FSGroup = %v, want %v", ptrInt64Value(sc.FSGroup), ptrInt64Value(tt.wantFS))
			}
		})
	}
}

func TestBuildUpgradeExecutorJob_AllowsOIDCWithoutUpgradeConfig(t *testing.T) {
	t.Setenv(constants.EnvOperatorVersion, "0.0.0-test")

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
			UID:       "test-cluster-uid",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 3,
			SelfInit: &openbaov1alpha1.SelfInitConfig{
				Enabled: true,
				OIDC: &openbaov1alpha1.SelfInitOIDCConfig{
					Enabled: true,
				},
			},
			Upgrade: nil,
		},
	}

	jobs := ExecutorJobs{
		Platform:     constants.PlatformKubernetes,
		ClientConfig: portopenbao.ClientConfig{JWTAuthStrategy: portopenbao.JWTAuthStrategyStandard},
	}
	job, err := jobs.build(t.Context(), logr.Discard(), cluster, "test-job", "test-cluster-0")
	if err != nil {
		t.Fatalf("jobs.build() error = %v", err)
	}

	if job.Spec.Template.Spec.ServiceAccountName != "test-cluster-upgrade-serviceaccount" {
		t.Fatalf("ServiceAccountName = %q, want %q", job.Spec.Template.Spec.ServiceAccountName, "test-cluster-upgrade-serviceaccount")
	}

	foundRole := false
	foundStrategy := false
	for _, env := range job.Spec.Template.Spec.Containers[0].Env {
		if env.Name == constants.EnvUpgradeJWTAuthRole {
			foundRole = true
			if env.Value != portauth.RoleNameUpgrade {
				t.Fatalf("UPGRADE_JWT_AUTH_ROLE = %q, want %q", env.Value, portauth.RoleNameUpgrade)
			}
		}
		if env.Name == constants.EnvOpenBaoJWTAuthStrategy {
			foundStrategy = true
			if env.Value != portopenbao.JWTAuthStrategyStandard {
				t.Fatalf("OPENBAO_JWT_AUTH_STRATEGY = %q, want %q", env.Value, portopenbao.JWTAuthStrategyStandard)
			}
		}
	}
	if !foundRole {
		t.Fatalf("missing %s env var", constants.EnvUpgradeJWTAuthRole)
	}
	if !foundStrategy {
		t.Fatalf("missing %s env var", constants.EnvOpenBaoJWTAuthStrategy)
	}
}

func TestBuildUpgradeExecutorJob_SetsResourceRequirements(t *testing.T) {
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
			UID:       "test-cluster-uid",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 3,
			Upgrade: &openbaov1alpha1.UpgradeConfig{
				Image:       "test-image",
				JWTAuthRole: "test-role",
			},
		},
	}

	jobs := ExecutorJobs{Platform: constants.PlatformKubernetes}
	job, err := jobs.build(t.Context(), logr.Discard(), cluster, "test-job", "test-cluster-1")
	if err != nil {
		t.Fatalf("jobs.build() error = %v", err)
	}

	resources := job.Spec.Template.Spec.Containers[0].Resources
	if got := resources.Requests[corev1.ResourceCPU]; got.Cmp(resource.MustParse("100m")) != 0 {
		t.Fatalf("CPU request = %s, want 100m", got.String())
	}
	if got := resources.Requests[corev1.ResourceMemory]; got.Cmp(resource.MustParse("128Mi")) != 0 {
		t.Fatalf("memory request = %s, want 128Mi", got.String())
	}
	if got := resources.Limits[corev1.ResourceCPU]; got.Cmp(resource.MustParse("500m")) != 0 {
		t.Fatalf("CPU limit = %s, want 500m", got.String())
	}
	if got := resources.Limits[corev1.ResourceMemory]; got.Cmp(resource.MustParse("512Mi")) != 0 {
		t.Fatalf("memory limit = %s, want 512Mi", got.String())
	}
}

func TestBuildUpgradeExecutorJob_RequiresJWTAuthWhenOIDCDisabled(t *testing.T) {
	t.Setenv(constants.EnvOperatorVersion, "0.0.0-test")

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 3,
			SelfInit: &openbaov1alpha1.SelfInitConfig{
				Enabled: true,
				OIDC: &openbaov1alpha1.SelfInitOIDCConfig{
					Enabled: false,
				},
			},
			Upgrade: nil,
		},
	}

	jobs := ExecutorJobs{Platform: constants.PlatformKubernetes}
	_, err := jobs.build(t.Context(), logr.Discard(), cluster, "test-job", "test-cluster-0")
	if err == nil {
		t.Fatalf("jobs.build() expected error, got nil")
	}
}

func TestBuildUpgradeExecutorJob_DefaultImageConfigurationError(t *testing.T) {
	t.Setenv(constants.EnvOperatorVersion, "")

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 3,
			SelfInit: &openbaov1alpha1.SelfInitConfig{
				Enabled: true,
				OIDC: &openbaov1alpha1.SelfInitOIDCConfig{
					Enabled: true,
				},
			},
		},
	}

	jobs := ExecutorJobs{Platform: constants.PlatformKubernetes}
	_, err := jobs.build(t.Context(), logr.Discard(), cluster, "test-job", "test-cluster-0")
	if err == nil {
		t.Fatal("jobs.build() error = nil, want error")
	}
	if reason, ok := operatorerrors.Reason(err); !ok || reason != constants.ReasonHelperImageConfigurationInvalid {
		t.Fatalf("reason = %q,%v want %q,true", reason, ok, constants.ReasonHelperImageConfigurationInvalid)
	}
}

func ptrInt64Equal(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func ptrInt64Value(p *int64) int64 {
	if p == nil {
		return -1
	}
	return *p
}

func TestEnsureExecutorJob_CreateAlreadyExists(t *testing.T) {
	started := metav1.NewTime(time.Now().Add(-time.Second))
	scheme := runtime.NewScheme()
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
			UID:       "test-cluster-uid",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Replicas: 3,
			Upgrade: &openbaov1alpha1.UpgradeConfig{
				Image:       "upgrade-executor:0.1.0",
				JWTAuthRole: "upgrade-role",
			},
		},
		Status: openbaov1alpha1.OpenBaoClusterStatus{Upgrade: &openbaov1alpha1.UpgradeProgress{StartedAt: &started}},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*batchv1.Job); ok {
					obj.SetCreationTimestamp(metav1.Now())
					if err := c.Create(ctx, obj, opts...); err != nil {
						return err
					}
					return apierrors.NewAlreadyExists(schema.GroupResource{Group: "batch", Resource: "jobs"}, obj.GetName())
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()

	jobs := ExecutorJobs{Client: k8sClient, Scheme: scheme, Verifier: nil}
	result, err := jobs.Ensure(t.Context(), logr.Discard(), cluster, "test-cluster-1", allowTestJob)
	require.NoError(t, err)
	require.NotNil(t, result)

	require.Equal(t, "upgrade-test-cluster-rolling-stepdown-leader-91f3c39278", result.Name)
	require.Equal(t, "test-cluster-1", result.Annotations["openbao.org/upgrade-run-id"])
	require.Contains(t, result.Spec.Template.Spec.Containers[0].Env,
		corev1.EnvVar{Name: constants.EnvUpgradeStepDownPod, Value: "test-cluster-1"})
	require.Empty(t, result.Status.Conditions)
	require.Zero(t, result.Status.Succeeded)
	require.Zero(t, result.Status.Failed)
	// Existing Jobs remain observable after the authority to start one expires.
	read, err := jobs.Ensure(t.Context(), logr.Discard(), cluster, "test-cluster-1", nil)
	require.NoError(t, err)
	require.Equal(t, result, read)
}

func TestEnsureExecutorJob_RejectsForeignSucceededJob(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))

	cluster := &openbaov1alpha1.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{
		Name:      "test-cluster",
		Namespace: "default",
		UID:       "test-cluster-uid",
	}}
	jobName := ExecutorJobName(cluster, "run-1")
	foreignJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: cluster.Namespace},
		Status:     batchv1.JobStatus{Succeeded: 1},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(foreignJob).Build()

	jobs := ExecutorJobs{Client: k8sClient, Scheme: scheme, Verifier: nil}
	result, err := jobs.Ensure(t.Context(), logr.Discard(), cluster, "run-1", allowTestJob)
	require.Nil(t, result)
	assert.ErrorContains(t, err, "requires managed controller owner OpenBaoCluster")
}

func TestEnsureExecutorJob_VerifiesDefaultUpgradeExecutorImageForHardenedCluster(t *testing.T) {
	t.Setenv(constants.EnvOperatorVersion, "0.1.0")

	scheme := runtime.NewScheme()
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))

	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "default",
			UID:       "test-cluster-uid",
		},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{
			Profile:  openbaov1alpha1.ProfileHardened,
			Replicas: 3,
			Upgrade: &openbaov1alpha1.UpgradeConfig{
				JWTAuthRole: "upgrade-role",
			},
		},
	}

	verifier := &captureImageVerifier{
		digest: constants.DefaultUpgradeImageRepository + "@sha256:1111111111111111111111111111111111111111111111111111111111111111",
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	jobs := ExecutorJobs{Client: k8sClient, Scheme: scheme, Verifier: verifier}
	publish := func(allow func(context.Context) error) (*batchv1.Job, error) {
		return jobs.Ensure(t.Context(), logr.Discard(), cluster, "test-cluster-1", allow)
	}
	_, err := publish(nil)
	require.ErrorContains(t, err, "authorization")
	verifier.called = false
	denied := apierrors.NewServiceUnavailable("lock expired")
	_, err = publish(func(context.Context) error {
		require.True(t, verifier.called, "authorization must follow image verification")
		return denied
	})
	require.ErrorIs(t, err, denied)
	list := &batchv1.JobList{}
	require.NoError(t, k8sClient.List(t.Context(), list))
	require.Empty(t, list.Items)
	result, err := publish(allowTestJob)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, verifier.called)
	require.Equal(t, constants.DefaultUpgradeImageRepository+":0.1.0", verifier.imageRef)

	job := &batchv1.Job{}
	err = k8sClient.Get(context.Background(), client.ObjectKey{
		Namespace: cluster.Namespace,
		Name:      result.Name,
	}, job)
	require.NoError(t, err)
	require.Len(t, job.Spec.Template.Spec.Containers, 1)
	assert.Equal(t, verifier.digest, job.Spec.Template.Spec.Containers[0].Image)
}

func allowTestJob(context.Context) error { return nil }

func TestInterruptedStepDownFindsExactReceipt(t *testing.T) {
	t.Parallel()
	scheme := runtime.NewScheme()
	require.NoError(t, openbaov1alpha1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	cluster := &openbaov1alpha1.OpenBaoCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default", UID: "original"},
		Spec: openbaov1alpha1.OpenBaoClusterSpec{Replicas: 3, Upgrade: &openbaov1alpha1.UpgradeConfig{
			Image: "executor:test", JWTAuthRole: "upgrade",
		}},
		Status: openbaov1alpha1.OpenBaoClusterStatus{Upgrade: &openbaov1alpha1.UpgradeProgress{
			ExecutionID: "attempt-3", Inputs: &openbaov1alpha1.RollingUpgradeInputs{Replicas: 5},
		}},
	}
	cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "rev"})
	runID := RollingStepDownRunID(cluster, "test-cluster-rev-4")
	require.Equal(t, "upgrade-test-cluster-rolling-stepdown-leader-d53c14ab78", ExecutorJobName(cluster, runID))
	require.Equal(t, "upgrade-test-cluster-rolling-stepdown-leader-53c341c769", ExecutorJobName(cluster, "test-cluster-rev-4"))
	var creates int
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			creates++
			job := obj.(*batchv1.Job)
			job.UID = "receipt"
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			if err := c.Create(ctx, job, opts...); err != nil {
				return err
			}
			return context.DeadlineExceeded
		},
	}).Build()
	jobs := ExecutorJobs{Client: c, Reader: c, Scheme: scheme}
	result, err := jobs.Ensure(t.Context(), logr.Discard(), cluster, runID, allowTestJob)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, result)
	// The receipt survives loss of authority and a subsequent edit of the request.
	cluster.Spec.Replicas = 1
	receipt, err := jobs.Ensure(t.Context(), logr.Discard(), cluster, runID, nil)
	require.NoError(t, err)
	require.Equal(t, 1, creates)
	require.Equal(t, "receipt", string(receipt.UID))
	require.Len(t, receipt.Status.Conditions, 1)
	require.Equal(t, batchv1.JobComplete, receipt.Status.Conditions[0].Type)
	require.Equal(t, corev1.ConditionTrue, receipt.Status.Conditions[0].Status)
	require.Equal(t, runID, receipt.Annotations["openbao.org/upgrade-run-id"])
	require.Equal(t, "rolling-stepdown-leader", receipt.Annotations["openbao.org/upgrade-action"])
	require.Len(t, receipt.Spec.Template.Spec.Containers, 1)
	env := make(map[string]string)
	for _, v := range receipt.Spec.Template.Spec.Containers[0].Env {
		require.NotContains(t, env, v.Name)
		env[v.Name] = v.Value
	}
	require.Equal(t, "rolling-stepdown-leader", env[constants.EnvUpgradeAction])
	require.Equal(t, "rev", env["UPGRADE_BLUE_REVISION"])
	require.Equal(t, "5", env[constants.EnvClusterReplicas])
	require.Equal(t, "test-cluster-rev-4", env["UPGRADE_STEP_DOWN_POD"])
	require.NotContains(t, env, "UPGRADE_GREEN_REVISION")
	require.NotContains(t, env, "UPGRADE_BLUE_REPLICAS")

	receipt.Annotations["openbao.org/upgrade-action"] = "bluegreen-repair-consensus"
	require.NoError(t, c.Update(t.Context(), receipt))
	result, err = jobs.Ensure(t.Context(), logr.Discard(), cluster, runID, allowTestJob)
	require.ErrorContains(t, err, "unexpected action or attempt identity")
	require.Nil(t, result)
	require.Equal(t, 1, creates)
}
