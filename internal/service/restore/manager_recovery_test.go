package restore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
)

func TestPreparedRestoreRechecksProfileBeforeCommitment(t *testing.T) {
	f := newRestoreRecoveryFixture(t)
	var changed bool
	f.client = interceptor.NewClient(f.base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption) error {
			if _, ok := obj.(*appsv1.StatefulSet); ok && !changed {
				cluster := f.cluster(t)
				cluster.Spec.Profile = openbaov1alpha1.ProfileHardened
				require.NoError(t, f.base.Update(ctx, cluster))
				changed = true
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	require.ErrorContains(t, f.step(t), "profile changed")
	require.True(t, changed)
	f.requireLockHeld(t)
	require.Nil(t, f.restore(t).Status.Execution.CommittedAt)
	require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
	require.Zero(t, f.jobCreates)
	// A fresh pass must validate the new profile before it commits this Job.
	f.client = f.base
	require.NoError(t, f.step(t))
	require.Equal(t, openbaov1alpha1.RestorePhaseFailed, f.restore(t).Status.Phase)
	require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
	require.Zero(t, f.jobCreates)
}

func TestPreparedRestoreRechecksProfileBeforeFailure(t *testing.T) {
	t.Run("metadata edit preserves a valid failure", func(t *testing.T) {
		f, secret := newPreparedS3ProfileFixture(t)
		target := f.cluster(t)
		live := target.DeepCopy()
		live.Labels = map[string]string{"example.com/note": "edited"}
		require.NoError(t, f.base.Update(t.Context(), live))
		delete(secret.Data, "secretAccessKey")
		require.NoError(t, f.base.Update(t.Context(), secret))

		manager := NewManager(f.client, f.scheme, nil, nil, "")
		_, result, err := manager.reconcilePreparedRestore(t.Context(), testLogger(), f.restore(t), target)
		require.NoError(t, err)
		require.NotNil(t, result)
		stored := f.restore(t)
		require.Equal(t, openbaov1alpha1.RestorePhaseFailed, stored.Status.Phase)
		condition := meta.FindStatusCondition(stored.Status.Conditions, RestoreConfigurationConditionType)
		require.NotNil(t, condition)
		require.Equal(t, constants.ReasonCredentialsSecretInvalid, condition.Reason)
		require.Nil(t, f.cluster(t).Status.OperationLock)
		require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
		require.Zero(t, f.jobCreates)
	})
	t.Run("profile changes", func(t *testing.T) {
		checkPreparedRestoreProfileChange(t, false)
	})
	t.Run("profile changes back after the Secret read", func(t *testing.T) {
		checkPreparedRestoreProfileChange(t, true)
	})
}

func preparedRestoreNetwork() *openbaov1alpha1.NetworkConfig {
	port := intstr.FromInt32(443)
	return &openbaov1alpha1.NetworkConfig{
		EgressRules: []networkingv1.NetworkPolicyEgressRule{{
			To: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"kubernetes.io/metadata.name": "objectstore"},
			}}},
			Ports: []networkingv1.NetworkPolicyPort{{Port: &port}},
		}},
	}
}

func newPreparedS3ProfileFixture(t *testing.T) (*restoreRecoveryFixture, *corev1.Secret) {
	t.Helper()
	request := preparedRestoreRequest()
	request.Spec.JWTAuthRole = "prepared-restore"
	request.Spec.Source.Target.CredentialsSecretRef = &corev1.LocalObjectReference{Name: "source"}
	f := newPreparedRestoreFixture(t, request)
	cluster := f.cluster(t)
	cluster.Spec.Profile = openbaov1alpha1.ProfileHardened
	cluster.Spec.Network = preparedRestoreNetwork()
	require.NoError(t, f.base.Update(t.Context(), cluster))
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: request.Namespace},
		Data:       map[string][]byte{"accessKeyId": []byte("test"), "secretAccessKey": []byte("test")},
	}
	require.NoError(t, f.base.Create(t.Context(), secret))
	return f, secret
}

