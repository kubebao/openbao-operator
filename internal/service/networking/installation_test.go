package networking

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

const (
	foreignOwnerUID    = "foreign-owner"
	lostCreateResponse = "lost response"
	foreignCreateRace  = "foreign race"
)

func TestRepairNeedsEstablishedServingVoters(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*api.OpenBaoCluster, *appsv1.StatefulSet)
	}{
		{"uninitialized", func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) { c.Status.Initialized = false }},
		{"paused", func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) { c.Spec.Paused = true }},
		{"break glass", func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.BreakGlass = &api.BreakGlassStatus{Active: true}
		}},
		{"restore hold", func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Annotations = map[string]string{constants.AnnotationRestoreHold: "true"}
		}},
		{"restore operation", func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationRestore}
		}},
		{"missing recorded voter pool", func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: "retained"})
		}},
		{"completed handoff awaiting verification", func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle}
		}},
		{"previous operator has not switched to rolling updates", func(c *api.OpenBaoCluster, _ *appsv1.StatefulSet) {
			c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
		}},
		{"foreign controller", func(_ *api.OpenBaoCluster, v *appsv1.StatefulSet) { v.OwnerReferences[0].UID = foreignOwnerUID }},
		{"missing annotation", func(_ *api.OpenBaoCluster, v *appsv1.StatefulSet) { v.Annotations = nil }},
		{"wrong governing Service", func(_ *api.OpenBaoCluster, v *appsv1.StatefulSet) { v.Spec.ServiceName = "other" }},
		{"reader", func(_ *api.OpenBaoCluster, v *appsv1.StatefulSet) {
			v.Spec.Template.Labels[constants.LabelOpenBaoWorkloadPool] = constants.LabelValueOpenBaoWorkloadPoolReadReplica
		}},
		{"wrong revision", func(_ *api.OpenBaoCluster, v *appsv1.StatefulSet) {
			v.Spec.Template.Labels[constants.LabelOpenBaoRevision] = "candidate"
		}},
		{"no published voters", func(_ *api.OpenBaoCluster, v *appsv1.StatefulSet) { v.Spec.Replicas = ptr.To(int32(0)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			m, cluster, voters := networkFixture(t)
			establishNetwork(t, m, cluster)
			deletePolicies(t, m, cluster)
			require.NoError(t, m.client.Delete(ctx, headlessService(cluster)))
			tc.change(cluster, voters)
			status := cluster.Status.DeepCopy()
			require.NoError(t, m.client.Update(ctx, cluster))
			cluster.Status = *status
			require.NoError(t, m.client.Status().Update(ctx, cluster))
			require.NoError(t, m.client.Update(ctx, voters))
			require.NoError(t, m.RepairInstallation(ctx, logr.Discard(), cluster))
			requirePolicyAbsent(t, m, cluster, networkPolicyName(cluster))
			requirePolicyAbsent(t, m, cluster, jobNetworkPolicyName(cluster))
			err := m.reader.Get(ctx, client.ObjectKeyFromObject(headlessService(cluster)), &corev1.Service{})
			require.True(t, apierrors.IsNotFound(err))
		})
	}
}

func TestRepairUsesRecordedPoolDuringUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name, serving, observed string
		want                    bool
	}{
		{"original voters", "", "", true},
		{"candidate does not replace the original", "", "candidate", false},
		{"retained voters after handoff", "retained", "retained", true},
		{"original no longer serves", "retained", "", false},
		{"candidate does not prove installation", "retained", "candidate", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			m, cluster, voters := networkFixture(t)
			establishNetwork(t, m, cluster)
			deletePolicies(t, m, cluster)
			require.NoError(t, m.client.Delete(ctx, headlessService(cluster)))
			if tc.observed != "" {
				require.NoError(t, m.client.Delete(ctx, voters))
				voters.Name = resourceidentity.VoterStatefulSetName(cluster, tc.observed)
				voters.ResourceVersion = ""
				voters.Spec.Template.Labels[constants.LabelOpenBaoRevision] = tc.observed
				require.NoError(t, m.client.Create(ctx, voters))
			}
			cluster.Spec.Version, cluster.Spec.Image, cluster.Spec.Replicas = "2.7.4", "openbao/openbao:2.7.4", 5
			require.NoError(t, m.client.Update(ctx, cluster))
			cluster.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: tc.serving})
			cluster.Status.Upgrade = &api.UpgradeProgress{
				ExecutionID: "rolling", FromVersion: cluster.Status.CurrentVersion, TargetVersion: "2.7.3",
				Inputs: &api.RollingUpgradeInputs{Replicas: 3},
			}
			require.NoError(t, m.client.Status().Update(ctx, cluster))
			require.NoError(t, m.RepairInstallation(ctx, logr.Discard(), cluster))
			service := &corev1.Service{}
			err := m.reader.Get(ctx, client.ObjectKeyFromObject(headlessService(cluster)), service)
			if tc.want {
				require.NoError(t, err)
				require.True(t, metav1.IsControlledBy(service, cluster))
				require.Equal(t, resourceidentity.ServicePodSelector(cluster), service.Spec.Selector)
			} else {
				require.True(t, apierrors.IsNotFound(err))
			}
			for _, name := range []string{networkPolicyName(cluster), jobNetworkPolicyName(cluster)} {
				if tc.want {
					observedPolicy(t, m, cluster, name)
				} else {
					requirePolicyAbsent(t, m, cluster, name)
				}
			}
		})
	}
}

