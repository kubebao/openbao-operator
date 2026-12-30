package networking

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceapply"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
)

func TestRepairCommittedCutover(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wantSwitch bool
		change     func(*api.OpenBaoCluster, *corev1.Service)
	}{
		{"complete the recorded switch", true, nil},
		{"ACME route without a public Service", true, func(c *api.OpenBaoCluster, s *corev1.Service) {
			c.Spec.Service = nil
			c.Spec.TLS.Enabled = true
			c.Spec.TLS.Mode = api.TLSModeACME
			c.Spec.TLS.ACME = &api.ACMEConfig{}
			s.Name = c.Name + "-acme"
			s.Spec.PublishNotReadyAddresses = true
		}},
		{"unknown selector", false, func(_ *api.OpenBaoCluster, s *corev1.Service) { s.Spec.Selector["another"] = "tenant" }},
		{"replaced owner", false, func(_ *api.OpenBaoCluster, s *corev1.Service) { s.OwnerReferences[0].UID = "successor-cluster-uid" }},
		{"service withdrawn", false, func(c *api.OpenBaoCluster, _ *corev1.Service) { c.Spec.Service = nil }},
		{"replacement candidate", false, func(c *api.OpenBaoCluster, _ *corev1.Service) {
			c.Status.BlueGreen.Commitment.GreenUID = "replacement-voter-uid"
		}},
		{"missing serving decision", false, func(c *api.OpenBaoCluster, _ *corev1.Service) { c.Status.SetServingVoters(nil) }},
		{"different accepted strategy", false, func(c *api.OpenBaoCluster, _ *corev1.Service) {
			c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyRollingUpdate
		}},
		{"without upgrade lock", false, func(c *api.OpenBaoCluster, _ *corev1.Service) { c.Status.OperationLock = nil }},
		{"restore isolation", false, func(c *api.OpenBaoCluster, _ *corev1.Service) {
			c.Annotations = map[string]string{constants.AnnotationRestoreOrigin: "source"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			m, c, source := networkFixture(t)
			c.Status.AcceptedUpgradeStrategy = api.UpdateStrategyBlueGreen
			c.Status.BlueGreen = &api.BlueGreenStatus{
				OperationID: "switch", Phase: api.PhaseCleanup, BlueControllerRevision: "controller-1", GreenRevision: "green",
				Commitment: &api.BlueGreenCommitment{BlueUID: source.UID, GreenUID: "promoted"},
			}
			c.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: "green"})
			c.Status.OperationLock = &api.OperationLockStatus{Operation: api.ClusterOperationUpgrade, Holder: constants.UpgradeLockHolder}
			c.Spec.Service = &api.ServiceConfig{Annotations: map[string]string{"requested": "deferred"}}
			c.Spec.Image = "openbao/openbao:9.9.9"
			target := source.DeepCopy()
			target.UID, target.ResourceVersion, target.Name = "promoted", "", c.Name+"-green"
			target.Spec.Template.Labels[constants.LabelOpenBaoRevision] = "green"
			require.NoError(t, m.client.Create(ctx, target))
			svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: c.Name + "-public", Namespace: c.Namespace, UID: "public", Annotations: map[string]string{"current": "preserved"}}}
			svc.Spec.Type = corev1.ServiceTypeClusterIP
			svc.Spec.Selector = resourceidentity.ServicePodSelector(c)
			svc.Spec.Selector["controller-revision-hash"] = "controller-1"
			require.NoError(t, resourceapply.PrepareOwned(svc, c, testScheme))
			if tc.change != nil {
				tc.change(c, svc)
			}
			require.NoError(t, m.client.Create(ctx, svc))
			observed := c.Status.DeepCopy()
			require.NoError(t, m.client.Update(ctx, c))
			c.Status = *observed
			require.NoError(t, m.client.Status().Update(ctx, c))
			require.NoError(t, m.ensureHeadlessService(ctx, logr.Discard(), c))
			for range 2 {
				require.NoError(t, m.RepairInstallation(ctx, logr.Discard(), c))
				live := &corev1.Service{}
				require.NoError(t, m.reader.Get(ctx, client.ObjectKeyFromObject(svc), live))
				want := svc.DeepCopy()
				if tc.wantSwitch {
					delete(want.Spec.Selector, "controller-revision-hash")
					want.Spec.Selector[constants.LabelOpenBaoRevision] = "green"
				}
				require.Equal(t, want.Spec, live.Spec)
				require.Equal(t, want.Annotations, live.Annotations)
				require.Equal(t, want.UID, live.UID)
			}
			require.NoError(t, m.client.Delete(ctx, svc))
			require.NoError(t, m.RepairInstallation(ctx, logr.Discard(), c))
			require.True(t, apierrors.IsNotFound(m.reader.Get(ctx, client.ObjectKeyFromObject(svc), &corev1.Service{})))
		})
	}
}