func checkPreparedRestoreProfileChange(t *testing.T, changeBack bool) {
	t.Helper()
	f, secret := newPreparedS3ProfileFixture(t)
	changed := false
	f.client = interceptor.NewClient(f.base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok && key.Name == secret.Name && !changed {
				target := f.cluster(t)
				target.Spec.Profile = openbaov1alpha1.ProfileDevelopment
				// The fake client does not advance generation for spec changes.
				target.Generation++
				require.NoError(t, c.Update(ctx, target))
				pair := secret.Data
				secret.Data = map[string][]byte{"caCert": []byte("CA")}
				require.NoError(t, c.Update(ctx, secret))
				changed = true
				if changeBack {
					require.NoError(t, c.Get(ctx, key, obj, opts...))
					secret.Data = pair
					require.NoError(t, c.Update(ctx, secret))
					target.Spec.Profile = openbaov1alpha1.ProfileHardened
					target.Generation++
					return c.Update(ctx, target)
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	manager := NewManager(f.client, f.scheme, nil, nil, "")
	before := f.restore(t)
	_, result, err := manager.reconcilePreparedRestore(t.Context(), testLogger(), before.DeepCopy(), f.cluster(t))
	require.True(t, changed, "did not read the source Secret: %s", f.restore(t).Status.Message)
	if changeBack {
		require.ErrorContains(t, err, "generation changed")
	} else {
		require.ErrorContains(t, err, "profile changed")
	}
	require.Nil(t, result)
	require.Equal(t, before.Status, f.restore(t).Status)
	require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
	f.requireLockHeld(t)
	require.Zero(t, f.jobCreates)
	f.client = f.base
	if changeBack {
		// Check the restored key pair without invoking image verification.
		_, result, err = manager.reconcilePreparedRestore(t.Context(), testLogger(), f.restore(t), f.cluster(t))
		require.NoError(t, err)
		require.Nil(t, result)
		condition := meta.FindStatusCondition(f.restore(t).Status.Conditions, RestoreConfigurationConditionType)
		require.NotNil(t, condition)
		require.Equal(t, metav1.ConditionTrue, condition.Status)
		return
	}
	require.NoError(t, f.step(t))
	f.requireCreatedIdentity(t)
}

func TestPreparedRestoreRechecksPoolsBeforeCommitment(t *testing.T) {
	t.Run("temporary read error", func(t *testing.T) {
		f := newRestoreRecoveryFixture(t)
		unavailable := apierrors.NewTimeoutError("read pool", 1)
		f.client = interceptor.NewClient(f.base, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*appsv1.StatefulSet); ok {
					return unavailable
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		require.ErrorIs(t, f.step(t), unavailable)
		f.requireLockHeld(t)
		require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
		require.Zero(t, f.jobCreates)
		f.client = f.base
		require.NoError(t, f.step(t))
		require.Equal(t, 1, f.jobCreates)
	})
	t.Run("missing reader after interrupted hold", func(t *testing.T) {
		f := newRestoreRecoveryFixture(t)
		m := NewManager(f.client, f.scheme, nil, nil, "")
		require.NoError(t, m.holdTarget(t.Context(), f.restore(t), f.cluster(t)))
		cluster := f.cluster(t)
		cluster.Spec.ReadReplicas = &openbaov1alpha1.ReadReplicaConfig{Replicas: 1}
		require.NoError(t, f.base.Update(t.Context(), cluster))
		require.NoError(t, f.step(t))
		require.Equal(t, openbaov1alpha1.RestorePhaseFailed, f.restore(t).Status.Phase)
		require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
		require.Nil(t, f.cluster(t).Status.OperationLock)
		require.Zero(t, f.jobCreates)
	})
}

func TestRestoreCreationRecoversWithFreshManager(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		failStage    openbaov1alpha1.RestoreExecutionStage
		writeApplied bool
		wantStage    openbaov1alpha1.RestoreExecutionStage
		wantJobs     int
		wantUnknown  bool
	}{
		{
			name:      "commitment rejected before Job creation",
			failStage: openbaov1alpha1.RestoreExecutionStageCommitted,
			wantStage: openbaov1alpha1.RestoreExecutionStagePrepared,
		},
		{
			name:      "commitment acknowledgement lost before Job creation",
			failStage: openbaov1alpha1.RestoreExecutionStageCommitted, writeApplied: true,
			wantStage: openbaov1alpha1.RestoreExecutionStageCommitted, wantUnknown: true,
		},
		{
			name:      "Created receipt rejected after Job creation",
			failStage: openbaov1alpha1.RestoreExecutionStageCreated,
			wantStage: openbaov1alpha1.RestoreExecutionStageCommitted, wantJobs: 1,
		},
		{
			name:      "Created receipt acknowledgement lost after Job creation",
			failStage: openbaov1alpha1.RestoreExecutionStageCreated, writeApplied: true,
			wantStage: openbaov1alpha1.RestoreExecutionStageCreated, wantJobs: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newRestoreRecoveryFixture(t)
			injected := errors.New("restore receipt write failed")
			failed := false
			f.client = interceptor.NewClient(f.base, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					r, ok := obj.(*openbaov1alpha1.OpenBaoRestore)
					if ok && !failed && r.Status.Execution.Stage == tt.failStage {
						failed = true
						if tt.writeApplied {
							require.NoError(t, c.Status().Patch(ctx, obj, patch, opts...))
						}
						return injected
					}
					return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
				},
			})

			require.ErrorIs(t, f.step(t), injected)
			require.True(t, failed)
			require.Equal(t, tt.wantStage, f.restore(t).Status.Execution.Stage)
			require.Equal(t, tt.wantJobs, f.jobCreates)
			f.requireLockHeld(t)
			require.NoError(t, f.step(t))
			if tt.wantUnknown {
				require.Equal(t, openbaov1alpha1.RestorePhaseUnknown, f.restore(t).Status.Phase)
				require.Equal(t, openbaov1alpha1.RestoreExecutionStageUnknown, f.restore(t).Status.Execution.Stage)
				require.NoError(t, f.step(t))
				require.Zero(t, f.jobCreates)
				f.requireLockHeld(t)
				return
			}
			f.requireCreatedIdentity(t)
			f.finishAcceptedRestore(t)
		})
	}
}

