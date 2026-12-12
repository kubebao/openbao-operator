//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

func watchProbeEditRelease(ctx context.Context, c client.WithWatch, accepted *appsv1.StatefulSet, executionID string) (<-chan error, error) {
	key := client.ObjectKeyFromObject(accepted)
	held := &appsv1.StatefulSet{}
	if err := c.Get(ctx, key, held); err != nil {
		return nil, fmt.Errorf("read voter partition after editing the probe: %w", err)
	}
	partition, err := probeEditPartition(accepted, held)
	if err != nil {
		return nil, err
	}
	if partition == 0 || partition > *accepted.Spec.UpdateStrategy.RollingUpdate.Partition {
		return nil, fmt.Errorf("expected a held voter partition after editing the probe, got %d", partition)
	}
	if err := confirmProbeEdit(ctx, c, key, executionID); err != nil {
		return nil, err
	}
	stream, err := c.Watch(ctx, &appsv1.StatefulSetList{}, client.InNamespace(key.Namespace),
		client.MatchingFields{"metadata.name": key.Name},
		&client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: held.ResourceVersion}})
	if err != nil {
		return nil, fmt.Errorf("watch voter partition after editing the probe: %w", err)
	}
	result := make(chan error, 1)
	go func() {
		defer stream.Stop()
		result <- observeProbeEditRelease(ctx, c, stream, held, executionID)
	}()
	return result, nil
}

func observeProbeEditRelease(ctx context.Context, c client.Reader, stream watch.Interface, held *appsv1.StatefulSet, executionID string) error {
	before := *held.Spec.UpdateStrategy.RollingUpdate.Partition
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("no release below partition %d after the probe edit: %w", before, ctx.Err())
		case event, open := <-stream.ResultChan():
			if !open {
				return fmt.Errorf("watch closed before a release below partition %d", before)
			}
			if event.Type == watch.Error {
				return fmt.Errorf("watch voter partition: %w", apierrors.FromObject(event.Object))
			}
			sts, ok := event.Object.(*appsv1.StatefulSet)
			if !ok || event.Type != watch.Modified {
				return fmt.Errorf("unexpected voter watch event %s for %T", event.Type, event.Object)
			}
			partition, err := probeEditPartition(held, sts)
			if err != nil {
				return err
			}
			if partition > before {
				return fmt.Errorf("voter partition rose from %d to %d after the probe edit", before, partition)
			}
			if partition < before {
				// Read status last. Completion permits a new template.
				return confirmProbeEdit(ctx, c, client.ObjectKeyFromObject(held), executionID)
			}
		}
	}
}

func probeEditPartition(accepted, current *appsv1.StatefulSet) (int32, error) {
	if current.UID != accepted.UID || current.Status.UpdateRevision != accepted.Status.UpdateRevision ||
		!equality.Semantic.DeepEqual(current.Spec.Template, accepted.Spec.Template) {
		return 0, fmt.Errorf("voter identity, revision or template changed before release")
	}
	rolling := current.Spec.UpdateStrategy.RollingUpdate
	if rolling == nil || rolling.Partition == nil || *rolling.Partition < 0 {
		return 0, fmt.Errorf("missing or invalid voter partition after the probe edit")
	}
	return *rolling.Partition, nil
}

func confirmProbeEdit(ctx context.Context, c client.Reader, key client.ObjectKey, executionID string) error {
	cluster := &api.OpenBaoCluster{}
	if err := c.Get(ctx, key, cluster); err != nil {
		return fmt.Errorf("confirm upgrade after editing the probe: %w", err)
	}
	progress := cluster.Status.Upgrade
	if progress == nil || progress.ExecutionID != executionID || progress.CompletedAt != nil || progress.Failure != nil {
		return fmt.Errorf("original upgrade no longer active during the observed release")
	}
	if probes := cluster.Spec.Probes; probes == nil || probes.Startup == nil || probes.Startup.FailureThreshold != 181 {
		return fmt.Errorf("expected the requested startup probe threshold to remain 181")
	}
	return nil
}

func TestE2EFixtureProbeEditRelease(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, api.AddToScheme(scheme))
	for _, tt := range []struct {
		name   string
		change func(*appsv1.StatefulSet, *api.OpenBaoCluster)
		want   string
	}{
		{name: "release after a status-only update"},
		{name: "only pre-edit progress", change: func(sts *appsv1.StatefulSet, _ *api.OpenBaoCluster) {
			*sts.Spec.UpdateStrategy.RollingUpdate.Partition = 1
		}, want: "watch closed"},
		{name: "replaced StatefulSet", change: func(sts *appsv1.StatefulSet, _ *api.OpenBaoCluster) {
			sts.UID = "other"
		}, want: "changed before release"},
		{name: "different revision", change: func(sts *appsv1.StatefulSet, _ *api.OpenBaoCluster) {
			sts.Status.UpdateRevision = "other"
		}, want: "changed before release"},
		{name: "different template", change: func(sts *appsv1.StatefulSet, _ *api.OpenBaoCluster) {
			sts.Spec.Template.Labels = map[string]string{"changed": "true"}
		}, want: "changed before release"},
		{name: "new attempt", change: func(_ *appsv1.StatefulSet, cluster *api.OpenBaoCluster) {
			cluster.Status.Upgrade.ExecutionID = "retry"
		}, want: "no longer active"},
		{name: "completed", change: func(_ *appsv1.StatefulSet, cluster *api.OpenBaoCluster) {
			cluster.Status.Upgrade.CompletedAt = ptr.To(metav1.Now())
		}, want: "no longer active"},
		{name: "cleared", change: func(_ *appsv1.StatefulSet, cluster *api.OpenBaoCluster) {
			cluster.Status.Upgrade = nil
		}, want: "no longer active"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			accepted := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
				Namespace: "tenant", Name: "voters", UID: "original", ResourceVersion: "10",
			}}
			accepted.Status.UpdateRevision = "accepted"
			accepted.Spec.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(2))}
			// A release between the pre-edit read and the post-edit read cannot count.
			held := accepted.DeepCopy()
			held.ResourceVersion = "20"
			*held.Spec.UpdateStrategy.RollingUpdate.Partition = 1
			cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Namespace: held.Namespace, Name: held.Name}}
			cluster.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 181}}
			cluster.Status.Upgrade = &api.UpgradeProgress{ExecutionID: "original"}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(held, cluster).
				WithStatusSubresource(cluster).WithInterceptorFuncs(interceptor.Funcs{
				Watch: func(ctx context.Context, c client.WithWatch, _ client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
					options := (&client.ListOptions{}).ApplyOptions(opts)
					require.Equal(t, held.Namespace, options.Namespace)
					require.Equal(t, "metadata.name=voters", options.AsListOptions().FieldSelector)
					require.Equal(t, held.ResourceVersion, options.Raw.ResourceVersion)
					next := held.DeepCopy()
					next.ResourceVersion = "22"
					*next.Spec.UpdateStrategy.RollingUpdate.Partition = 0
					if tt.change != nil {
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster))
						tt.change(next, cluster)
						require.NoError(t, c.Status().Update(ctx, cluster))
					}
					events := watch.NewRaceFreeFake()
					events.Modify(held)
					events.Modify(next)
					events.Stop()
					return events, nil
				},
			}).Build()
			release, err := watchProbeEditRelease(t.Context(), c, accepted, "original")
			require.NoError(t, err)
			if tt.want != "" {
				require.ErrorContains(t, <-release, tt.want)
				return
			}
			require.NoError(t, <-release)
		})
	}
}
