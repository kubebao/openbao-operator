//go:build integration

package integration

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

// Resolve the file as kubelet would for this revision, independently of the publisher.
func voterStartupSource(t *testing.T, sts *appsv1.StatefulSet, cm *corev1.ConfigMap) string {
	t.Helper()
	for _, v := range sts.Spec.Template.Spec.Volumes {
		if v.Name != "config" {
			continue
		}
		require.NotNil(t, v.ConfigMap)
		require.Equal(t, cm.Name, v.ConfigMap.Name)
		key := constants.OpenBaoConfigFileName
		if len(v.ConfigMap.Items) != 0 {
			require.Len(t, v.ConfigMap.Items, 1)
			require.Equal(t, key, v.ConfigMap.Items[0].Path)
			key = v.ConfigMap.Items[0].Key
		}
		source := cm.Data[key]
		require.NotEmpty(t, source, "missing startup key %q", key)
		require.Equal(t, sts.Spec.Template.Annotations[constants.AnnotationConfigHash],
			fmt.Sprintf("%x", sha256.Sum256([]byte(source))), "wrong source at %q", key)
		return source
	}
	t.Fatal("no voter config volume")
	return ""
}

func TestVoterStartupSourceAcrossTemplatePublication(t *testing.T) {
	const finalLevel = "warn"
	installStatefulSetMutationPolicy(t)
	f := newVoterScaleDownFixture(t, 3)
	require.Eventually(t, func() bool {
		redirect := f.original.DeepCopy()
		redirect.Spec.Template.Spec.Volumes[0].ConfigMap.Name = "another-map"
		err := f.operator.Patch(ctx, redirect, client.MergeFrom(f.original), client.DryRunAll)
		return err != nil && strings.Contains(err.Error(), "cannot modify StatefulSet volumes")
	}, 10*time.Second, 100*time.Millisecond)
	key := client.ObjectKeyFromObject(f.cluster)
	configKey := client.ObjectKey{Namespace: key.Namespace, Name: resourceidentity.ConfigMapName(f.cluster)}
	config := func() *corev1.ConfigMap {
		t.Helper()
		cm := &corev1.ConfigMap{}
		require.NoError(t, k8sClient.Get(ctx, configKey, cm))
		return cm
	}
	original := voterStartupSource(t, f.original, config())
	f.cluster.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	stsKind, err := f.operator.GroupVersionKindFor(f.original)
	require.NoError(t, err)
	deps := f.deps
	deps.Kubernetes.Client = interceptor.NewClient(f.operator, interceptor.Funcs{
		Apply: func(c context.Context, next client.WithWatch,
			ac runtime.ApplyConfiguration, opts ...client.ApplyOption,
		) error {
			obj, ok := ac.(client.Object)
			if ok && obj.GetObjectKind().GroupVersionKind() == stsKind && obj.GetName() == key.Name {
				return apierrors.NewServiceUnavailable("test rejected template")
			}
			return next.Apply(c, ac, opts...)
		},
	})
	_, err = app.NewInfraReconciler(deps).Reconcile(ctx, logr.Discard(), f.cluster)
	require.ErrorContains(t, err, "test rejected template")
	held := &appsv1.StatefulSet{}
	require.NoError(t, k8sClient.Get(ctx, key, held))
	require.Equal(t, f.original.Spec.Template, held.Spec.Template)
	require.Equal(t, original, voterStartupSource(t, held, config()))

	// Voter zero can be recreated from currentRevision until the last release.
	published := f.reconcile(t)
	require.Equal(t, int32(3), *published.Spec.UpdateStrategy.RollingUpdate.Partition)
	sources := config()
	require.Equal(t, original, voterStartupSource(t, f.original, sources))
	debug := voterStartupSource(t, published, sources)
	require.Contains(t, debug, `"debug"`)
	require.Len(t, sources.Data, 2)
	require.Equal(t, published.Spec.Template, f.reconcile(t).Spec.Template)
	require.Equal(t, sources.Data, config().Data, "the previous status has not observed the new template")

	for name, edit := range map[string]func(*corev1.ConfigMapVolumeSource){
		"remove selection": func(v *corev1.ConfigMapVolumeSource) { v.Items = nil },
		"another map":      func(v *corev1.ConfigMapVolumeSource) { v.Name = "another-map" },
		"another source":   func(v *corev1.ConfigMapVolumeSource) { v.Items[0].Key = "config.hcl" },
		"another path":     func(v *corev1.ConfigMapVolumeSource) { v.Items[0].Path = "different.hcl" },
		"optional":         func(v *corev1.ConfigMapVolumeSource) { v.Optional = ptr.To(true) },
		"file mode":        func(v *corev1.ConfigMapVolumeSource) { v.Items[0].Mode = ptr.To(int32(0400)) },
		"volume mode":      func(v *corev1.ConfigMapVolumeSource) { v.DefaultMode = ptr.To(int32(0400)) },
	} {
		t.Run(name, func(t *testing.T) {
			changed := published.DeepCopy()
			edit(changed.Spec.Template.Spec.Volumes[0].ConfigMap)
			require.ErrorContains(t, f.operator.Patch(ctx, changed, client.MergeFrom(published), client.DryRunAll),
				"cannot modify StatefulSet volumes")
		})
	}

	require.NoError(t, k8sClient.Get(ctx, key, published))
	published.Status.ObservedGeneration = published.Generation
	published.Status.UpdateRevision = "debug"
	published.Status.UpdatedReplicas = 0
	require.NoError(t, k8sClient.Status().Update(ctx, published))
	f.reconcile(t)
	require.Equal(t, sources.Data, config().Data, "currentRevision still needs the old source")

	require.NoError(t, k8sClient.Get(ctx, key, published))
	published.Status.ObservedGeneration = published.Generation
	published.Status.CurrentRevision = "debug"
	published.Status.UpdatedReplicas = 3
	require.NoError(t, k8sClient.Status().Update(ctx, published))
	f.reconcile(t)
	remaining := config()
	require.Len(t, remaining.Data, 1)
	require.Equal(t, debug, voterStartupSource(t, published, remaining))
	require.NoError(t, k8sClient.Get(ctx, key, f.cluster))
	f.cluster.Spec.Configuration.LogLevel = finalLevel
	require.NoError(t, k8sClient.Update(ctx, f.cluster))
	next := f.reconcile(t)
	both := config()
	require.Equal(t, debug, voterStartupSource(t, published, both))
	require.Contains(t, voterStartupSource(t, next, both), fmt.Sprintf("%q", finalLevel))
}