func TestRestoreAmbiguousCreateRecoversWithFreshManager(t *testing.T) {
	t.Parallel()
	for _, lookupUnavailable := range []bool{false, true} {
		name := "Job observed immediately"
		if lookupUnavailable {
			name = "Job lookup also fails until the next manager"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRestoreRecoveryFixture(t)
			created := false
			lookupFailed := false
			injected := apierrors.NewTimeoutError("response lost after server created Job", 1)
			f.client = interceptor.NewClient(f.base, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					require.NoError(t, c.Create(ctx, obj, opts...))
					if _, ok := obj.(*batchv1.Job); ok {
						created = true
						return injected
					}
					return nil
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*batchv1.Job); ok && created && lookupUnavailable && !lookupFailed {
						lookupFailed = true
						return injected
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			err := f.step(t)
			if lookupUnavailable {
				require.ErrorIs(t, err, injected)
				require.True(t, lookupFailed)
				require.Equal(t, openbaov1alpha1.RestoreExecutionStageCommitted, f.restore(t).Status.Execution.Stage)
			} else {
				require.NoError(t, err)
			}
			jobUID := f.job(t).UID
			require.NoError(t, f.step(t))
			f.requireCreatedIdentity(t)
			require.Equal(t, jobUID, f.restore(t).Status.Execution.JobUID)
			f.finishAcceptedRestore(t)
		})
	}
}

func TestRestoreCreatedReceiptRecoveryRejectsDifferentOperation(t *testing.T) {
	t.Parallel()
	f := newRestoreRecoveryFixture(t)
	injected := errors.New("Created receipt rejected")
	f.client = interceptor.NewClient(f.base, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if r, ok := obj.(*openbaov1alpha1.OpenBaoRestore); ok && r.Status.Execution.Stage == openbaov1alpha1.RestoreExecutionStageCreated {
				return injected
			}
			return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
		},
	})
	require.ErrorIs(t, f.step(t), injected)
	require.Equal(t, openbaov1alpha1.RestoreExecutionStageCommitted, f.restore(t).Status.Execution.Stage)
	job := f.job(t)
	job.Annotations[restoreExecutionIDAnnotation] = "different-operation"
	require.NoError(t, f.base.Update(t.Context(), job))
	f.client = f.base
	for range 2 {
		require.NoError(t, f.step(t))
		require.Equal(t, openbaov1alpha1.RestorePhaseUnknown, f.restore(t).Status.Phase)
		require.Equal(t, openbaov1alpha1.RestoreExecutionStageUnknown, f.restore(t).Status.Execution.Stage)
		require.Empty(t, f.restore(t).Status.Execution.JobUID, "a mismatched Job must not receive a creation receipt")
		require.Equal(t, job.UID, f.job(t).UID)
		f.requireLockHeld(t)
	}
	require.Equal(t, 1, f.jobCreates)
}

