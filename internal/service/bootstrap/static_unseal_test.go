package bootstrap

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestInitializedStaticSealRequiresOriginalSecret(t *testing.T) {
	for _, tt := range []struct {
		name        string
		initialized bool
		selfInit    bool
	}{
		{"initialized", true, false},
		{"self-initialization recorded", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newMinimalCluster("existing", "default")
			cluster.Status.Initialized = tt.initialized
			cluster.Status.SelfInitialized = tt.selfInit
			c := fake.NewClientBuilder().WithScheme(testScheme).Build()
			key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.UnsealSecretName(cluster)}
			guard := interceptor.NewClient(c, interceptor.Funcs{
				Get: func(ctx context.Context, reader client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					require.Equal(t, key, k)
					require.IsType(t, &metav1.PartialObjectMetadata{}, obj)
					return reader.Get(ctx, k, obj, opts...)
				},
			})
			manager := NewManager(guard, testScheme, "openbao-operator-system")
			ensure := func() error { return manager.ensureUnsealSecret(t.Context(), logr.Discard(), cluster) }
			require.True(t, apierrors.IsNotFound(ensure()), "a missing key must be restored")
			require.True(t, apierrors.IsNotFound(c.Get(t.Context(), key, &corev1.Secret{})))

			// Restoring the key alone cannot prove that the current cluster owns it.
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Namespace: key.Namespace, Name: key.Name,
				Annotations: map[string]string{constants.AnnotationOpenBaoOwnerUID: string(cluster.UID)},
			}, Data: map[string][]byte{unsealSecretKey: []byte("original-key")}}
			require.NoError(t, c.Create(t.Context(), secret))
			require.ErrorContains(t, ensure(), "requires managed controller owner")
			current := &corev1.Secret{}
			require.NoError(t, c.Get(t.Context(), key, current))
			require.Equal(t, secret.ResourceVersion, current.ResourceVersion)

			// Only the recovery process supplies the missing ownership record.
			owner := metav1.NewControllerRef(cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"))
			current.OwnerReferences = []metav1.OwnerReference{*owner}
			require.NoError(t, c.Update(t.Context(), current))
			require.NoError(t, ensure())
			require.NoError(t, c.Get(t.Context(), key, secret))
			require.Equal(t, current.ResourceVersion, secret.ResourceVersion)
		})
	}
}
