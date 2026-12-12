package rolling

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// Keep the initial generation, readiness budget, random ID and publication digest in the
// same status write. A second starter cannot overwrite the winning attempt's
// evidence by patching a separate StatefulSet annotation.
const rollingExecutionPrefix = "vp1."

type rollingAttemptV1 struct {
	Generation, ReadinessSeconds int64
	Attempt                      string
}

func parseRollingAttempt(id string) (rollingAttemptV1, bool) {
	suffix, ok := strings.CutPrefix(id, rollingExecutionPrefix)
	fields := strings.Split(suffix, ".")
	if !ok || len(fields) != 4 || fields[2] == "" || len(fields[3]) != sha256.Size*2 {
		return rollingAttemptV1{}, false
	}
	generation, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || generation < 1 {
		return rollingAttemptV1{}, false
	}
	seconds, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || seconds < 1 || seconds > maxReadinessSeconds {
		return rollingAttemptV1{}, false
	}
	return rollingAttemptV1{Generation: generation, ReadinessSeconds: seconds, Attempt: fields[2]}, true
}

// Keep the v1 digest independent of fields added to VoterPublication. Changes
// to this encoding need a new version while existing attempts can still resume.
type rollingPublicationV1 struct {
	ClusterUID, StatefulSetUID types.UID
	rollingAttemptV1
	FromVersion, TargetVersion    string
	RequestedImage, ResolvedImage string
	RequestedReplicas, Replicas   int32
	Revision, Fingerprint         string
	Template                      corev1.PodTemplateSpec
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
	attempt, ok := parseRollingAttempt(progress.ExecutionID)
	return ok && progress.ExecutionID == m.rollingPublicationID(sts, cluster, attempt)
}

func (m *Manager) newRollingPublicationID(sts *appsv1.StatefulSet, cluster *api.OpenBaoCluster, id string) string {
	return m.rollingPublicationID(sts, cluster, rollingAttemptV1{
		Generation: cluster.Generation, Attempt: id,
		ReadinessSeconds: int64(publishedReadinessDeadline(cluster, sts) / time.Second),
	})
}

func (m *Manager) rollingPublicationID(sts *appsv1.StatefulSet, cluster *api.OpenBaoCluster, attempt rollingAttemptV1) string {
	if m.voterRolloutGuard == nil {
		return ""
	}
	publication, ok := m.voterRolloutGuard.ObserveVoterUpgrade(cluster, sts)
	if !ok || attempt.Generation < 1 || publication.Generation < attempt.Generation || attempt.Attempt == "" {
		return ""
	}
	// Reapplying the same template can advance its source generation. Bind the
	// attempt to the original generation and both the rendered fingerprint and
	// the stored template, which includes API defaults and admission changes.
	data, err := json.Marshal(rollingPublicationV1{
		ClusterUID: publication.ClusterUID, StatefulSetUID: publication.StatefulSetUID, rollingAttemptV1: attempt,
		FromVersion: cluster.Status.CurrentVersion, TargetVersion: publication.Version,
		RequestedImage: cluster.Spec.Image, ResolvedImage: publication.Image,
		RequestedReplicas: cluster.Spec.Replicas, Replicas: publication.Replicas,
		Revision: publication.Revision, Fingerprint: publication.Fingerprint, Template: sts.Spec.Template,
	})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s%d.%d.%s.%x", rollingExecutionPrefix, attempt.Generation, attempt.ReadinessSeconds, attempt.Attempt, sha256.Sum256(data))
}

// The template binds the hash, but a ConfigMap can change independently. Check
// the mounted bytes again before each disruptive action on a bound attempt.
func (m *Manager) checkReplacementConfig(ctx context.Context, cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet) error {
	if cluster.Status.Upgrade == nil || !strings.HasPrefix(cluster.Status.Upgrade.ExecutionID, rollingExecutionPrefix) {
		return nil
	}
	if err := m.voterRolloutGuard.CheckVoterUpgradeConfig(ctx, cluster, sts); err != nil {
		return fmt.Errorf("%w: %w", errPartitionRetry, err)
	}
	return nil
}