func TestRestoreTerminalWritesRecoverWithFreshManager(t *testing.T) {
	t.Parallel()
	for _, succeeded := range []bool{false, true} {
		for _, terminalPhase := range []bool{false, true} {
			for _, writeApplied := range []bool{false, true} {
				name := fmt.Sprintf("succeeded=%t/terminalPhase=%t/writeApplied=%t", succeeded, terminalPhase, writeApplied)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					f := newRestoreRecoveryFixture(t)
					require.NoError(t, f.step(t))
					f.requireCreatedIdentity(t)
					f.markJobTerminal(t, succeeded)
					injected := errors.New("terminal restore status response failed")
					failed := false
					f.client = interceptor.NewClient(f.base, interceptor.Funcs{
						SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
							r, ok := obj.(*openbaov1alpha1.OpenBaoRestore)
							matches := ok && r.Status.Execution.Stage == openbaov1alpha1.RestoreExecutionStageTerminalObserved
							if ok && terminalPhase {
								matches = r.Status.Phase == openbaov1alpha1.RestorePhaseUnknown
							}
							if matches && !failed {
								failed = true
								if writeApplied {
									require.NoError(t, c.Status().Patch(ctx, obj, patch, opts...))
								}
								return injected
							}
							return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
						},
					})

					require.ErrorIs(t, f.step(t), injected)
					require.True(t, failed)
					f.requireLockHeld(t)
					stored := f.restore(t)
					if terminalPhase && writeApplied {
						require.Equal(t, openbaov1alpha1.RestorePhaseUnknown, stored.Status.Phase)
						require.Nil(t, stored.Status.CompletionTime)
					} else {
						require.Equal(t, openbaov1alpha1.RestorePhaseRunning, stored.Status.Phase)
						require.Nil(t, stored.Status.CompletionTime)
					}
					if !terminalPhase && !writeApplied {
						require.Equal(t, openbaov1alpha1.RestoreExecutionStageCreated, stored.Status.Execution.Stage)
					}
					require.NoError(t, f.step(t))
					f.requireUncertainExecutionHeld(t, succeeded)
				})
			}
		}
	}
}

// The fixture supplies Job observations and injects failures across fresh managers.
type restoreRecoveryFixture struct {
	scheme     *runtime.Scheme
	base       client.WithWatch
	client     client.WithWatch
	key        client.ObjectKey
	clusterKey client.ObjectKey
	jobCreates int
}

func newRestoreRecoveryFixture(t *testing.T) *restoreRecoveryFixture {
	t.Helper()
	r := preparedRestoreRequest()
	r.Spec.JWTAuthRole = "restore"
	return newPreparedRestoreFixture(t, r)
}

func preparedRestoreRequest() *openbaov1alpha1.OpenBaoRestore {
	r := newRunningRestoreForObservation()
	r.Spec.Image = "example.com/restore:0.5.0"
	r.Spec.Source = openbaov1alpha1.RestoreSource{
		AllowUnverifiedSnapshot: true,
		Key:                     "snapshots/restore.snap",
		Target:                  openbaov1alpha1.BackupTarget{Endpoint: "https://s3.example.com", Bucket: "snapshots"},
	}
	return r
}

func restoreTestVoterPool(cluster *openbaov1alpha1.OpenBaoCluster) *appsv1.StatefulSet {
	return managedVoterStatefulSetForCluster(&appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: cluster.Namespace, Generation: 2},
		Spec:       appsv1.StatefulSetSpec{Replicas: &cluster.Spec.Replicas},
	}, cluster)
}

