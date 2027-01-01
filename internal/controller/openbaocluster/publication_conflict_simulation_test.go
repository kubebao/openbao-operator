package openbaocluster

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const publicationTarget = "2.7.4"

// A request for three voters on the new version arrives while five voters
// serve. A status update races the authorized template write.
// During the retry delay ordinary repair cannot release the old revision.
// The actor grants publication directly. U1 tests the rolling decision.
func TestPublicationConflictSimulation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newServingWorld(t, 5)
		w.seedRaft(5)
		ctx := t.Context()
		life, _ := w.bind()
		w.install(life)
		initial := w.set()
		c := w.cluster()
		c.Generation++
		c.Spec.Replicas = 3
		c.Spec.Version = publicationTarget
		c.Spec.Image = "openbao/openbao:" + publicationTarget
		c.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyRollingUpdate}
		require.NoError(t, w.store.Update(ctx, c))
		serving := w.servingPool()
		require.Len(t, serving.Pods, 5)

		probe := &publicationClient{Client: w.store, w: w}
		w.store = probe
		allow := func() error { return nil }
		require.Error(t, probe.publish(allow))
		require.True(t, probe.conflicted, "the original apply must lose the status race")
		checkOriginal := func() {
			t.Helper()
			current := w.set()
			require.Equal(t, initial.UID, current.UID)
			require.Equal(t, initial.Spec.Template, current.Spec.Template)
			require.EqualValues(t, 5, *current.Spec.Replicas)
			require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, current.Spec.UpdateStrategy.Type)
			require.Equal(t, initialRevision, current.Status.UpdateRevision)
			require.Equal(t, serving.Pods, w.servingPool().Pods)
			require.Equal(t, "accepted", w.cluster().Status.Upgrade.ExecutionID)
		}
		checkOriginal()
		// Restart, keep the same five healthy members and observe fresh
		// replication. Neither fresh sample authorizes the ordinary rollout.
		life, _ = w.bind()
		for range 2 {
			time.Sleep(5 * time.Second)
			require.NoError(t, w.replicate())
			pass := life.parent.Applications.StartPass()
			_, err := life.reconcileWorkload(ctx, logr.Discard(), w.cluster(), pass, nil)
			require.NoError(t, err)
			require.Empty(t, probe.releases, "attempted release before publishing the version change")
			checkOriginal()
		}

		// The stored approval cannot replace a live recheck on a later pass.
		require.ErrorIs(t, probe.publish(nil), portworkload.ErrVoterRolloutWaiting)
		checkOriginal()
		denied := errors.New("reader lost readiness")
		require.ErrorIs(t, probe.publish(func() error { return denied }), denied)
		checkOriginal()
		require.NoError(t, probe.publish(allow))
		published := w.set()
		require.Equal(t, initial.UID, published.UID)
		require.EqualValues(t, 5, *published.Spec.Replicas)
		require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, published.Spec.UpdateStrategy.Type)
		require.Equal(t, publicationTarget, published.Annotations[constants.AnnotationVoterTemplateVersion])
		require.Equal(t, c.Spec.Image, published.Spec.Template.Spec.Containers[0].Image)
		require.Equal(t, initialRevision, published.Status.UpdateRevision, "the StatefulSet actor has not observed publication")
		require.Equal(t, serving.Pods, w.servingPool().Pods)
		require.Empty(t, probe.releases)
	})
}

type publicationClient struct {
	client.Client
	w          *voterWorld
	conflicted bool
	releases   []string
}

func (c *publicationClient) publish(recheck func() error) error {
	t := c.w.t
	t.Helper()
	raft := &rolloutRaft{world: c.w}
	deps := app.InfraDependencies{
		Kubernetes: app.InfraKubernetesRuntime{
			Client: c, APIReader: c, Scheme: c.Scheme(), OperatorNamespace: "openbao-operator-system",
		},
		ScaleDown: app.InfraScaleDownRuntime{Runtime: raft, Membership: raft},
	}
	var next portworkload.UpgradeCandidate
	_, err := app.NewInfraReconciler(deps).WithCandidate(&next).Reconcile(t.Context(), logr.Discard(), c.w.cluster())
	require.NoError(t, err)
	require.NotNil(t, next.PublishVoters)
	require.NotNil(t, next.Voters)
	require.EqualValues(t, 5, *next.Voters.Spec.Replicas)
	// The operation actor approves only the pool and template that the
	// workload actor assessed. A retry must reuse that approval.
	cluster := c.w.cluster()
	if !c.conflicted {
		require.NotEmpty(t, next.VoterTarget)
		cluster.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade, Holder: constants.UpgradeLockHolder}
		source, err := portworkload.RollingTarget(next.Voters)
		require.NoError(t, err)
		cluster.Status.Upgrade = &api.UpgradeProgress{ExecutionID: "accepted", FromVersion: cluster.Status.CurrentVersion, TargetVersion: cluster.Spec.Version, Inputs: &api.RollingUpgradeInputs{
			VoterSource: source, VoterTarget: next.VoterTarget, TransitionHash: next.TransitionHash, VoterUID: string(next.Voters.UID), Replicas: 5, Image: cluster.Spec.Image, ResolvedImage: next.ResolvedImage, ResolvedInitImage: next.ResolvedInitImage,
		}}
		require.NoError(t, c.Client.Status().Update(t.Context(), cluster))
		next = portworkload.UpgradeCandidate{}
		_, err = app.NewInfraReconciler(deps).WithCandidate(&next).Reconcile(t.Context(), logr.Discard(), cluster)
		require.NoError(t, err)
		require.NotNil(t, next.PublishVoters)
	}
	_, err = next.PublishVoters(t.Context(), logr.Discard(), cluster, recheck)
	return err
}

func (c *publicationClient) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	o, ok := obj.(client.Object)
	if c.conflicted || !ok || o.GetObjectKind().GroupVersionKind().Kind != "StatefulSet" ||
		o.GetAnnotations()[constants.AnnotationVoterTemplateVersion] != publicationTarget {
		return c.Client.Apply(ctx, obj, opts...)
	}
	t, s := c.w.t, c.w.set()
	require.Equal(t, s.UID, o.GetUID())
	require.Equal(t, s.ResourceVersion, o.GetResourceVersion())
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, s.Spec.UpdateStrategy.Type)
	s.Status.Conditions = append(s.Status.Conditions, appsv1.StatefulSetCondition{Type: "Advanced", Status: "True"})
	require.NoError(t, c.Client.Status().Update(ctx, s))
	require.NotEqual(t, s.ResourceVersion, o.GetResourceVersion())
	err := c.Client.Apply(ctx, obj, opts...)
	c.conflicted = apierrors.IsConflict(err)
	return err
}

func (c *publicationClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*corev1.Pod); ok {
		c.releases = append(c.releases, obj.GetName())
	}
	return c.Client.Delete(ctx, obj, opts...)
}
