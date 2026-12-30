package bluegreen

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/security"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	"github.com/kubebao/openbao-operator/internal/service/opslifecycle"
)

const defaultValidationHookTimeoutSeconds int32 = 300

type normalizedValidationHook struct {
	Image          string   `json:"image"`
	Command        []string `json:"command"`
	Args           []string `json:"args"`
	TimeoutSeconds int32    `json:"timeoutSeconds"`
}

func normalizeValidationHook(hook *openbaov1alpha1.ValidationHookConfig) (normalizedValidationHook, error) {
	if hook == nil {
		return normalizedValidationHook{}, fmt.Errorf("hook is required")
	}
	image := strings.TrimSpace(hook.Image)
	if image == "" {
		return normalizedValidationHook{}, fmt.Errorf("hook.image is required")
	}

	return normalizedValidationHook{
		Image:          image,
		Command:        append([]string{}, hook.Command...),
		Args:           append([]string{}, hook.Args...),
		TimeoutSeconds: ptr.Deref(hook.TimeoutSeconds, defaultValidationHookTimeoutSeconds),
	}, nil
}

func validationHookSpecHash(hook *openbaov1alpha1.ValidationHookConfig) (string, error) {
	normalized, err := normalizeValidationHook(hook)
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(normalized)
	if err != nil {
		return "", fmt.Errorf("failed to encode normalized validation hook: %w", err)
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

func validationHookJobName(clusterName, operationID, greenRevision, specHash string) string {
	payload := strings.Join([]string{operationID, greenRevision, specHash}, "|")
	sum := sha256.Sum256([]byte(payload))
	suffix := hex.EncodeToString(sum[:])[:12]

	base := strings.ToLower(fmt.Sprintf("%s%s-validation-hook", jobNamePrefix, clusterName))
	base = strings.ReplaceAll(base, "_", "-")
	maxBaseLen := 63 - 1 - len(suffix)
	if len(base) > maxBaseLen {
		base = strings.TrimRight(base[:maxBaseLen], "-")
	}
	return fmt.Sprintf("%s-%s", base, suffix)
}

// Write only the receipt and its operation ID. A later pass may have
// changed the phase or already committed the Job while this pass waited.
func (m *Manager) persistValidationHook(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, operationID string, next *openbaov1alpha1.BlueGreenValidationHookStatus) error {
	if m.adminOpsMutator == nil {
		return fmt.Errorf("adminops status mutator is required")
	}
	before := cluster.Status.BlueGreen
	if err := m.adminOpsMutator(ctx, cluster, func(obj *openbaov1alpha1.OpenBaoCluster) error {
		live := obj.Status.BlueGreen
		// An edit can trigger rollback. Clearing a receipt depends only
		// on the same live checkpoint, never on the current hook spec.
		if obj.UID != cluster.UID || !sameHookCheckpoint(live, before) || (next != nil && obj.Generation != cluster.Generation) {
			return fmt.Errorf("validation hook checkpoint changed")
		}
		if live.Commitment != nil && next != nil && next.Stage == openbaov1alpha1.BlueGreenValidationHookStageCommitted {
			if err := checkExecution(cluster, obj); err != nil {
				return err
			}
		}
		live.OperationID = operationID
		live.ValidationHook = next.DeepCopy()
		// Invalidate an approval prompt with the new receipt. The process
		// can stop before the workflow returns to its outer decision writer.
		if live.Phase == openbaov1alpha1.PhaseSyncing {
			withdrawOffer(live)
			invalidatePromotionHold(obj.Status.Operations, operationID)
		}
		return nil
	}, adminops.PatchUpgradeCheckpoint); err != nil {
		return fmt.Errorf("failed to persist blue/green validation hook status: %w", err)
	}
	return nil
}

func sameHookCheckpoint(live, before *openbaov1alpha1.BlueGreenStatus) bool {
	return live != nil && before != nil && live.Phase == before.Phase && live.OperationID == before.OperationID &&
		live.GreenRevision == before.GreenRevision && live.BlueRevision == before.BlueRevision &&
		reflect.DeepEqual(live.Commitment, before.Commitment) && reflect.DeepEqual(live.ValidationHook, before.ValidationHook)
}

func invalidatePromotionHold(ops *openbaov1alpha1.ClusterOperationsStatus, operationID string) {
	if ops == nil || ops.Upgrade == nil || ops.Upgrade.Active == nil {
		return
	}
	active := ops.Upgrade.Active
	if active.Strategy == openbaov1alpha1.UpdateStrategyBlueGreen && active.ExecutionID == operationID && active.Stage == openbaov1alpha1.UpgradeStageAwaitingPromotion {
		active.Stage = openbaov1alpha1.UpgradeStageSyncing
		active.Promotion = nil
	}
}

func (m *Manager) clearValidationHook(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster) error {
	id := cluster.Status.BlueGreen.OperationID
	if cluster.Status.BlueGreen.Phase == openbaov1alpha1.PhaseIdle {
		id = ""
	}
	return m.persistValidationHook(ctx, cluster, id, nil)
}

func (m *Manager) readValidationHookJob(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster,
) (*batchv1.Job, error) {
	receipt := cluster.Status.BlueGreen.ValidationHook
	if receipt == nil {
		return nil, fmt.Errorf("validation hook receipt is required")
	}
	job, err := opslifecycle.ReadManagedJob(
		ctx, m.executionReader(),
		types.NamespacedName{Namespace: cluster.Namespace, Name: receipt.JobName},
		cluster,
		openbaov1alpha1.GroupVersion.WithKind("OpenBaoCluster"),
		"observe blue-green validation hook",
	)
	if err != nil {
		return nil, err
	}
	if job.Name != receipt.JobName {
		return nil, fmt.Errorf("validation hook Job name %q does not match receipt %q", job.Name, receipt.JobName)
	}
	if job.Annotations[AnnotationValidationHookOperationID] != receipt.OperationID ||
		job.Annotations[AnnotationValidationHookGreenRevision] != receipt.GreenRevision ||
		job.Annotations[AnnotationValidationHookSpecHash] != receipt.SpecHash {
		return nil, fmt.Errorf("validation hook Job %s/%s identity annotations do not match the persisted receipt", job.Namespace, job.Name)
	}
	if receipt.JobUID != "" && job.UID != receipt.JobUID {
		return nil, fmt.Errorf("validation hook Job %s/%s UID %q does not match receipt UID %q", job.Namespace, job.Name, job.UID, receipt.JobUID)
	}
	return job, nil
}

func (m *Manager) buildValidationHookJob(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	receipt *openbaov1alpha1.BlueGreenValidationHookStatus,
	hook *openbaov1alpha1.ValidationHookConfig,
) (*batchv1.Job, error) {
	normalized, err := normalizeValidationHook(hook)
	if err != nil {
		return nil, err
	}

	verifiedDigest, err := m.verifyOperatorImageDigest(
		ctx,
		logger,
		cluster,
		normalized.Image,
		constants.ReasonValidationHookImageVerificationFailed,
		"Validation hook image verification failed",
	)
	if err != nil {
		return nil, err
	}

	jobLabels := map[string]string{
		constants.LabelAppName:          constants.LabelValueAppNameOpenBao,
		constants.LabelAppInstance:      cluster.Name,
		constants.LabelAppManagedBy:     constants.LabelValueAppManagedByOpenBaoOperator,
		constants.LabelOpenBaoCluster:   cluster.Name,
		constants.LabelOpenBaoComponent: ComponentValidationHook,
	}
	security.AddManagedWorkloadSecurityLabels(jobLabels, cluster)

	podSecurityContext := &corev1.PodSecurityContext{
		RunAsNonRoot: ptr.To(true),
		SeccompProfile: &corev1.SeccompProfile{
			Type: corev1.SeccompProfileTypeRuntimeDefault,
		},
	}
	if m.Platform != constants.PlatformOpenShift {
		podSecurityContext.RunAsUser = ptr.To(constants.UserNonRoot)
		podSecurityContext.RunAsGroup = ptr.To(constants.UserNonRoot)
	}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      receipt.JobName,
			Namespace: cluster.Namespace,
			Labels:    jobLabels,
			Annotations: map[string]string{
				AnnotationValidationHookOperationID:   receipt.OperationID,
				AnnotationValidationHookGreenRevision: receipt.GreenRevision,
				AnnotationValidationHookSpecHash:      receipt.SpecHash,
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          ptr.To(int32(0)),
			ActiveDeadlineSeconds: ptr.To(int64(normalized.TimeoutSeconds)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: maps.Clone(jobLabels)},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: ptr.To(false),
					ImagePullSecrets:             cluster.Spec.ImagePullSecrets,
					RestartPolicy:                corev1.RestartPolicyNever,
					SecurityContext:              podSecurityContext,
					Containers: []corev1.Container{{
						Name:    "validation",
						Image:   cmp.Or(verifiedDigest, normalized.Image),
						Command: normalized.Command,
						Args:    normalized.Args,
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							Capabilities: &corev1.Capabilities{
								Drop: []corev1.Capability{"ALL"},
							},
							ReadOnlyRootFilesystem: ptr.To(true),
							RunAsNonRoot:           ptr.To(true),
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("100m"),
								corev1.ResourceMemory: resource.MustParse("128Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("500m"),
								corev1.ResourceMemory: resource.MustParse("512Mi"),
							},
						},
					}},
				},
			},
		},
	}, nil
}

