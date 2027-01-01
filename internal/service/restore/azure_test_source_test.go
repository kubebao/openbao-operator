package restore

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/storageenv"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

const azureReaderRole = "azure-reader"

func azureTestRequest(profile api.Profile) (*api.OpenBaoRestore, *api.OpenBaoCluster) {
	r := preparedRestoreRequest()
	r.Spec.TargetLifecycle = api.RestoreTargetLifecycleDisposable
	r.Spec.ClusterTemplate = &api.RestoreClusterTemplate{}
	r.Spec.Source.AllowUnverifiedSnapshot = true
	r.Spec.Source.Target = api.BackupTarget{Provider: constants.StorageProviderAzure, Bucket: "snapshots",
		Azure:                &api.AzureTargetConfig{StorageAccount: "example"},
		CredentialsSecretRef: &corev1.LocalObjectReference{Name: "reader"}}
	r.Spec.JWTAuthRole = azureReaderRole
	r.Annotations = map[string]string{
		constants.AnnotationRestoreTestSource:      "source-uid",
		constants.AnnotationRestoreTestAzureSource: "primary/source/" + string(profile),
	}
	source := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: "primary", UID: "source-uid"}}
	source.Spec.Profile = profile
	source.Status.Backup = &api.BackupStatus{RestoreTest: &api.RestoreTestStatus{Active: &api.RestoreTestRun{
		Namespace: r.Namespace, Name: r.Name, Key: r.Spec.Source.Key, UID: r.UID,
	}}}
	return r, source
}

func addAzureTestSource(t *testing.T, f *restoreRecoveryFixture, source *api.OpenBaoCluster) {
	t.Helper()
	reader := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: f.key.Namespace, Name: "reader"},
		Data: map[string][]byte{"connectionString": []byte("AccountName=example;AccountKey=cmVhZGVy")}}
	require.NoError(t, f.base.Create(t.Context(), reader))
	if source != nil {
		status := source.Status.DeepCopy()
		require.NoError(t, f.base.Create(t.Context(), source))
		source.Status = *status
		require.NoError(t, f.base.Status().Update(t.Context(), source))
	}
}

func TestAzureRestoreTestWaitsForSourceBindingAcrossRestarts(t *testing.T) {
	for _, profile := range []api.Profile{api.ProfileHardened, api.ProfileDevelopment} {
		t.Run(string(profile), func(t *testing.T) {
			r, source := azureTestRequest(profile)
			source.Status.Backup.RestoreTest.Active.UID = ""
			f := newPreparedRestoreFixture(t, r)
			addAzureTestSource(t, f, source)
			require.NoError(t, f.step(t))
			require.Zero(t, f.jobCreates)
			// This fixture represents an interrupted attempt that already placed the hold.
			require.Equal(t, string(r.UID), f.cluster(t).Annotations[constants.AnnotationRestoreHold])
			require.Nil(t, f.restore(t).Status.Execution.CommittedAt)
			condition := meta.FindStatusCondition(f.restore(t).Status.Conditions, RestoreConfigurationConditionType)
			require.NotNil(t, condition)
			require.Equal(t, "AwaitingSourceBinding", condition.Reason)
			require.NoError(t, f.base.Get(t.Context(), client.ObjectKeyFromObject(source), source))
			source.Status.Backup.RestoreTest.Active.UID = r.UID
			require.NoError(t, f.base.Status().Update(t.Context(), source))
			require.NoError(t, f.step(t))
			f.requireCreatedIdentity(t)
			require.Equal(t, api.ProfileDevelopment, f.cluster(t).Spec.Profile)
			pod := f.job(t).Spec.Template.Spec
			container := pod.Containers[0]
			require.Equal(t, r.Spec.Image, container.Image)
			var modes, flags []string
			for _, env := range container.Env {
				switch env.Name {
				case constants.EnvExecutorMode:
					modes = append(modes, env.Value)
				case constants.EnvBackupAzureRequireHTTPS:
					flags = append(flags, env.Value)
				}
			}
			if profile == api.ProfileHardened {
				require.Equal(t, []string{"restore-azure-identity"}, modes)
				require.Equal(t, []string{"true"}, flags)
			} else {
				require.Equal(t, []string{"restore"}, modes)
				require.Empty(t, flags)
			}
			var reader string
			for _, volume := range pod.Volumes {
				if volume.Name == restoreCredentialsVolume {
					reader = volume.Secret.SecretName
				}
			}
			require.Equal(t, "reader", reader)
		})
	}
}

