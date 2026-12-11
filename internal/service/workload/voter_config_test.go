package workload

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestRestoreHeldVoterConfig(t *testing.T) {
	const published = "published"
	for _, tt := range []struct {
		name      string
		existing  bool
		race      bool
		unowned   bool
		otherName bool
		want      string
	}{
		{name: "missing", want: published},
		{name: "existing drift is left alone", existing: true, want: "other"},
		{name: "concurrent create wins", race: true, want: "other"},
		{name: "unowned StatefulSet", unowned: true},
		{name: "template mounts another map", otherName: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			cluster := newMinimalCluster("bao", "ns")
			sts, err := buildStatefulSet(cluster, published, true, "", "", "")
			require.NoError(t, err)
			if !tt.unowned {
				require.NoError(t, resourceapply.PrepareOwned(sts, cluster, testScheme))
			}
			name := resourceidentity.ConfigMapName(cluster)
			if tt.otherName {
				name += "-other"
			}
			other := workloadConfigMap(cluster, name, "other")
			require.NoError(t, resourceapply.PrepareOwned(other, cluster, testScheme))
			builder := fake.NewClientBuilder().WithScheme(testScheme)
			if tt.existing {
				builder.WithObjects(other)
			}
			if tt.race {
				builder.WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						require.NoError(t, c.Create(ctx, other))
						return c.Create(ctx, obj, opts...)
					},
				})
			}
			c := builder.Build()
			m := NewManager(c, testScheme, "")
			err = m.restoreHeldVoterConfig(ctx, cluster, sts, name, published)
			switch {
			case tt.race:
				require.True(t, apierrors.IsAlreadyExists(err), "expected a create conflict, got %v", err)
			case tt.unowned:
				require.ErrorContains(t, err, "requires managed controller owner")
			default:
				require.NoError(t, err)
			}
			got := &corev1.ConfigMap{}
			err = c.Get(ctx, client.ObjectKeyFromObject(other), got)
			if tt.want == "" {
				require.True(t, apierrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got.Data[configFileName])
		})
	}
}
