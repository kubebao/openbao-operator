package workload

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	"github.com/google/go-containerregistry/pkg/name"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/security"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
)

// Use the images resolved under the current verification policy. Do not apply
// unrelated spec edits, change counts or release the voter partition.
func (m *Manager) restoreReaderImage(ctx context.Context, logger logr.Logger, cluster *api.OpenBaoCluster,
	voters, reads *appsv1.StatefulSet, spec StatefulSetSpec, readers []*corev1.Pod) error {
	var err error
	spec.staticUnsealSecret, err = m.staticUnsealSecretName(ctx, logger, cluster)
	if err != nil {
		return err
	}
	if err := m.checkStaticUnsealMount(ctx, cluster, reads, spec); err != nil {
		return err
	}
	if err := m.checkReaderMounts(ctx, reads); err != nil {
		return err
	}
	restored := reads.DeepCopy()
	if restored.Labels == nil {
		restored.Labels = make(map[string]string)
	}
	if cluster.Spec.Profile == api.ProfileDevelopment {
		delete(restored.Labels, constants.LabelOpenBaoDigestEnforcement)
	}
	security.AddManagedWorkloadSecurityLabels(restored.Labels, cluster)
	pod := &restored.Spec.Template.Spec
	bao := workloadContainer(pod.Containers, constants.ContainerBao)
	if bao == nil {
		return fmt.Errorf("cannot identify the OpenBao reader container")
	}
	bao.Image = spec.Image
	restored.Annotations[constants.AnnotationResolvedMainImage] = spec.Image
	if security.ManagedWorkloadDigestEnforcementRequired(cluster) {
		if _, err := name.NewDigest(spec.Image); err != nil {
			return fmt.Errorf("waiting for a digest-pinned reader image")
		}
		if init := workloadContainer(pod.InitContainers, configInitContainerName); init != nil {
			if _, err := name.NewDigest(spec.InitContainerImage); err != nil {
				return fmt.Errorf("waiting for a digest-pinned reader init image")
			}
			init.Image = spec.InitContainerImage
		}
	}
	if err := m.verifyReaderVersions(ctx, cluster, spec.Image, readers); err != nil {
		return err
	}
	// A lock, restore or voter release can race the earlier observations.
	// The patch also pins the reader StatefulSet resource version.
	live := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(voters), live); err != nil {
		return fmt.Errorf("confirm held voters before reader recovery: %w", err)
	}
	if live.UID != voters.UID || live.ResourceVersion != voters.ResourceVersion {
		return fmt.Errorf("voter StatefulSet changed before reader recovery")
	}
	if err := m.confirmWithdrawalRequest(ctx, cluster, voters, spec.Image); err != nil {
		return err
	}
	if err := m.recheckReaderPods(ctx, reads, readers); err != nil {
		return err
	}
	patch := client.MergeFromWithOptions(reads, client.MergeFromWithOptimisticLock{})
	if err := m.client.Patch(ctx, restored, patch); err != nil {
		return fmt.Errorf("restore reader image before scale down: %w", err)
	}
	return fmt.Errorf("waiting for readers to recover on the original image")
}