func TestRepairDoesNotOpenRestoreDestination(t *testing.T) {
	m, cluster, _ := networkFixture(t)
	establishNetwork(t, m, cluster)
	deletePolicies(t, m, cluster)
	require.NoError(t, m.client.Delete(t.Context(), headlessService(cluster)))
	cluster.Annotations = map[string]string{constants.AnnotationRestoreOrigin: "destination"}
	require.NoError(t, m.client.Update(t.Context(), cluster))
	require.NoError(t, m.RepairInstallation(t.Context(), logr.Discard(), cluster))
	require.NoError(t, m.reader.Get(t.Context(), client.ObjectKeyFromObject(headlessService(cluster)), &corev1.Service{}))
	requirePolicyAbsent(t, m, cluster, networkPolicyName(cluster))
	requirePolicyAbsent(t, m, cluster, jobNetworkPolicyName(cluster))
}

func TestRepairRechecksAfterEachWrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*api.OpenBaoCluster)
	}{
		{"proof withdrawn", func(c *api.OpenBaoCluster) { c.Status.SetInstalledNetworkGrants(nil) }},
		{"break glass", func(c *api.OpenBaoCluster) { c.Status.BreakGlass = &api.BreakGlassStatus{Active: true} }},
		{"serving pool changed", func(c *api.OpenBaoCluster) {
			c.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: "other"})
		}},
		{"controller revision changed", func(c *api.OpenBaoCluster) {
			c.Status.SetServingVoters(&api.VoterPoolIdentity{ControllerRevision: "other"})
		}},
		{"unfinished handoff", func(c *api.OpenBaoCluster) { c.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseCleanup} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, cluster, _ := networkFixture(t)
			establishNetwork(t, m, cluster)
			deletePolicies(t, m, cluster)
			m.client = interceptor.NewClient(m.client.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					require.Equal(t, networkPolicyName(cluster), obj.GetName())
					require.NoError(t, c.Create(ctx, obj, opts...))
					live := cluster.DeepCopy()
					tc.change(live)
					return c.Status().Update(ctx, live)
				},
			})
			require.NoError(t, m.RepairInstallation(t.Context(), logr.Discard(), cluster))
			observedPolicy(t, m, cluster, networkPolicyName(cluster))
			requirePolicyAbsent(t, m, cluster, jobNetworkPolicyName(cluster))
		})
	}
}