func TestAzureRestoreTestUsesIndependentReader(t *testing.T) {
	for _, tc := range []struct {
		name, account   string
		metadata, ready bool
	}{
		{"trust alone", "", false, false},
		{"reader account", "reader-account", false, true},
		{"reader metadata", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, source := azureTestRequest(api.ProfileHardened)
			r.Spec.ServiceAccountName = tc.account
			if tc.metadata {
				r.Spec.Source.Target.WorkloadIdentity = &api.WorkloadIdentityConfig{
					PodLabels: map[string]string{"identity": "reader"},
				}
			}
			f := newPreparedRestoreFixture(t, r)
			addAzureTestSource(t, f, source)
			secret := &corev1.Secret{}
			require.NoError(t, f.base.Get(t.Context(), client.ObjectKey{Namespace: r.Namespace, Name: "reader"}, secret))
			secret.Data = map[string][]byte{"caCert": []byte("trust-only")}
			require.NoError(t, f.base.Update(t.Context(), secret))
			if tc.account != "" {
				require.NoError(t, f.base.Create(t.Context(), &corev1.ServiceAccount{
					ObjectMeta: metav1.ObjectMeta{Name: tc.account, Namespace: r.Namespace},
				}))
			}
			require.NoError(t, f.step(t))
			if !tc.ready {
				require.Zero(t, f.jobCreates)
				require.Nil(t, f.restore(t).Status.Execution.CommittedAt)
				return
			}
			f.requireCreatedIdentity(t)
			pod := f.job(t).Spec.Template.Spec
			if tc.account != "" {
				require.Equal(t, tc.account, pod.ServiceAccountName)
			}
			id, err := storageenv.SelectAzureIdentity(storageenv.AzureIdentityConfig{
				StorageAccount: "example", Container: "snapshots", AllowWorkloadIdentity: true,
			})
			require.NoError(t, err)
			require.Contains(t, pod.Containers[0].Env, corev1.EnvVar{Name: constants.EnvBackupAzureIdentity, Value: id})
		})
	}
}

func TestAzureRestoreTestReaderChangesUnderLock(t *testing.T) {
	for _, tc := range []struct {
		name         string
		held, expire bool
	}{
		{"repair", false, false},
		{"expire", false, true},
		{"repair with earlier hold", true, false},
		{"expire with earlier hold", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, source := azureTestRequest(api.ProfileHardened)
			f := newPreparedRestoreFixture(t, r)
			require.NoError(t, rbacv1.AddToScheme(f.scheme))
			addAzureTestSource(t, f, source)
			request := f.restore(t)
			request.Status.Execution = nil
			request.Status.Phase = api.RestorePhaseValidating
			require.NoError(t, f.base.Status().Update(t.Context(), request))
			target := f.cluster(t)
			if !tc.held {
				delete(target.Annotations, constants.AnnotationRestoreHold)
				require.NoError(t, f.base.Update(t.Context(), target))
				target.Status.OperationLock = nil
				require.NoError(t, f.base.Status().Update(t.Context(), target))
			}
			reader := &corev1.Secret{}
			key := client.ObjectKey{Namespace: request.Namespace, Name: "reader"}
			require.NoError(t, f.base.Get(t.Context(), key, reader))
			reads := 0
			f.client = interceptor.NewClient(f.base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Secret); ok && k == key {
						reads++
						if reads == 2 {
							f.requireLockHeld(t)
							reader.Data = nil
							require.NoError(t, c.Update(ctx, reader))
						}
					}
					return c.Get(ctx, k, obj, opts...)
				},
			})
			for range 2 {
				require.NoError(t, f.step(t))
				waiting := f.restore(t)
				require.Equal(t, api.RestorePhaseValidating, waiting.Status.Phase)
				require.Nil(t, waiting.Status.Execution)
				require.Equal(t, request.Status.Target.ReservedAt, waiting.Status.Target.ReservedAt)
				require.Equal(t, target.Annotations[constants.AnnotationRestoreHold], f.cluster(t).Annotations[constants.AnnotationRestoreHold])
				require.Equal(t, tc.held, f.cluster(t).Status.OperationLock != nil)
				require.Zero(t, f.jobCreates)
			}
			if tc.expire {
				waiting := f.restore(t)
				waiting.Status.Target.ReservedAt = metav1.NewTime(time.Now().Add(-targetBootstrapDeadline(waiting) - time.Minute))
				require.NoError(t, f.base.Status().Update(t.Context(), waiting))
				require.NoError(t, f.step(t))
				require.Equal(t, api.RestorePhaseFailed, f.restore(t).Status.Phase)
				require.Nil(t, f.cluster(t).Status.OperationLock)
				require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
				require.Zero(t, f.jobCreates)
				return
			}
			reader.Data = map[string][]byte{"accountKey": []byte("cmVhZGVy")}
			require.NoError(t, f.base.Update(t.Context(), reader))
			require.NoError(t, f.step(t))
			require.NoError(t, f.step(t))
			f.requireCreatedIdentity(t)
		})
	}
}

