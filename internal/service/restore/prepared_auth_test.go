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

func TestPreparedRestoreRechecksStaticToken(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*corev1.Secret)
		reason string
	}{
		{name: "valid identity"},
		{"wrong cluster", func(secret *corev1.Secret) {
			secret.Labels[constants.LabelOpenBaoCluster] = "other"
		}, constants.ReasonTokenSecretInvalid},
		{"missing purpose", func(secret *corev1.Secret) {
			delete(secret.Labels, constants.LabelOpenBaoCredentialPurpose)
		}, constants.ReasonTokenSecretInvalid},
		{name: "deleted Secret", reason: constants.ReasonTokenSecretMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := preparedRestoreRequest()
			r.Spec.TokenSecretRef = &corev1.LocalObjectReference{Name: "restore-token"}
			f := newPreparedRestoreFixture(t, r)
			secret := restoreTokenForTest(r)
			if tc.change != nil {
				tc.change(secret)
			}
			if tc.reason != constants.ReasonTokenSecretMissing {
				require.NoError(t, f.base.Create(t.Context(), secret))
			}

			// A Shared-mode target used the default JWT role at validation.
			// Its next reconciliation sees OIDC disabled and must check the token.
			initial := f.cluster(t)
			initial.Spec.SelfInit = &api.SelfInitConfig{Enabled: true, OIDC: &api.SelfInitOIDCConfig{Enabled: true}}
			writer := interceptor.NewClient(f.base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Secret); ok {
						t.Fatal("Secret read through cached client")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			manager := NewManager(writer, f.scheme, nil, nil, "").WithReader(f.base)
			result, err := manager.validateExecutionReadiness(t.Context(), testLogger(), f.restore(t), initial)
			require.NoError(t, err)
			require.Nil(t, result)
			_, err = manager.Reconcile(t.Context(), testLogger(), f.restore(t))
			require.NoError(t, err)
			if tc.reason == "" {
				f.requireCreatedIdentity(t)
				return
			}
			stored := f.restore(t)
			require.Equal(t, api.RestorePhaseFailed, stored.Status.Phase)
			condition := meta.FindStatusCondition(stored.Status.Conditions, RestoreConfigurationConditionType)
			require.NotNil(t, condition)
			require.Equal(t, tc.reason, condition.Reason)
			require.Nil(t, stored.Status.Execution.CommittedAt)
			require.Zero(t, f.jobCreates)
			require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
			require.Nil(t, f.cluster(t).Status.OperationLock)
		})
	}
}

func TestPreparedRestoreTokenReadErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		retry bool
	}{
		{"denied", apierrors.NewForbidden(corev1.Resource("secrets"), "restore-token", nil), false},
		{"throttled", apierrors.NewTooManyRequests("retry", 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := preparedRestoreRequest()
			r.Spec.TokenSecretRef = &corev1.LocalObjectReference{Name: "restore-token"}
			f := newPreparedRestoreFixture(t, r)
			require.NoError(t, f.base.Create(t.Context(), restoreTokenForTest(r)))
			reader := interceptor.NewClient(f.base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Secret); ok {
						return tc.err
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			manager := NewManager(f.client, f.scheme, nil, nil, "").WithReader(reader)
			_, err := manager.Reconcile(t.Context(), testLogger(), f.restore(t))
			require.Zero(t, f.jobCreates)
			require.Nil(t, f.restore(t).Status.Execution.CommittedAt)
			require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
			if tc.retry {
				require.ErrorIs(t, err, tc.err)
				f.requireLockHeld(t)
				require.NoError(t, f.step(t))
				f.requireCreatedIdentity(t)
				return
			}
			require.NoError(t, err)
			require.Equal(t, api.RestorePhaseFailed, f.restore(t).Status.Phase)
			require.Nil(t, f.cluster(t).Status.OperationLock)
		})
	}
}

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

func TestPreparedRestoreRefreshesFailedReadinessOnJWTRetry(t *testing.T) {
	r := preparedRestoreRequest()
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
	result, err := manager.validateExecutionReadiness(t.Context(), testLogger(), f.restore(t), initial)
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
