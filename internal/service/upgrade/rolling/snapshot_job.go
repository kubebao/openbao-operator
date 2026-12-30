package rolling

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	"github.com/kubebao/openbao-operator/internal/platform/resourceownership"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/core"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/snapshot"
)

// selectSnapshotJob recognizes generation-only Jobs from older controllers.
// Look up the transition name even after the first Job expires. The queued
// upgrade can already have started its own snapshot at the same generation.
func (m *Manager) selectSnapshotJob(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (*batchv1.Job, string, error) {
	if p := cluster.Status.RollingPreparation(); p != nil && p.SnapshotJob != "" {
		return m.preparedSnapshot(ctx, cluster, p)
	}
	generation := strconv.FormatInt(cluster.Generation, 10)
	legacy := snapshotJobPrefix(cluster) + generation
	scoped := resumedSnapshotPrefix(cluster, cluster.Status.Upgrade) + generation
	job, err := snapshot.ReadJob(ctx, m.jobReader(), cluster, legacy)
	if err != nil {
		return nil, "", err
	}
	name := m.backupJobName(cluster)
	if job != nil {
		bound := job.Annotations[constants.AnnotationSnapshotTransition]
		switch {
		case bound == scoped || (bound == "" && name == legacy):
			return job, legacy, nil
		case bound == "":
			return job, legacy, m.bindSnapshot(ctx, job, scoped)
		case kube.JobTerminalCondition(job) == "":
			return nil, "", fmt.Errorf("previous pre-upgrade snapshot Job %s is still running", job.Name)
		}
		name = scoped
	}
	current, err := snapshot.ReadJob(ctx, m.jobReader(), cluster, scoped)
	if current != nil {
		name = scoped
	}
	return current, name, err
}

// Bind an earlier controller's Job before recording success. Cleanup can lag
// behind completion and the next transition must not use that success again.
func (m *Manager) bindSnapshot(ctx context.Context, job *batchv1.Job, transition string) error {
	before := job.DeepCopy()
	if job.Annotations == nil {
		job.Annotations = make(map[string]string)
	}
	job.Annotations[constants.AnnotationSnapshotTransition] = transition
	if err := m.client.Patch(ctx, job, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("bind pre-upgrade snapshot Job %s: %w", job.Name, err)
	}
	if job.Annotations[constants.AnnotationSnapshotTransition] != transition {
		return fmt.Errorf("pre-upgrade snapshot Job %s lost its transition", job.Name)
	}
	return nil
}

// A prior controller can have saved the receipt before it marked the Job.
// A removed Job no longer occupies the name of the queued request.
func (m *Manager) bindRecordedSnapshot(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	progress := cluster.Status.Upgrade
	if progress == nil || progress.PreUpgradeSnapshotJobName == "" {
		return nil
	}
	name := progress.PreUpgradeSnapshotJobName
	generation := strconv.FormatInt(cluster.Generation, 10)
	if name != snapshotJobPrefix(cluster)+generation || name == m.backupJobName(cluster) {
		return nil
	}
	job, err := snapshot.ReadJob(ctx, m.jobReader(), cluster, name)
	if err != nil || job == nil {
		return err
	}
	transition := resumedSnapshotPrefix(cluster, cluster.Status.Upgrade) + generation
	switch job.Annotations[constants.AnnotationSnapshotTransition] {
	case "":
		return m.bindSnapshot(ctx, job, transition)
	case transition:
		return nil
	default:
		return fmt.Errorf("recorded pre-upgrade snapshot Job %s belongs to a different transition", name)
	}
}

// A late snapshot for X → A can run at the generation that requests A → B.
// Leave the generation-only name to the request that owns that generation.
func (m *Manager) backupJobName(cluster *openbaov1alpha1.OpenBaoCluster) string {
	prefix := snapshotJobPrefix(cluster)
	if p := cluster.Status.Upgrade; p != nil && !upgrade.RollingStartedInGeneration(p, cluster.Generation) {
		prefix = resumedSnapshotPrefix(cluster, p)
	}
	return prefix + strconv.FormatInt(cluster.Generation, 10)
}

// Use the transition, which survives retries, and leave room for a
// 19-digit generation in the Job name even with a long cluster name.
func snapshotTransition(cluster *openbaov1alpha1.OpenBaoCluster, p *openbaov1alpha1.UpgradeProgress) string {
	from, to := cluster.Status.CurrentVersion, cluster.Spec.Version
	if p != nil {
		from, to = p.FromVersion, p.TargetVersion
	}
	key := sha256.Sum256([]byte(string(cluster.UID) + "\x00" + from + "\x00" + to))
	return fmt.Sprintf("%x", key[:12])
}

func resumedSnapshotPrefix(cluster *openbaov1alpha1.OpenBaoCluster, p *openbaov1alpha1.UpgradeProgress) string {
	return "pre-upgrade-" + snapshotTransition(cluster, p) + "-gen"
}

// A default can change across restarts without a new cluster generation.
// Reserve a unique replacement in status before submitting another Job.
func (m *Manager) replacementSnapshotName(c *openbaov1alpha1.OpenBaoCluster, previous string) string {
	if gen, ok := snapshotGeneration(c, previous); ok && gen < c.Generation {
		return m.backupJobName(c)
	}
	nonce := strings.ReplaceAll(string(uuid.NewUUID()), "-", "")[:11]
	return fmt.Sprintf("pre-%s-%s-gen%d", snapshotTransition(c, c.Status.Upgrade), nonce, c.Generation)
}

var resumedSnapshotPattern = regexp.MustCompile("^pre-(upgrade-[a-f0-9]{24}|[a-f0-9]{24}-[a-f0-9]{11})-gen")

func snapshotJobPrefix(cluster *openbaov1alpha1.OpenBaoCluster) string {
	return "pre-upgrade-backup-" + cluster.Name + "-gen"
}

func validSnapshotReceipt(cluster *openbaov1alpha1.OpenBaoCluster, progress *openbaov1alpha1.UpgradeProgress) bool {
	name := progress.PreUpgradeSnapshotJobName
	_, ok := snapshotGeneration(cluster, name)
	return ok && (strings.HasPrefix(name, snapshotJobPrefix(cluster)) || strings.HasPrefix(name, resumedSnapshotPrefix(cluster, progress)) ||
		strings.HasPrefix(name, "pre-"+snapshotTransition(cluster, progress)+"-"))
}

func snapshotGeneration(cluster *openbaov1alpha1.OpenBaoCluster, name string) (int64, bool) {
	prefix := snapshotJobPrefix(cluster)
	if !strings.HasPrefix(name, prefix) {
		prefix = resumedSnapshotPattern.FindString(name)
		if prefix == "" {
			return 0, false
		}
	}
	suffix := strings.TrimPrefix(name, prefix)
	generation, err := strconv.ParseInt(suffix, 10, 64)
	return generation, err == nil && generation > 0 && generation <= cluster.Generation && strconv.FormatInt(generation, 10) == suffix
}

func snapshotLabels(cluster *openbaov1alpha1.OpenBaoCluster) client.MatchingLabels {
	return client.MatchingLabels{
		constants.LabelAppInstance:       cluster.Name,
		constants.LabelAppManagedBy:      constants.LabelValueAppManagedByOpenBaoOperator,
		constants.LabelOpenBaoCluster:    cluster.Name,
		constants.LabelOpenBaoComponent:  constants.ComponentBackup,
		constants.LabelOpenBaoBackupType: constants.BackupTypePreUpgrade,
	}
}

// A blocked prerequisite must not abandon the current generation's running
// snapshot. Cleanup of superseded Jobs remains independent of this decision.
func (m *Manager) pendingSnapshot(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) (bool, error) {
	if p := cluster.Status.RollingPreparation(); p != nil {
		if p.SnapshotJob == "" || p.SnapshotComplete {
			return false, nil
		}
		job, _, err := m.preparedSnapshot(ctx, cluster, p)
		return snapshot.JobStateFromBatchJob(job) == snapshot.JobStateRunning, err
	}
	if cluster.Spec.Upgrade == nil || !cluster.Spec.Upgrade.PreUpgradeSnapshot || !core.IsUpgradeOperationLockHeldByUs(cluster.Status.OperationLock) {
		return false, nil
	}
	job, _, err := m.selectSnapshotJob(ctx, cluster)
	return job != nil && kube.JobTerminalCondition(job) == "", err
}

// Use the Job watch cache to find candidates. Generations only increase for
// this cluster UID. An optimistic patch protects against Job replacement.
func (m *Manager) scheduleSnapshotCleanup(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if !cluster.Status.Initialized || cluster.Generation < 1 || cluster.DeletionTimestamp != nil {
		return nil
	}
	var jobs batchv1.JobList
	if err := m.client.List(ctx, &jobs, client.InNamespace(cluster.Namespace), snapshotLabels(cluster)); err != nil {
		return fmt.Errorf("list pre-upgrade snapshot Jobs for cleanup: %w", err)
	}
	var cleanupErr error
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if job.DeletionTimestamp != nil ||
			!resourceownership.HasManagedControllerOwnerProof(job, cluster, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
			continue
		}
		if p := cluster.Status.RollingPreparation(); p != nil && p.SnapshotJob == job.Name && !p.SnapshotComplete {
			continue
		}
		generation, ok := snapshotGeneration(cluster, job.Name)
		if !ok {
			continue
		}
		if generation == cluster.Generation {
			// Equal versions do not prove that the candidate was published.
			// Keep the result until the attempt records this exact snapshot.
			p := cluster.Status.Upgrade
			if p == nil || p.PreUpgradeSnapshotJobName != job.Name || kube.JobTerminalCondition(job) != batchv1.JobComplete {
				continue
			}
		}
		action := expireSnapshot
		if generation < cluster.Generation && kube.JobTerminalCondition(job) == "" {
			action = stopSupersededSnapshot
		}
		if err := m.setSnapshotCleanup(ctx, job, action); client.IgnoreNotFound(err) != nil {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	return cleanupErr
}
