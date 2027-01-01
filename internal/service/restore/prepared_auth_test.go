package restore

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

func restoreTokenForTest(r *api.OpenBaoRestore) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: r.Spec.TokenSecretRef.Name, Namespace: r.Namespace,
			Labels: map[string]string{
				constants.LabelOpenBaoCluster:           r.Spec.Cluster,
				constants.LabelOpenBaoCredentialPurpose: constants.LabelValueCredentialPurposeRestoreToken,
			},
		},
		Data: map[string][]byte{"token": []byte("fixture-token")},
	}
}

func TestPreparedRestoreRejectsAuthChangeBeforeHold(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		enableOIDC, omitSecret bool
	}{
		{"switch to JWT", true, false},
		{"switch to JWT while the old Secret is missing", true, true},
		{"switch to a static token", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := preparedRestoreRequest()
			t.Setenv(constants.EnvOperatorBackupImage, r.Spec.Image)
			r.Spec.TokenSecretRef = &corev1.LocalObjectReference{Name: "restore-token"}
			f := newPreparedRestoreFixture(t, r)
			if !tc.omitSecret {
				require.NoError(t, f.base.Create(t.Context(), restoreTokenForTest(r)))
			}
			original := f.cluster(t)
			original.Spec.SelfInit = &api.SelfInitConfig{Enabled: true, OIDC: &api.SelfInitOIDCConfig{Enabled: !tc.enableOIDC}}
			live := original.DeepCopy()
			live.Spec.SelfInit.OIDC.Enabled = tc.enableOIDC
			require.NoError(t, f.base.Update(t.Context(), live))

			// The rendered Job still uses the configuration from the earlier read.
			manager := NewManager(f.client, f.scheme, nil, nil, "")
			_, err := manager.createRestoreJob(t.Context(), testLogger(), f.restore(t), original, r.Status.Execution.JobName)
			require.ErrorContains(t, err, "authentication changed")
			require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
			require.Zero(t, f.jobCreates)
			require.Nil(t, f.restore(t).Status.Execution.CommittedAt)
			f.requireLockHeld(t)

			require.NoError(t, f.step(t))
			f.requireCreatedIdentity(t)
			condition := meta.FindStatusCondition(f.restore(t).Status.Conditions, RestoreConfigurationConditionType)
			require.NotNil(t, condition)
			require.Equal(t, metav1.ConditionTrue, condition.Status)
			env := f.job(t).Spec.Template.Spec.Containers[0].Env
			if tc.enableOIDC {
				require.Contains(t, condition.Message, "JWT role")
				require.Contains(t, env, corev1.EnvVar{Name: constants.EnvBackupAuthMethod, Value: constants.BackupAuthMethodJWT})
				for _, item := range env {
					require.NotEqual(t, constants.EnvBackupTokenPath, item.Name)
				}
			} else {
				require.Contains(t, condition.Message, "token Secret")
				require.Contains(t, env, corev1.EnvVar{Name: constants.EnvBackupAuthMethod, Value: constants.BackupAuthMethodToken})
				require.Contains(t, env, corev1.EnvVar{Name: constants.EnvBackupTokenPath, Value: restoreTokenMountPath + "/token"})
			}
		})
	}
}

func TestPreparedRestoreKeepsExplicitRoleWhenBootstrapChanges(t *testing.T) {
	r := preparedRestoreRequest()
	r.Spec.JWTAuthRole = "custom-restore"
	r.Spec.TokenSecretRef = &corev1.LocalObjectReference{Name: "unused"}
	f := newPreparedRestoreFixture(t, r)
	original := f.cluster(t)
	original.Spec.SelfInit = &api.SelfInitConfig{Enabled: true, OIDC: &api.SelfInitOIDCConfig{Enabled: true}}

	manager := NewManager(f.client, f.scheme, nil, nil, "")
	_, err := manager.createRestoreJob(t.Context(), testLogger(), f.restore(t), original, r.Status.Execution.JobName)
	require.NoError(t, err)
	f.requireCreatedIdentity(t)
	env := f.job(t).Spec.Template.Spec.Containers[0].Env
	require.Contains(t, env, corev1.EnvVar{Name: constants.EnvBackupJWTAuthRole, Value: r.Spec.JWTAuthRole})
}