func newAzureReaderFixture(t *testing.T, azure *api.AzureTargetConfig, ref *corev1.LocalObjectReference) *restoreRecoveryFixture {
	t.Helper()
	request := preparedRestoreRequest()
	request.Spec.JWTAuthRole = azureReaderRole
	request.Spec.Source.Target = api.BackupTarget{
		Provider: constants.StorageProviderAzure, Bucket: "snapshots", Azure: azure,
		Endpoint: "https://other.blob.core.windows.net", CredentialsSecretRef: ref,
		WorkloadIdentity: &api.WorkloadIdentityConfig{PodLabels: map[string]string{"azure.workload.identity/use": "true"}},
	}
	f := newPreparedRestoreFixture(t, request)
	cluster := f.cluster(t)
	cluster.Spec.Profile = api.ProfileHardened
	cluster.Spec.Network = preparedRestoreNetwork()
	cluster.Spec.OperatorImageVerification = &api.ImageVerificationConfig{Enabled: true, PublicKey: "test"}
	require.NoError(t, f.base.Update(t.Context(), cluster))
	if ref != nil && ref.Name != "" {
		require.NoError(t, f.base.Create(t.Context(), &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: ref.Name, Namespace: request.Namespace},
		}))
	}
	return f
}

func reconcileAzureReader(t *testing.T, f *restoreRecoveryFixture) {
	t.Helper()
	verifier := &restoreImageVerifier{digest: "registry.example/backup@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	manager := NewManager(f.client, f.scheme, nil, verifier, "")
	_, err := manager.Reconcile(t.Context(), testLogger(), f.restore(t))
	require.NoError(t, err)
}

func TestAzureReaderRejectsImmutableInputs(t *testing.T) {
	named := &corev1.LocalObjectReference{Name: "reader"}
	account := &api.AzureTargetConfig{StorageAccount: "reader"}
	for _, tc := range []struct {
		name  string
		azure *api.AzureTargetConfig
		ref   *corev1.LocalObjectReference
	}{
		{"wrong account endpoint", account, nil},
		{"unnamed Secret", account, &corev1.LocalObjectReference{}},
		{"blank Secret name", account, &corev1.LocalObjectReference{Name: " "}},
		{"missing account", nil, named},
		{"invalid account", &api.AzureTargetConfig{StorageAccount: "not-an-account"}, named},
		{"empty effective container", &api.AzureTargetConfig{StorageAccount: "reader", Container: " "}, named},
	} {
		for _, stage := range []string{"validating", "prepared", "held"} {
			t.Run(tc.name+"/"+stage, func(t *testing.T) {
				f := newAzureReaderFixture(t, tc.azure, tc.ref)
				request, cluster := f.restore(t), f.cluster(t)
				switch stage {
				case "validating":
					request.Status.Phase, request.Status.Execution = api.RestorePhaseValidating, nil
					require.NoError(t, f.base.Status().Update(t.Context(), request))
					cluster.Status.OperationLock = nil
					require.NoError(t, f.base.Status().Update(t.Context(), cluster))
				case "held":
					metav1.SetMetaDataAnnotation(&cluster.ObjectMeta, constants.AnnotationRestoreHold, string(request.UID))
					require.NoError(t, f.base.Update(t.Context(), cluster))
				}

				reconcileAzureReader(t, f)
				failed := f.restore(t)
				condition := meta.FindStatusCondition(failed.Status.Conditions, RestoreConfigurationConditionType)
				require.NotNil(t, condition)
				require.Equal(t, metav1.ConditionFalse, condition.Status)
				require.Equal(t, constants.ReasonCredentialsSecretInvalid, condition.Reason)
				require.Equal(t, api.RestorePhaseFailed, failed.Status.Phase)
				require.NotNil(t, failed.Status.CompletionTime)
				if stage == "validating" {
					require.Nil(t, failed.Status.Execution)
					require.Equal(t, cluster.ResourceVersion, f.cluster(t).ResourceVersion, "validation must not acquire the target")
				} else {
					require.Nil(t, failed.Status.Execution.CommittedAt)
				}
				require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
				require.Nil(t, f.cluster(t).Status.OperationLock)
				require.Zero(t, f.jobCreates)
			})
		}
	}
}

func TestAzureReaderFailureCannotReleaseCommittedRestore(t *testing.T) {
	f := newAzureReaderFixture(t, &api.AzureTargetConfig{StorageAccount: "reader"}, nil)
	request, cluster := f.restore(t), f.cluster(t)
	metav1.SetMetaDataAnnotation(&cluster.ObjectMeta, constants.AnnotationRestoreHold, string(request.UID))
	require.NoError(t, f.base.Update(t.Context(), cluster))
	now := metav1.Now()
	request.Status.Execution.Stage = api.RestoreExecutionStageCommitted
	request.Status.Execution.CommittedAt = &now
	request.Status.Execution.TargetUID = cluster.UID
	require.NoError(t, f.base.Status().Update(t.Context(), request))

	// The missing Job leaves submission uncertain. Do not retry validation.
	reconcileAzureReader(t, f)
	require.Equal(t, api.RestorePhaseUnknown, f.restore(t).Status.Phase)
	require.Equal(t, string(request.UID), f.cluster(t).Annotations[constants.AnnotationRestoreHold])
	f.requireLockHeld(t)
	require.Zero(t, f.jobCreates)
}

func TestAzureReaderCanRepairEndpointWithConnectionString(t *testing.T) {
	f := newAzureReaderFixture(t, &api.AzureTargetConfig{StorageAccount: "reader"}, &corev1.LocalObjectReference{Name: "reader"})
	reconcileAzureReader(t, f)
	waiting := f.restore(t)
	require.Equal(t, api.RestorePhaseRunning, waiting.Status.Phase)
	require.Nil(t, waiting.Status.Execution.CommittedAt)
	require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
	require.Zero(t, f.jobCreates)

	secret := &corev1.Secret{}
	require.NoError(t, f.base.Get(t.Context(), client.ObjectKey{Name: "reader", Namespace: waiting.Namespace}, secret))
	secret.Data = map[string][]byte{"connectionString": []byte("AccountName=reader;AccountKey=cmVhZGVy")}
	require.NoError(t, f.base.Update(t.Context(), secret))
	reconcileAzureReader(t, f)
	f.requireCreatedIdentity(t)
}

func TestPreparedAzureRestoreWaitsForRepairBeforeHold(t *testing.T) {
	for _, outcome := range []string{"repair", "cancel", "deadline"} {
		t.Run(outcome, func(t *testing.T) {
			r := preparedRestoreRequest()
			r.Spec.JWTAuthRole = azureReaderRole
			r.Spec.Source.Target = api.BackupTarget{Provider: constants.StorageProviderAzure,
				Bucket: "snapshots", Azure: &api.AzureTargetConfig{StorageAccount: "example"},
				CredentialsSecretRef: &corev1.LocalObjectReference{Name: "reader"}}
			f := newPreparedRestoreFixture(t, r)
			cluster := f.cluster(t)
			cluster.Spec.Profile = api.ProfileHardened
			cluster.Spec.Network = preparedRestoreNetwork()
			cluster.Spec.OperatorImageVerification = &api.ImageVerificationConfig{Enabled: true, PublicKey: "test"}
			require.NoError(t, f.base.Update(t.Context(), cluster))
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: r.Namespace},
				Data: map[string][]byte{"caCert": []byte("trust-only")}}
			require.NoError(t, f.base.Create(t.Context(), secret))
			step := func() { reconcileAzureReader(t, f) }
			step()
			waiting := f.restore(t)
			require.Equal(t, api.RestoreExecutionStagePrepared, waiting.Status.Execution.Stage)
			require.Nil(t, waiting.Status.Execution.CommittedAt)
			require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
			require.Zero(t, f.jobCreates)
			condition := meta.FindStatusCondition(waiting.Status.Conditions, RestoreConfigurationConditionType)
			require.NotNil(t, condition)
			require.Equal(t, constants.ReasonCredentialsSecretInvalid, condition.Reason)
			require.Contains(t, condition.Message, "workload identity")
			switch outcome {
			case "cancel":
				require.NoError(t, f.base.Delete(t.Context(), waiting))
			case "deadline":
				expired := metav1.NewTime(time.Now().Add(-constants.DefaultRestorePreparationTimeout - time.Minute))
				waiting.Status.Execution.PreparedAt = &expired
				require.NoError(t, f.base.Status().Update(t.Context(), waiting))
			default:
				secret.Data = map[string][]byte{"accountKey": []byte("cmVhZGVy")}
				require.NoError(t, f.base.Update(t.Context(), secret))
				step()
				f.requireCreatedIdentity(t)
				id, err := storageenv.SelectAzureIdentity(storageenv.AzureIdentityConfig{
					StorageAccount: "example", Container: "snapshots", AccountKey: "cmVhZGVy",
				})
				require.NoError(t, err)
				job := f.job(t)
				require.Contains(t, job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: constants.EnvBackupAzureIdentity, Value: id})
				// An existing Job must remain observable without selecting credentials again.
				require.NoError(t, f.base.Delete(t.Context(), secret))
				step()
				require.Equal(t, job.UID, f.job(t).UID)
				require.Equal(t, 1, f.jobCreates)
				return
			}
			step()
			require.Zero(t, f.jobCreates)
			require.Nil(t, f.cluster(t).Status.OperationLock)
			require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
		})
	}
}