func newPreparedRestoreFixture(t *testing.T, r *openbaov1alpha1.OpenBaoRestore) *restoreRecoveryFixture {
	t.Helper()
	f := &restoreRecoveryFixture{scheme: runtime.NewScheme()}
	require.NoError(t, openbaov1alpha1.AddToScheme(f.scheme))
	require.NoError(t, batchv1.AddToScheme(f.scheme))
	require.NoError(t, appsv1.AddToScheme(f.scheme))
	require.NoError(t, corev1.AddToScheme(f.scheme))
	r.Finalizers = []string{openbaov1alpha1.OpenBaoRestoreFinalizer}
	r.Status.Execution = newRestoreExecutionStatus(r)
	setTestResourceVersion(r)
	cluster := newRestoreObservationCluster(r)
	var data *corev1.PersistentVolumeClaim
	if r.Spec.ClusterTemplate != nil {
		cluster, data = freshTargetObjects(r)
		r.Status.Execution.TargetUID = cluster.UID
		r.Status.Target = &openbaov1alpha1.RestoreTargetStatus{UID: cluster.UID, DataPVCUID: data.UID, BootstrapClusterID: "empty", ReservedAt: metav1.Now()}
	} else {
		cluster.Spec.Profile = openbaov1alpha1.ProfileDevelopment
		cluster.Spec.Replicas = 3
	}
	setTestResourceVersion(cluster)
	cluster.Status.Initialized = true
	cluster.Status.OperationLock = &openbaov1alpha1.OperationLockStatus{
		Operation: openbaov1alpha1.ClusterOperationRestore,
		Holder:    constants.ControllerNameOpenBaoRestore + "/" + r.Name,
		Message:   restoreLockMessage(r),
	}
	sts := restoreTestVoterPool(cluster)
	f.key, f.clusterKey = client.ObjectKeyFromObject(r), client.ObjectKeyFromObject(cluster)
	f.base = fake.NewClientBuilder().WithScheme(f.scheme).WithObjects(r, cluster, sts).
		WithStatusSubresource(r, cluster, &batchv1.Job{}, sts).WithReturnManagedFields().
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if job, ok := obj.(*batchv1.Job); ok {
					f.jobCreates++
					// The fake client does not assign server UIDs. Give each create
					// attempt a distinct UID so identity assertions detect replay.
					job.UID = types.UID(fmt.Sprintf("restore-job-%d", f.jobCreates))
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	if data != nil {
		require.NoError(t, f.base.Create(t.Context(), data))
	}
	f.client = f.base
	return f
}

func (f *restoreRecoveryFixture) restore(t *testing.T) *openbaov1alpha1.OpenBaoRestore {
	t.Helper()
	r := &openbaov1alpha1.OpenBaoRestore{}
	require.NoError(t, f.base.Get(t.Context(), f.key, r))
	return r
}

func (f *restoreRecoveryFixture) cluster(t *testing.T) *openbaov1alpha1.OpenBaoCluster {
	t.Helper()
	cluster := &openbaov1alpha1.OpenBaoCluster{}
	require.NoError(t, f.base.Get(t.Context(), f.clusterKey, cluster))
	return cluster
}

func (f *restoreRecoveryFixture) job(t *testing.T) *batchv1.Job {
	t.Helper()
	r := f.restore(t)
	job := &batchv1.Job{}
	require.NoError(t, f.base.Get(t.Context(), client.ObjectKey{Namespace: r.Namespace, Name: r.Status.Execution.JobName}, job))
	return job
}

func (f *restoreRecoveryFixture) step(t *testing.T) error {
	t.Helper()
	// Every call discards the previous Manager and all in-memory API objects.
	manager := NewManager(f.client, f.scheme, nil, nil, "")
	_, err := manager.Reconcile(t.Context(), testLogger(), f.restore(t))
	return err
}

func (f *restoreRecoveryFixture) requireLockHeld(t *testing.T) {
	t.Helper()
	r := f.restore(t)
	lock := f.cluster(t).Status.OperationLock
	require.NotNil(t, lock)
	require.Equal(t, openbaov1alpha1.ClusterOperationRestore, lock.Operation)
	require.Equal(t, constants.ControllerNameOpenBaoRestore+"/"+r.Name, lock.Holder)
}

func (f *restoreRecoveryFixture) requireCreatedIdentity(t *testing.T) {
	t.Helper()
	r, job := f.restore(t), f.job(t)
	require.Equal(t, openbaov1alpha1.RestoreExecutionStageCreated, r.Status.Execution.Stage)
	require.Equal(t, string(r.UID), r.Status.Execution.OperationID)
	require.Equal(t, r.Status.Execution.OperationID, job.Annotations[restoreExecutionIDAnnotation])
	require.Equal(t, types.UID("restore-job-1"), job.UID)
	require.Equal(t, job.UID, r.Status.Execution.JobUID)
	require.Equal(t, 1, f.jobCreates)
	f.requireLockHeld(t)
}

func (f *restoreRecoveryFixture) markJobTerminal(t *testing.T, succeeded bool) {
	t.Helper()
	job := f.job(t)
	if succeeded {
		job.Status.Succeeded = 1
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	} else {
		job.Status.Failed = 1
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	}
	require.NoError(t, f.base.Status().Update(t.Context(), job))
}

func (f *restoreRecoveryFixture) finishAcceptedRestore(t *testing.T) {
	t.Helper()
	f.markJobTerminal(t, true)
	require.NoError(t, f.step(t))
	f.requireUncertainExecutionHeld(t, true)
}

func (f *restoreRecoveryFixture) requireUncertainExecutionHeld(t *testing.T, succeeded bool) {
	t.Helper()
	r := f.restore(t)
	wantResult := openbaov1alpha1.RestoreExecutionResultFailed
	if succeeded {
		wantResult = openbaov1alpha1.RestoreExecutionResultSucceeded
		require.Contains(t, r.Status.Message, "accepted")
		require.Contains(t, r.Status.Message, "administrator recovery")
	}
	require.Equal(t, openbaov1alpha1.RestorePhaseUnknown, r.Status.Phase)
	require.Equal(t, wantResult, r.Status.Execution.TerminalResult)
	require.Equal(t, types.UID("restore-job-1"), r.Status.Execution.JobUID)
	require.Nil(t, r.Status.CompletionTime)
	for range 2 {
		require.NoError(t, f.step(t))
		require.Equal(t, r.Status, f.restore(t).Status)
	}
	f.requireLockHeld(t)
	require.Equal(t, r.Status.Execution.OperationID, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
	require.Nil(t, f.cluster(t).Status.Restore, "acceptance must not restart voters")
	require.Equal(t, r.Status.Execution.JobUID, f.job(t).UID)
	require.Equal(t, 1, f.jobCreates, "uncertainty must not replay the restore")
}

func TestFailedExecutionClosesClaimsBeforeReleasingHold(t *testing.T) {
	for _, concurrentClaim := range []bool{false, true} {
		t.Run(map[bool]string{false: "no claim", true: "claim races terminal receipt"}[concurrentClaim], func(t *testing.T) {
			f := newRestoreRecoveryFixture(t)
			r := f.restore(t)
			r.Status.Execution.TargetUID = f.cluster(t).UID
			require.NotEmpty(t, r.Status.Execution.TargetUID)
			require.NoError(t, f.base.Status().Update(t.Context(), r))
			require.NoError(t, f.step(t))
			f.markJobTerminal(t, false)
			if concurrentClaim {
				f.client = interceptor.NewClient(f.base, interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if value, ok := obj.(*openbaov1alpha1.OpenBaoRestore); ok && value.Status.Execution.Stage == openbaov1alpha1.RestoreExecutionStageTerminalObserved {
						live := f.restore(t)
						live.Status.SubmissionClaim = &openbaov1alpha1.RestoreSubmissionClaim{PodUID: "executor"}
						require.NoError(t, c.Status().Update(ctx, live))
					}
					return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
				}})
				require.True(t, apierrors.IsConflict(f.step(t)))
				f.client = f.base
			}
			require.NoError(t, f.step(t))
			if concurrentClaim {
				require.Equal(t, openbaov1alpha1.RestorePhaseUnknown, f.restore(t).Status.Phase)
				f.requireLockHeld(t)
			} else {
				require.Equal(t, openbaov1alpha1.RestorePhaseFailed, f.restore(t).Status.Phase)
				require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
				require.Nil(t, f.cluster(t).Status.OperationLock)
			}
		})
	}
}

