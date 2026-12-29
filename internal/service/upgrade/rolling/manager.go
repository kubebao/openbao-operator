package rolling

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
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

// Candidate carries the workload assessed for this pass. Only a new
// attempt needs to publish one. No candidate survives a retry or a restart.
type Candidate struct {
	Voters  *appsv1.StatefulSet
	Publish func(context.Context, logr.Logger, *openbaov1alpha1.OpenBaoCluster) (recon.Result, error)
}

// WithCandidate binds a copy of the rolling manager to one Lifecycle pass.
func (m Manager) WithCandidate(next *Candidate) *Manager {
	m.candidate = next
	return &m
}

// Manager reconciles version and Raft-aware upgrade behavior for an OpenBaoCluster.
type Manager struct {
	candidate             *Candidate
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
	waiting, err := m.checkPrefixRollout(ctx, cluster, &decision)
	if err != nil {
		return recon.Result{}, err
	}
	if waiting {
		return recon.Result{RequeueAfter: constants.RequeueShort}, nil
	}
	if decision.action == upgradeStart && m.candidate != nil {
		ready, err := m.checkCandidate(ctx, logger, cluster)
		if err != nil || !ready {
			return recon.Result{RequeueAfter: constants.RequeueShort}, err
		}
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

// A same-version spec can still require an image rollout. Preserve an
// existing operation and its retry decision until its checkpoint retires.
func (m *Manager) checkPrefixRollout(ctx context.Context, cluster *openbaov1alpha1.OpenBaoCluster, decision *upgradeDecision) (bool, error) {
	if cluster.Status.Upgrade != nil || !portworkload.SameServerVersion(cluster) {
		return false, nil
	}
	// Before publication, running Pods still match the old template.
	// Use the resolved candidate to identify a same-version image change.
	if m.candidate != nil && m.candidate.Publish != nil {
		decision.action = upgradeStart
		return false, nil
	}
	state, err := kube.ObservePrefixRollout(ctx, m.jobReader(), cluster)
	if err != nil {
		return false, fmt.Errorf("observe voters before rolling upgrade: %w", err)
	}
	switch state {
	case portworkload.PrefixUnchanged:
		return false, nil
	case portworkload.PrefixUpgrade:
		decision.action = upgradeStart
		return false, nil
	case portworkload.PrefixWaiting:
		return true, nil
	}
	return true, nil
}
