package openbaocluster

import (
	"context"
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

const warnImageFailurePolicy = "Warn"

type installedVerifier string

func (v installedVerifier) Verify(_ context.Context, ref string, _ imageverify.VerifyConfig) (string, error) {
	if ref == string(v) {
		return ref, nil
	}
	return "", fmt.Errorf("unavailable proposed image %s", ref)
}

func TestRepairAfterRejectedImage(t *testing.T) {
	for _, tc := range []struct {
		name       string
		editConfig bool
		mismatch   bool
	}{
		{name: "only the image and routes changed"},
		{name: "unreproducible configuration", editConfig: true},
		{name: "image version rejected before verification", mismatch: true},
		{name: "mismatched tag and changed configuration", mismatch: true, editConfig: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHeldFixture(t, func(o *heldObjects) {
				o.cluster.Spec.Maintenance = nil
				o.cluster.Spec.ImageVerification = &api.ImageVerificationConfig{Enabled: true, FailurePolicy: "Block"}
			})
			ctx := t.Context()
			c := f.cluster()
			infra := f.r
			infra.deps.ImageVerification.ImageVerifier = installedVerifier(c.Spec.Image)
			_, err := infra.Reconcile(ctx, logr.Discard(), c)
			require.NoError(t, err)
			require.NotEmpty(t, c.Status.InstalledNetworkGrants())
			require.NoError(t, f.c.Status().Update(ctx, c))

			voters, readers := f.set(heldVoters), f.set(heldReaders)
			policies := &netv1.NetworkPolicyList{}
			require.NoError(t, f.c.List(ctx, policies))
			require.Len(t, policies.Items, 2)
			for i := range policies.Items {
				require.NoError(t, f.c.Delete(ctx, &policies.Items[i]))
			}
			services := &corev1.ServiceList{}
			require.NoError(t, f.c.List(ctx, services))
			require.NotEmpty(t, services.Items)
			for i := range services.Items {
				require.NoError(t, f.c.Delete(ctx, &services.Items[i]))
			}
			configs := map[string]map[string]string{}
			for _, name := range []string{resourceidentity.ConfigMapName(c), resourceidentity.ReadReplicaConfigMapName(c)} {
				cm := &corev1.ConfigMap{}
				f.get(name, cm)
				configs[name] = cm.Data
				require.NoError(t, f.c.Delete(ctx, cm))
			}
			f.updateCluster(func(c *api.OpenBaoCluster) {
				const rejectedVersion = "2.6.5"
				c.Spec.Version = rejectedVersion
				c.Spec.Image = "openbao/openbao:" + rejectedVersion
				if tc.mismatch {
					c.Spec.Image = "openbao/openbao:2.6.4"
				}
				c.Spec.Network.APIServerEndpointIPs = append(c.Spec.Network.APIServerEndpointIPs, "192.0.2.17")
				c.Spec.Service = &api.ServiceConfig{Type: corev1.ServiceTypeLoadBalancer}
				if tc.editConfig {
					c.Spec.Configuration = &api.OpenBaoConfiguration{LogLevel: "debug"}
				}
			})
			for range 2 {
				if tc.mismatch {
					require.ErrorContains(t, f.reconcile(), "does not match spec.version")
				} else {
					require.ErrorContains(t, f.reconcile(), "unavailable proposed image")
				}
				require.Equal(t, voters.Spec, f.set(heldVoters).Spec)
				require.Equal(t, readers.Spec, f.set(heldReaders).Spec)
				require.NoError(t, f.c.List(ctx, services))
				require.Len(t, services.Items, 1)
				require.Equal(t, heldVoters, services.Items[0].Name)
				for _, prior := range policies.Items {
					actual := &netv1.NetworkPolicy{}
					f.get(prior.Name, actual)
					require.Equal(t, prior.Spec, actual.Spec)
				}
				for name, bytes := range configs {
					actual := &corev1.ConfigMap{}
					err = f.c.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: name}, actual)
					if tc.editConfig {
						require.True(t, apierrors.IsNotFound(err), "must not publish %s from a changed rendering", name)
						continue
					}
					require.NoError(t, err)
					require.Equal(t, bytes, actual.Data)
				}
			}
		})
	}
}

func TestPublishedUpgradeVerifiesAcceptedImagesUnderLivePolicy(t *testing.T) {
	f := newHeldFixture(t, func(o *heldObjects) { o.cluster.Spec.Maintenance = nil })
	sts, c := f.set(heldVoters), f.cluster()
	digest, err := portworkload.RollingTarget(sts)
	require.NoError(t, err)
	sts.Annotations[constants.AnnotationPoolAttempt] = "active"
	require.NoError(t, f.c.Update(t.Context(), sts))
	image := portworkload.OpenBaoContainerImage(&sts.Spec.Template.Spec)
	helper := portworkload.ConfigInitContainerImage(&sts.Spec.Template.Spec)
	c.Status.Upgrade = &api.UpgradeProgress{ExecutionID: "active", TargetVersion: c.Spec.Version, Inputs: &api.RollingUpgradeInputs{
		TransitionHash: "transition", VoterUID: string(sts.UID), VoterTarget: digest, ResolvedImage: image, ResolvedInitImage: helper, Image: image, Replicas: *sts.Spec.Replicas,
	}}
	c.Status.Upgrade.Failure = &api.ControllerErrorStatus{Reason: " \t"}
	c.Spec.Version, c.Spec.Image, c.Spec.InitContainer.Image = "2.6.5", "unavailable:2.6.5", "unavailable:init"
	c.Spec.ImageVerification = &api.ImageVerificationConfig{Enabled: true, FailurePolicy: "Block", PublicKey: "test-key"}
	c.Spec.OperatorImageVerification = c.Spec.ImageVerification.DeepCopy()
	f.r.deps.ImageVerification = RuntimeImageVerificationConfig{ImageVerifier: installedVerifier(image), OperatorImageVerifier: installedVerifier(helper)}
	next := &portworkload.UpgradeCandidate{}
	_, err = f.r.WithCandidate(next).reconcile(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	require.True(t, next.ImagePolicyAllowsPublication(c))
	require.Equal(t, sts.Spec.Template, f.set(heldVoters).Spec.Template)
	f.r.deps.ImageVerification.OperatorImageVerifier = installedVerifier("no-longer-trusted")
	next = &portworkload.UpgradeCandidate{}
	_, err = f.r.WithCandidate(next).reconcile(t.Context(), logr.Discard(), c)
	require.ErrorContains(t, err, "policy=Block")
	require.False(t, next.ImagePolicyAllowsPublication(c))

	c.Spec.OperatorImageVerification.FailurePolicy = warnImageFailurePolicy
	next = &portworkload.UpgradeCandidate{}
	_, err = f.r.WithCandidate(next).reconcile(t.Context(), logr.Discard(), c)
	require.NoError(t, err)
	require.True(t, next.ImagePolicyAllowsPublication(c), "Warn allows the accepted images despite the failed check")
	c.Status.Upgrade.ExecutionID = "another-attempt"
	require.False(t, next.ImagePolicyAllowsPublication(c))
}
