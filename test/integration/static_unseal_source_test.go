//go:build integration

package integration

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func TestVAP_OpenBaoCluster_StaticUnsealSourceIsImmutable(t *testing.T) {
	namespace := newTestNamespace(t)
	waitForOpenBaoClusterAdmissionPolicies(t, namespace)

	staticWith := func(secret string) *openbaov1alpha1.UnsealConfig {
		unseal := &openbaov1alpha1.UnsealConfig{Type: "static"}
		if secret != "" {
			unseal.CredentialsSecretRef = &corev1.LocalObjectReference{Name: secret}
		}
		return unseal
	}
	tests := []struct {
		name      string
		initial   *openbaov1alpha1.UnsealConfig
		updated   *openbaov1alpha1.UnsealConfig
		wantError bool
	}{
		{name: "add reference to generated key", initial: nil, updated: staticWith("original-key"), wantError: true},
		{name: "change reference", initial: staticWith("original-key"), updated: staticWith("other-key"), wantError: true},
		{name: "remove reference", initial: staticWith("original-key"), updated: staticWith(""), wantError: true},
		{name: "keep reference", initial: staticWith("original-key"), updated: staticWith("original-key")},
		{name: "omit default static config", initial: nil, updated: staticWith("")},
	}
	for index, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newMinimalClusterObj(namespace, fmt.Sprintf("static-unseal-%d", index))
			cluster.Spec.Unseal = tt.initial
			require.NoError(t, k8sClient.Create(ctx, cluster))
			require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: cluster.Name}, cluster))

			cluster.Spec.Unseal = tt.updated
			err := k8sClient.Update(ctx, cluster, client.DryRunAll)
			if tt.wantError {
				requireAdmissionDenied(t, err)
				require.ErrorContains(t, err, "spec.unseal.credentialsSecretRef cannot be added, changed, or removed")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestStaticUnsealSourceSurvivesLostRecords(t *testing.T) {
	t.Parallel()
	c := newControllerClient(t)
	for _, tt := range []struct {
		name string
		ref  string
	}{
		{name: "generated"},
		{name: "legacy-reference", ref: "referenced-key"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			namespace := newTestNamespace(t)
			cluster := newMinimalClusterObj(namespace, tt.name)
			cluster.Spec.Unseal = &openbaov1alpha1.UnsealConfig{Type: "static"}
			if tt.ref != "" {
				cluster.Spec.Unseal.CredentialsSecretRef = &corev1.LocalObjectReference{Name: tt.ref}
			}
			require.NoError(t, k8sClient.Create(ctx, cluster))
			createTLSSecret(t, namespace, cluster.Name)
			key := types.NamespacedName{Namespace: namespace, Name: resourceidentity.UnsealSecretName(cluster)}
			generated := func(owner []metav1.OwnerReference) *corev1.Secret {
				return &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name: key.Name, Namespace: namespace, OwnerReferences: owner,
						Labels:      resourceidentity.Labels(cluster),
						Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
					},
					Data: map[string][]byte{"key": []byte("placeholder")},
				}
			}
			owner := []metav1.OwnerReference{*metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))}
			if tt.ref != "" {
				// Earlier releases generated a key even when the spec had a reference.
				require.NoError(t, c.Create(ctx, generated(owner)))
			}
			voter, reader := newTestStatefulSetSpec(cluster), newTestStatefulSetSpec(cluster)
			reader.Name, reader.Pool = resourceidentity.ReadReplicaStatefulSetName(cluster), constants.LabelValueOpenBaoWorkloadPoolReadReplica
			reconcile := func(spec workloadsvc.StatefulSetSpec) error {
				return reconcileClusterResources(ctx, discardLogger(), c, k8sScheme, cluster, spec)
			}
			mounted := func(name string) string {
				t.Helper()
				set := &appsv1.StatefulSet{}
				require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, set))
				for _, volume := range set.Spec.Template.Spec.Volumes {
					if volume.Name == constants.VolumeUnseal {
						return volume.Secret.SecretName
					}
				}
				return ""
			}
			require.NoError(t, reconcile(voter))
			require.Equal(t, key.Name, mounted(voter.Name))

			secret := &corev1.Secret{}
			require.NoError(t, k8sClient.Get(ctx, key, secret))
			require.NoError(t, c.Delete(ctx, secret))
			for range 2 {
				require.ErrorIs(t, reconcile(reader), portopenbao.ErrStaticUnsealSourceUnverified)
			}
			require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Secret{})), "a replacement key was created")
			require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx,
				types.NamespacedName{Namespace: namespace, Name: reader.Name}, &appsv1.StatefulSet{})))
			require.Equal(t, key.Name, mounted(voter.Name))

			// The voter is lost too. An incomplete record must not select the reference.
			require.NoError(t, c.Create(ctx, generated(nil)))
			require.NoError(t, c.Delete(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: voter.Name}}))
			require.ErrorIs(t, reconcile(voter), portopenbao.ErrStaticUnsealSourceUnverified)

			require.NoError(t, k8sClient.Get(ctx, key, secret))
			secret.OwnerReferences = owner
			require.NoError(t, c.Update(ctx, secret))
			for _, spec := range []workloadsvc.StatefulSetSpec{voter, reader} {
				require.NoError(t, reconcile(spec))
				require.Equal(t, key.Name, mounted(spec.Name))
			}
			restored := &corev1.Secret{}
			require.NoError(t, k8sClient.Get(ctx, key, restored))
			require.Equal(t, secret.ResourceVersion, restored.ResourceVersion)
		})
	}
}