func TestRepairContinuesAcrossIndependentFailures(t *testing.T) {
	ctx := t.Context()
	m, cluster, _ := networkFixture(t)
	establishNetwork(t, m, cluster)
	deletePolicies(t, m, cluster)
	require.NoError(t, m.client.Delete(ctx, headlessService(cluster)))
	discoveryErr, policyErr := errors.New("discovery unavailable"), errors.New("workload policy unavailable")
	m.client = interceptor.NewClient(m.client.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			switch obj.GetName() {
			case resourceidentity.HeadlessServiceName(cluster):
				return discoveryErr
			case networkPolicyName(cluster):
				return policyErr
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	err := m.RepairInstallation(ctx, logr.Discard(), cluster)
	require.ErrorIs(t, err, discoveryErr)
	require.ErrorIs(t, err, policyErr)
	requirePolicyAbsent(t, m, cluster, networkPolicyName(cluster))
	observedPolicy(t, m, cluster, jobNetworkPolicyName(cluster))
}

func TestPolicyCreateOutcomesAndQuietReplay(t *testing.T) {
	for _, outcome := range []string{lostCreateResponse, "matching race", foreignCreateRace, "changed policy"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := t.Context()
			m, cluster, _ := networkFixture(t)
			establishNetwork(t, m, cluster)
			before := observedPolicy(t, m, cluster, jobNetworkPolicyName(cluster))
			workload := observedPolicy(t, m, cluster, networkPolicyName(cluster))
			require.NoError(t, m.client.Delete(ctx, workload))
			cluster.Spec.Network.APIServerEgress = &api.APIServerEgressConfig{Mode: "Cilium", Port: 7443}
			cluster.Generation++
			require.NoError(t, m.client.Update(ctx, cluster))
			writes := 0
			m.client = interceptor.NewClient(m.client.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					writes++
					require.Equal(t, workload.Name, obj.GetName())
					created := obj.(*netv1.NetworkPolicy).DeepCopy()
					switch outcome {
					case foreignCreateRace:
						created.OwnerReferences[0].UID = foreignOwnerUID
					case "changed policy":
						created.Spec.Egress = nil
					}
					require.NoError(t, c.Create(ctx, created, opts...))
					if outcome == lostCreateResponse {
						return io.ErrUnexpectedEOF
					}
					return c.Create(ctx, obj, opts...)
				},
				Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
					t.Fatal("repair must not apply over an existing object")
					return nil
				},
			})
			err := m.RepairInstallation(ctx, logr.Discard(), cluster)
			switch outcome {
			case foreignCreateRace, "changed policy":
				require.Error(t, err)
			default:
				require.NoError(t, err)
				require.NoError(t, m.RepairInstallation(ctx, logr.Discard(), cluster))
				require.Equal(t, workload.Spec, observedPolicy(t, m, cluster, workload.Name).Spec)
			}
			require.Equal(t, 1, writes)
			require.Equal(t, before, observedPolicy(t, m, cluster, before.Name))
		})
	}
}

func TestAdoptThenWithdrawNetworkPermission(t *testing.T) {
	m, cluster, _ := networkFixture(t)
	ctx := t.Context()
	establishNetwork(t, m, cluster)
	grants := cluster.Status.InstalledNetworkGrants()
	cluster.Status.SetInstalledNetworkGrants(nil)
	require.NoError(t, m.client.Status().Update(ctx, cluster))
	// Adoption can observe the prior release's exact pair without writing
	// either policy. Later eligible publication can withdraw a grant.
	writes := 0
	m.client = interceptor.NewClient(m.client.(client.WithWatch), interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			writes++
			return c.Apply(ctx, obj, opts...)
		},
	})
	require.NoError(t, m.ensureNetworkPolicies(ctx, logr.Discard(), cluster))
	require.Equal(t, grants, cluster.Status.InstalledNetworkGrants())
	require.Zero(t, writes)
	old := ingressPeer("edge")
	cluster.Spec.Network.TrustedIngressPeers = nil
	cluster.Generation++
	establishNetwork(t, m, cluster)
	require.NotEqual(t, grants, cluster.Status.InstalledNetworkGrants())
	authorized := observedPolicy(t, m, cluster, networkPolicyName(cluster))
	require.NoError(t, m.client.Delete(ctx, authorized))
	cluster.Spec.Network.TrustedIngressPeers = []netv1.NetworkPolicyPeer{old}
	cluster.Generation++
	require.NoError(t, m.client.Update(ctx, cluster))
	require.NoError(t, m.RepairInstallation(ctx, logr.Discard(), cluster))
	require.Equal(t, authorized.Spec, observedPolicy(t, m, cluster, authorized.Name).Spec)
}

func TestRepairHoldsAfterServingSetReplacement(t *testing.T) {
	m, cluster, voters := networkFixture(t)
	establishNetwork(t, m, cluster)
	deletePolicies(t, m, cluster)
	m.reader = interceptor.NewClient(m.client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			err := c.Get(ctx, key, obj, opts...)
			if observed, ok := obj.(*appsv1.StatefulSet); ok && err == nil && key.Name == voters.Name && voters.UID != "another-pool" {
				// Replace the serving set immediately after the manager observes it.
				require.Equal(t, voters.UID, observed.UID)
				require.NoError(t, c.Delete(ctx, voters))
				voters.UID, voters.ResourceVersion = "another-pool", ""
				require.NoError(t, c.Create(ctx, voters))
			}
			return err
		},
	})
	require.NoError(t, m.RepairInstallation(t.Context(), logr.Discard(), cluster))
	m.reader = m.client
	require.Equal(t, "another-pool", string(voters.UID))
	requirePolicyAbsent(t, m, cluster, networkPolicyName(cluster))
	requirePolicyAbsent(t, m, cluster, jobNetworkPolicyName(cluster))
}