func TestPreparedRestoreRefreshesFailedReadinessOnJWTRetry(t *testing.T) {
	r := preparedRestoreRequest()
	t.Setenv(constants.EnvOperatorBackupImage, r.Spec.Image)
	r.Spec.TokenSecretRef = &corev1.LocalObjectReference{Name: "missing"}
	f := newPreparedRestoreFixture(t, r)
	// Interrupt the terminal write after the controller records the missing Secret.
	interrupted := apierrors.NewServiceUnavailable("failure status write interrupted")
	f.client = interceptor.NewClient(f.base, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if req, ok := obj.(*api.OpenBaoRestore); ok && subresource == "status" && req.Status.Phase == api.RestorePhaseFailed {
				return interrupted
			}
			return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
		},
	})
	require.ErrorIs(t, f.step(t), interrupted)
	stored := f.restore(t)
	require.Equal(t, api.RestoreExecutionStagePrepared, stored.Status.Execution.Stage)
	require.Nil(t, stored.Status.Execution.CommittedAt)
	condition := meta.FindStatusCondition(stored.Status.Conditions, RestoreConfigurationConditionType)
	require.NotNil(t, condition)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, constants.ReasonTokenSecretMissing, condition.Reason)
	f.requireLockHeld(t)

	f.client = f.base
	cluster := f.cluster(t)
	cluster.Spec.SelfInit = &api.SelfInitConfig{Enabled: true, OIDC: &api.SelfInitOIDCConfig{Enabled: true}}
	require.NoError(t, f.base.Update(t.Context(), cluster))
	require.NoError(t, f.step(t))
	f.requireCreatedIdentity(t)
	require.Contains(t, f.job(t).Spec.Template.Spec.Containers[0].Env,
		corev1.EnvVar{Name: constants.EnvBackupAuthMethod, Value: constants.BackupAuthMethodJWT})
	condition = meta.FindStatusCondition(f.restore(t).Status.Conditions, RestoreConfigurationConditionType)
	require.NotNil(t, condition)
	require.Equal(t, metav1.ConditionTrue, condition.Status)
	require.NotEqual(t, constants.ReasonTokenSecretMissing, condition.Reason)
	require.Contains(t, condition.Message, "JWT role")
}

func TestPreparedRestoreLosesDefaultRoleWithoutToken(t *testing.T) {
	r := preparedRestoreRequest()
	f := newPreparedRestoreFixture(t, r)
	initial := f.cluster(t)
	initial.Spec.SelfInit = &api.SelfInitConfig{Enabled: true, OIDC: &api.SelfInitOIDCConfig{Enabled: true}}
	manager := NewManager(f.client, f.scheme, nil, nil, "")
	_, result, err := manager.reconcileExecutionReadiness(t.Context(), testLogger(), f.restore(t), initial)
	require.NoError(t, err)
	require.Nil(t, result)

	require.NoError(t, f.step(t))
	stored := f.restore(t)
	require.Equal(t, api.RestorePhaseFailed, stored.Status.Phase)
	condition := meta.FindStatusCondition(stored.Status.Conditions, RestoreConfigurationConditionType)
	require.NotNil(t, condition)
	require.Equal(t, constants.ReasonAuthenticationRequired, condition.Reason)
	require.Nil(t, stored.Status.Execution.CommittedAt)
	require.Zero(t, f.jobCreates)
	require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
	require.Nil(t, f.cluster(t).Status.OperationLock)
}

