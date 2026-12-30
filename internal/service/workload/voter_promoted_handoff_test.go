package workload

import (
	"testing"

	"github.com/stretchr/testify/require"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

func TestResolvedVoterHandoff(t *testing.T) {
	_, cluster, sts, _ := voterTemplateFixture(t)
	cluster.Status.BlueGreen = &api.BlueGreenStatus{Phase: api.PhaseIdle, BlueRevision: "promoted"}
	cluster.Status.SetServingVoters(&api.VoterPoolIdentity{Revision: "promoted", ControllerRevision: ""})
	sts.Name = cluster.Name + "-promoted"
	*sts.Spec.UpdateStrategy.RollingUpdate.Partition = *sts.Spec.Replicas
	sts.Annotations[constants.AnnotationOpenBaoOwnerUID] = string(cluster.UID)
	sts.Annotations[constants.AnnotationClusterGeneration] = "1"
	sts.Annotations[constants.AnnotationVoterTemplateVersion] = cluster.Spec.Version
	sts.Annotations[constants.AnnotationResolvedMainImage] = sts.Spec.Template.Spec.Containers[0].Image
	fingerprint, err := portworkload.TemplateFingerprint(&sts.Spec.Template)
	require.NoError(t, err)
	sts.Annotations[constants.AnnotationVoterRolloutTemplate] = deferredVoterTemplate + fingerprint

	desired := sts.DeepCopy()
	desired.Spec.Template.Spec.Containers[0].Image = "openbao/openbao@sha256:" + computeConfigHash("resolved")
	desired.Annotations[constants.AnnotationResolvedMainImage] = desired.Spec.Template.Spec.Containers[0].Image
	require.True(t, samePromotionWithResolvedImage(cluster, sts, desired))
	edited := desired.DeepCopy()
	edited.Spec.Template.Annotations = map[string]string{"example.org/change": "restart"}
	require.False(t, samePromotionWithResolvedImage(cluster, sts, edited))
	edited = desired.DeepCopy()
	edited.Annotations[constants.AnnotationVoterDigestSource] = cluster.Spec.Image
	require.False(t, samePromotionWithResolvedImage(cluster, sts, edited))
	edited = desired.DeepCopy()
	*edited.Spec.Replicas--
	require.False(t, samePromotionWithResolvedImage(cluster, sts, edited))
	edited.Spec.Replicas = nil
	require.False(t, samePromotionWithResolvedImage(cluster, sts, edited))
	prefixed := cluster.DeepCopy()
	prefixed.Spec.Version = "v" + cluster.Status.CurrentVersion
	require.False(t, samePromotionWithResolvedImage(prefixed, sts, desired), "a prefix change needs image evidence")
	cluster.Generation++
	require.False(t, samePromotionWithResolvedImage(cluster, sts, desired))
}
