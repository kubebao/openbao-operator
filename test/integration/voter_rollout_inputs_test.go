//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/service/provisioner"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

func TestScaleDownRechecksPublishedVoterInputs(t *testing.T) {
	t.Parallel()
	const input = "published-transit"
	for _, tt := range []struct {
		name                            string
		missingMap, external, changeRef bool
	}{
		{name: "restore retired self-init map", missingMap: true},
		{name: "existing external reference", external: true},
		{name: "desired reference changed", external: true, changeRef: true},
		{name: "inline input"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newVoterScaleDownFixtureWithSetup(t, 3, func(c *api.OpenBaoCluster) {
				if tt.missingMap {
					return
				}
				c.Spec.Unseal = &api.UnsealConfig{Type: "transit", Transit: &api.TransitSealConfig{
					Address: "https://unused.invalid", KeyName: "envtest", MountPath: "transit/",
				}}
				if tt.external {
					c.Spec.Unseal.CredentialsSecretRef = &corev1.LocalObjectReference{Name: input}
					require.NoError(t, k8sClient.Create(ctx, rolloutTransitSecret(c.Namespace, input)))
				} else {
					c.Spec.Unseal.Transit.Token = "placeholder"
				}
			})
			c := f.cluster
			updateClusterStatus(t, c, func(s *api.OpenBaoClusterStatus) { s.SelfInitialized = true })
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(c), c))
			c.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
			require.NoError(t, k8sClient.Update(ctx, c))
			published := f.reconcile(t)
			simulateVoterRollout(t, f.operator, f.original, published, 3, c.Status.CurrentVersion)

			markerKey := client.ObjectKey{Namespace: c.Namespace, Name: resourceidentity.ConfigInitMapName(c)}
			marker := &corev1.ConfigMap{}
			require.NoError(t, k8sClient.Get(ctx, markerKey, marker))
			require.Equal(t, constants.CompletedSelfInitConfig, marker.Data[constants.OpenBaoConfigFileName])
			if tt.missingMap {
				require.NoError(t, f.operator.Delete(ctx, marker))
			}
			if tt.external {
				require.NoError(t, k8sClient.Delete(ctx, rolloutTransitSecret(c.Namespace, input)))
			}
			c.Spec.Replicas = 2
			c.Spec.Configuration.LogLevel = "warn"
			if tt.changeRef {
				c.Spec.Unseal.CredentialsSecretRef.Name = "pending-transit"
				require.NoError(t, k8sClient.Create(ctx, rolloutTransitSecret(c.Namespace, "pending-transit")))
			}
			require.NoError(t, k8sClient.Update(ctx, c))
			step := func(wantErr string, wantPartition int32) {
				t.Helper()
				f.raft.index++
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(c), c))
				_, err := app.NewInfraReconciler(f.deps).Reconcile(ctx, logr.Discard(), c)
				if wantErr != "" {
					require.ErrorContains(t, err, wantErr)
				} else {
					require.NoError(t, err)
				}
				observed := &appsv1.StatefulSet{}
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(published), observed))
				require.Equal(t, published.UID, observed.UID)
				require.Equal(t, published.Spec.Template, observed.Spec.Template)
				require.EqualValues(t, 3, *observed.Spec.Replicas)
				require.Equal(t, wantPartition, *observed.Spec.UpdateStrategy.RollingUpdate.Partition)
				require.Empty(t, f.raft.steps)
			}
			if tt.missingMap {
				step("", 3)
				restored := &corev1.ConfigMap{}
				require.NoError(t, k8sClient.Get(ctx, markerKey, restored))
				require.NotEqual(t, marker.UID, restored.UID)
				complete, err := resourceownership.CheckSelfInitCompletionMarker("check replacement", restored, c)
				require.NoError(t, err)
				require.True(t, complete)
			}
			if tt.external {
				for range 3 {
					step(input, 3)
				}
				key := client.ObjectKey{Namespace: c.Namespace, Name: input}
				require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Secret{})))
				restored := rolloutTransitSecret(c.Namespace, input)
				restored.Data = nil
				require.NoError(t, k8sClient.Create(ctx, restored))
				step("token", 3)
				restored.Data = rolloutTransitSecret(c.Namespace, input).Data
				require.NoError(t, k8sClient.Update(ctx, restored))
			}
			// A fresh pair of Raft observations can now release one ordinal.
			step("", 3)
			step("", 2)
		})
	}
}

func rolloutTransitSecret(namespace, name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Data:       map[string][]byte{"token": []byte("placeholder")},
	}
}

