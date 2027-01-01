//go:build integration

package rolling

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/workload"
)

func TestAuthorizationAcrossPublicationRestart(t *testing.T) {
	live := newRollingTestAPI(t)
	ctx, logger := t.Context(), logr.Discard()
	w := workload.NewManager(live, live.Scheme(), "")
	c, voters := publishInitialVoters(t, live, w, "reader-first", 1)
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, voters.Spec.UpdateStrategy.Type)
	createRollingVoter(t, live, c, voters, 0, oldRaftRevision)
	c.Spec.ReadReplicas = &api.ReadReplicaConfig{Replicas: 1}
	require.NoError(t, live.Update(ctx, c))
	readerSpec := workload.StatefulSetSpec{Name: resourceidentity.ReadReplicaStatefulSetName(c), Pool: constants.LabelValueOpenBaoWorkloadPoolReadReplica, Replicas: 1, DisableSelfInit: true, Image: c.Spec.Image, InitContainerImage: c.Spec.InitContainer.Image}
	require.NoError(t, w.EnsureStatefulSet(ctx, logger, c, "reader", readerSpec))
	readerKey := client.ObjectKey{Namespace: c.Namespace, Name: readerSpec.Name}
	readers := &appsv1.StatefulSet{}
	read := func() {
		t.Helper()
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(c), c))
		require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(voters), voters))
		require.NoError(t, live.Get(ctx, readerKey, readers))
	}
	read()
	require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, readers.Spec.UpdateStrategy.Type)
	c.Spec.Version, c.Spec.Image = "2.7.2", "openbao/openbao:2.7.2"
	require.NoError(t, live.Update(ctx, c))
	lost := errors.New("publication reply lost")
	reconcile := func(propose bool) error {
		t.Helper()
		read()
		m := newManagerWithClientFactory(live, live.Scheme(), nil, rollingTestClientFactory(), nil).WithVoterRolloutGuard(w).WithAdminOpsStatusMutator(testAdminOpsMutator(live))
		n := &portworkload.UpgradeCandidate{}
		if propose {
			readerSpec.Image = c.Spec.Image
			v := workload.StatefulSetSpec{Name: c.Name, Pool: constants.LabelValueOpenBaoWorkloadPoolVoter, Replicas: 1, Image: c.Spec.Image, InitContainerImage: c.Spec.InitContainer.Image}
			n.Voters, n.Readers, n.ResolvedImage, n.ResolvedInitImage = voters, readers, c.Spec.Image, c.Spec.InitContainer.Image
			require.NoError(t, w.AssessTransition(ctx, logger, c, n, v, "fixture"))
			var err error
			n.ReaderHash, err = w.RollingTarget(ctx, logger, c, readers, readerSpec, "reader")
			require.NoError(t, err)
			n.PublishReaders = func(ctx context.Context, l logr.Logger, current *api.OpenBaoCluster) (recon.Result, error) {
				r := readerSpec
				r.RollingTarget = n.ReaderHash
				return recon.Result{}, w.EnsureStatefulSet(ctx, l, current, "reader", r)
			}
			n.Publish = func(ctx context.Context, l logr.Logger, current *api.OpenBaoCluster) (recon.Result, error) {
				v.RollingTarget, v.BeforePublish = n.TargetHash, n.BeforeVoters
				if err := w.EnsureStatefulSet(ctx, l, current, "fixture", v); err != nil {
					return recon.Result{}, err
				}
				return recon.Result{}, lost
			}
		}
		_, err := m.WithCandidate(n).Reconcile(ctx, logger, c)
		read()
		return err
	}
	require.NoError(t, reconcile(true))
	require.NotNil(t, portworkload.Transition(c))
	accepted := c.Status.Upgrade.DeepCopy()
	require.NoError(t, reconcile(true))
	require.Equal(t, c.Spec.Image, portworkload.OpenBaoContainerImage(&readers.Spec.Template.Spec))
	originalReader := readers.Spec.Template.DeepCopy()
	c.Spec.Resources = &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}}
	require.NoError(t, live.Update(ctx, c))
	require.NoError(t, reconcile(true))
	require.Equal(t, accepted.ExecutionID, c.Status.Upgrade.ExecutionID)
	require.NotEqual(t, accepted.Inputs.VoterTarget, c.Status.Upgrade.Inputs.VoterTarget)
	require.Equal(t, accepted.StartedAt, c.Status.Upgrade.StartedAt)
	require.NoError(t, reconcile(true))
	require.Equal(t, accepted.FromVersion, voters.Annotations[constants.AnnotationVoterTemplateVersion])
	settle := func(sts *appsv1.StatefulSet) {
		t.Helper()
		sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, CurrentRevision: "next", UpdateRevision: "next", Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, CurrentReplicas: 1}
		if sts == voters {
			sts.Status.CurrentRevision, sts.Status.CurrentReplicas = oldRaftRevision, 0
		}
		require.NoError(t, live.Status().Update(ctx, sts))
		pod := &corev1.Pod{ObjectMeta: *sts.Spec.Template.ObjectMeta.DeepCopy(), Spec: *sts.Spec.Template.Spec.DeepCopy()}
		pod.Name, pod.Namespace = sts.Name+"-0", sts.Namespace
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
		pod.Labels[appsv1.StatefulSetRevisionLabel] = "next"
		require.NoError(t, live.Create(ctx, pod))
		pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
		require.NoError(t, live.Status().Update(ctx, pod))
	}
	settle(readers)
	require.ErrorIs(t, reconcile(true), lost)
	require.Equal(t, originalReader, &readers.Spec.Template)
	require.Equal(t, "100m", voters.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().String())
	acceptedVoters := voters.Spec.Template.DeepCopy()
	c.Spec.Version, c.Spec.Image, c.Spec.Resources = "2.7.3", "openbao/openbao:2.7.3", nil
	require.NoError(t, live.Update(ctx, c))
	voters.Status.ObservedGeneration, voters.Status.UpdateRevision, voters.Status.UpdatedReplicas = voters.Generation, "next", 0
	require.NoError(t, live.Status().Update(ctx, voters))
	require.NoError(t, reconcile(false))
	require.NotEmpty(t, voters.Annotations[constants.AnnotationVoterReplacement])
	require.NoError(t, reconcile(false))
	old := &corev1.Pod{}
	key := client.ObjectKey{Namespace: c.Namespace, Name: c.Name + "-0"}
	if err := live.Get(ctx, key, old); err == nil {
		require.NotNil(t, old.DeletionTimestamp)
		require.NoError(t, live.Delete(ctx, old, client.GracePeriodSeconds(0)))
	} else {
		require.NoError(t, client.IgnoreNotFound(err))
	}
	settle(voters)
	require.NoError(t, reconcile(false))
	require.NoError(t, reconcile(false))
	require.Equal(t, accepted.TargetVersion, c.Status.CurrentVersion)
	require.Equal(t, acceptedVoters, &voters.Spec.Template)
	require.Equal(t, originalReader, &readers.Spec.Template)
}
