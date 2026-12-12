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

func watchProbeEditRelease(ctx context.Context, c client.WithWatch, accepted *appsv1.StatefulSet, edited *api.OpenBaoCluster) (<-chan error, error) {
	progress := edited.Status.Upgrade
	if progress == nil || progress.ExecutionID == "" || progress.CompletedAt != nil || progress.Failure != nil {
		return nil, fmt.Errorf("expected an active upgrade in the probe patch response")
	}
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

	// Each watch starts at its own post-edit resource version. A late GET
	// cannot recover CompletedAt once AdminOps clears the upgrade status.
	watchFrom := func(list client.ObjectList, rv string) (watch.Interface, error) {
		return c.Watch(ctx, list, client.InNamespace(key.Namespace), client.MatchingFields{"metadata.name": key.Name},
			&client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: rv}})
	}
	voters, err := watchFrom(&appsv1.StatefulSetList{}, held.ResourceVersion)
	if err != nil {
		return nil, fmt.Errorf("watch voter partition after editing the probe: %w", err)
	}
	upgrades, err := watchFrom(&api.OpenBaoClusterList{}, edited.ResourceVersion)
	if err != nil {
		voters.Stop()
		return nil, fmt.Errorf("watch upgrade after editing the probe: %w", err)
	}
	result := make(chan error, 1)
	go func() {
		defer voters.Stop()
		defer upgrades.Stop()
		result <- observeProbeEditRelease(ctx, voters.ResultChan(), upgrades.ResultChan(), held, progress.ExecutionID)
	}()
	return result, nil
}

func observeProbeEditRelease(ctx context.Context, voters, upgrades <-chan watch.Event, held *appsv1.StatefulSet, executionID string) error {
	before := *held.Spec.UpdateStrategy.RollingUpdate.Partition
	for voters != nil || upgrades != nil {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for voter release and upgrade completion after the probe edit: %w", ctx.Err())
		case event, open := <-voters:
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
				voters = nil
			}
		case event, open := <-upgrades:
			if !open {
				return fmt.Errorf("watch closed before upgrade completion")
			}
			if event.Type == watch.Error {
				return fmt.Errorf("watch upgrade: %w", apierrors.FromObject(event.Object))
			}
			cluster, ok := event.Object.(*api.OpenBaoCluster)
			if !ok || event.Type != watch.Modified {
				return fmt.Errorf("unexpected upgrade watch event %s for %T", event.Type, event.Object)
			}
			progress := cluster.Status.Upgrade
			if progress == nil || progress.ExecutionID != executionID || progress.Failure != nil {
				return fmt.Errorf("original upgrade ended without a successful checkpoint")
			}
			if probes := cluster.Spec.Probes; probes == nil || probes.Startup == nil || probes.Startup.FailureThreshold != 181 {
				return fmt.Errorf("expected the requested startup probe threshold to remain 181")
			}
			if progress.CompletedAt != nil {
				if progress.CurrentPartition != 0 {
					return fmt.Errorf("upgrade completed at partition %d", progress.CurrentPartition)
				}
				upgrades = nil
			}
		}
	}
	return nil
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

func TestE2EFixtureProbeEditRelease(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, api.AddToScheme(scheme))
	for _, tt := range []struct {
		name   string
		change func(*appsv1.StatefulSet, *api.OpenBaoCluster)
		want   string
	}{
		{name: "release and completion observed after cleanup"},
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
		}, want: "without a successful checkpoint"},
		{name: "failure", change: func(_ *appsv1.StatefulSet, cluster *api.OpenBaoCluster) {
			cluster.Status.Upgrade.Failure = &api.ControllerErrorStatus{Reason: "Failed"}
		}, want: "without a successful checkpoint"},
		{name: "cleared without completion", change: func(_ *appsv1.StatefulSet, cluster *api.OpenBaoCluster) {
			cluster.Status.Upgrade = nil
		}, want: "without a successful checkpoint"},
		{name: "completed with held voter", change: func(_ *appsv1.StatefulSet, cluster *api.OpenBaoCluster) {
			cluster.Status.Upgrade.CurrentPartition = 1
		}, want: "completed at partition 1"},
		{name: "withdrawn edit", change: func(_ *appsv1.StatefulSet, cluster *api.OpenBaoCluster) {
			cluster.Spec.Probes.Startup.FailureThreshold = 180
		}, want: "remain 181"},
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
			cluster := &api.OpenBaoCluster{ObjectMeta: metav1.ObjectMeta{Namespace: held.Namespace, Name: held.Name, ResourceVersion: "15"}}
			cluster.Spec.Probes = &api.ProbeConfig{Startup: &api.StartupProbeConfig{FailureThreshold: 181}}
			cluster.Status.Upgrade = &api.UpgradeProgress{ExecutionID: "original", CurrentPartition: 2}
			next := held.DeepCopy()
			next.ResourceVersion = "22"
			*next.Spec.UpdateStrategy.RollingUpdate.Partition = 0
			completed := cluster.DeepCopy()
			completed.Status.Upgrade.CurrentPartition = 0
			completed.Status.Upgrade.CompletedAt = ptr.To(metav1.Now())
			cleared := completed.DeepCopy()
			cleared.Status.Upgrade = nil
			if tt.change != nil {
				tt.change(next, completed)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(held, cleared).WithInterceptorFuncs(interceptor.Funcs{
				Watch: func(_ context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
					options := (&client.ListOptions{}).ApplyOptions(opts)
					require.Equal(t, held.Namespace, options.Namespace)
					require.Equal(t, "metadata.name=voters", options.AsListOptions().FieldSelector)
					events := watch.NewRaceFreeFake()
					switch list.(type) {
					case *appsv1.StatefulSetList:
						require.Equal(t, held.ResourceVersion, options.Raw.ResourceVersion)
						events.Modify(held)
						events.Modify(next)
					case *api.OpenBaoClusterList:
						require.Equal(t, cluster.ResourceVersion, options.Raw.ResourceVersion)
						events.Modify(cluster)
						events.Modify(completed)
						events.Modify(cleared)
					default:
						t.Fatalf("unexpected watch for %T", list)
					}
					events.Stop()
					return events, nil
				},
			}).Build()
			release, err := watchProbeEditRelease(t.Context(), c, accepted, cluster)
			require.NoError(t, err)
			if tt.want != "" {
				require.ErrorContains(t, <-release, tt.want)
				return
			}
			require.NoError(t, <-release)
		})
	}
}