type voterRolloutStep struct{ manager *workload.Manager }

func (s voterRolloutStep) Reconcile(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster) (recon.Result, error) {
	return s.manager.ReconcileVoterRollout(ctx, logger, cluster)
}

func TestScaleDownChecksPublishedTransitFiles(t *testing.T) {
	const input = "published-transit"
	for _, tc := range []struct {
		name             string
		rotate, withdraw bool
	}{
		{name: "restore a referenced file"},
		{name: "restore the reference after losing access", rotate: true},
		{name: "withdraw reduction after restoring file", withdraw: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _, cert, key := externalTLSChainPEM(t, "unused.invalid")
			f := newVoterScaleDownFixtureWithSetup(t, 3, func(c *api.OpenBaoCluster) {
				c.Spec.Unseal = &api.UnsealConfig{Type: "transit", CredentialsSecretRef: &corev1.LocalObjectReference{Name: input},
					Transit: &api.TransitSealConfig{Address: "https://unused.invalid", KeyName: "envtest", MountPath: "transit/",
						TLSCACert: "/etc/bao/seal-creds/ca.pem", TLSClientCert: "/etc/bao/seal-creds/client.pem", TLSClientKey: "/etc/bao/seal-creds/client.key"}}
				s := rolloutTransitSecret(c.Namespace, input)
				s.Data["ca.pem"], s.Data["client.pem"], s.Data["client.key"] = root, cert, key
				require.NoError(t, k8sClient.Create(ctx, s))
			})
			c := f.cluster
			c.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
			require.NoError(t, k8sClient.Update(ctx, c))
			published := f.reconcile(t)
			simulateVoterRollout(t, f.operator, f.original, published, 3, c.Status.CurrentVersion)
			old := &corev1.Secret{}
			oldKey := client.ObjectKey{Namespace: c.Namespace, Name: input}
			require.NoError(t, k8sClient.Get(ctx, oldKey, old))
			original := c.Spec.Unseal.DeepCopy()
			c.Spec.Replicas = 2
			// The next template no longer needs these files.
			c.Spec.Unseal.Transit.TLSCACert = ""
			c.Spec.Unseal.Transit.TLSClientCert = ""
			c.Spec.Unseal.Transit.TLSClientKey = ""
			var syncAccess func(bool)
			if tc.rotate {
				syncAccess = setupVoterSecretAccess(t, f, oldKey)
				syncAccess(true)
				c.Spec.Unseal.CredentialsSecretRef.Name = "pending-transit"
				require.NoError(t, k8sClient.Create(ctx, rolloutTransitSecret(c.Namespace, "pending-transit")))
			}
			require.NoError(t, k8sClient.Update(ctx, c))
			steps := []app.SubReconciler{app.NewInfraReconciler(f.deps)}
			step := func(wantPartition int32, wantError string) {
				t.Helper()
				f.raft.index++
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(c), c))
				result, err := app.RunWorkloadReconcilers(ctx, f.operator, f.operator, logr.Discard(), c.DeepCopy(), c, steps, nil, nil, app.DefaultWorkloadResultPolicy())
				require.NoError(t, err)
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(c), c))
				require.Equal(t, constants.RequeueShort, result.RequeueAfter)
				if wantError != "" {
					require.NotNil(t, c.Status.Workload)
					require.NotNil(t, c.Status.Workload.LastError)
					require.Equal(t, constants.ReasonVoterStartupInputsMissing, c.Status.Workload.LastError.Reason)
					require.Contains(t, c.Status.Workload.LastError.Message, wantError)
				} else if c.Status.Workload != nil {
					require.Nil(t, c.Status.Workload.LastError)
				}
				observed := &appsv1.StatefulSet{}
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(published), observed))
				require.Equal(t, published.UID, observed.UID)
				require.Equal(t, published.Spec.Template, observed.Spec.Template)
				require.EqualValues(t, 3, *observed.Spec.Replicas)
				require.Equal(t, wantPartition, *observed.Spec.UpdateStrategy.RollingUpdate.Partition)
				require.Empty(t, f.raft.steps)
			}
			if tc.rotate {
				syncAccess(false)
				// Denial must block the rollout even when the Secret is intact.
				step(3, "previous unseal reference")
			}
			delete(old.Data, "client.pem")
			require.NoError(t, k8sClient.Update(ctx, old))
			if tc.rotate {
				step(3, "previous unseal reference")
				c.Spec.Unseal = original
				require.NoError(t, k8sClient.Update(ctx, c))
				// The spec can reach Workload before the provisioner restores the grant.
				step(3, "cannot read published voter Secret")
				syncAccess(true)
			}
			step(3, "client.pem")
			old.Data["client.pem"] = cert
			require.NoError(t, k8sClient.Update(ctx, old))
			if tc.withdraw {
				c.Spec.Unseal = original
				c.Spec.Replicas = 3
				require.NoError(t, k8sClient.Update(ctx, c))
				// The ordinary rollout waits for a second Raft observation. This
				// pass must retire the obsolete error even though it requeues.
				mgr := workload.NewManager(f.operator, k8sScheme, "").WithRaftMembershipReader(f.raft)
				steps = append(steps, voterRolloutStep{mgr})
			}
			step(3, "")
			step(2, "")
		})
	}
}