// commitValidationHook returns true only for the pass that can create the Job.
func (m *Manager) commitValidationHook(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	receipt *openbaov1alpha1.BlueGreenValidationHookStatus,
) (bool, error) {
	// Match the precision of the persisted metav1.Time on read-back.
	now := metav1.NewTime(time.Now().Truncate(time.Second))
	receipt.Stage = openbaov1alpha1.BlueGreenValidationHookStageCommitted
	receipt.CommittedAt = &now
	if err := m.persistValidationHook(ctx, cluster, cluster.Status.BlueGreen.OperationID, receipt); err != nil {
		return false, err
	}
	bg := cluster.Status.BlueGreen
	if bg == nil || bg.OperationID != receipt.OperationID || !reflect.DeepEqual(bg.ValidationHook, receipt) {
		return false, fmt.Errorf("validation hook commitment changed before Job creation")
	}
	if canDiscardUnstartedHook(bg.Phase) {
		// Only the pass that committed this receipt knows it did not
		// attempt creation. Recovery must still treat a missing Job as unknown.
		return false, m.clearValidationHook(ctx, cluster)
	}
	if bg.Phase != openbaov1alpha1.PhaseSyncing || bg.GreenRevision != receipt.GreenRevision {
		return false, fmt.Errorf("validation hook target changed before Job creation")
	}
	return true, nil
}

