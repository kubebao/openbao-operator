package bluegreen

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	"github.com/google/go-containerregistry/pkg/name"
	appsv1 "k8s.io/api/apps/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// A promoted pool keeps its name when RollingUpdate changes its image.
// Recheck the requested tag before a spelling change. The pool name
// alone proves neither the current image nor the tag's current digest.
func (m *Manager) checkIdleBlueTarget(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	bg := cluster.Status.BlueGreen
	current, requested := cluster.Status.CurrentVersion, cluster.Spec.Version
	if bg == nil || bg.Phase != openbaov1alpha1.PhaseIdle || bg.BlueRevision == "" || current == "" || current == requested {
		return false, nil
	}

	if semver.SameVersion(current, requested) && bg.GreenRevision == "" && cluster.Spec.Image != "" {
		match, err := m.matchesVerifiedBlueTag(ctx, logger, cluster)
		if err != nil {
			return false, err
		}
		if match {
			confirmed, err := m.confirmBlueVoterImage(ctx, cluster)
			if err != nil {
				return false, err
			}
			if confirmed {
				// Status consumes the same durable acknowledgement as a promotion.
				bg.GreenVersion = requested
			}
			return true, nil
		}
	}

	// Never deploy Green over Blue, even if an earlier rolling change
	// left the requested revision in the active StatefulSet's name.
	if m.calculateRevision(cluster) == bg.BlueRevision {
		return false, fmt.Errorf("upgrade target matches the active Blue revision %q: choose a distinct image reference", bg.BlueRevision)
	}
	return false, nil
}

func (m *Manager) matchesVerifiedBlueTag(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	tag, err := name.NewTag(cluster.Spec.Image)
	if err != nil {
		return false, nil
	}
	blue, err := name.NewDigest(cluster.Status.BlueGreen.BlueImage)
	if err != nil || tag.Context().Name() != blue.Context().Name() {
		return false, nil
	}
	digest, err := m.verifyImageDigest(ctx, logger, cluster, cluster.Spec.Image, constants.ReasonBlueGreenImageVerificationFailed, "Blue image verification failed")
	return digest == cluster.Status.BlueGreen.BlueImage, err
}

func (m *Manager) confirmBlueVoterImage(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	bg := cluster.Status.BlueGreen
	sts, pods, err := m.readPromotedVoters(ctx, cluster, bg.BlueRevision)
	if err != nil || sts == nil || len(pods) != int(*sts.Spec.Replicas) {
		return false, err
	}
	for i := range pods {
		pod := &pods[i]
		revision := pod.Labels[appsv1.StatefulSetRevisionLabel]
		if pod.UID == "" || pod.DeletionTimestamp != nil || !resourceownership.IsStatefulSetPod(pod, sts) ||
			revision == "" || (revision != sts.Status.CurrentRevision && revision != sts.Status.UpdateRevision) ||
			portworkload.OpenBaoContainerImage(&pod.Spec) != bg.BlueImage {
			return false, nil
		}
	}
	return true, nil
}