func TestScaleDownFinalizesRepairAfterSecretRotation(t *testing.T) {
	t.Run("status saved", func(t *testing.T) { testScaleDownAfterSecretRotation(t, false) })
	t.Run("interrupted status write", func(t *testing.T) { testScaleDownAfterSecretRotation(t, true) })
}

func testScaleDownAfterSecretRotation(t *testing.T, interrupted bool) {
	t.Helper()
	const input = "published-transit"
	f := newVoterScaleDownFixtureWithSetup(t, 3, func(c *api.OpenBaoCluster) {
		c.Spec.Unseal = &api.UnsealConfig{Type: "transit", CredentialsSecretRef: &corev1.LocalObjectReference{Name: input},
			Transit: &api.TransitSealConfig{Address: "https://unused.invalid", KeyName: "envtest", MountPath: "transit/"}}
		require.NoError(t, k8sClient.Create(ctx, rolloutTransitSecret(c.Namespace, input)))
	})
	c := f.cluster
	failed := f.startVoterRepair(t)
	repair := f.reconcile(t)
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, repair.Spec.UpdateStrategy.Type)
	require.NotEmpty(t, repair.Annotations[constants.AnnotationVoterTemplateRepair])
	repair.Status.ObservedGeneration = repair.Generation
	repair.Status.UpdateRevision = "corrected"
	repair.Status.UpdatedReplicas = 0
	require.NoError(t, k8sClient.Status().Update(ctx, repair))

	syncAccess := setupVoterSecretAccess(t, f, client.ObjectKey{Namespace: c.Namespace, Name: input})
	syncAccess(true)
	c.Spec.Replicas = 2
	c.Spec.Unseal.CredentialsSecretRef.Name = "pending-transit"
	require.NoError(t, k8sClient.Create(ctx, rolloutTransitSecret(c.Namespace, "pending-transit")))
	require.NoError(t, k8sClient.Update(ctx, c))
	syncAccess(false)

	step := func() *appsv1.StatefulSet {
		t.Helper()
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(c), c))
		result, err := app.RunWorkloadReconcilers(ctx, f.operator, f.operator, logr.Discard(), c.DeepCopy(), c,
			[]app.SubReconciler{app.NewInfraReconciler(f.deps)}, nil, nil, app.DefaultWorkloadResultPolicy())
		require.NoError(t, err)
		require.Equal(t, constants.RequeueShort, result.RequeueAfter)
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(c), c))
		sts := &appsv1.StatefulSet{}
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(repair), sts))
		require.Equal(t, repair.UID, sts.UID)
		require.Equal(t, repair.Spec.Template, sts.Spec.Template)
		require.EqualValues(t, 3, *sts.Spec.Replicas)
		require.Empty(t, f.raft.steps)
		return sts
	}

	// A replacement still needs the old reference. Denial must prevent deletion.
	require.Equal(t, repair.Spec, step().Spec)
	require.NotNil(t, c.Status.Workload)
	require.NotNil(t, c.Status.Workload.LastError)
	require.Equal(t, constants.ReasonVoterStartupInputsMissing, c.Status.Workload.LastError.Reason)
	got := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(failed), got))
	require.Equal(t, failed.UID, got.UID)
	require.Nil(t, got.DeletionTimestamp)

	// Simulate completed replacements between passes. OnDelete can leave
	// currentRevision behind even when every voter runs updateRevision.
	creator := newPrivilegedImpersonatedClient(t, "system:serviceaccount:kube-system:statefulset-controller")
	for _, name := range []string{"voters-0", "voters-1", "voters-2"} {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: c.Namespace, Name: name}}
		require.NoError(t, creator.Delete(ctx, pod, client.GracePeriodSeconds(0)))
	}
	reportVoterRolloutRevision(t, f.original, repair, 0, c.Status.CurrentVersion, repair.Status.UpdateRevision)
	// A Pod on the corrected revision can still be waiting for its inputs.
	// The StatefulSet's Ready count can lag the Pod status.
	last := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(failed), last))
	last.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, k8sClient.Status().Update(ctx, last))
	require.Equal(t, repair.Spec, step().Spec)
	require.NotNil(t, c.Status.Workload)
	require.NotNil(t, c.Status.Workload.LastError)
	require.Equal(t, constants.ReasonVoterStartupInputsMissing, c.Status.Workload.LastError.Reason)
	last.Status.Conditions[0].Status = corev1.ConditionTrue
	require.NoError(t, k8sClient.Status().Update(ctx, last))
	repairStep := step
	if interrupted {
		// Stop after each StatefulSet write, before Workload publishes status.
		repairStep = func() *appsv1.StatefulSet { return f.reconcile(t) }
	}
	first := repairStep()
	require.NotEmpty(t, first.Annotations[constants.AnnotationVoterRolloutObservation])
	require.Equal(t, repair.Spec, first.Spec)
	if c.Status.Workload != nil {
		require.Nil(t, c.Status.Workload.LastError)
	}
	require.Equal(t, repair.Spec, repairStep().Spec, "a repeated Raft sample cannot finish the repair")
	f.raft.index++
	finished := repairStep()
	require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, finished.Spec.UpdateStrategy.Type)
	require.Zero(t, *finished.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.Empty(t, finished.Annotations[constants.AnnotationVoterTemplateRepair])
	require.Empty(t, finished.Annotations[constants.AnnotationVoterRolloutObservation])

	finished.Status.ObservedGeneration = finished.Generation
	finished.Status.CurrentReplicas = *finished.Spec.Replicas
	finished.Status.CurrentRevision = finished.Status.UpdateRevision
	if interrupted {
		// All voters use the new revision, but one is no longer Ready.
		// Scale-down must wait without asking for the old Secret again.
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(c), c))
		require.NotNil(t, c.Status.Workload)
		require.NotNil(t, c.Status.Workload.LastError)
		require.Equal(t, constants.ReasonVoterStartupInputsMissing, c.Status.Workload.LastError.Reason)
		last.Status.Conditions[0].Status = corev1.ConditionFalse
		require.NoError(t, k8sClient.Status().Update(ctx, last))
		finished.Status.ReadyReplicas--
		require.NoError(t, k8sClient.Status().Update(ctx, finished))
		finished = step()
		if c.Status.Workload != nil {
			require.Nil(t, c.Status.Workload.LastError)
		}
		last.Status.Conditions[0].Status = corev1.ConditionTrue
		require.NoError(t, k8sClient.Status().Update(ctx, last))
		finished.Status.ReadyReplicas++
	}
	require.NoError(t, k8sClient.Status().Update(ctx, finished))
	reduced := f.reconcile(t)
	require.Equal(t, [][2]int32{{3, 2}}, f.raft.steps)
	require.EqualValues(t, 2, *reduced.Spec.Replicas)
}

