package rolling

import (
	"context"
	"errors"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/platform/constants"
	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
	recon "github.com/kubebao/openbao-operator/internal/platform/reconcile"
	"github.com/kubebao/openbao-operator/internal/port/adminops"
	portbackup "github.com/kubebao/openbao-operator/internal/port/backup"
	"github.com/kubebao/openbao-operator/internal/port/imageverify"
	portopenbao "github.com/kubebao/openbao-operator/internal/port/openbao"
	portworkload "github.com/kubebao/openbao-operator/internal/port/workload"
	"github.com/kubebao/openbao-operator/internal/service/upgrade"
	"github.com/kubebao/openbao-operator/internal/service/upgrade/raftops"
)

// WithCandidate binds a copy of the rolling manager to one Lifecycle pass.
func (m Manager) WithCandidate(next *portworkload.UpgradeCandidate) *Manager {
	m.candidate = next
	return &m
}

// Manager reconciles version and Raft-aware upgrade behavior for an OpenBaoCluster.
type Manager struct {
	candidate             *portworkload.UpgradeCandidate
	client                client.Client
	reader                client.Reader
	scheme                *runtime.Scheme
	backupRuntime         portbackup.PreUpgradeSnapshotRuntime
	recorder              events.EventRecorder
	clientFactory         raftops.OpenBaoClientFactory
	operatorImageVerifier imageverify.Verifier
	adminOpsMutator       adminops.StatusMutator
	voterRolloutGuard     portworkload.VoterRolloutGuard
}

// NewManager constructs a Manager that uses the provided Kubernetes client and scheme.
func NewManager(
	c client.Client,
	scheme *runtime.Scheme,
	backupRuntime portbackup.PreUpgradeSnapshotRuntime,
	operatorImageVerifier imageverify.Verifier,
	recorder ...events.EventRecorder,
) *Manager {
	var eventRecorder events.EventRecorder
	if len(recorder) > 0 {
		eventRecorder = recorder[0]
	}
	return &Manager{
		client:                c,
		reader:                c,
		scheme:                scheme,
		backupRuntime:         backupRuntime,
		recorder:              eventRecorder,
		clientFactory:         raftops.DefaultOpenBaoClientFactory,
		operatorImageVerifier: operatorImageVerifier,
	}
}

// WithReader configures a live reader for status read-before-write flows.
func (m *Manager) WithReader(reader client.Reader) *Manager {
	if reader != nil {
		m.reader = reader
	}
	return m
}

// WithVoterRolloutGuard configures publication validation and Raft catch-up checks.
func (m *Manager) WithVoterRolloutGuard(guard portworkload.VoterRolloutGuard) *Manager {
	m.voterRolloutGuard = guard
	return m
}

func (m *Manager) jobReader() client.Reader {
	if m.reader != nil {
		return m.reader
	}
	return m.client
}

// WithAdminOpsStatusMutator configures the adminops-plane status persistence hook.
func (m *Manager) WithAdminOpsStatusMutator(mutator adminops.StatusMutator) *Manager {
	if mutator != nil {
		m.adminOpsMutator = mutator
	}
	return m
}

func metricsFor(c *openbaov1alpha1.OpenBaoCluster) *upgrade.Metrics {
	return upgrade.NewMetrics(c.Namespace, c.Name)
}

// Reconcile advances one rolling attempt and collects superseded snapshot Jobs.
// A cleanup failure never releases a reservation or hides an upgrade error.
func (m *Manager) Reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	if err := portworkload.RequireRollingUpdate(cluster); err != nil {
		return recon.Result{}, err
	}
	hold := cluster.Status.BreakGlass
	if !cluster.Status.Initialized || cluster.Spec.Paused || cluster.DeletionTimestamp != nil || cluster.Annotations[constants.AnnotationRestoreHold] != "" || (hold != nil && hold.Active) {
		return recon.Result{RequeueAfter: constants.RequeueStandard}, nil
	}
	reservation := cluster.Status.OperationLock.DeepCopy()
	result, err := m.reconcile(ctx, logger, cluster)
	if err == nil && result.RequeueAfter <= 0 && !reservation.SameReservation(cluster.Status.OperationLock) {
		result.RequeueAfter = constants.RequeueShort
	}
	if cleanupErr := m.ScheduleSnapshotCleanup(ctx, cluster); cleanupErr != nil {
		logger.Error(cleanupErr, "Failed to schedule cleanup of pre-upgrade snapshot Jobs")
		if result.RequeueAfter <= 0 || result.RequeueAfter > time.Minute {
			result.RequeueAfter = time.Minute
		}
	}
	return result, err
}