func TestAzureRestoreModeFollowsStoragePolicyAcrossImageOverrides(t *testing.T) {
	const mirror = "mirror.example.test/executor:0.7.1"
	const previous = "example.test/executor:0.7.0"
	t.Setenv(constants.EnvOperatorBackupImage, mirror)
	for _, tc := range []struct {
		name, inherited, override, wantImage string
	}{
		{"default mirror", "", "", mirror},
		{"inherited", previous, "", previous},
		{"request", mirror, previous, previous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := preparedRestoreRequest()
			r.Spec.Source.Target.Provider = constants.StorageProviderAzure
			r.Spec.Image = tc.override
			r.Status.Execution = newRestoreExecutionStatus(r)
			cluster := newRestoreObservationCluster(r)
			cluster.Spec.Backup = &api.BackupSchedule{Image: tc.inherited}
			for _, profile := range []api.Profile{api.ProfileDevelopment, api.ProfileHardened} {
				cluster.Spec.Profile = profile
				identity := ""
				if profile == api.ProfileHardened {
					_, err := (&Manager{}).buildRestoreJob(r, cluster, "", "")
					require.ErrorContains(t, err, "identity selection")
					identity = "selected-reader"
				}
				job, err := (&Manager{}).buildRestoreJob(r, cluster, "", identity)
				require.NoError(t, err)
				container := job.Spec.Template.Spec.Containers[0]
				require.Equal(t, tc.wantImage, container.Image)
				mode := constants.ExecutorModeRestore
				if profile == api.ProfileHardened {
					mode = constants.ExecutorModeRestoreAzureIdentity
					require.Contains(t, container.Env, corev1.EnvVar{Name: constants.EnvBackupAzureIdentity, Value: identity})
				}
				require.Contains(t, container.Env, corev1.EnvVar{Name: constants.EnvExecutorMode, Value: mode})
			}
		})
	}
}

