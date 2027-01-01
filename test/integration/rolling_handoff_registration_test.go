//go:build integration

package integration

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	app "github.com/kubebao/openbao-operator/internal/app/openbaocluster"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

// Start at the boundary between the compatible operator and the new one.
// Only the legacy record identifies the serving revision.
func TestSwitchedVoterRegistration(t *testing.T) {
	ns := newTestNamespace(t)
	waitForOpenBaoClusterAdmissionPolicies(t, ns)
	c := newMinimalClusterObj(ns, "switched")
	c.Spec.Replicas = 3
	c.Spec.Service = &api.ServiceConfig{}
	c.Spec.Version = scaleDownInitialVersion
	c.Spec.Image = "openbao/openbao:" + c.Spec.Version
	c.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyRollingUpdate}
	require.NoError(t, k8sClient.Create(ctx, c))
	createTLSSecret(t, ns, c.Name)
	operator := newControllerClient(t)
	spec := newTestStatefulSetSpec(c)
	// The 0.7.1 controller derived this suffix for three voters running
	// openbao/openbao:2.7.2. The new controller reads it from the handoff.
	const revision = "fd03d47320de9875"
	spec.Name, spec.Revision = c.Name+"-"+revision, revision
	require.NoError(t, reconcileClusterResources(ctx, discardLogger(), operator, k8sScheme, c, spec))
	read := func(name string, obj client.Object) {
		t.Helper()
		require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, obj))
	}
	var set appsv1.StatefulSet
	read(spec.Name, &set)
	// The initial render stages one voter. The previous installation
	// already ran the full pool when it handed control to RollingUpdate.
	staged := set.DeepCopy()
	set.Spec.Replicas = &c.Spec.Replicas
	set.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}
	require.NoError(t, operator.Patch(ctx, &set, client.MergeFrom(staged)))
	require.Equal(t, int32(3), *set.Spec.Replicas)
	set.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: set.Generation, CurrentRevision: "stable", UpdateRevision: "stable",
		Replicas: 3, CurrentReplicas: 3, UpdatedReplicas: 3, ReadyReplicas: 3,
	}
	require.NoError(t, k8sClient.Status().Update(ctx, &set))
	createPoolClaimRange(t, c, set.Name, 0, c.Spec.Replicas)
	createVoterPodsFrom(t, &set, &set, 0, c.Spec.Version)
	updateClusterStatus(t, c, func(s *api.OpenBaoClusterStatus) {
		s.Initialized, s.CurrentVersion = true, c.Spec.Version
		s.ReadyReplicas, s.ObservedGeneration = c.Spec.Replicas, c.Generation
		s.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
		s.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueRevision: spec.Revision}
		s.Conditions = []metav1.Condition{{
			Type: string(api.ConditionAvailable), Status: metav1.ConditionTrue, ObservedGeneration: c.Generation,
			LastTransitionTime: metav1.Now(), Reason: "Available",
		}}
	})
	// Registration may change the cluster status. It has no reason to
	// change the workload, its data claims or client routing.
	protected := []client.Object{&set}
	for ordinal := range c.Spec.Replicas {
		name := fmt.Sprintf("%s-%d", set.Name, ordinal)
		pod, claim := &corev1.Pod{}, &corev1.PersistentVolumeClaim{}
		read(name, pod)
		read("data-"+name, claim)
		protected = append(protected, pod, claim)
	}
	var service corev1.Service
	read(c.Name+"-public", &service)
	wrong := service.DeepCopy()
	wrong.Spec.Selector[constants.LabelOpenBaoRevision] = "different-pool"
	require.NoError(t, operator.Patch(ctx, wrong, client.MergeFrom(&service)))

	// Each attempt starts with a fresh API read and application instance.
	register := func() (bool, error) {
		t.Helper()
		current := &api.OpenBaoCluster{}
		read(c.Name, current)
		apps := app.NewApplications(app.ApplicationsConfig{Client: operator, APIReader: operator})
		changed, err := apps.RegisterVersion(ctx, current)
		read(c.Name, c)
		require.Nil(t, c.Status.OperationLock)
		require.Nil(t, c.Status.Upgrade)
		require.Nil(t, c.Status.RollingPreparation())
		return changed, err
	}
	changed, err := register()
	require.ErrorContains(t, err, service.Name)
	require.False(t, changed)
	require.Nil(t, c.Status.ServingVoters())

	// Repair the old Service, then accept the same revision exactly once.
	fixed := wrong.DeepCopy()
	fixed.Spec.Selector = service.Spec.Selector
	require.NoError(t, operator.Patch(ctx, fixed, client.MergeFrom(wrong)))
	require.Equal(t, service.UID, fixed.UID)
	require.Equal(t, service.Spec.Selector, fixed.Spec.Selector)
	protected = append(protected, fixed)
	changed, err = register()
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, &api.VoterPoolIdentity{Revision: spec.Revision}, c.Status.ServingVoters())
	accepted := c.ResourceVersion
	changed, err = register()
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, accepted, c.ResourceVersion)
	for _, original := range protected {
		live := original.DeepCopyObject().(client.Object)
		read(original.GetName(), live)
		require.Equal(t, original.GetUID(), live.GetUID(), original.GetName())
		require.Nil(t, live.GetDeletionTimestamp(), original.GetName())
		require.Equal(t, original.GetGeneration(), live.GetGeneration(), original.GetName())
	}
	read(service.Name, fixed)
	require.Equal(t, service.Spec.Selector, fixed.Spec.Selector)
	var sets appsv1.StatefulSetList
	require.NoError(t, k8sClient.List(ctx, &sets, client.InNamespace(ns)))
	require.Len(t, sets.Items, 1, "adoption created another StatefulSet")
}