func TestPreparedRestoreSelectsS3Executor(t *testing.T) {
	const current = "registry.example/backup@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const older = "registry.example/backup:0.7.0"
	const readOnly = "restore-read-only-source"
	t.Setenv(constants.EnvOperatorVersion, "")
	for _, tc := range []struct {
		name, deployment, requested, inherited string
		explicitS3, oidc                       bool
		role, wantImage, wantMode, wantError   string
	}{
		{name: "default S3 rejects inherited override", deployment: current, inherited: older,
			wantError: "require the operator's backup executor"},
		{name: "explicit S3 rejects request override", explicitS3: true, deployment: current, requested: older, inherited: current,
			wantError: "require the operator's backup executor"},
		{name: "override cannot replace missing deployment default", requested: current,
			wantError: "configure the release-matched backup executor"},
		{name: "use operator default", deployment: current, wantImage: current, wantMode: readOnly},
		{name: "inherit matching digest", deployment: current, inherited: current, explicitS3: true,
			wantImage: current, wantMode: readOnly},
		{name: "matching request wins over older backup", deployment: current, requested: current, inherited: older,
			wantImage: current, wantMode: readOnly},
		{name: "outdated deployment must still understand the new mode", deployment: older,
			wantImage: older, wantMode: readOnly},
		{name: "explicit JWT accepts request override", deployment: current, requested: older, role: "restore",
			wantImage: older, wantMode: "restore"},
		{name: "default JWT accepts inherited override without deployment default", inherited: older, oidc: true,
			wantImage: older, wantMode: "restore"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvOperatorBackupImage, tc.deployment)
			r := preparedRestoreRequest()
			r.Spec.Image = tc.requested
			r.Spec.JWTAuthRole = tc.role
			r.Spec.TokenSecretRef = &corev1.LocalObjectReference{Name: "restore-token"}
			if tc.explicitS3 {
				r.Spec.Source.Target.Provider = constants.StorageProviderS3
			}
			f := newPreparedRestoreFixture(t, r)
			cluster := f.cluster(t)
			cluster.Spec.Backup = &api.BackupSchedule{Image: tc.inherited}
			if tc.oidc {
				cluster.Spec.SelfInit = &api.SelfInitConfig{Enabled: true, OIDC: &api.SelfInitOIDCConfig{Enabled: true}}
			}
			require.NoError(t, f.base.Update(t.Context(), cluster))
			require.NoError(t, f.base.Create(t.Context(), restoreTokenForTest(r)))

			require.NoError(t, f.step(t))
			if tc.wantError != "" {
				stored := f.restore(t)
				require.Equal(t, api.RestorePhaseFailed, stored.Status.Phase)
				require.Contains(t, stored.Status.Message, tc.wantError)
				require.Nil(t, stored.Status.Execution.CommittedAt)
				require.Zero(t, f.jobCreates)
				require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
				require.Nil(t, f.cluster(t).Status.OperationLock)
				return
			}
			f.requireCreatedIdentity(t)
			container := f.job(t).Spec.Template.Spec.Containers[0]
			require.Equal(t, tc.wantImage, container.Image)
			require.Contains(t, container.Env, corev1.EnvVar{Name: "EXECUTOR_MODE", Value: tc.wantMode})
		})
	}
}

func TestPreparedRestoreRechecksS3ExecutorBeforeHoldOrRejection(t *testing.T) {
	const current = "registry.example/backup:current"
	const older = "registry.example/backup:0.7.0"
	t.Setenv(constants.EnvOperatorBackupImage, current)
	for _, tc := range []struct {
		name, original, live string
		enableOIDC           bool
	}{
		{name: "inherited image changed before hold", original: current, live: older},
		{name: "inherited image corrected before rejection", original: older, live: current},
		{name: "JWT enabled before rejection", original: older, live: older, enableOIDC: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := preparedRestoreRequest()
			r.Spec.Image = ""
			r.Spec.TokenSecretRef = &corev1.LocalObjectReference{Name: "restore-token"}
			f := newPreparedRestoreFixture(t, r)
			require.NoError(t, f.base.Create(t.Context(), restoreTokenForTest(r)))
			original := f.cluster(t)
			original.Spec.Backup = &api.BackupSchedule{Image: tc.original}
			live := original.DeepCopy()
			live.Spec.Backup.Image = tc.live
			if tc.enableOIDC {
				live.Spec.SelfInit = &api.SelfInitConfig{Enabled: true, OIDC: &api.SelfInitOIDCConfig{Enabled: true}}
			}
			require.NoError(t, f.base.Update(t.Context(), live))

			manager := NewManager(f.client, f.scheme, nil, nil, "")
			_, err := manager.createRestoreJob(t.Context(), testLogger(), f.restore(t), original, r.Status.Execution.JobName)
			require.ErrorContains(t, err, "changed during preparation")
			require.Nil(t, f.restore(t).Status.Execution.CommittedAt)
			require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
			require.Zero(t, f.jobCreates)
			f.requireLockHeld(t)

			require.NoError(t, f.step(t))
			if tc.live == older && !tc.enableOIDC {
				require.Equal(t, api.RestorePhaseFailed, f.restore(t).Status.Phase)
				require.Zero(t, f.jobCreates)
				require.Nil(t, f.cluster(t).Status.OperationLock)
				return
			}
			f.requireCreatedIdentity(t)
			container := f.job(t).Spec.Template.Spec.Containers[0]
			require.Equal(t, tc.live, container.Image)
			mode := constants.ExecutorModeRestoreReadOnlySource
			if tc.enableOIDC {
				mode = constants.ExecutorModeRestore
			}
			require.Contains(t, container.Env, corev1.EnvVar{Name: constants.EnvExecutorMode, Value: mode})
		})
	}
}