func TestPreparedRestoreRechecksStaticToken(t *testing.T) {
	for _, tt := range []struct {
		name    string
		purpose string
	}{
		{name: "restore credential", purpose: constants.LabelValueCredentialPurposeRestoreToken},
		{name: "missing restore purpose"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := preparedRestoreRequest()
			t.Setenv(constants.EnvOperatorBackupImage, r.Spec.Image)
			r.Spec.TokenSecretRef = &corev1.LocalObjectReference{Name: "restore-token"}
			f := newPreparedRestoreFixture(t, r)
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: r.Spec.TokenSecretRef.Name, Namespace: r.Namespace,
				Labels: map[string]string{constants.LabelOpenBaoCluster: r.Spec.Cluster},
			}}
			if tt.purpose != "" {
				secret.Labels[constants.LabelOpenBaoCredentialPurpose] = tt.purpose
			}
			require.NoError(t, f.base.Create(t.Context(), secret))

			require.NoError(t, f.step(t))
			if tt.purpose != "" {
				f.requireCreatedIdentity(t)
				return
			}
			stored := f.restore(t)
			condition := meta.FindStatusCondition(stored.Status.Conditions, RestoreConfigurationConditionType)
			require.NotNil(t, condition)
			require.Equal(t, constants.ReasonTokenSecretInvalid, condition.Reason)
			require.Equal(t, openbaov1alpha1.RestorePhaseFailed, stored.Status.Phase)
			require.Nil(t, stored.Status.Execution.CommittedAt)
			require.Zero(t, f.jobCreates)
			require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
			require.Nil(t, f.cluster(t).Status.OperationLock)
		})
	}
}