func TestRepairPreservesForeignOrTerminatingPolicy(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		m, cluster, _ := networkFixture(t)
		ctx := t.Context()
		establishNetwork(t, m, cluster)
		main := observedPolicy(t, m, cluster, networkPolicyName(cluster))
		require.NoError(t, m.client.Delete(ctx, observedPolicy(t, m, cluster, jobNetworkPolicyName(cluster))))
		if foreign {
			main.OwnerReferences[0].UID = "another"
			require.NoError(t, m.client.Update(ctx, main))
		} else {
			main.Finalizers = []string{"example.com/block-delete"}
			require.NoError(t, m.client.Update(ctx, main))
			require.NoError(t, m.client.Delete(ctx, main))
		}
		key := client.ObjectKeyFromObject(main)
		before := &netv1.NetworkPolicy{}
		require.NoError(t, m.client.Get(ctx, key, before))
		require.ErrorContains(t, m.RepairInstallation(ctx, logr.Discard(), cluster), main.Name)
		after := &netv1.NetworkPolicy{}
		require.NoError(t, m.client.Get(ctx, key, after))
		require.Equal(t, before, after)
		observedPolicy(t, m, cluster, jobNetworkPolicyName(cluster))
	}
}

func TestRepairBeforePolicyAdoption(t *testing.T) {
	m, cluster, _ := networkFixture(t)
	ctx := t.Context()
	require.NoError(t, m.RepairInstallation(ctx, logr.Discard(), cluster))
	service := headlessService(cluster)
	require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(service), service))
	require.Equal(t, corev1.ClusterIPNone, service.Spec.ClusterIP)
	require.Empty(t, cluster.Status.InstalledNetworkGrants())
	requirePolicyAbsent(t, m, cluster, networkPolicyName(cluster))
	requirePolicyAbsent(t, m, cluster, jobNetworkPolicyName(cluster))

	// A missing checkpoint does not hide a policy collision.
	require.NoError(t, m.client.Create(ctx, newPolicy(cluster, networkPolicyName(cluster), nil, "NotIn")))
	require.ErrorContains(t, m.RepairInstallation(ctx, logr.Discard(), cluster), "lacks managed ownership")
	requirePolicyAbsent(t, m, cluster, jobNetworkPolicyName(cluster))
}

func TestDiscoveryCreateNeedsOwnedReadback(t *testing.T) {
	for _, outcome := range []string{lostCreateResponse, foreignCreateRace, "changed selector"} {
		t.Run(outcome, func(t *testing.T) {
			m, cluster, _ := networkFixture(t)
			m.client = interceptor.NewClient(m.client.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					service := obj.(*corev1.Service).DeepCopy()
					switch outcome {
					case foreignCreateRace:
						service.OwnerReferences[0].UID = foreignOwnerUID
					case "changed selector":
						service.Spec.Selector = nil
					}
					require.NoError(t, c.Create(ctx, service, opts...))
					if outcome == lostCreateResponse {
						return io.ErrUnexpectedEOF
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			err := m.RepairInstallation(t.Context(), logr.Discard(), cluster)
			if outcome == lostCreateResponse {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, resourceidentity.HeadlessServiceName(cluster))
			}
		})
	}
}

func TestRepairPolicyReadErrorDoesNotHideMissingSibling(t *testing.T) {
	m, cluster, _ := networkFixture(t)
	establishNetwork(t, m, cluster)
	deletePolicies(t, m, cluster)
	m.reader = interceptor.NewClient(m.client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == networkPolicyName(cluster) {
				return io.ErrUnexpectedEOF
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	require.ErrorIs(t, m.RepairInstallation(t.Context(), logr.Discard(), cluster), io.ErrUnexpectedEOF)
	m.reader = m.client
	requirePolicyAbsent(t, m, cluster, networkPolicyName(cluster))
	observedPolicy(t, m, cluster, jobNetworkPolicyName(cluster))
}
