package workload

import (
	"context"
	"errors"
	"fmt"
	"strings"

	imagename "github.com/google/go-containerregistry/pkg/name"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/security"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// ErrReaderVersionUnavailable marks a failed health request that must be retried
// while the held workload remains available for authorized maintenance.
var ErrReaderVersionUnavailable = errors.New("cannot confirm reader version before image withdrawal")

// PodVersionReader reads the full version from one Pod without following redirects.
type PodVersionReader func(context.Context, client.Reader, *api.OpenBaoCluster, string) (string, error)

// WithPodVersionReader configures the version check for ambiguous registration labels.
func (m *Manager) WithPodVersionReader(read PodVersionReader) *Manager {
	m.readPodVersion = read
	return m
}

// Registration encodes both a build separator and a prerelease separator
// as a hyphen. The label alone cannot authorize an image rollback.
func (m *Manager) verifyReaderVersions(
	ctx context.Context, cluster *api.OpenBaoCluster, original string, pods []*corev1.Pod,
) error {
	_, digestErr := imagename.NewDigest(original)
	for _, pod := range pods {
		if pod == nil || !strings.Contains(pod.Labels[portopenbao.LabelVersion], "-") {
			continue
		}
		// Restoring the confirmed voter digest leaves this reader's image
		// unchanged. It still has to recover before the pool can shrink.
		if digestErr == nil && !portworkload.PodReady(pod) && portworkload.OpenBaoContainerImage(&pod.Spec) == original {
			continue
		}
		if m.readPodVersion == nil {
			return fmt.Errorf("%w: cannot resolve the version label on %s", portworkload.ErrVoterTemplateRolloutPending, pod.Name)
		}
		readCtx, cancel := context.WithTimeout(ctx, portopenbao.DefaultRequestTimeout)
		version, err := m.readPodVersion(readCtx, m.reader, cluster, pod.Name)
		cancel()
		if err != nil {
			return fmt.Errorf("%w for %s: %w", ErrReaderVersionUnavailable, pod.Name, err)
		}
		if !semver.SameVersion(version, cluster.Status.CurrentVersion) {
			return fmt.Errorf("%w: reader %s reports another version", portworkload.ErrVoterTemplateRolloutPending, pod.Name)
		}
	}
	return nil
}

// The StatefulSet patch cannot detect a reader that started, registered or
// was replaced during verification. Recheck each ordinal, including missing
// Pods, immediately before the patch. Kubernetes does not lock both objects.
func (m *Manager) recheckReaderPods(ctx context.Context, reads *appsv1.StatefulSet, pods []*corev1.Pod) error {
	if reads.Spec.Replicas == nil || len(pods) != int(*reads.Spec.Replicas) {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	for i := range *reads.Spec.Replicas {
		before := pods[i]
		name := fmt.Sprintf("%s-%d", reads.Name, i)
		live, err := m.poolPod(ctx, reads, name)
		if err != nil {
			return fmt.Errorf("recheck reader %s before image withdrawal: %w", name, err)
		}
		if before == nil && live == nil {
			continue
		}
		if before == nil || live == nil || before.UID != live.UID ||
			before.ResourceVersion == "" || before.ResourceVersion != live.ResourceVersion {
			return fmt.Errorf("%w: reader %s changed during image withdrawal", portworkload.ErrVoterTemplateRolloutPending, name)
		}
	}
	return nil
}

// The UID-bound hold permits reader recovery only. AdminOps still requires
// the normal publication evidence before it can release a voter.
func (v voterTemplate) canRestoreReaderImage(cluster *api.OpenBaoCluster) bool {
	return (v.singleVoterPrefixHold(cluster) || v.heldPrefixImage(cluster)) && v.canWithdrawVoters(cluster)
}

// A prefix edit can reach the readers while every voter still runs the
// original image. Restore the image and its admission labels without applying
// a replica edit or releasing a voter. A rollback across versions needs recovery.
func (m *Manager) restoreReaderImage(
	ctx context.Context, cluster *api.OpenBaoCluster, template voterTemplate,
	desired, reads *appsv1.StatefulSet, readers []*corev1.Pod,
) error {
	image := desired.Annotations[constants.AnnotationResolvedMainImage]
	if !template.canRestoreReaderImage(cluster) ||
		image == "" || image == template.image || image != portworkload.OpenBaoContainerImage(&desired.Spec.Template.Spec) {
		return nil
	}
	published, requested, err := m.heldVoterImages(ctx, template.sts, desired)
	if err != nil || published != portworkload.PrefixUpgrade || requested != portworkload.PrefixUnchanged {
		return err
	}
	if err := m.verifyReaderVersions(ctx, cluster, image, readers); err != nil {
		return err
	}
	live, err := m.confirmWithdrawal(ctx, cluster, template, image)
	if err != nil || live == nil {
		return err
	}
	updated := reads.DeepCopy()
	if err := restoreReaderTemplate(live, desired, updated, image); err != nil {
		return err
	}
	if err := m.recheckReaderPods(ctx, reads, readers); err != nil {
		return err
	}
	patch := client.MergeFromWithOptions(reads, client.MergeFromWithOptimisticLock{})
	if err := m.client.Patch(ctx, updated, patch); err != nil {
		return fmt.Errorf("restore reader image after prefix withdrawal: %w", err)
	}
	return nil
}

func (m *Manager) confirmWithdrawal(
	ctx context.Context, cluster *api.OpenBaoCluster, template voterTemplate, image string,
) (*api.OpenBaoCluster, error) {
	live := &api.OpenBaoCluster{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(cluster), live); err != nil {
		return nil, fmt.Errorf("confirm reader image withdrawal: %w", err)
	}
	if live.UID != cluster.UID || live.Generation != cluster.Generation || live.Status.OperationLock != nil ||
		live.Annotations[constants.AnnotationRestoreHold] != "" ||
		!template.withdrawalRequested(live, image) || live.Status.CurrentVersion != cluster.Status.CurrentVersion {
		return nil, nil
	}
	voters := &appsv1.StatefulSet{}
	if err := m.reader.Get(ctx, client.ObjectKeyFromObject(template.sts), voters); err != nil {
		return nil, fmt.Errorf("confirm frozen voters before reader image withdrawal: %w", err)
	}
	if voters.UID != template.sts.UID || voters.ResourceVersion != template.sts.ResourceVersion {
		return nil, nil
	}
	return live, nil
}

func restoreReaderTemplate(cluster *api.OpenBaoCluster, desired, reads *appsv1.StatefulSet, image string) error {
	pod := &reads.Spec.Template.Spec
	bao := workloadContainer(pod.Containers, constants.ContainerBao)
	if bao == nil {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	// Restore both managed images and the profile together. Admission
	// checks init containers too when Hardened requires image digests.
	if reads.Labels == nil {
		reads.Labels = make(map[string]string)
	}
	if cluster.Spec.Profile == api.ProfileDevelopment {
		delete(reads.Labels, constants.LabelOpenBaoDigestEnforcement)
	}
	security.AddManagedWorkloadSecurityLabels(reads.Labels, cluster)
	reads.Annotations[constants.AnnotationResolvedMainImage] = image
	bao.Image = image
	if !security.ManagedWorkloadDigestEnforcementRequired(cluster) {
		return nil
	}
	init := workloadContainer(pod.InitContainers, configInitContainerName)
	if init == nil {
		return nil
	}
	verified := workloadContainer(desired.Spec.Template.Spec.InitContainers, configInitContainerName)
	if verified == nil || verified.Image == "" {
		return portworkload.ErrVoterTemplateRolloutPending
	}
	init.Image = verified.Image
	return nil
}
