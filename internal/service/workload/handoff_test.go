package workload

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

type switchFixture struct {
	cluster *api.OpenBaoCluster
	set     *appsv1.StatefulSet
	pod     *corev1.Pod
	service *corev1.Service
}

func switchedVoters() switchFixture {
	c := servingCluster()
	c.Generation = 4
	c.Spec.Replicas = 1
	c.Spec.Service = &api.ServiceConfig{}
	c.Spec.Version = servingTestVersion
	c.Spec.Image = "openbao:" + c.Spec.Version
	c.Spec.Upgrade = &api.UpgradeConfig{Strategy: api.UpdateStrategyRollingUpdate}
	c.Status = api.OpenBaoClusterStatus{
		Initialized: true, CurrentVersion: c.Spec.Version, ReadyReplicas: 1, ObservedGeneration: c.Generation,
		AcceptedUpgradeStrategy: api.UpdateStrategyRollingUpdate,
		BlueGreen:               &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueRevision: "retained"},
		Conditions:              []metav1.Condition{{Type: string(api.ConditionAvailable), Status: metav1.ConditionTrue, ObservedGeneration: c.Generation}},
	}
	set, pod := servingSet(c, "retained")
	set.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
	set.Status.CurrentRevision = set.Status.UpdateRevision
	set.Status.CurrentReplicas = 1
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: resourceidentity.PublicServiceName(c), Namespace: c.Namespace, UID: "public",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(c, api.GroupVersion.WithKind("OpenBaoCluster"))},
		Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(c.UID)},
	}, Spec: corev1.ServiceSpec{Selector: resourceidentity.ServicePodSelector(c)}}
	return switchFixture{c, set, pod, svc}
}

// The old controller holds its new template above every voter after a switch.
func (x switchFixture) hold() {
	s := x.set
	s.Spec.UpdateStrategy = legacyPartition(1)
	s.Status.UpdatedReplicas = 0
	s.Status.UpdateRevision = "deferred"
}

func TestRollingHandoff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		setup   func(switchFixture)
		allowed bool
	}{
		{"settled", func(switchFixture) {}, true},
		{"held template", switchFixture.hold, false},
		{"spec alone", func(x switchFixture) { x.cluster.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen }, false},
		{"unobserved acceptance", func(x switchFixture) { x.cluster.Status.ObservedGeneration-- }, false},
		{"old availability", func(x switchFixture) { x.cluster.Status.Conditions[0].ObservedGeneration-- }, false},
		{"unrelated backup", func(x switchFixture) {
			x.cluster.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationBackup, Holder: "another"}
		}, false},
		{"restore", func(x switchFixture) {
			x.cluster.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationRestore, Holder: constants.BackupLockHolder}
		}, false},
		{"specific request", func(x switchFixture) {
			x.cluster.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationBackup, Holder: constants.BackupLockHolder, RequestUID: "other"}
		}, false},
		{"operation in progress", func(x switchFixture) { x.cluster.Status.OperationLock = &api.OperationLockStatus{} }, false},
		{"stale owner", func(x switchFixture) { x.set.OwnerReferences[0].UID = otherVoterOwner }, false},
		{"different strategy", func(x switchFixture) { x.set.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType }, false},
		{"new pod pending", func(x switchFixture) { x.set.Status.UpdatedReplicas = 0 }, false},
		{"matching template under a partition", func(x switchFixture) {
			x.set.Spec.UpdateStrategy = legacyPartition(1)
		}, false},
		{"unobserved publication", func(x switchFixture) { x.set.Generation++ }, false},
		{"old voter", func(x switchFixture) { x.pod.OwnerReferences[0].UID = "old-workload" }, false},
		{"unready", func(x switchFixture) { x.pod.Status.Conditions[0].Status = corev1.ConditionFalse }, false},
		{"other image", func(x switchFixture) { x.pod.Spec.Containers[0].Image = "openbao:unexpected" }, false},
		{"other revision", func(x switchFixture) { x.pod.Labels[appsv1.StatefulSetRevisionLabel] = "unexpected-template" }, false},
		{"wrong pool", func(x switchFixture) { x.pod.Labels[constants.LabelOpenBaoRevision] = "wrong-pool" }, false},
		{"stale service", func(x switchFixture) { x.service.Spec.Selector[constants.LabelOpenBaoRevision] = "retained" }, false},
		{"different service owner", func(x switchFixture) { x.service.OwnerReferences[0].UID = otherVoterOwner }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := switchedVoters()
			tc.setup(x)
			before := x.cluster.DeepCopy()
			got, err := CheckRollingHandoff(t.Context(), revisionInferenceTestClient(t, x.set, x.pod, x.service), x.cluster)
			require.Equal(t, before, x.cluster)
			if tc.allowed {
				require.NoError(t, err)
				require.Equal(t, x.set.UID, got.UID)
				return
			}
			require.Error(t, err)
			require.Nil(t, got)
		})
	}
}

func TestHeldVotersNeedRestartBeforeUpgrade(t *testing.T) {
	t.Parallel()
	x := switchedVoters()
	x.hold()
	_, err := CheckRollingHandoff(t.Context(), revisionInferenceTestClient(t, x.set, x.pod, x.service), x.cluster)
	require.ErrorContains(t, err, "spec.runtime.restartAt")
}

func TestRollingHandoffRequiresCompleteEvidence(t *testing.T) {
	t.Parallel()
	x := switchedVoters()
	other, extra := servingSet(x.cluster, "second")
	for name, objects := range map[string][]client.Object{
		"missing workload":       {x.pod, x.service},
		"missing voter":          {x.set, x.service},
		"missing public Service": {x.set, x.pod},
		"two workloads":          {x.set, x.pod, x.service, other},
		"orphan":                 {x.set, x.pod, x.service, extra},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := CheckRollingHandoff(t.Context(), revisionInferenceTestClient(t, objects...), x.cluster)
			require.Error(t, err)
		})
	}
}

func TestRollingHandoffRechecksWorkload(t *testing.T) {
	t.Parallel()
	x := switchedVoters()
	var reads int
	reader := fake.NewClientBuilder().WithObjects(x.set, x.pod, x.service).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, dst client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, dst, opts...); err != nil {
				return err
			}
			if sets, ok := dst.(*appsv1.StatefulSetList); ok {
				reads++
				if reads == 2 {
					sets.Items[0].ResourceVersion = "later"
				}
			}
			return nil
		},
	}).Build()
	_, err := CheckRollingHandoff(t.Context(), reader, x.cluster)
	require.ErrorContains(t, err, "changed while verifying")
	require.Equal(t, 2, reads)
}

func legacyPartition(n int32) appsv1.StatefulSetUpdateStrategy {
	return appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType, RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: &n}}
}
