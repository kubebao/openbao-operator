package bootstrap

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
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
)

func TestStaticUnsealKeyIsNotReplaced(t *testing.T) {
	voter := func(name string) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
	}
	for _, tt := range []struct {
		name   string
		status openbaov1alpha1.OpenBaoClusterStatus
		used   func(*openbaov1alpha1.OpenBaoCluster) client.Object
	}{
		{name: "version retained", status: openbaov1alpha1.OpenBaoClusterStatus{CurrentVersion: "2.7.4"}},
		{name: "initialized", status: openbaov1alpha1.OpenBaoClusterStatus{Initialized: true}},
		{name: "self-initialized", status: openbaov1alpha1.OpenBaoClusterStatus{SelfInitialized: true}},
		{name: "self-init completed before the status update", used: func(cluster *openbaov1alpha1.OpenBaoCluster) client.Object {
			marker := &corev1.ConfigMap{ObjectMeta: ownedUnsealSecret(cluster).ObjectMeta,
				Data: map[string]string{configFileName: completedSelfInitConfig}}
			marker.Name = resourceidentity.ConfigInitMapName(cluster)
			return marker
		}},
		{name: "first voter removed with retained storage", used: func(*openbaov1alpha1.OpenBaoCluster) client.Object {
			return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-existing-0", Namespace: "default"}}
		}},
		{name: "first voter published", used: func(*openbaov1alpha1.OpenBaoCluster) client.Object { return voter("existing") }},
		{name: "retained voter published", used: func(c *openbaov1alpha1.OpenBaoCluster) client.Object {
			c.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "retained"})
			return voter("existing-retained")
		}},
		{name: "retained pool removed with surviving data", used: func(c *openbaov1alpha1.OpenBaoCluster) client.Object {
			c.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: "retained"})
			return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-existing-retained-1", Namespace: c.Namespace}}
		}},
		{name: "earlier pool data after loss of serving identity", used: func(c *openbaov1alpha1.OpenBaoCluster) client.Object {
			return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
				Name: "data-existing-earlier-0", Namespace: c.Namespace,
				Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(c.UID)},
			}}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newMinimalCluster("existing", "default")
			cluster.Status = tt.status
			builder := fake.NewClientBuilder().WithScheme(testScheme)
			if tt.used != nil {
				builder = builder.WithObjects(tt.used(cluster))
			}
			c := builder.Build()
			key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.UnsealSecretName(cluster)}
			// The operator must never read the key bytes of an existing Secret.
			guard := interceptor.NewClient(c, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					_, full := obj.(*corev1.Secret)
					require.False(t, full, "read the full Secret")
					return c.Get(ctx, k, obj, opts...)
				},
			})
			manager := NewManager(guard, testScheme, "openbao-operator-system")
			ensure := func() error { return manager.ensureUnsealSecret(t.Context(), logr.Discard(), cluster) }

			err := ensure()
			require.ErrorIs(t, err, portopenbao.ErrStaticUnsealSourceUnverified)
			require.True(t, apierrors.IsNotFound(err))
			require.True(t, apierrors.IsNotFound(c.Get(t.Context(), key, &corev1.Secret{})), "a replacement key was created")

			// Restoring the bytes alone cannot prove that this cluster owns the key.
			original := ownedUnsealSecret(cluster)
			owner := original.OwnerReferences
			original.OwnerReferences = nil
			require.NoError(t, c.Create(t.Context(), original))
			require.ErrorIs(t, ensure(), portopenbao.ErrStaticUnsealSourceUnverified)

			original.OwnerReferences = owner
			require.NoError(t, c.Update(t.Context(), original))
			require.NoError(t, ensure())
			current := &corev1.Secret{}
			require.NoError(t, c.Get(t.Context(), key, current))
			require.Equal(t, original.ResourceVersion, current.ResourceVersion)
		})
	}
}