func TestAzureRestoreAcceptsEmptyLegacySourceUID(t *testing.T) {
	r, _ := azureTestRequest(api.ProfileDevelopment)
	r.Spec.ClusterTemplate = nil
	r.Spec.TargetLifecycle = ""
	r.Annotations = map[string]string{constants.AnnotationRestoreTestSource: ""}
	f := newPreparedRestoreFixture(t, r)
	addAzureTestSource(t, f, nil)
	require.NoError(t, f.step(t))
	require.Equal(t, api.RestorePhaseRunning, f.restore(t).Status.Phase, f.restore(t).Status.Message)
	f.requireCreatedIdentity(t)
	require.Contains(t, f.job(t).Spec.Template.Spec.Containers[0].Env,
		corev1.EnvVar{Name: constants.EnvExecutorMode, Value: constants.ExecutorModeRestore})
}

func TestAzureRestoreTestRechecksProfileAfterTargetHold(t *testing.T) {
	r, source := azureTestRequest(api.ProfileDevelopment)
	f := newPreparedRestoreFixture(t, r)
	addAzureTestSource(t, f, source)
	changed := false
	f.client = interceptor.NewClient(f.base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			// Change the source while the controller confirms the target hold.
			if !changed && key == f.clusterKey &&
				meta.IsStatusConditionTrue(f.restore(t).Status.Conditions, RestoreConfigurationConditionType) {
				changed = true
				source.Spec.Profile = api.ProfileHardened
				return c.Update(ctx, source)
			}
			return nil
		},
	})
	require.NoError(t, f.step(t))
	require.True(t, changed)
	got := f.restore(t)
	require.Equal(t, api.RestorePhaseFailed, got.Status.Phase, got.Status.Message)
	condition := meta.FindStatusCondition(got.Status.Conditions, constants.RestoreConditionType)
	require.NotNil(t, condition)
	require.Equal(t, "AzureRestoreTestSourceInvalid", condition.Reason)
	require.Nil(t, got.Status.Execution.CommittedAt)
	require.Zero(t, f.jobCreates)
	require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
	require.Nil(t, f.cluster(t).Status.OperationLock)
}

