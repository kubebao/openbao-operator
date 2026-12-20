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

// reconcileVerifiedSpelling waits for Status to publish a verified spelling.
// Persist removal of a consumed or superseded request before another
// operation can read back the old status. Promotions clear GreenImage at
// completion and follow the regular completion path.
func reconcileVerifiedSpelling(cluster *openbaov1alpha1.OpenBaoCluster, completed string) bool {
	bg := cluster.Status.BlueGreen
	if bg == nil || bg.Phase != openbaov1alpha1.PhaseIdle ||
		bg.GreenRevision != "" || bg.GreenImage == "" || bg.GreenVersion == "" {
		return false
	}
	if completed == "" || completed == cluster.Status.CurrentVersion {
		bg.GreenVersion, bg.GreenImage = "", ""
	}
	return true
}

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
			running, err := m.blueVoterImage(ctx, cluster)
			if err != nil || running == "" {
				return true, err
			}
			if running == bg.BlueImage {
				// Bind the acknowledgement to the tag that was verified.
				bg.GreenVersion, bg.GreenImage = requested, cluster.Spec.Image
				return true, nil
			}
			// A complete OnDelete pool can still run an older tag. A
			// different target needs a real upgrade, even when the new
			// digest has already reached the StatefulSet template.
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

// blueVoterImage returns an image only when all owned ordinals agree.
// An unrelated Pod with the same labels cannot confirm or block the pool.
func (m *Manager) blueVoterImage(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (string, error) {
	sts, pods, err := m.readPromotedVoters(ctx, cluster, cluster.Status.BlueGreen.BlueRevision)
	if err != nil || sts == nil {
		return "", err
	}
	var image string
	var observed int32
	for i := range pods {
		pod := &pods[i]
		if !resourceownership.IsStatefulSetPod(pod, sts) {
			continue
		}
		revision := pod.Labels[appsv1.StatefulSetRevisionLabel]
		actual := portworkload.OpenBaoContainerImage(&pod.Spec)
		if pod.UID == "" || pod.DeletionTimestamp != nil || actual == "" || (image != "" && image != actual) ||
			revision == "" || (revision != sts.Status.CurrentRevision && revision != sts.Status.UpdateRevision) {
			return "", nil
		}
		image = actual
		observed++
	}
	if observed != *sts.Spec.Replicas {
		return "", nil
	}
	return image, nil
}
