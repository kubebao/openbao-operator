package rolling

import (
	"context"
	"errors"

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

var (
	// ErrNoUpgradeToken indicates that no suitable upgrade JWT role is configured.
	ErrNoUpgradeToken = errors.New("no upgrade JWT role configured: set spec.upgrade.jwtAuthRole or enable spec.selfInit.oidc.enabled")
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
	clientConfig          portopenbao.ClientConfig
	operatorImageVerifier imageverify.Verifier
	adminOpsMutator       adminops.StatusMutator
	voterRolloutGuard     portworkload.VoterRolloutGuard
	Platform              string
}

// NewManager constructs a Manager that uses the provided Kubernetes client and scheme.
func NewManager(
	c client.Client,
	scheme *runtime.Scheme,
	backupRuntime portbackup.PreUpgradeSnapshotRuntime,
	clientConfig portopenbao.ClientConfig,
	operatorImageVerifier imageverify.Verifier,
	platform string,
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
		clientConfig:          clientConfig,
		operatorImageVerifier: operatorImageVerifier,
		Platform:              platform,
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

const rollingStrategy = string(openbaov1alpha1.UpdateStrategyRollingUpdate)

func metricsFor(c *openbaov1alpha1.OpenBaoCluster) *upgrade.Metrics {
	return upgrade.NewMetrics(c.Namespace, c.Name)
}

// Reconcile ensures upgrades progress safely for the given OpenBaoCluster.
//
// The upgrade state machine follows these phases:
//  1. Detection: Check if upgrade is needed or if we're resuming an existing one
//  2. Pre-upgrade Validation: Validate version, check cluster health
//  3. Initialize Upgrade: Set up upgrade state, lock StatefulSet partition
//  4. Pod-by-Pod Update: Step down leader if needed, update each pod in reverse ordinal order
//  5. Finalization: Clear upgrade state, update current version
//
// Returns the reconcile result for follow-up scheduling along with any error.
func (m *Manager) Reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster) (outcome upgrade.ReconcileResult, err error) {
	outcome.Result, err = m.reconcile(ctx, logger, cluster, &outcome.Acknowledgements)
	if errors.Is(err, errSnapshotPending) {
		outcome.Result = recon.Result{RequeueAfter: constants.RequeueShort}
		return outcome, nil
	}
	return outcome, err
}

func (m *Manager) reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, acknowledgements *upgrade.RequestAcknowledgements) (recon.Result, error) {
	logger = logger.WithValues(
		"specVersion", cluster.Spec.Version,
		"statusVersion", cluster.Status.CurrentVersion,
	)

	if !cluster.Status.Initialized {
		return recon.Result{RequeueAfter: constants.RequeueStandard}, nil
	}
	if portworkload.EffectiveStrategy(cluster) != openbaov1alpha1.UpdateStrategyRollingUpdate {
		return recon.Result{}, nil
	}
	if hold := cluster.Status.BreakGlass; hold != nil && hold.Active && cluster.Spec.BreakGlassAck != hold.Nonce {
		logger.Info("Upgrade paused for break glass", "reason", hold.Reason)
		return recon.Result{RequeueAfter: constants.RequeueStandard}, nil
	}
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
	acknowledgements.Merge(decision.acknowledgements)
	if ready, err := m.prepareStart(ctx, logger, cluster, &decision); err != nil || !ready {
		return recon.Result{RequeueAfter: constants.RequeueShort}, err
	}
	if decision.action != upgradeIdle {
		logger.Info("Selected rolling upgrade action", "action", decision.action,
			"failureReason", upgrade.UpgradeFailureReason(cluster.Status.Upgrade),
			"retryRequestField", upgrade.RequestRetryFieldPath)
	}
	if result, done, err := m.ensureUpgradeLock(ctx, logger, cluster, decision.action); done {
		return result, err
	}

	if result, err := m.prepareUpgradeExecution(ctx, logger, cluster, decision); result.RequeueAfter > 0 || err != nil {
		return result, err
	}

	return m.reconcileUpgradeExecution(ctx, logger, cluster)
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