// After losing the voter and initialization status, an owned reader still
// records earlier use of the key, whichever Secret the reader now mounts.
func TestStaticUnsealKeyChecksSurvivingPools(t *testing.T) {
	const earlierUID = "earlier-cluster"
	for _, pool := range []struct {
		name, revision string
	}{
		{name: "original voter missing"},
		{name: "retained voter missing", revision: "retained"},
	} {
		for _, tt := range []struct {
			name    string
			change  func(*appsv1.StatefulSet)
			created bool
		}{
			{name: "both records", change: func(*appsv1.StatefulSet) {}},
			{name: "legacy", change: func(s *appsv1.StatefulSet) { s.Annotations = nil }},
			{name: "stale controller", change: func(s *appsv1.StatefulSet) { s.OwnerReferences[0].UID = earlierUID }},
			{name: "stale annotation", change: func(s *appsv1.StatefulSet) {
				s.Annotations[constants.AnnotationOpenBaoOwnerUID] = earlierUID
			}},
			{name: "earlier cluster", created: true, change: func(s *appsv1.StatefulSet) {
				s.OwnerReferences[0].UID = earlierUID
				s.Annotations[constants.AnnotationOpenBaoOwnerUID] = earlierUID
			}},
			{name: "one label", created: true, change: func(s *appsv1.StatefulSet) {
				s.Annotations = nil
				delete(s.Labels, constants.LabelAppManagedBy)
			}},
			{name: "labels only", created: true, change: func(s *appsv1.StatefulSet) { s.OwnerReferences, s.Annotations = nil, nil }},
		} {
			t.Run(pool.name+"/"+tt.name, func(t *testing.T) {
				cluster := newMinimalCluster("existing", "default")
				if pool.revision != "" {
					cluster.Status.AcceptedUpgradeStrategy = openbaov1alpha1.UpdateStrategyRollingUpdate
					cluster.Status.SetServingVoters(&openbaov1alpha1.VoterPoolIdentity{Revision: pool.revision})
				}
				original := ownedUnsealSecret(cluster)
				set := &appsv1.StatefulSet{ObjectMeta: *original.ObjectMeta.DeepCopy()}
				set.Name, set.Labels = "existing-read", resourceidentity.Labels(cluster)
				tt.change(set)
				c := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(set).Build()
				manager := NewManager(c, testScheme, "openbao-operator-system")
				key := client.ObjectKeyFromObject(original)

				err := manager.ensureUnsealSecret(t.Context(), logr.Discard(), cluster)
				found := c.Get(t.Context(), key, &corev1.Secret{})
				if tt.created {
					require.NoError(t, err)
					require.NoError(t, found)
					return
				}
				require.ErrorIs(t, err, portopenbao.ErrStaticUnsealSourceUnverified)
				require.True(t, apierrors.IsNotFound(found), "a replacement key was created")

				require.NoError(t, c.Create(t.Context(), original))
				require.NoError(t, manager.ensureUnsealSecret(t.Context(), logr.Discard(), cluster))
			})
		}
	}
}

func TestStaticUnsealKeyIsCreatedOnceForANewCluster(t *testing.T) {
	cluster := newMinimalCluster("new", "default")
	c := newTestClient(t)
	manager := NewManager(c, testScheme, "openbao-operator-system")
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.UnsealSecretName(cluster)}
	first, second := &corev1.Secret{}, &corev1.Secret{}
	require.NoError(t, manager.ensureUnsealSecret(t.Context(), logr.Discard(), cluster))
	require.NoError(t, c.Get(t.Context(), key, first))
	require.Equal(t, string(cluster.UID), first.Annotations[constants.AnnotationOpenBaoOwnerUID])
	require.NoError(t, manager.ensureUnsealSecret(t.Context(), logr.Discard(), cluster))
	require.NoError(t, c.Get(t.Context(), key, second))
	require.Equal(t, first.ResourceVersion, second.ResourceVersion)
}

func TestStaticUnsealKeyWaitsForReadableEvidence(t *testing.T) {
	cluster := newMinimalCluster("existing", "default")
	for _, denied := range []struct{ kind, name string }{
		{kind: "Secret", name: resourceidentity.UnsealSecretName(cluster)},
		{kind: "StatefulSet", name: cluster.Name},
		{kind: "StatefulSet", name: resourceidentity.ReadReplicaStatefulSetName(cluster)},
	} {
		t.Run(denied.kind+"/"+denied.name, func(t *testing.T) {
			c := newTestClient(t)
			reader := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if obj.GetObjectKind().GroupVersionKind().Kind == denied.kind && k.Name == denied.name {
						return apierrors.NewForbidden(appsv1.Resource("test"), k.Name, nil)
					}
					return c.Get(ctx, k, obj, opts...)
				},
			})
			manager := NewManagerWithReader(c, reader, testScheme, "openbao-operator-system")
			require.True(t, apierrors.IsForbidden(manager.ensureUnsealSecret(t.Context(), logr.Discard(), cluster)))
			secrets := &corev1.SecretList{}
			require.NoError(t, c.List(t.Context(), secrets))
			require.Empty(t, secrets.Items)
		})
	}
}