func TestPreparedRestoreReleasesInterruptedHoldAfterImageRejection(t *testing.T) {
	t.Setenv(constants.EnvOperatorBackupImage, "registry.example/backup:current")
	r := preparedRestoreRequest()
	r.Spec.Image = ""
	r.Spec.TokenSecretRef = &corev1.LocalObjectReference{Name: "restore-token"}
	f := newPreparedRestoreFixture(t, r)
	require.NoError(t, f.base.Create(t.Context(), restoreTokenForTest(r)))

	// Preparation stopped after the hold write but before execution commitment.
	manager := NewManager(f.client, f.scheme, nil, nil, "")
	require.NoError(t, manager.holdTarget(t.Context(), f.restore(t), f.cluster(t)))
	cluster := f.cluster(t)
	marker := cluster.Annotations[constants.AnnotationRestoreHold]
	require.NotEmpty(t, marker)
	cluster.Spec.Backup = &api.BackupSchedule{Image: "registry.example/backup:0.7.0"}
	require.NoError(t, f.base.Update(t.Context(), cluster))

	// Fail the first cleanup patch so the next reconciliation must release the hold.
	f.client = interceptor.NewClient(f.base, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*api.OpenBaoCluster); ok {
				return apierrors.NewServiceUnavailable("target temporarily unavailable")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	require.NoError(t, f.step(t))
	stored := f.restore(t)
	require.Equal(t, api.RestorePhaseFailed, stored.Status.Phase)
	require.Contains(t, stored.Status.Message, "require the operator's backup executor")
	require.Nil(t, stored.Status.Execution.CommittedAt)
	require.Equal(t, marker, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
	f.requireLockHeld(t)

	f.client = f.base
	require.NoError(t, f.step(t))
	require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
	require.Nil(t, f.cluster(t).Status.OperationLock)
	require.Nil(t, f.restore(t).Status.Execution.CommittedAt)
	require.Zero(t, f.jobCreates)
}

func TestPreparedRestoreRejectsImageOnDeletingTarget(t *testing.T) {
	t.Setenv(constants.EnvOperatorBackupImage, "registry.example/backup:current")
	r := preparedRestoreRequest()
	r.Spec.TokenSecretRef = &corev1.LocalObjectReference{Name: "restore-token"}
	f := newPreparedRestoreFixture(t, r)
	require.NoError(t, f.base.Create(t.Context(), restoreTokenForTest(r)))

	// A temporary failure reading the target must not finalize a stale rejection.
	unavailable := apierrors.NewServiceUnavailable("test read error")
	reader := interceptor.NewClient(f.base, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return unavailable
		},
	})
	m := NewManager(f.client, f.scheme, nil, nil, "").WithReader(reader)
	_, err := m.createRestoreJob(t.Context(), testLogger(), f.restore(t), f.cluster(t), r.Status.Execution.JobName)
	require.ErrorIs(t, err, unavailable)
	require.Equal(t, api.RestorePhaseRunning, f.restore(t).Status.Phase)
	f.requireLockHeld(t)

	// A finalizer keeps the original target visible after deletion starts.
	cluster := f.cluster(t)
	cluster.Finalizers = append(cluster.Finalizers, "test.kubebao.org/retain")
	require.NoError(t, f.base.Update(t.Context(), cluster))
	require.NoError(t, f.base.Delete(t.Context(), cluster))
	require.NotNil(t, f.cluster(t).DeletionTimestamp)
	require.NoError(t, f.step(t))
	stored := f.restore(t)
	require.Equal(t, api.RestorePhaseFailed, stored.Status.Phase)
	require.Contains(t, stored.Status.Message, "require the operator's backup executor")
	require.Nil(t, stored.Status.Execution.CommittedAt)
	require.Zero(t, f.jobCreates)
	require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
	require.Nil(t, f.cluster(t).Status.OperationLock)
}