func (m *Manager) reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (recon.Result, error) {
	logger = logger.WithValues(
		"specVersion", cluster.Spec.Version,
		"statusVersion", cluster.Status.CurrentVersion,
	)

	if progress := cluster.Status.Upgrade; progress != nil && progress.CompletedAt != nil {
		return m.finishPublishedUpgrade(ctx, logger, cluster)
	}
	if p := cluster.Status.RollingPreparation(); m.superseded(cluster, p) {
		return recon.Result{RequeueAfter: constants.RequeueShort}, m.withdrawPreparation(ctx, logger, cluster, p)
	}
	if err := upgrade.ValidateUpgradeTargetVersion(logger, cluster.Status.CurrentVersion, portworkload.RollingInputsFor(cluster).Version); err != nil {
		return recon.Result{}, err
	}
	if err := portopenbao.ValidateSealPlugins(cluster); err != nil {
		return recon.Result{}, operatorerrors.WrapPermanentConfig(err)
	}

	decision := decideUpgrade(cluster)
	observed := cluster.Status.UpgradeRequests.DeepCopy()
	result, err := m.execute(ctx, logger, cluster, decision)
	if errors.Is(err, errSnapshotPending) {
		result, err = recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	if writeErr := upgrade.CommitIgnoredRetry(ctx, m.adminOpsMutator, cluster, observed, decision.ignoredRetry); writeErr != nil {
		return recon.Result{}, errors.Join(err, writeErr)
	}
	return result, err
}

func (m *Manager) execute(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, decision upgradeDecision) (recon.Result, error) {
	if ready, err := m.prepareStart(ctx, logger, cluster, &decision); err != nil || !ready {
		return recon.Result{RequeueAfter: constants.RequeueShort}, err
	}
	if decision.action != upgradeIdle {
		logger.Info("Selected rolling upgrade action", "action", decision.action,
			"failureReason", cluster.Status.Upgrade.FailureReason(),
			"retryRequestField", upgrade.RequestRetryFieldPath)
	}
	if result, done, err := m.ensureUpgradeLock(ctx, logger, cluster, decision.action); done {
		return result, err
	}

	if portworkload.Transition(cluster) != nil {
		return m.reconcileTransition(ctx, logger, cluster, decision)
	}
	if cluster.Status.Upgrade != nil {
		// An older attempt can still have active workers. Keep its reservation
		// until the previous controller finishes or recovers the upgrade.
		return recon.Result{}, legacyUpgradeError()
	}
	return m.prepareUpgradeExecution(ctx, logger, cluster)
}

func legacyUpgradeError() error {
	return operatorerrors.WrapPermanentConfig(errors.New("unfinished legacy rolling upgrade: finish or recover the upgrade with the previous controller before migrating"))
}

// A resolved image change can need a snapshot even when the version
// strings match. Accepted attempts always follow their recorded decision.
func (m *Manager) prepareStart(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, decision *upgradeDecision) (bool, error) {
	if cluster.Status.Upgrade != nil {
		return true, nil
	}
	if next := m.candidate; next != nil && next.Publish != nil && next.Voters != nil {
		decision.action = upgradeStart
		return m.checkCandidate(ctx, logger, cluster)
	}
	// An absent assessment cannot start an upgrade. Release rechecks
	// outstanding workers against live state.
	if w := cluster.Status.Workload; w != nil && w.LastError != nil {
		decision.action = upgradeIdle
		return true, nil
	}
	if decision.action == upgradeStart || (m.candidate != nil && m.candidate.Voters != nil) {
		return false, m.releaseIdleUpgradeLock(ctx, logger, cluster)
	}
	return true, nil
}