func (m *Manager) commitAndCreateValidationHookJob(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	hook *openbaov1alpha1.ValidationHookConfig,
) (*JobResult, bool, error) {
	receipt := cluster.Status.BlueGreen.ValidationHook.DeepCopy()
	job, err := m.buildValidationHookJob(ctx, logger, cluster, receipt, hook)
	if err != nil {
		return nil, false, err
	}
	if err := opslifecycle.PrepareManagedJobOwner(job, cluster, m.scheme); err != nil {
		return nil, false, fmt.Errorf("failed to prepare validation hook Job ownership %s/%s: %w", cluster.Namespace, receipt.JobName, err)
	}

	if cluster.Status.BlueGreen.Commitment != nil {
		if err := m.checkSyncCandidate(ctx, cluster); err != nil {
			return nil, false, err
		}
	}
	canCreate, err := m.commitValidationHook(ctx, cluster, receipt)
	if err != nil || !canCreate {
		return nil, err == nil, err
	}

	logger.Info("Creating pre-promotion validation hook Job", "job", receipt.JobName, "operationID", receipt.OperationID)
	if err := m.client.Create(ctx, job); err != nil {
		// The API server may have accepted the Job before the reply was lost.
		return m.observePersistedValidationHook(ctx, cluster, err)
	}
	return m.recordValidationHookJob(ctx, cluster, job)
}

func canDiscardUnstartedHook(phase openbaov1alpha1.BlueGreenPhase) bool {
	return phase == openbaov1alpha1.PhaseIdle || phase == openbaov1alpha1.PhaseRollingBack ||
		phase == openbaov1alpha1.PhaseRollbackCleanup
}

