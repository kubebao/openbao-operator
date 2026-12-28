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
		live, err := m.voterPod(ctx, reads, name)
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
