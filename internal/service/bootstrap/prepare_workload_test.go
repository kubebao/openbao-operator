package bootstrap

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestPrepareWorkloadLeavesMainConfigToWorkload(t *testing.T) {
	for _, tt := range []struct {
		name      string
		published bool
	}{
		{name: "initial creation"},
		{name: "existing configuration", published: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newMinimalCluster("bao", "default")
			cluster.Spec.SelfInit = &api.SelfInitConfig{Enabled: true}
			cluster.Status.Initialized = tt.published
			c := newTestClient(t)
			require.NoError(t, c.Create(t.Context(), cluster))
			key := client.ObjectKey{Namespace: cluster.Namespace, Name: resourceidentity.ConfigMapName(cluster)}
			if tt.published {
				require.NoError(t, c.Create(t.Context(), ownedUnsealSecret(cluster)))
				require.NoError(t, c.Create(t.Context(), &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name: key.Name, Namespace: key.Namespace,
						OwnerReferences: []metav1.OwnerReference{
							*metav1.NewControllerRef(cluster, api.GroupVersion.WithKind("OpenBaoCluster")),
						},
					},
					Data: map[string]string{configFileName: "published"},
				}))
			}
			manager := NewManager(c, testScheme, "operator")
			rendered, err := manager.PrepareWorkload(t.Context(), logr.Discard(), cluster)
			require.NoError(t, err)
			require.NotEmpty(t, rendered)
			cm := &corev1.ConfigMap{}
			err = c.Get(t.Context(), key, cm)
			if !tt.published {
				require.True(t, apierrors.IsNotFound(err), "bootstrap must leave initial publication to workload")
				return
			}
			require.NoError(t, err)
			require.Equal(t, "published", cm.Data[configFileName])
			key.Name = resourceidentity.ConfigInitMapName(cluster)
			require.NoError(t, c.Get(t.Context(), key, cm))
			require.Equal(t, completedSelfInitConfig, cm.Data[configFileName])
		})
	}
}
