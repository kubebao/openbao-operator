package upgrade

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
)

// Keep the initial generation, readiness budget, random ID and publication digest in the
// same status write. A second starter cannot overwrite the winning attempt's
// evidence by patching a separate StatefulSet annotation.
const rollingExecutionPrefix = "vp1."

// MaxRollingReadinessSeconds leaves room for the final health check.
const MaxRollingReadinessSeconds = int64((time.Duration(math.MaxInt64) - DefaultHealthCheckTimeout) / time.Second)

// RollingPublicationBound distinguishes a versioned checkpoint from a legacy ID.
// Even a malformed versioned checkpoint must pass the publication check.
func RollingPublicationBound(progress *api.UpgradeProgress) bool {
	return progress != nil && strings.HasPrefix(progress.ExecutionID, rollingExecutionPrefix)
}

// RollingRequest captures only the requested fields needed to verify the
// publication and wait for its readers. Pause and safety checks stay live.
func RollingRequest(cluster *api.OpenBaoCluster) api.RollingUpgradeInputs {
	inputs := api.RollingUpgradeInputs{Image: cluster.Spec.Image, Replicas: cluster.Spec.Replicas}
	if readers := cluster.Spec.ReadReplicas; readers != nil {
		inputs.ReadReplicas = readers.Replicas
	}
	return inputs
}

// RollingExecution projects the accepted request over a newer desired state.
// Callers use the result for this pass only. Never write its spec to the API.
func RollingExecution(cluster *api.OpenBaoCluster) *api.OpenBaoCluster {
	progress := cluster.Status.Upgrade
	if progress == nil || progress.ExecutionID == "" || progress.Inputs == nil || progress.CompletedAt != nil || progress.Failure != nil {
		return cluster
	}
	inputs := progress.Inputs
	if progress.TargetVersion == cluster.Spec.Version && *inputs == RollingRequest(cluster) {
		return cluster
	}
	active := cluster.DeepCopy()
	active.Spec.Version, active.Spec.Image, active.Spec.Replicas = progress.TargetVersion, inputs.Image, inputs.Replicas
	if active.Spec.ReadReplicas == nil && inputs.ReadReplicas > 0 {
		active.Spec.ReadReplicas = &api.ReadReplicaConfig{}
	}
	if active.Spec.ReadReplicas != nil {
		active.Spec.ReadReplicas.Replicas = inputs.ReadReplicas
	}
	return active
}

// RollingStartedInGeneration reports whether the accepted publication
// identifies this exact generation. Older IDs have no generation proof.
func RollingStartedInGeneration(progress *api.UpgradeProgress, generation int64) bool {
	attempt, ok := parseRollingAttempt(progress.ExecutionID)
	return ok && attempt.Generation == generation
}

// RollingReadinessBudget returns the timeout recorded when the upgrade started.
func RollingReadinessBudget(id string) (time.Duration, bool) {
	attempt, ok := parseRollingAttempt(id)
	return time.Duration(attempt.ReadinessSeconds) * time.Second, ok
}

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
	if err != nil || seconds < 1 || seconds > MaxRollingReadinessSeconds {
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

// MatchesRollingPublication checks the publication observed on sts. Before the
// checkpoint and for legacy attempts, only the current generation is valid.
// A bound attempt requires the same template even at the current generation.
func MatchesRollingPublication(
	cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, publication portworkload.VoterPublication,
) bool {
	progress := cluster.Status.Upgrade
	if progress != nil && (progress.CompletedAt != nil || progress.Failure != nil ||
		progress.TargetVersion != cluster.Spec.Version || progress.FromVersion != cluster.Status.CurrentVersion) {
		return false
	}
	if !RollingPublicationBound(progress) {
		return publication.Generation == cluster.Generation
	}
	attempt, ok := parseRollingAttempt(progress.ExecutionID)
	// The first pass can still see a pending reduction. Use the same
	// accepted count as a resumed attempt. Older IDs used the spec count.
	voters := portworkload.RollingVoters(cluster, 0)
	return ok && progress.ExecutionID == rollingPublicationID(cluster, sts, publication, attempt, voters)
}

// NewRollingPublicationID binds a new attempt to the current voter publication.
func NewRollingPublicationID(
	cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, publication portworkload.VoterPublication,
	id string, readiness time.Duration,
) string {
	// The existing digest binds two counts. Bind the selected population
	// as the execution request. RollingExecution restores it on resume.
	return rollingPublicationID(cluster, sts, publication, rollingAttemptV1{
		Generation: cluster.Generation, Attempt: id, ReadinessSeconds: int64(readiness / time.Second),
	}, portworkload.RollingVoters(cluster, publication.Replicas))
}

func rollingPublicationID(
	cluster *api.OpenBaoCluster, sts *appsv1.StatefulSet, publication portworkload.VoterPublication, attempt rollingAttemptV1, voters int32,
) string {
	if attempt.Generation < 1 || publication.Generation < attempt.Generation || attempt.Attempt == "" {
		return ""
	}
	// Reapplying the same template can advance its source generation. Bind the
	// attempt to the original generation and both the rendered fingerprint and
	// the stored template, which includes API defaults and admission changes.
	data, err := json.Marshal(rollingPublicationV1{
		ClusterUID: publication.ClusterUID, StatefulSetUID: publication.StatefulSetUID, rollingAttemptV1: attempt,
		FromVersion: cluster.Status.CurrentVersion, TargetVersion: publication.Version,
		RequestedImage: cluster.Spec.Image, ResolvedImage: publication.Image,
		RequestedReplicas: voters, Replicas: publication.Replicas,
		Revision: publication.Revision, Fingerprint: publication.Fingerprint, Template: sts.Spec.Template,
	})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s%d.%d.%s.%x", rollingExecutionPrefix, attempt.Generation,
		attempt.ReadinessSeconds, attempt.Attempt, sha256.Sum256(data))
}
