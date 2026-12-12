package rolling

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// Keep the initial generation, random attempt ID and publication digest in the
// same status write. A second starter cannot overwrite the winning attempt's
// evidence by patching a separate StatefulSet annotation.
const rollingExecutionPrefix = "vp1."

// Keep the v1 digest independent of fields added to VoterPublication. Changes
// to this encoding need a new version while existing attempts can still resume.
type rollingPublicationV1 struct {
	ClusterUID, StatefulSetUID          types.UID
	Generation                          int64
	Attempt, FromVersion, TargetVersion string
	RequestedImage, ResolvedImage       string
	RequestedReplicas, Replicas         int32
	Revision, Fingerprint               string
	Template                            corev1.PodTemplateSpec
}

// A pending template edit can advance the cluster generation while the workload
// controller keeps the accepted template. Check the binding even if the source
// is current. A new revision at the same generation belongs to a different rollout.
func (m *Manager) executionTemplateObserved(sts *appsv1.StatefulSet, cluster *api.OpenBaoCluster) bool {
	progress := cluster.Status.Upgrade
	if progress == nil || !strings.HasPrefix(progress.ExecutionID, rollingExecutionPrefix) {
		// Starts, retries and older attempts need the current generation.
		return statefulSetTemplateCurrent(sts, cluster)
	}
	if progress.CompletedAt != nil || progress.Failure != nil ||
		progress.TargetVersion != cluster.Spec.Version || progress.FromVersion != cluster.Status.CurrentVersion {
		return false
	}
	source, rest, ok := strings.Cut(strings.TrimPrefix(progress.ExecutionID, rollingExecutionPrefix), ".")
	if !ok {
		return false
	}
	attempt, _, ok := strings.Cut(rest, ".")
	generation, err := strconv.ParseInt(source, 10, 64)
	return ok && err == nil && progress.ExecutionID == m.rollingPublicationID(sts, cluster, attempt, generation)
}

func (m *Manager) rollingPublicationID(sts *appsv1.StatefulSet, cluster *api.OpenBaoCluster, attempt string, generation int64) string {
	if m.voterRolloutGuard == nil {
		return ""
	}
	publication, ok := m.voterRolloutGuard.ObserveVoterUpgrade(cluster, sts)
	if !ok || generation < 1 || publication.Generation < generation || attempt == "" {
		return ""
	}
	// Reapplying the same template can advance its source generation. Bind the
	// attempt to the original generation and both the rendered fingerprint and
	// the stored template, which includes API defaults and admission changes.
	data, err := json.Marshal(rollingPublicationV1{
		ClusterUID: publication.ClusterUID, StatefulSetUID: publication.StatefulSetUID, Generation: generation,
		Attempt: attempt, FromVersion: cluster.Status.CurrentVersion, TargetVersion: publication.Version,
		RequestedImage: cluster.Spec.Image, ResolvedImage: publication.Image,
		RequestedReplicas: cluster.Spec.Replicas, Replicas: publication.Replicas,
		Revision: publication.Revision, Fingerprint: publication.Fingerprint, Template: sts.Spec.Template,
	})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s%d.%s.%x", rollingExecutionPrefix, generation, attempt, sha256.Sum256(data))
}
