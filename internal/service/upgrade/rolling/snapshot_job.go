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

// Earlier controllers could start a snapshot before writing either
// rolling checkpoint. A missing preparation or a new generation does
// not prove that the worker stopped. At admission allow only the Job
// being adopted. On release require every worker to have settled.
func (m *Manager) checkSnapshotWorkers(ctx context.Context, c *openbaov1alpha1.OpenBaoCluster, adopt string) error {
	var jobs batchv1.JobList
	if err := m.jobReader().List(ctx, &jobs, client.InNamespace(c.Namespace), snapshotLabels(c)); err != nil {
		return fmt.Errorf("check outstanding pre-upgrade snapshot Jobs: %w", err)
	}
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if job.Name == adopt || kube.JobTerminalCondition(job) != "" {
			continue
		}
		if _, ok := ownedSnapshotGeneration(c, job); ok {
			return errSnapshotPending
		}
	}
	return nil
}

func ownedSnapshotGeneration(c *openbaov1alpha1.OpenBaoCluster, job *batchv1.Job) (int64, bool) {
	if !resourceownership.HasManagedControllerOwnerProof(job, c, openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster")) {
		return 0, false
	}
	return snapshotGeneration(c, job.Name)
}

// Keep the current generation until the execution records success or an
// accepted replacement excludes this Job. An ordinary generation name
// can still be waiting for a queued upgrade to claim it.
func (m *Manager) retireReplacedSnapshot(ctx context.Context, c *openbaov1alpha1.OpenBaoCluster, job *batchv1.Job) error {
	if kube.JobTerminalCondition(job) == "" || job.Spec.TTLSecondsAfterFinished != nil {
		return nil
	}
	progress := c.Status.Upgrade
	var replacement string
	if p := c.Status.RollingPreparation(); p != nil {
		replacement = p.SnapshotJob
	} else if progress != nil {
		replacement = progress.PreUpgradeSnapshotJobName
		if job.Name == replacement && kube.JobTerminalCondition(job) == batchv1.JobComplete {
			return m.setSnapshotCleanup(ctx, job, expireSnapshot)
		}
	}
	if replacement == job.Name || !strings.HasPrefix(replacement, "pre-"+snapshotTransition(c, progress)+"-") {
		return nil
	}
	// A cached preparation can be older than the Job list. Check the
	// replacement before freeing quota for its worker.
	if _, err := m.readRollingStart(ctx, c); err != nil {
		return err
	}
	return m.setSnapshotCleanup(ctx, job, discardSupersededSnapshot)
}

// ScheduleSnapshotCleanup uses the watch cache for cleanup. Neither a stale list nor a failed TTL
// patch can release a reservation. Protect each patch by resource version.
func (m *Manager) ScheduleSnapshotCleanup(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	if !cluster.Status.Initialized || cluster.Generation < 1 || cluster.DeletionTimestamp != nil {
		return nil
	}
	var jobs batchv1.JobList
	if err := m.client.List(ctx, &jobs, client.InNamespace(cluster.Namespace), snapshotLabels(cluster)); err != nil {
		return fmt.Errorf("list pre-upgrade snapshot Jobs for cleanup: %w", err)
	}
	var cleanupErr error
	for i := range jobs.Items {
		if err := m.cleanupSnapshotJob(ctx, cluster, &jobs.Items[i]); client.IgnoreNotFound(err) != nil {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	return cleanupErr
}

func (m *Manager) cleanupSnapshotJob(ctx context.Context, c *openbaov1alpha1.OpenBaoCluster, job *batchv1.Job) error {
	generation, ok := ownedSnapshotGeneration(c, job)
	if !ok || job.DeletionTimestamp != nil {
		return nil
	}
	if p := c.Status.RollingPreparation(); p != nil && p.SnapshotJob == job.Name && !p.SnapshotComplete {
		return nil
	}
	if generation == c.Generation {
		return m.retireReplacedSnapshot(ctx, c, job)
	}
	if kube.JobTerminalCondition(job) == "" {
		return m.setSnapshotCleanup(ctx, job, stopSupersededSnapshot)
	}
	return m.setSnapshotCleanup(ctx, job, expireSnapshot)
}

// A late snapshot loses its purpose once a voter moves. Stop only the
// reserved Job, or the previous controller's Job for this transition.
// Give it a TTL before forgetting the name. Never record a receipt.
func (m *Manager) retireLostSnapshot(ctx context.Context, c *openbaov1alpha1.OpenBaoCluster, p *openbaov1alpha1.RollingPreparation) error {
	job, err := m.lostSnapshotJob(ctx, c, p)
	if err != nil || job == nil {
		return err
	}
	if !core.IsUpgradeOperationLockHeldByUs(c.Status.OperationLock) || job.UID == "" {
		return rollingAttemptChanged()
	}
	if _, err := m.readRollingStart(ctx, c); err != nil {
		return err
	}
	if kube.JobTerminalCondition(job) != "" {
		return m.setSnapshotCleanup(ctx, job, expireSnapshot)
	}
	if p != nil {
		if err := m.markSnapshotStopping(ctx, c, p, job); err != nil {
			return err
		}
	}
	if err := m.setSnapshotCleanup(ctx, job, stopSupersededSnapshot); err != nil {
		return err
	}
	return errSnapshotPending
}

func (m *Manager) lostSnapshotJob(ctx context.Context, c *openbaov1alpha1.OpenBaoCluster, p *openbaov1alpha1.RollingPreparation) (*batchv1.Job, error) {
	if p != nil {
		job, err := snapshot.ReadJob(ctx, m.jobReader(), c, p.SnapshotJob)
		if job != nil && p.SnapshotUID != "" && p.SnapshotUID != string(job.UID) {
			return nil, rollingAttemptChanged()
		}
		return job, err
	}
	generation := strconv.FormatInt(c.Generation, 10)
	legacy, scoped := snapshotJobPrefix(c)+generation, resumedSnapshotPrefix(c, c.Status.Upgrade)+generation
	job, err := snapshot.ReadJob(ctx, m.jobReader(), c, legacy)
	if err != nil {
		return nil, err
	}
	// Like selectSnapshotJob, recognize an unbound generation-only Job
	// even when the previous controller started it after the first request.
	// Once it expires, the same generation can also have a scoped worker.
	if job != nil && (kube.JobTerminalCondition(job) == "" || job.Spec.TTLSecondsAfterFinished == nil) {
		bound := job.Annotations[constants.AnnotationSnapshotTransition]
		if bound == "" || bound == scoped {
			return job, nil
		}
	}
	return snapshot.ReadJob(ctx, m.jobReader(), c, scoped)
}
