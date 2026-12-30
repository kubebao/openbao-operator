package bluegreen

import (
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

// Publishing the serving identity and reconciling its Service are separate
// writes. A later invalid proposal can interrupt them for several passes.
func TestCleanupWaitsForServingSelector(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		peersGone, missing, disabled bool
		acme, unrecorded             bool
	}{
		{name: "ACME validation still uses Blue", acme: true},
		{name: "missing ACME Service", acme: true, missing: true, peersGone: true},
		{name: "existing ACME after disabling", acme: true, disabled: true, peersGone: true},
		{name: "resume committed cleanup before voter registration", unrecorded: true},
		{name: "before removing peers"},
		{name: "after removing peers", peersGone: true},
		{name: "required Service missing", peersGone: true, missing: true},
		{name: "existing route after disabling", peersGone: true, disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			c, cli, _ := syncedAttempt(t)
			accepted := acceptOffer(t, c, cli)
			bg := accepted.Status.BlueGreen
			bg.Phase = api.PhaseCleanup
			bg.Commitment.BluePeersRemoved = tc.peersGone
			if tc.unrecorded {
				require.Nil(t, accepted.Status.ServingVoters())
				accepted.Status.OperationLock = nil
			} else {
				accepted.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: bg.GreenRevision})
			}
			require.NoError(t, cli.Status().Update(ctx, accepted))
			suffix := "-public"
			if tc.acme {
				suffix = "-acme"
				if !tc.disabled {
					accepted.Spec.TLS.Enabled = true
					accepted.Spec.TLS.Mode = api.TLSModeACME
					accepted.Spec.TLS.ACME = &api.ACMEConfig{}
				}
			} else if !tc.disabled {
				accepted.Spec.Service = &api.ServiceConfig{}
			}
			accepted.Spec.Image = "openbao/openbao:9.9.9"
			accepted.Generation++
			require.NoError(t, cli.Update(ctx, accepted))
			svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
				Name: c.Name + suffix, Namespace: c.Namespace, UID: "public",
				Annotations:     map[string]string{constants.AnnotationOpenBaoOwnerUID: string(c.UID)},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(c, api.GroupVersion.WithKind("OpenBaoCluster"))},
			}}
			selector := resourceidentity.PodSelectorLabels(c)
			selector[constants.LabelOpenBaoComponent] = constants.ComponentOpenBaoCluster
			selector[constants.LabelOpenBaoRevision] = bg.BlueRevision
			svc.Spec.Selector = selector
			if !tc.missing {
				require.NoError(t, cli.Create(ctx, svc))
			}
			blue := executionTestStatefulSet(c, bg.BlueRevision, bg.BlueReplicas, "openbao:2.4.4")
			name := upgrade.ExecutorJobName(c.Name, ActionRemoveBluePeers, bg.OperationID+"/", bg.BlueRevision, bg.GreenRevision)
			jobKey := client.ObjectKey{Namespace: c.Namespace, Name: name}
			for range 2 {
				waiting := reconcileGreenAttempt(t, cli, c)
				require.Equal(t, api.PhaseCleanup, waiting.Status.BlueGreen.Phase)
				require.NotNil(t, waiting.Status.OperationLock)
				require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(blue), blue))
				require.True(t, apierrors.IsNotFound(cli.Get(ctx, jobKey, &batchv1.Job{})))
			}
			fresh := &api.OpenBaoCluster{}
			require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(c), fresh))
			require.Equal(t, &api.VoterPoolIdentity{Revision: bg.GreenRevision}, fresh.Status.ServingVoters(),
				"the next repair must see the committed pool even before the selector changes")
			if tc.disabled {
				require.NoError(t, cli.Delete(ctx, svc))
			} else {
				svc.Spec.Selector[constants.LabelOpenBaoRevision] = bg.GreenRevision
				if tc.missing {
					require.NoError(t, cli.Create(ctx, svc))
				} else {
					require.NoError(t, cli.Update(ctx, svc))
				}
			}
			reconcileGreenAttempt(t, cli, c)
			if tc.peersGone {
				require.True(t, apierrors.IsNotFound(cli.Get(ctx, client.ObjectKeyFromObject(blue), blue)))
			} else {
				require.NoError(t, cli.Get(ctx, jobKey, &batchv1.Job{}))
			}
		})
	}
}