// Initialization status is never recorded here, so the surviving reader is the
// only evidence of earlier use once the voter and the generated Secret are lost.
func TestStaticUnsealReaderPreventsReplacementKey(t *testing.T) {
	c := newControllerClient(t)
	namespace := newTestNamespace(t)
	cluster := newMinimalClusterObj(namespace, "surviving-reader")
	cluster.Spec.Unseal = &openbaov1alpha1.UnsealConfig{Type: "static"}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	createTLSSecret(t, namespace, cluster.Name)
	voter, reader := newTestStatefulSetSpec(cluster), newTestStatefulSetSpec(cluster)
	reader.Name, reader.Pool = resourceidentity.ReadReplicaStatefulSetName(cluster), constants.LabelValueOpenBaoWorkloadPoolReadReplica
	reconcile := func(spec workloadsvc.StatefulSetSpec) error {
		return reconcileClusterResources(ctx, discardLogger(), c, k8sScheme, cluster, spec)
	}
	require.NoError(t, reconcile(voter))
	require.NoError(t, reconcile(reader))

	key := types.NamespacedName{Namespace: namespace, Name: resourceidentity.UnsealSecretName(cluster)}
	voterKey := types.NamespacedName{Namespace: namespace, Name: voter.Name}
	original := &corev1.Secret{}
	require.NoError(t, k8sClient.Get(ctx, key, original))
	require.NoError(t, c.Delete(ctx, original))
	require.NoError(t, c.Delete(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: voter.Name}}))
	for range 2 {
		require.ErrorIs(t, reconcile(voter), portopenbao.ErrStaticUnsealSourceUnverified)
	}
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Secret{})), "a replacement key was created")
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, voterKey, &appsv1.StatefulSet{})))

	original.UID, original.ResourceVersion = "", ""
	require.NoError(t, c.Create(ctx, original))
	require.NoError(t, reconcile(voter))
	require.NoError(t, k8sClient.Get(ctx, voterKey, &appsv1.StatefulSet{}))
}

// A real API server keeps the exact owner records and resource versions, and the
// controller identity passes through the operator's admission policies.
func TestMaintenanceReachesOwnedPoolsWithoutIdentityLabels(t *testing.T) {
	ensureDefaultAdmissionPoliciesApplied(t)
	c := newControllerClient(t)
	namespace := newTestNamespace(t)
	cluster := newMinimalClusterObj(namespace, "unlabelled-pools")
	cluster.Spec.Unseal = &openbaov1alpha1.UnsealConfig{Type: "static"}
	require.NoError(t, k8sClient.Create(ctx, cluster))
	createTLSSecret(t, namespace, cluster.Name)
	voter, reader := newTestStatefulSetSpec(cluster), newTestStatefulSetSpec(cluster)
	reader.Name, reader.Pool = resourceidentity.ReadReplicaStatefulSetName(cluster), constants.LabelValueOpenBaoWorkloadPoolReadReplica

	voter.Replicas, reader.Replicas = 3, 2
	// The first publication creates the key. Before initialization a new cluster has one voter and no readers.
	require.NoError(t, reconcileClusterResources(ctx, discardLogger(), c, k8sScheme, cluster, voter))
	updateClusterStatus(t, cluster, func(status *openbaov1alpha1.OpenBaoClusterStatus) { status.Initialized = true })

	objects := make([]client.Object, 0, 4)
	for _, spec := range []workloadsvc.StatefulSetSpec{voter, reader} {
		require.NoError(t, reconcileClusterResources(ctx, discardLogger(), c, k8sScheme, cluster, spec))
		set := &appsv1.StatefulSet{}
		require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: spec.Name}, set))
		require.Equal(t, spec.Replicas, *set.Spec.Replicas)
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: spec.Name + "-0", Namespace: namespace,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "pause", Image: "registry.k8s.io/pause:3.9"}}},
		}
		require.NoError(t, c.Create(ctx, pod))
		unlabelled := set.DeepCopy()
		delete(unlabelled.Labels, constants.LabelOpenBaoCluster)
		require.NoError(t, c.Patch(ctx, unlabelled, client.MergeFrom(set)))
		objects = append(objects, unlabelled, pod)
	}
	// This Pod has the next name in the voter pool, but another StatefulSet controlled it.
	stale := objects[1].DeepCopyObject().(*corev1.Pod)
	stale.ObjectMeta = metav1.ObjectMeta{Name: voter.Name + "-1", Namespace: namespace, OwnerReferences: stale.OwnerReferences}
	stale.OwnerReferences[0].UID = "replaced-set"
	require.NoError(t, c.Create(ctx, stale))

	manager := workloadsvc.NewManager(c, k8sScheme, "")
	for _, enabled := range []bool{true, false} {
		cluster.Spec.Maintenance = &openbaov1alpha1.MaintenanceConfig{Enabled: enabled}
		require.NoError(t, manager.ReconcileOwnedMaintenance(ctx, cluster))
		for _, obj := range objects {
			generation := obj.GetGeneration()
			require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj))
			_, marked := obj.GetAnnotations()[constants.AnnotationMaintenance]
			require.Equal(t, enabled, marked, "%T %s", obj, obj.GetName())
			require.Equal(t, generation, obj.GetGeneration())
			require.NotContains(t, obj.GetLabels(), constants.LabelOpenBaoCluster)
		}
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(stale), stale))
		require.NotContains(t, stale.Annotations, constants.AnnotationMaintenance)
	}
}