// Use the provisioner's actual name-scoped grant for the published Secret.
// The rest of the fixture uses the normal integration controller client.
func setupVoterSecretAccess(t *testing.T, f *voterScaleDownFixture, key client.ObjectKey) func(bool) {
	t.Helper()
	t.Setenv("POD_NAMESPACE", "openbao-operator-system")
	t.Setenv("OPERATOR_SERVICE_ACCOUNT_NAME", "openbao-operator-controller")
	ensureProvisionerRBACApplied(t)
	manager, err := provisioner.NewManager(newImpersonatedClient(t, provisionerUsername), logr.Discard())
	require.NoError(t, err)
	reader := newImpersonatedClientWithGroups(t, controllerUsername, "system:authenticated")
	f.deps.Kubernetes.APIReader = interceptor.NewClient(f.operator, interceptor.Funcs{
		Get: func(ctx context.Context, next client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if k == key {
				return reader.Get(ctx, k, obj, opts...)
			}
			return next.Get(ctx, k, obj, opts...)
		},
	})
	return func(allowed bool) {
		t.Helper()
		require.NoError(t, manager.EnsureTenantSecretRBAC(ctx, key.Namespace))
		require.Eventually(t, func() bool {
			err := reader.Get(ctx, key, &corev1.Secret{})
			if allowed {
				return err == nil
			}
			return apierrors.IsForbidden(err)
		}, 10*time.Second, 100*time.Millisecond)
	}
}
