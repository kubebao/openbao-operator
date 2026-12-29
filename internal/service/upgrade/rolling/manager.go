package rolling

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	openbaov1alpha1 "github.com/kubebao/openbao-operator/api/v1alpha1"
	"github.com/kubebao/openbao-operator/internal/adapter/kube"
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
	active := upgrade.RollingExecution(cluster)
	outcome.Result, err = m.reconcile(ctx, logger, active, &outcome.Acknowledgements)
	if active != cluster {
		cluster.Status, cluster.ResourceVersion = active.Status, active.ResourceVersion
	}
	// Cleanup must not gate the current upgrade, idle lock release or a regular backup.
	if cleanupErr := m.scheduleSnapshotCleanup(ctx, cluster); cleanupErr != nil {
		logger.Error(cleanupErr, "Failed to schedule cleanup of pre-upgrade snapshot Jobs")
		if outcome.RequeueAfter <= 0 || outcome.RequeueAfter > time.Minute {
			outcome.RequeueAfter = time.Minute
		}
	}
	return outcome, err
}

func (m *Manager) reconcile(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, acknowledgements *upgrade.RequestAcknowledgements) (recon.Result, error) {
	logger = logger.WithValues(
		"specVersion", cluster.Spec.Version,
		"statusVersion", cluster.Status.CurrentVersion,
	)

	metrics := upgrade.NewMetrics(cluster.Namespace, cluster.Name)
	strategy := string(portworkload.EffectiveStrategy(cluster))

	if result, done := m.shouldSkipUpgradeReconcile(logger, cluster); done {
		return result, nil
	}
	if progress := cluster.Status.Upgrade; progress != nil && progress.CompletedAt != nil {
		return m.finishPublishedUpgrade(ctx, logger, cluster, metrics, strategy)
	}
	if err := upgrade.ValidateUpgradeTargetVersion(logger, cluster.Status.CurrentVersion, cluster.Spec.Version); err != nil {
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
	if result, done, err := m.ensureUpgradeLock(ctx, logger, cluster, metrics, strategy, decision.action); done || err != nil {
		return result, err
	}

	if result, done, err := m.prepareUpgradeExecution(ctx, logger, cluster, metrics, strategy, decision); done || err != nil {
		return result, err
	}

	return m.reconcileUpgradeExecution(ctx, logger, cluster, metrics, strategy)
}

// A resolved image change can need a snapshot even when the version
// strings match. Accepted attempts always follow their recorded decision.
func (m *Manager) prepareStart(ctx context.Context, logger logr.Logger, cluster *openbaov1alpha1.OpenBaoCluster, decision *upgradeDecision) (bool, error) {
	if cluster.Status.Upgrade != nil {
		return true, nil
	}
	if next := m.candidate; next != nil {
		if next.Publish != nil && next.Voters != nil {
			decision.action = upgradeStart
			return m.checkCandidate(ctx, logger, cluster)
		}
		// Storage and replica repairs need the reservation back. Only a
		// current snapshot in progress can keep it during a preparation hold.
		if running, err := m.pendingSnapshot(ctx, cluster); err != nil || running {
			return false, err
		}
		if w := cluster.Status.Workload; w != nil && w.LastError != nil {
			// The workload reconciler owns the retry interval for a rejected target.
			decision.action = upgradeIdle
			return true, nil
		}
		if decision.action == upgradeStart {
			return false, m.releaseIdleUpgradeLock(ctx, logger, cluster)
		}
	}
	if !portworkload.SameServerVersion(cluster) {
		return true, nil
	}
	state, err := kube.ObservePrefixRollout(ctx, m.jobReader(), cluster)
	if err != nil {
		return false, fmt.Errorf("observe voters before rolling upgrade: %w", err)
	}
	if state == portworkload.PrefixUnchanged {
		return true, nil
	}
	if m.candidate != nil {
		return false, m.releaseIdleUpgradeLock(ctx, logger, cluster)
	}
	// Standalone reconciliation of an already published template.
	decision.action = upgradeStart
	return state == portworkload.PrefixUpgrade, nil
}