// Recovery only reads the committed identity. It never needs the requested
// hook or another attempt to create the Job.
func (m *Manager) observePersistedValidationHook(
	ctx context.Context,
	cluster *openbaov1alpha1.OpenBaoCluster,
	createErr error,
) (*JobResult, bool, error) {
	receipt := cluster.Status.BlueGreen.ValidationHook
	switch receipt.Stage {
	case openbaov1alpha1.BlueGreenValidationHookStageCommitted, openbaov1alpha1.BlueGreenValidationHookStageCreated:
		job, err := m.readValidationHookJob(ctx, cluster)
		if err != nil {
			return nil, false, m.validationHookReadFailed(ctx, cluster, createErr, err)
		}
		return m.recordValidationHookJob(ctx, cluster, job)
	case openbaov1alpha1.BlueGreenValidationHookStageUnknown:
		return nil, false, fmt.Errorf("pre-promotion hook execution %s is Unknown and will not be recreated automatically", receipt.OperationID)
	default:
		return nil, false, fmt.Errorf("pre-promotion hook execution %s has invalid stage %q", receipt.OperationID, receipt.Stage)
	}
}

func (m *Manager) validationHookReadFailed(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, createErr, readErr error,
) error {
	if !apierrors.IsNotFound(readErr) {
		if createErr != nil {
			return fmt.Errorf("validation hook Job create failed and its outcome could not be observed: create error: %v; read error: %w", createErr, readErr)
		}
		return readErr
	}
	bg := cluster.Status.BlueGreen
	receipt := bg.ValidationHook.DeepCopy()
	receipt.Stage = openbaov1alpha1.BlueGreenValidationHookStageUnknown
	if err := m.persistValidationHook(ctx, cluster, bg.OperationID, receipt); err != nil {
		if createErr != nil {
			return fmt.Errorf("validation hook Job create failed and marking the execution Unknown also failed: create error: %v; status error: %w", createErr, err)
		}
		return err
	}
	if createErr != nil {
		return fmt.Errorf("validation hook execution %s is Unknown after its committed Job creation failed: %w", receipt.OperationID, createErr)
	}
	return fmt.Errorf("validation hook execution %s is Unknown because committed Job %s/%s is missing", receipt.OperationID, cluster.Namespace, receipt.JobName)
}

// Persist the Job UID before its result, even if the first observation
// already shows a terminal Job.
func (m *Manager) recordValidationHookJob(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, job *batchv1.Job,
) (*JobResult, bool, error) {
	bg := cluster.Status.BlueGreen
	receipt := bg.ValidationHook.DeepCopy()
	result := jobResultFromJob(job)
	now := metav1.Now()
	switch {
	case receipt.Stage == openbaov1alpha1.BlueGreenValidationHookStageCommitted:
		receipt.Stage = openbaov1alpha1.BlueGreenValidationHookStageCreated
		receipt.JobUID = job.UID
		receipt.CreatedAt = &now
	case result.Running:
		return result, false, nil
	default:
		receipt.Stage = openbaov1alpha1.BlueGreenValidationHookStageTerminalObserved
		receipt.TerminalObservedAt = &now
		receipt.TerminalResult = openbaov1alpha1.BlueGreenValidationHookResultFailed
		if result.Succeeded {
			receipt.TerminalResult = openbaov1alpha1.BlueGreenValidationHookResultSucceeded
		}
	}
	if err := m.persistValidationHook(ctx, cluster, bg.OperationID, receipt); err != nil {
		return nil, false, err
	}
	return result, true, nil
}

// A prepared hook has no external effects. Once execution is committed,
// only that exact receipt can provide evidence for promotion.
func (m *Manager) prepareRequestedHook(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, hook *openbaov1alpha1.ValidationHookConfig,
) (bool, error) {
	bg := cluster.Status.BlueGreen
	id := strings.TrimSpace(bg.OperationID)
	if id == "" {
		if bg.ValidationHook != nil {
			return false, fmt.Errorf("blue/green operation ID is required")
		}
		return true, m.persistValidationHook(ctx, cluster, string(uuid.NewUUID()), nil)
	}
	green := strings.TrimSpace(bg.GreenRevision)
	if green == "" {
		return false, fmt.Errorf("green revision is required")
	}
	hash, err := validationHookSpecHash(hook)
	if err != nil {
		return false, err
	}
	if bg.Commitment != nil && bg.Commitment.HookSpecHash != hash {
		return false, fmt.Errorf("validation hook does not match the accepted requirements")
	}
	name := validationHookJobName(cluster.Name, id, green, hash)
	if receipt := bg.ValidationHook; receipt != nil {
		if receipt.OperationID == id && receipt.GreenRevision == green &&
			receipt.SpecHash == hash && receipt.JobName == name {
			return false, nil
		}
		if receipt.Stage != openbaov1alpha1.BlueGreenValidationHookStagePrepared {
			return false, fmt.Errorf("pre-promotion hook specification changed after execution %s was committed", receipt.OperationID)
		}
	}
	return true, m.persistValidationHook(ctx, cluster, id, &openbaov1alpha1.BlueGreenValidationHookStatus{
		OperationID: id, GreenRevision: green, SpecHash: hash, JobName: name,
		Stage: openbaov1alpha1.BlueGreenValidationHookStagePrepared, PreparedAt: ptr.To(metav1.Now()),
	})
}

