//go:build integration

package rolling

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
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	workloadsvc "github.com/kubebao/openbao-operator/internal/service/workload"
)

func TestRetryRejectsVoterRecoveryBeforeDelete(t *testing.T) {
	ctx, logger := t.Context(), logr.Discard()
	live := newRollingTestAPI(t)
	_, _, _, observer := rollingRaftFixture(t, 2)
	workload := workloadsvc.NewManager(live, live.Scheme(), "").WithRaftMembershipReader(observer)
	m := newManagerWithClientFactory(live, live.Scheme(), nil, rollingTestClientFactory(), nil).
		WithVoterRolloutGuard(workload).WithAdminOpsStatusMutator(testAdminOpsMutator(live))
	cluster, sts, _ := startPublishedRollingUpgrade(t, m, workload)
	key := client.ObjectKeyFromObject(sts)
	*sts.Spec.UpdateStrategy.RollingUpdate.Partition = 1
	require.NoError(t, live.Update(ctx, sts))
	lower := &corev1.Pod{}
	require.NoError(t, live.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: "bao-1"}, lower))
	lower.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, live.Status().Update(ctx, lower))

	observed := cluster.Status.Upgrade.DeepCopy()
	cluster.Status.Upgrade.Failure = &api.ControllerErrorStatus{Reason: upgrade.ReasonPodNotReady}
	require.NoError(t, m.patchUpgradeStatus(ctx, cluster, observed))
	cluster.Spec.Probes.Startup.FailureThreshold = 61
	cluster.Spec.Upgrade.Requests = &api.UpgradeRequestConfig{Retry: "correct-probe"}
	require.NoError(t, live.Update(ctx, cluster))
	require.NoError(t, publishAcceptedVoters(t, workload, cluster))
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	sts.Status.ObservedGeneration, sts.Status.UpdateRevision, sts.Status.UpdatedReplicas = sts.Generation, "corrected", 0
	require.NoError(t, live.Status().Update(ctx, sts))

	// Recover the selected voter after the last read. A UID alone would
	// still match and the API server would accept the stale deletion.
	attempted := false
	m.client = interceptor.NewClient(live, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			require.Equal(t, lower.UID, obj.GetUID())
			attempted = true
			lower.Status.Conditions[0].Status = corev1.ConditionTrue
			require.NoError(t, c.Status().Update(ctx, lower))
			return c.Delete(ctx, obj, opts...)
		},
	})
	check := func() error { return m.resetRolloutPodsForRetry(ctx, logger, cluster) }
	require.ErrorContains(t, check(), "awaiting a fresh Autopilot observation")
	require.ErrorContains(t, check(), "has not refreshed")
	require.False(t, attempted)
	peer := observer.state.Servers["bao-2"]
	peer.LastContact = refreshedRaftContact
	observer.state.Servers["bao-2"] = peer
	err := check()
	require.ErrorIs(t, err, operatorerrors.ErrTransientKubernetesAPI)
	require.True(t, apierrors.IsConflict(err), "expected a delete precondition conflict, got %v", err)
	require.True(t, attempted)
	current := &corev1.Pod{}
	require.NoError(t, live.Get(ctx, client.ObjectKeyFromObject(lower), current))
	require.Equal(t, lower.UID, current.UID)
	require.Nil(t, current.DeletionTimestamp)
	require.NoError(t, live.Get(ctx, key, sts))
	require.Equal(t, voterRetryHoldValue, sts.Annotations[constants.AnnotationVoterRetryHold])
}

func TestRetryTemplateRepairRestoresRollingStrategyThroughRealAPI(t *testing.T) {
	environment := &envtest.Environment{}
	config, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	fixture, cluster, sts, observer := rollingRaftFixture(t, 0)
	live, err := client.NewWithWatch(config, client.Options{Scheme: fixture.scheme})
	require.NoError(t, err)
	cluster.Namespace = "retry-template-real-api"
	require.NoError(t, live.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cluster.Namespace}}))
	require.NoError(t, live.Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: cluster.Namespace}}))
	statuses := sts.Status
	sts.Namespace, sts.UID, sts.ResourceVersion = cluster.Namespace, "", ""
	sts.Spec.ServiceName = sts.Name
	sts.Spec.Template.Labels = map[string]string{"app": sts.Name}
	sts.Spec.Selector = &metav1.LabelSelector{MatchLabels: sts.Spec.Template.Labels}
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	sts.Annotations[constants.AnnotationVoterRetryHold] = voterRetryHoldValue
	sts.Annotations[constants.AnnotationResolvedMainImage] = cluster.Spec.Image
	sts.Status = appsv1.StatefulSetStatus{}
	require.NoError(t, live.Create(t.Context(), sts))
	statuses.CurrentRevision, statuses.ObservedGeneration, statuses.Replicas = oldRaftRevision, sts.Generation, 3
	sts.Status = statuses
	require.NoError(t, live.Status().Update(t.Context(), sts))
	identities := map[string]string{}
	for _, name := range []string{"bao-0", "bao-1", "bao-2"} {
		pod := &corev1.Pod{}
		require.NoError(t, fixture.client.Get(t.Context(), client.ObjectKey{Namespace: testNamespace, Name: name}, pod))
		status := pod.Status
		pod.Namespace, pod.UID, pod.ResourceVersion = cluster.Namespace, "", ""
		pod.Labels["app"] = sts.Name
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
		pod.Status = corev1.PodStatus{}
		require.NoError(t, live.Create(t.Context(), pod))
		identities[name] = string(pod.UID)
		pod.Status = status
		require.NoError(t, live.Status().Update(t.Context(), pod))
	}
	manager := &Manager{client: live, reader: live, scheme: fixture.scheme,
		voterRolloutGuard: workloadsvc.NewManager(live, fixture.scheme, "").WithRaftMembershipReader(observer)}
	require.Error(t, manager.resetRolloutPodsForRetry(t.Context(), logr.Discard(), cluster))
	require.NoError(t, live.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.Equal(t, appsv1.OnDeleteStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	for _, name := range []string{"bao-1", "bao-2"} {
		peer := observer.state.Servers[name]
		peer.LastContact = refreshedRaftContact
		observer.state.Servers[name] = peer
	}
	require.NoError(t, manager.resetRolloutPodsForRetry(t.Context(), logr.Discard(), cluster))
	require.NoError(t, live.Get(t.Context(), client.ObjectKeyFromObject(sts), sts))
	require.Equal(t, appsv1.RollingUpdateStatefulSetStrategyType, sts.Spec.UpdateStrategy.Type)
	require.EqualValues(t, 0, *sts.Spec.UpdateStrategy.RollingUpdate.Partition)
	require.Empty(t, sts.Annotations[constants.AnnotationVoterRetryHold])
	for name, uid := range identities {
		pod := &corev1.Pod{}
		require.NoError(t, live.Get(t.Context(), client.ObjectKey{Namespace: cluster.Namespace, Name: name}, pod))
		require.Equal(t, uid, string(pod.UID))
	}
}
