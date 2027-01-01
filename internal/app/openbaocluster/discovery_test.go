package openbaocluster

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
)

const rejectedPeerVersion = "2.6.3"

func TestRejectedUpgradeRepairsOnlyEstablishedPeerDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*heldObjects)
		want   bool
	}{
		{"existing installation", func(*heldObjects) {}, true},
		{"not initialized", func(o *heldObjects) { o.cluster.Status.Initialized = false }, false},
		{"different installation", func(o *heldObjects) { o.voters.OwnerReferences[0].UID = heldOtherOwnerUID }, false},
		{"no governing service", func(o *heldObjects) { o.voters.Spec.ServiceName = "different" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHeldFixture(t, func(o *heldObjects) {
				tc.change(o)
				o.cluster.Spec.Version = rejectedPeerVersion
			})
			original := f.set(heldVoters)
			require.ErrorIs(t, f.reconcile(), operatorerrors.ErrPermanentConfig)
			require.Equal(t, original.Spec, f.set(heldVoters).Spec)
			services := &corev1.ServiceList{}
			require.NoError(t, f.c.List(t.Context(), services))
			if !tc.want {
				require.Empty(t, services.Items)
				return
			}
			require.Len(t, services.Items, 1)
			peer := &services.Items[0]
			require.True(t, resourceownership.HasOwnerProof(peer, f.cluster()))
			require.Equal(t, resourceidentity.HeadlessServiceName(f.cluster()), peer.Name)
			require.Equal(t, corev1.ClusterIPNone, peer.Spec.ClusterIP)
			require.True(t, peer.Spec.PublishNotReadyAddresses)
			require.Subset(t, original.Spec.Template.Labels, peer.Spec.Selector)
			require.ErrorIs(t, f.reconcile(), operatorerrors.ErrPermanentConfig)
			current := &corev1.Service{}
			f.get(peer.Name, current)
			require.Equal(t, peer.ResourceVersion, current.ResourceVersion)
		})
	}
}

func TestRejectedUpgradePreservesUnrelatedPeerService(t *testing.T) {
	f := newHeldFixture(t, func(o *heldObjects) { o.cluster.Spec.Version = rejectedPeerVersion })
	cluster := f.cluster()
	name := resourceidentity.HeadlessServiceName(cluster)
	foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace}}
	require.NoError(t, f.c.Create(t.Context(), foreign))
	require.ErrorIs(t, f.reconcile(), operatorerrors.ErrPermanentConfig)
	current := &corev1.Service{}
	require.NoError(t, f.c.Get(t.Context(), client.ObjectKeyFromObject(foreign), current))
	require.Equal(t, foreign, current)
}
