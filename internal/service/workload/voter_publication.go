package workload

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceidentity"
	"github.com/kubebao/openbao-operator/internal/platform/semver"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// voterTemplate describes one StatefulSet snapshot. Its markers can be
// incomplete. Read the set again after a write.
type voterTemplate struct {
	sts                        *appsv1.StatefulSet
	marker                     string
	repair                     string
	generation, version, image string
}

func readVoterTemplate(sts *appsv1.StatefulSet) voterTemplate {
	a := sts.Annotations
	template := voterTemplate{
		sts: sts,
		// Older controllers used a prefix for deferred templates.
		marker:     strings.TrimPrefix(a[constants.AnnotationVoterRolloutTemplate], "deferred:"),
		repair:     a[constants.AnnotationVoterTemplateRepair],
		generation: a[constants.AnnotationClusterGeneration],
		version:    a[constants.AnnotationVoterTemplateVersion],
		image:      a[constants.AnnotationResolvedMainImage],
	}
	return template
}

func (v voterTemplate) currentGeneration(cluster *api.OpenBaoCluster) bool {
	return v.generation == strconv.FormatInt(cluster.Generation, 10)
}

// Carry a pinned image tag from the serving StatefulSet only
// across a continuous request. An intervening generation could have
// replaced the tag, even when the pinned digest has not changed.
func (v voterTemplate) retainsSource(cluster *api.OpenBaoCluster, image string) bool {
	generation, ok := portworkload.RecordedGeneration(cluster, v.sts)
	if !ok || cluster.Generation-generation > 1 {
		return false
	}
	return v.image == image && v.version == cluster.Spec.Version && v.matchesRequestedImage(cluster)
}

// A later edit can invalidate the generation without changing the owner of
// the published version rollout. Only AdminOps can release those voters.
func (v voterTemplate) changesVersion(cluster *api.OpenBaoCluster) bool {
	current := cluster.Status.CurrentVersion
	return v.version != "" && current != "" && !semver.SameVersion(v.version, current)
}

func (v voterTemplate) hasDistinctRevisions() bool {
	return portworkload.HasDistinctVoterRevisions(v.sts)
}

// CheckVoterConfig only observes the mounted configuration. Workload
// reconciliation owns recovery when the published bytes can be reproduced.
func (m *Manager) CheckVoterConfig(ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) error {
	name := resourceidentity.ConfigMapNameWithRevision(cluster, portworkload.StableVoterRevision(cluster))
	_, state, err := readMountedConfig(ctx, m.reader, cluster, sts, name)
	if err != nil {
		return err
	}
	if state != mountVerified {
		return fmt.Errorf("waiting for ConfigMap %s to match the published voter template", name)
	}
	return nil
}