func (m *Manager) reconcilePrePromotionHookJob(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
	hook *openbaov1alpha1.ValidationHookConfig,
) (*JobResult, bool, error) {
	if cluster == nil || cluster.Status.BlueGreen == nil {
		return nil, false, fmt.Errorf("blue/green status is required")
	}

	if hook != nil {
		if advanced, err := m.prepareRequestedHook(ctx, cluster, hook); err != nil || advanced {
			return nil, err == nil, err
		}
	}
	receipt := cluster.Status.BlueGreen.ValidationHook
	if receipt == nil {
		return nil, false, nil
	}
	switch receipt.Stage {
	case openbaov1alpha1.BlueGreenValidationHookStagePrepared:
		if hook == nil {
			return nil, false, fmt.Errorf("pre-promotion hook was removed after execution %s was prepared", receipt.OperationID)
		}
		return m.commitAndCreateValidationHookJob(ctx, logger, cluster, hook)
	case openbaov1alpha1.BlueGreenValidationHookStageTerminalObserved:
		result := &JobResult{Name: receipt.JobName, Exists: true}
		switch receipt.TerminalResult {
		case openbaov1alpha1.BlueGreenValidationHookResultSucceeded:
			result.Succeeded = true
		case openbaov1alpha1.BlueGreenValidationHookResultFailed:
			result.Failed = true
		default:
			return nil, false, fmt.Errorf("validation hook receipt has invalid terminal result %q", receipt.TerminalResult)
		}
		return result, false, nil
	default:
		return m.observePersistedValidationHook(ctx, cluster, nil)
	}
}

func (m *Manager) deleteTerminalValidationHookJob(
	ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster,
) error {
	job, err := m.readValidationHookJob(ctx, cluster)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	if err := m.client.Delete(ctx, job, client.Preconditions{UID: &job.UID}); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to delete terminal validation hook Job %s/%s: %w", job.Namespace, job.Name, err)
	}
	return nil
}

func (m *Manager) settleValidationHook(
	ctx context.Context,
	logger logr.Logger,
	cluster *openbaov1alpha1.OpenBaoCluster,
) (bool, recon.Result, error) {
	if cluster == nil || cluster.Status.BlueGreen == nil || cluster.Status.BlueGreen.ValidationHook == nil {
		return false, recon.Result{}, nil
	}
	bg := cluster.Status.BlueGreen
	receipt := bg.ValidationHook
	prepared := receipt.Stage == openbaov1alpha1.BlueGreenValidationHookStagePrepared
	terminal := receipt.Stage == openbaov1alpha1.BlueGreenValidationHookStageTerminalObserved

	// Observe a committed Job even if a policy edit prevents promotion.
	if !prepared && !terminal {
		if _, _, err := m.observePersistedValidationHook(ctx, cluster, nil); err != nil {
			return true, recon.Result{}, err
		}
		return true, requeueShort(), nil
	}
	// Only Syncing can start a prepared hook or consume a terminal result.
	if bg.Phase == openbaov1alpha1.PhaseSyncing {
		return false, recon.Result{}, nil
	}
	if prepared && !canDiscardUnstartedHook(bg.Phase) {
		return true, recon.Result{}, fmt.Errorf("validation hook execution %s was not committed before phase %s", receipt.OperationID, bg.Phase)
	}
	if terminal {
		if err := m.deleteTerminalValidationHookJob(ctx, cluster); err != nil {
			return true, recon.Result{}, err
		}
		logger.Info("Deleted terminal pre-promotion validation hook Job", "job", receipt.JobName, "operationID", receipt.OperationID)
	}
	if err := m.clearValidationHook(ctx, cluster); err != nil {
		return true, recon.Result{}, err
	}
	return true, requeueShort(), nil
}