func TestAzureRestoreTestRejectsUnverifiedSourceBeforeCommit(t *testing.T) {
	for _, tc := range []string{"legacy", "bad name", "bad profile", "missing UID", "missing source", "replaced source",
		"profile changed", "missing run", "wrong key", "wrong child", "wrong namespace", "empty evidence"} {
		t.Run(tc, func(t *testing.T) {
			r, source := azureTestRequest(api.ProfileHardened)
			run := source.Status.Backup.RestoreTest.Active
			switch tc {
			case "legacy":
				delete(r.Annotations, constants.AnnotationRestoreTestAzureSource)
			case "empty evidence":
				r.Annotations[constants.AnnotationRestoreTestSource] = ""
				r.Annotations[constants.AnnotationRestoreTestAzureSource] = ""
			case "bad name":
				r.Annotations[constants.AnnotationRestoreTestAzureSource] = "primary/../Development"
			case "bad profile":
				r.Annotations[constants.AnnotationRestoreTestAzureSource] = "primary/source/unknown"
			case "missing UID":
				delete(r.Annotations, constants.AnnotationRestoreTestSource)
			case "missing source":
				source = nil
			case "replaced source":
				source.UID = "another-source-uid"
			case "profile changed":
				r.Annotations[constants.AnnotationRestoreTestAzureSource] = "primary/source/Development"
			case "missing run":
				source.Status.Backup.RestoreTest.Active = nil
			case "wrong key":
				run.Key = "different"
			case "wrong child":
				run.UID = "another-child-uid"
			case "wrong namespace":
				run.Namespace = "another-destination"
			}
			f := newPreparedRestoreFixture(t, r)
			addAzureTestSource(t, f, source)
			require.NoError(t, f.step(t))
			got := f.restore(t)
			require.Equal(t, api.RestorePhaseFailed, got.Status.Phase, got.Status.Message)
			condition := meta.FindStatusCondition(got.Status.Conditions, constants.RestoreConditionType)
			require.NotNil(t, condition)
			require.Equal(t, "AzureRestoreTestSourceInvalid", condition.Reason)
			require.Zero(t, f.jobCreates)
			require.Nil(t, got.Status.Execution.CommittedAt)
			require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
			require.Nil(t, f.cluster(t).Status.OperationLock)
		})
	}
}