func TestPreparedRestoreReleasesLockWhenReadinessDeadlineExpires(t *testing.T) {
	r := preparedRestoreRequest()
	t.Setenv(constants.EnvOperatorBackupImage, r.Spec.Image)
	r.Spec.TokenSecretRef = &corev1.LocalObjectReference{Name: "restore-token"}
	f := newPreparedRestoreFixture(t, r)
	readErr := errors.New("restore Secret read forbidden")
	reads := 0
	f.client = interceptor.NewClient(f.base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, secret := obj.(*corev1.Secret); secret && key.Name == r.Spec.TokenSecretRef.Name {
				reads++
				return readErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	require.ErrorIs(t, f.step(t), readErr)
	require.Equal(t, 1, reads)
	f.requireLockHeld(t)
	prepared := f.restore(t)
	require.Equal(t, openbaov1alpha1.RestoreExecutionStagePrepared, prepared.Status.Execution.Stage)
	expired := metav1.NewTime(time.Now().Add(-constants.DefaultRestorePreparationTimeout - time.Minute))
	prepared.Status.Execution.PreparedAt = &expired
	require.NoError(t, f.base.Status().Update(t.Context(), prepared))

	require.NoError(t, f.step(t))
	require.Equal(t, 1, reads, "an expired restore must stop before rechecking the Secret")
	stored := f.restore(t)
	require.Equal(t, openbaov1alpha1.RestorePhaseFailed, stored.Status.Phase)
	require.Contains(t, stored.Status.Message, "preparation deadline")
	require.Nil(t, stored.Status.Execution.CommittedAt)
	require.Zero(t, f.jobCreates)
	require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
	require.Nil(t, f.cluster(t).Status.OperationLock)
}

type restoreImageVerifier struct {
	requested string
	digest    string
}

func (v *restoreImageVerifier) Verify(_ context.Context, image string, _ imageverify.VerifyConfig) (string, error) {
	v.requested = image
	return v.digest, nil
}

func TestPreparedRestoreSelectsGuardedExecutor(t *testing.T) {
	const approved = "registry.example/backup@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const older = "registry.example/backup:older"
	const pinnedOlder = "registry.example/backup@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	t.Setenv(constants.EnvOperatorBackupImage, approved)
	for _, tt := range []struct {
		name, provider, restoreImage, backupImage, jwtRole, wantMode string
		hardened                                                     bool
	}{
		{name: "Hardened Azure rejects older static-token override", provider: "azure", hardened: true, restoreImage: older},
		{name: "Hardened Azure approves matching static-token digest", provider: "azure", hardened: true, backupImage: approved,
			wantMode: constants.ExecutorModeRestoreAzureIdentity},
		{name: "Hardened Azure preserves JWT image selection", provider: "azure", hardened: true, backupImage: older,
			jwtRole: "restore", wantMode: constants.ExecutorModeRestoreAzureIdentity},
		{name: "GCS rejects inherited image", provider: "gcs", backupImage: older},
		{name: "Azure rejects request override", provider: "azure", restoreImage: older, backupImage: approved},
		{name: "GCS uses deployment default", provider: "gcs", wantMode: constants.ExecutorModeRestoreGuarded},
		{name: "Azure inherits approved digest", provider: "azure", backupImage: approved, wantMode: constants.ExecutorModeRestoreGuarded},
		{name: "explicit approved image wins", provider: "gcs", restoreImage: approved, backupImage: older, wantMode: constants.ExecutorModeRestoreGuarded},
		{name: "JWT takes precedence", provider: "gcs", backupImage: older, jwtRole: "restore", wantMode: constants.ExecutorModeRestore},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := preparedRestoreRequest()
			r.Spec.Image = tt.restoreImage
			r.Spec.JWTAuthRole = tt.jwtRole
			r.Spec.TokenSecretRef = &corev1.LocalObjectReference{Name: "restore-token"}
			r.Spec.Source.Target.Provider = tt.provider
			if tt.hardened {
				r.Spec.Source.Target.Endpoint = "https://example.blob.core.windows.net"
				r.Spec.Source.Target.Azure = &openbaov1alpha1.AzureTargetConfig{StorageAccount: "example"}
				r.Spec.Source.Target.CredentialsSecretRef = &corev1.LocalObjectReference{Name: "reader"}
			}
			f := newPreparedRestoreFixture(t, r)
			cluster := f.cluster(t)
			if tt.hardened {
				addAzureTestSource(t, f, nil)
				cluster.Spec.Profile = openbaov1alpha1.ProfileHardened
				cluster.Spec.Network = preparedRestoreNetwork()
				cluster.Spec.OperatorImageVerification = &openbaov1alpha1.ImageVerificationConfig{Enabled: true, PublicKey: "test"}
			}
			cluster.Spec.Backup = &openbaov1alpha1.BackupSchedule{Image: tt.backupImage}
			require.NoError(t, f.base.Update(t.Context(), cluster))
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: r.Spec.TokenSecretRef.Name, Namespace: r.Namespace, Labels: map[string]string{
					constants.LabelOpenBaoCluster:           r.Spec.Cluster,
					constants.LabelOpenBaoCredentialPurpose: constants.LabelValueCredentialPurposeRestoreToken,
				},
			}}
			require.NoError(t, f.base.Create(t.Context(), secret))

			verifier := &restoreImageVerifier{digest: approved}
			if tt.jwtRole != "" {
				verifier.digest = pinnedOlder
			}
			manager := NewManager(f.client, f.scheme, nil, verifier, "")
			_, err := manager.Reconcile(t.Context(), testLogger(), f.restore(t))
			require.NoError(t, err)
			if tt.wantMode == "" {
				stored := f.restore(t)
				require.Equal(t, openbaov1alpha1.RestorePhaseFailed, stored.Status.Phase)
				require.Contains(t, stored.Status.Message, "require the operator's backup executor")
				require.Nil(t, stored.Status.Execution.CommittedAt)
				require.Zero(t, f.jobCreates)
				require.Empty(t, verifier.requested)
				require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
				require.Nil(t, f.cluster(t).Status.OperationLock)
				return
			}
			require.Equal(t, 1, f.jobCreates, f.restore(t).Status.Message)
			f.requireCreatedIdentity(t)
			container := f.job(t).Spec.Template.Spec.Containers[0]
			require.Contains(t, container.Env, corev1.EnvVar{Name: constants.EnvExecutorMode, Value: tt.wantMode})
			if tt.hardened {
				require.Contains(t, container.Env, corev1.EnvVar{Name: constants.EnvBackupAzureRequireHTTPS, Value: "true"})
				require.Equal(t, tt.backupImage, verifier.requested)
				require.Equal(t, verifier.digest, container.Image)
			} else if tt.jwtRole == "" {
				require.Equal(t, approved, container.Image)
			} else {
				require.Equal(t, older, container.Image)
			}
		})
	}
}

func TestReplacementBeforeCommitFailsWithoutTouchingReplacement(t *testing.T) {
	f := newRestoreRecoveryFixture(t)
	r := f.restore(t)
	r.Status.Execution.TargetUID = "original-target"
	require.NoError(t, f.base.Status().Update(t.Context(), r))
	require.NoError(t, f.step(t))
	require.Equal(t, openbaov1alpha1.RestorePhaseFailed, f.restore(t).Status.Phase)
	require.Equal(t, openbaov1alpha1.RestoreExecutionStagePrepared, f.restore(t).Status.Execution.Stage)
	require.Zero(t, f.jobCreates)
	require.Empty(t, f.cluster(t).Annotations[constants.AnnotationRestoreHold])
}
