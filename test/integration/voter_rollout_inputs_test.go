//go:build integration

package integration

import (
	"context"
	"testing"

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
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

func TestScaleDownRechecksPublishedVoterInputs(t *testing.T) {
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

func TestScaleDownChecksPublishedTransitFiles(t *testing.T) {
	const input = "published-transit"
	for _, tc := range []struct {
		name   string
		rotate bool
	}{
		{"restore a referenced file", false},
		{"rotate the reference and revoke the old grant", true},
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
			c.Spec.Replicas = 2
			// The next template no longer needs these files.
			c.Spec.Unseal.Transit.TLSCACert = ""
			c.Spec.Unseal.Transit.TLSClientCert = ""
			c.Spec.Unseal.Transit.TLSClientKey = ""
			denied := 0
			if tc.rotate {
				c.Spec.Unseal.CredentialsSecretRef.Name = "pending-transit"
				require.NoError(t, k8sClient.Create(ctx, rolloutTransitSecret(c.Namespace, "pending-transit")))
				restricted := newImpersonatedClientWithGroups(t, "voter-no-old-grant", "system:authenticated")
				f.deps.Kubernetes.APIReader = interceptor.NewClient(f.operator, interceptor.Funcs{
					Get: func(ctx context.Context, next client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if k == oldKey {
							err := restricted.Get(ctx, k, obj, opts...)
							require.True(t, apierrors.IsForbidden(err), "expected a name-scoped denial, got %v", err)
							denied++
							return err
						}
						return next.Get(ctx, k, obj, opts...)
					},
				})
			} else {
				delete(old.Data, "client.pem")
				require.NoError(t, k8sClient.Update(ctx, old))
			}
			require.NoError(t, k8sClient.Update(ctx, c))
			step := func(wantPartition int32, wantError bool) {
				t.Helper()
				f.raft.index++
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(c), c))
				result, err := app.RunWorkloadReconcilers(ctx, f.operator, f.operator, logr.Discard(), c.DeepCopy(), c, []app.SubReconciler{app.NewInfraReconciler(f.deps)}, nil, nil, app.DefaultWorkloadResultPolicy())
				require.NoError(t, err)
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(c), c))
				if wantError {
					require.Equal(t, constants.RequeueShort, result.RequeueAfter)
					require.NotNil(t, c.Status.Workload)
					require.NotNil(t, c.Status.Workload.LastError)
					require.Equal(t, constants.ReasonVoterStartupInputsMissing, c.Status.Workload.LastError.Reason)
					require.Contains(t, c.Status.Workload.LastError.Message, "client.pem")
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
			if !tc.rotate {
				step(3, true)
				old.Data["client.pem"] = cert
				require.NoError(t, k8sClient.Update(ctx, old))
			}
			step(3, false)
			step(2, false)
			if tc.rotate {
				require.Equal(t, 2, denied)
			}
		})
	}
}