func TestFreshTargetTimeoutUsesReservationAfterCreation(t *testing.T) {
	_, request := freshTargetFixture(t)
	now := time.Now()
	start := metav1.NewTime(now.Add(-2 * targetBootstrapDeadline(request)))
	request.Status.StartTime = &start
	request.Status.Target = &api.RestoreTargetStatus{ReservedAt: metav1.NewTime(now)}
	require.Empty(t, freshTargetTimeout(request, now))
	require.Equal(t, "Fresh target bootstrap deadline exceeded", freshTargetTimeout(request, now.Add(targetBootstrapDeadline(request)+time.Second)))
}

func TestAzureRestoreTestBindingSharesValidationDeadline(t *testing.T) {
	for _, tc := range []struct {
		name        string
		age         time.Duration
		extended    bool
		wantTimeout bool
	}{
		{name: "before deadline", age: time.Minute},
		{name: "source paused", age: 31 * time.Minute, wantTimeout: true},
		{name: "extended startup budget", age: 31 * time.Minute, extended: true},
		{name: "extended deadline elapsed", age: 86 * time.Minute, extended: true, wantTimeout: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, r := freshTargetFixture(t)
			test, source := azureTestRequest(api.ProfileHardened)
			r.Annotations = test.Annotations
			r.Spec.Source = test.Spec.Source
			if tc.extended {
				r.Spec.ClusterTemplate.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 720}}
			}
			require.NoError(t, c.Update(t.Context(), r))
			start := metav1.NewTime(time.Now().Add(-tc.age))
			r.Status.StartTime = &start
			require.NoError(t, c.Status().Update(t.Context(), r))
			require.NoError(t, c.Create(t.Context(), source))
			source.Status.Backup = &api.BackupStatus{RestoreTest: &api.RestoreTestStatus{Active: &api.RestoreTestRun{
				Namespace: r.Namespace, Name: r.Name, Key: r.Spec.Source.Key,
			}}}
			require.NoError(t, c.Status().Update(t.Context(), source))

			result, err := NewManager(c, c.Scheme(), nil, nil, "").handleValidating(t.Context(), testLogger(), r)
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(r), r))
			require.Nil(t, r.Status.Target)
			require.Nil(t, r.Status.Execution)
			var target api.OpenBaoCluster
			require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKey{Namespace: r.Namespace, Name: r.Spec.Cluster}, &target)))
			if tc.wantTimeout {
				require.Equal(t, api.RestorePhaseFailed, r.Status.Phase)
				condition := meta.FindStatusCondition(r.Status.Conditions, constants.RestoreConditionType)
				require.NotNil(t, condition)
				require.Equal(t, ReasonTargetBootstrapTimedOut, condition.Reason)
				return
			}
			require.Equal(t, api.RestorePhaseValidating, r.Status.Phase)
			require.Positive(t, result.RequeueAfter)
			condition := meta.FindStatusCondition(r.Status.Conditions, RestoreConfigurationConditionType)
			require.NotNil(t, condition)
			require.Equal(t, "AwaitingSourceBinding", condition.Reason)
		})
	}
}
