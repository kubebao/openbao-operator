package workload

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
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func greenPublicationCluster() *api.OpenBaoCluster {
	cluster := workloadOwnershipCluster()
	cluster.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyBlueGreen}
	cluster.Status.Initialized = true
	cluster.Status.BlueGreen = &api.BlueGreenStatus{
		Phase: api.PhaseDeployingGreen, BlueRevision: "blue", GreenRevision: "green",
	}
	return cluster
}

func TestGreenPublicationChecksGeneratedSecrets(t *testing.T) {
	for _, tt := range []struct {
		name       string
		unverified string
		missing    bool
		stale      bool
		external   bool
		referenced bool
	}{
		{name: "verified"},
		{name: "unverified key", unverified: constants.SuffixUnsealKey},
		{name: "missing key", unverified: constants.SuffixUnsealKey, missing: true},
		{name: "unverified CA", unverified: constants.SuffixTLSCA},
		{name: "missing CA", unverified: constants.SuffixTLSCA, missing: true},
		{name: "unverified server", unverified: constants.SuffixTLSServer},
		{name: "missing server", unverified: constants.SuffixTLSServer, missing: true},
		{name: "old controller and current annotation", unverified: constants.SuffixTLSServer, stale: true},
		{name: "referenced key still checks CA", unverified: constants.SuffixTLSCA, referenced: true},
		{name: "referenced key and external TLS", external: true, referenced: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := greenPublicationCluster()
			if tt.external {
				cluster.Spec.TLS.Mode = api.TLSModeExternal
			}
			if tt.referenced {
				cluster.Spec.Unseal = &api.UnsealConfig{
					Type: "static", CredentialsSecretRef: &corev1.LocalObjectReference{Name: "original-key"},
				}
			}
			blue := workloadOwnershipStatefulSet(cluster.Name+"-blue", cluster.Namespace, workloadOwnershipRef(cluster), cluster.Spec.Replicas)
			blue.Spec.Template.Spec.Volumes = buildStatefulSetVolumes(cluster, StatefulSetSpec{})
			objects := []client.Object{blue}
			for _, suffix := range []string{constants.SuffixUnsealKey, constants.SuffixTLSCA, constants.SuffixTLSServer} {
				if (suffix == tt.unverified && tt.missing) || (suffix == constants.SuffixUnsealKey && tt.referenced) {
					continue
				}
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: cluster.Name + suffix, Namespace: cluster.Namespace}}
				if !tt.external {
					secret.OwnerReferences = []metav1.OwnerReference{*workloadOwnershipRef(cluster)}
					if suffix != tt.unverified || tt.stale {
						secret.Annotations = map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)}
					}
					if suffix == tt.unverified && tt.stale {
						secret.OwnerReferences[0].UID = "earlier-cluster"
					}
				}
				objects = append(objects, secret)
			}
			mgr := workloadOwnershipManager(cluster, objects...)
			backend, ok := mgr.client.(client.WithWatch)
			require.True(t, ok)
			reader := interceptor.NewClient(backend, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					switch key.Name {
					case resourceidentity.UnsealSecretName(cluster), cluster.Name + constants.SuffixTLSCA, resourceidentity.TLSServerSecretName(cluster):
						require.IsType(t, &metav1.PartialObjectMetadata{}, obj)
					}
					require.NotEqual(t, "original-key", key.Name)
					return c.Get(ctx, key, obj, opts...)
				},
			})
			err := mgr.WithReader(reader).EnsureStatefulSetWithRevision(t.Context(), logr.Discard(), cluster, "fixture", "", "", "green", true)
			key := client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Name + "-green"}
			green := &appsv1.StatefulSet{}
			if tt.unverified != "" {
				require.ErrorContains(t, err, cluster.Name+tt.unverified)
				if tt.missing {
					require.ErrorIs(t, err, ErrStatefulSetPrerequisitesMissing)
				}
				require.True(t, apierrors.IsNotFound(mgr.client.Get(t.Context(), key, green)))
				return
			}
			require.NoError(t, err)
			require.NoError(t, mgr.client.Get(t.Context(), key, green))
			want := resourceidentity.UnsealSecretName(cluster)
			if tt.referenced {
				want = cluster.Spec.Unseal.CredentialsSecretRef.Name
			}
			require.NoError(t, requireStaticUnsealMount(green, want))
		})
	}
}

func TestGreenStaticKeyHoldPreservesMaintenanceRevocation(t *testing.T) {
	for _, tt := range []struct {
		name       string
		incomplete bool
		wantError  string
	}{
		{name: "incomplete key ownership", incomplete: true, wantError: "requires managed controller owner"},
		{name: "conflicting voter mount", wantError: "cannot verify the selected static unseal Secret"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := greenPublicationCluster()
			cluster.Spec.Unseal = &api.UnsealConfig{
				Type: "static", CredentialsSecretRef: &corev1.LocalObjectReference{Name: "other-key"},
			}
			adminOps := cluster.DeepCopy()
			adminOps.Spec.Maintenance = &api.MaintenanceConfig{Enabled: true}

			blue := workloadOwnershipStatefulSet(cluster.Name+"-blue", cluster.Namespace, workloadOwnershipRef(cluster), cluster.Spec.Replicas)
			blue.UID = "blue-uid"
			blue.Labels = resourceidentity.Labels(cluster)
			blue.Annotations = map[string]string{
				constants.AnnotationOpenBaoOwnerUID: string(cluster.UID),
				constants.AnnotationMaintenance:     maintenanceAnnotationEnabledValue,
			}
			key := resourceidentity.UnsealSecretName(cluster)
			blue.Spec.Template.Spec.Volumes = buildStatefulSetVolumes(cluster, StatefulSetSpec{staticUnsealSecret: key})
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Namespace: cluster.Namespace, Name: blue.Name + "-0", Labels: blue.Labels,
				Annotations:     map[string]string{constants.AnnotationMaintenance: maintenanceAnnotationEnabledValue},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(blue, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
			}}
			objects := []client.Object{blue, pod}
			if tt.incomplete {
				objects = append(objects, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
					Name: key, Namespace: cluster.Namespace, OwnerReferences: []metav1.OwnerReference{*workloadOwnershipRef(cluster)},
				}})
			}
			mgr := workloadOwnershipManager(cluster, objects...)
			// Infrastructure sees the disable request before AdminOps finishes its older pass.
			assertMaintenanceAnnotation(t, mgr, blue, pod, true)
			require.NoError(t, mgr.RevokeOwnedMaintenance(t.Context(), cluster))
			assertMaintenanceAnnotation(t, mgr, blue, pod, false)
			err := mgr.EnsureStatefulSetWithRevision(t.Context(), logr.Discard(), adminOps, "fixture", "", "", "green", true)
			require.ErrorContains(t, err, tt.wantError)
			assertMaintenanceAnnotation(t, mgr, blue, pod, false)
		})
	}
}
