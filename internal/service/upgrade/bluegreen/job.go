package bluegreen

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
)

const (
	jobNamePrefix = "upgrade-"
)

type JobResult = upgrade.JobResult

func jobResultFromJob(job *batchv1.Job) *JobResult {
	result := &JobResult{Name: job.Name, Exists: true}
	switch {
	case kube.JobSucceeded(job):
		result.Succeeded = true
	case kube.JobFailed(job):
		result.Failed = true
	default:
		result.Running = true
	}
	return result
}

func preUpgradeSnapshotJobName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	if cluster != nil && cluster.Status.BlueGreen != nil {
		return snapshotJobName(cluster, cluster.Status.BlueGreen.OperationID)
	}
	return snapshotJobName(cluster, "")
}

func snapshotJobName(cluster *openbaov1alpha1.OpenBaoCluster, attempt string) string {
	if cluster == nil {
		return ""
	}
	blueRevision := ""
	if cluster.Status.BlueGreen != nil {
		blueRevision = cluster.Status.BlueGreen.BlueRevision
	}

	payload := fmt.Sprintf("%s|pre-upgrade-snapshot|%s|%s|%s|%d|%s",
		cluster.Name,
		cluster.Status.CurrentVersion,
		cluster.Spec.Version,
		cluster.Spec.Image,
		cluster.Spec.Replicas,
		blueRevision,
	)
	if attempt != "" {
		payload += "|" + attempt
	}
	sum := sha256.Sum256([]byte(payload))
	suffix := hex.EncodeToString(sum[:])[:10]

	base := fmt.Sprintf("%s%s-preupgrade-snapshot", jobNamePrefix, cluster.Name)
	base = strings.ToLower(base)
	base = strings.ReplaceAll(base, "_", "-")

	maxBaseLen := 63 - 1 - len(suffix) // "-" + suffix
	if len(base) > maxBaseLen {
		base = base[:maxBaseLen]
		base = strings.TrimRight(base, "-")
	}

	return fmt.Sprintf("%s-%s", base, suffix)
}
